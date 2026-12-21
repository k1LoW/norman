package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// A worktree step whose claim push the mirror declines for a reason other than another claim stays
// in flight and is tried again, and is not recorded as a worktree another job holds.
func TestSharedDeclinedPushIsAnError(t *testing.T) {
	t.Run("control: the mirror takes pushes", func(t *testing.T) { advDeclinedPush(t, false) })
	t.Run("the mirror declines pushes", func(t *testing.T) { advDeclinedPush(t, true) })
}

func advDeclinedPush(t *testing.T, decline bool) {
	a, _ := newSharedEnvs(t, nil)
	repo := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", repo},
		{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	// ghq cannot find the repository until the flag exists.
	flag := filepath.Join(t.TempDir(), "ghq-works")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ghq"), []byte("#!/bin/sh\n[ -f "+shellQuote(flag)+" ] || exit 1\n[ \"$1\" = list ] && echo "+shellQuote(repo)+"\nexit 0\n"), 0o755); err != nil { //nolint:gosec
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	a.push(map[string]string{"workflows/hold/main.ts": `
import { fail, type Workflow } from "norman";
export default function (w: Workflow) {
  const wt = w.worktree({ repo: "o/r", branch: "b" });
  if (!wt.claimed) fail("no worktree");
  w.ask("done?", ["yes", "no"]);
}`})
	a.sync()

	x := a.file("hold", "")
	for range 6 {
		a.passes(1)
		a.settle()
	}
	claim := ledger.WorktreeClaimRef("o/r", "b")
	owner, _, _ := a.l.ClaimOwner(a.ctx, claim)
	t.Logf("x is %s; worktree steps so far: %s", a.state_(x), advWorktreeResults(t, a, x))
	t.Logf("local owner of the worktree claim: %q; on the mirror: %q", owner, mirrorClaim(t, a.mirrorPath(), claim))
	if a.state_(x) != ledger.StateFailed || owner != "" {
		a.dump(x)
		t.Fatal("setup: x must have failed at its worktree step and given the claim back")
	}

	// ghq works again, and the mirror declines pushes for now (fetches still work).
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(a.mirrorPath(), "hooks", "pre-receive")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if decline {
		if err := os.WriteFile(hook, []byte("#!/bin/sh\necho 'the mirror takes no pushes right now' >&2\nexit 1\n"), 0o755); err != nil { //nolint:gosec
			t.Fatal(err)
		}
	}
	if err := ops.Retry(a.ctx, a.l, x); err != nil {
		t.Fatal(err)
	}
	for range 6 {
		a.srv.syncShared(a.ctx)
		a.srv.Pass(a.ctx)
		a.settle()
	}
	got := advWorktreeResults(t, a, x)
	t.Logf("after the retry x is %s; worktree steps: %s", a.state_(x), got)
	t.Logf("worktree claim on the mirror: %q", mirrorClaim(t, a.mirrorPath(), claim))
	if strings.Contains(got, `"status":"succeeded","result":{"branch":"b","claimed":false`) {
		t.Fatal("a push the mirror declined was recorded as a worktree another job holds")
	}
}

// advWorktreeResults returns every finished worktree step of the job, in order.
func advWorktreeResults(t *testing.T, e *env, id string) string {
	t.Helper()
	ref, sha, err := e.l.Head(e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	_ = ref
	evs, err := e.l.EventsAt(e.ctx, sha, id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		if ev.Type == ledger.EvStepFinished && strings.Contains(string(ev.Data), `"claimed"`) {
			out = append(out, string(ev.Data))
		}
	}
	return strings.Join(out, " | ")
}
