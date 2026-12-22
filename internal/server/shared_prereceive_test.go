package server

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k1LoW/norman/internal/hooks"
	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// A hand push to an issue file whose job claim another node holds is refused by this node's ledger,
// as one with a local job branch is.
func TestSharedPreReceiveRefusesAnIssueHeldElsewhere(t *testing.T) {
	for _, kind := range []string{"state", "body", "delete"} {
		t.Run(kind, func(t *testing.T) {
			a, b := newSharedEnvs(t, nil)
			x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "ask", Body: "x"})
			if err != nil {
				t.Fatal(err)
			}
			a.sync()
			for range 3 {
				a.passes(1)
				a.settle()
			}
			if !a.hasJob(x.ID) {
				t.Fatal("setup: a must run x")
			}
			a.sync()
			b.sync()

			_, node, _, _ := b.l.ClaimInfo(b.ctx, ledger.MirrorClaimRef(ledger.JobClaimRef(x.ID)))
			t.Logf("b sees the job claim of x on the mirror held by node %q", node)
			serr := ops.Stop(b.ctx, b.l, x.ID, "from b")
			t.Logf("norman stop on b: %v", serr)
			if node != "a" || serr == nil {
				t.Fatal("setup: b must know that a holds x")
			}

			old, _ := b.l.Repo.Resolve(b.ctx, ledger.MainRef)
			data, ok, err := b.l.Repo.ReadFile(b.ctx, old, ledger.IssuePath(x.ID))
			if err != nil || !ok {
				t.Fatalf("read: %v %v", ok, err)
			}
			var next string
			switch kind {
			case "state":
				next = handCommit(t, b, ledger.IssuePath(x.ID), strings.Replace(string(data), "state: queued", "state: canceled", 1))
			case "body":
				next = handCommit(t, b, ledger.IssuePath(x.ID), string(data)+"\nmore context from b\n")
			case "delete":
				next = handCommit(t, b, ledger.IssuePath(x.ID), "")
			}
			herr := hooks.PreReceive(b.ctx, b.l.Repo, []hooks.RefUpdate{{Old: old, New: next, Ref: ledger.MainRef}}, nil)
			t.Logf("pre-receive on b: %v", herr)
			if herr != nil {
				return
			}
			if _, err := b.l.Repo.Git(b.ctx, "update-ref", ledger.MainRef, next, old); err != nil {
				t.Fatal(err)
			}
			b.sync()
			a.sync()
			t.Logf("x on a's main: %s", mustState(t, a, x.ID))

			v, _ := job.Load(a.ctx, a.l, x.ID)
			qs := v.OpenQuestions()
			if len(qs) != 1 {
				t.Fatalf("questions: %+v", qs)
			}
			if _, err := ops.Answer(a.ctx, a.l, x.ID, qs[0].QID, "yes"); err != nil {
				t.Fatal(err)
			}
			for range 5 {
				a.passes(1)
				a.settle()
			}
			log := a.recentLog()
			t.Logf("a's merge failures: %d", strings.Count(log, "does not merge cleanly"))
			t.Errorf("pre-receive on b accepted a hand edit of an issue that runs on node a")
			if a.hasJob(x.ID) {
				t.Errorf("a cannot merge x's job branch and keeps retrying; x is stuck on a")
			}
		})
	}
}

func mustState(t *testing.T, e *env, id string) string {
	t.Helper()
	head, _ := e.l.Repo.Resolve(e.ctx, ledger.MainRef)
	is, err := e.l.IssueAt(e.ctx, head, id)
	if err != nil {
		return "err: " + err.Error()
	}
	return is.State
}

// handCommit makes a commit on top of e's main that writes content to path, or deletes path when
// content is empty, as a human would in a working clone. It returns the commit without moving
// main.
func handCommit(t *testing.T, e *env, path, content string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "work")
	if out, err := exec.Command("git", "clone", "--quiet", "-b", "main", e.l.Path, dir).CombinedOutput(); err != nil { //nolint:gosec // git in a clone under t.TempDir
		t.Fatalf("%v %s", err, out)
	}
	run := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if content == "" {
		run("rm", "--quiet", path)
	} else if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	run("-c", "user.name=h", "-c", "user.email=h@example.com", "commit", "--quiet", "-am", "edit by hand")
	// The objects reach the ledger under a scratch ref, which is deleted once they are there.
	run("push", "--quiet", "origin", "HEAD:refs/heads/adv-tmp")
	run("push", "--quiet", "origin", ":refs/heads/adv-tmp")
	return run("rev-parse", "HEAD")
}

// The documented recovery from a conflict, merging the mirror's main in a clone and pushing it to the
// ledger, passes pre-receive even when the conflict is in an issue file another node holds the claim
// of, and both mains then sync.
func TestSharedConflictRecoveryThroughPreReceive(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "x", State: ledger.StateProposed, Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	if err := ops.Stop(b.ctx, b.l, x.ID, "from b"); err != nil {
		t.Fatal(err)
	}
	// Commands on an issue cannot conflict on main any more, so the conflict is in a workflow both
	// nodes changed.
	b.push(map[string]string{"workflows/one/main.ts": oneCommand + "// edited on b\n"})
	a.push(map[string]string{"workflows/one/main.ts": oneCommand + "// edited on a\n"})
	// Only main moves, so the claim b's stop took is still on the mirror when a resolves.
	if _, err := b.l.SyncMain(b.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.l.SyncMain(a.ctx); !errors.Is(err, ledger.ErrMainConflict) {
		t.Fatalf("setup: a must conflict with the mirror, got %v", err)
	}

	old, _ := a.l.Repo.Resolve(a.ctx, ledger.MainRef)
	mirror, _ := a.l.Repo.Resolve(a.ctx, ledger.MirrorMainRef)
	dir := filepath.Join(t.TempDir(), "work")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...) //nolint:gosec // git in a clone under t.TempDir
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	out, err := exec.Command("git", "clone", "--quiet", "-b", "main", a.l.Path, dir).CombinedOutput() //nolint:gosec // paths under t.TempDir
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	git("fetch", "--quiet", "origin", mirror)
	cmd := exec.Command("git", "-c", "user.name=h", "-c", "user.email=h@example.com", "merge", "--quiet", "FETCH_HEAD") //nolint:gosec // a fixed command
	cmd.Dir = dir
	_ = cmd.Run() // conflicts on the workflow
	git("checkout", "--theirs", "workflows/one/main.ts")
	git("add", "workflows/one/main.ts")
	// The resolution also changes the issue file, which b holds, so that it reads like neither side.
	f, err := os.OpenFile(filepath.Join(dir, ledger.IssuePath(x.ID)), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("resolved by hand\n"); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	git("add", ledger.IssuePath(x.ID))
	git("-c", "user.name=h", "-c", "user.email=h@example.com", "commit", "--quiet", "--no-edit")
	out, err = exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output() //nolint:gosec // a clone under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	next := strings.TrimSpace(string(out))
	// The objects reach the ledger without its hooks, which the call below runs instead.
	if out, err := exec.Command("git", "-C", a.l.Path, "fetch", "--quiet", dir, "HEAD").CombinedOutput(); err != nil { //nolint:gosec // paths under t.TempDir
		t.Fatalf("%v %s", err, out)
	}

	if sha, _ := a.l.Repo.Resolve(a.ctx, ledger.MirrorClaimRef(ledger.JobClaimRef(x.ID))); sha == "" {
		t.Fatal("setup: b's claim of x must be on the mirror")
	}
	if err := hooks.PreReceive(a.ctx, a.l.Repo, []hooks.RefUpdate{{Old: old, New: next, Ref: ledger.MainRef}}, nil); err != nil {
		t.Fatalf("pre-receive must accept a merge of the mirror's main: %v", err)
	}
	if err := a.l.Repo.UpdateRef(a.ctx, ledger.MainRef, next, old); err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	ha, _ := a.l.Repo.Resolve(a.ctx, ledger.MainRef)
	hb, _ := b.l.Repo.Resolve(b.ctx, ledger.MainRef)
	if ha != hb {
		t.Fatalf("both mains must sync after the recovery: a=%s b=%s", ha, hb)
	}
}
