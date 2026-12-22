package server

import (
	"fmt"
	"math/rand"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)


// b stops a queued issue for a that nobody holds yet. a, which syncs only later, never starts it,
// and its main keeps syncing once b's cancel arrives.
func TestSharedStopFromOtherNodeIsNeverRun(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "ask", Body: "x"}) // affinity a
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	if err := ops.Stop(b.ctx, b.l, x.ID, "from b"); err != nil {
		t.Fatalf("stop on b: %v", err)
	}
	for range 3 {
		a.passes(1)
		a.settle()
	}
	if a.hasJob(x.ID) {
		t.Fatal("a must not start an issue b stopped")
	}
	b.sync()
	a.sync()
	if got := a.state_(x.ID); got != ledger.StateCanceled {
		t.Fatalf("x on a is %s, want canceled", got)
	}
}

// x runs on a and is stopped there, retried on b, and run again on a to the end.
func TestSharedRetryOnOtherNodeRunsOnOwner(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "ask", Subject: "o/r#9", Body: "x"}) // affinity a
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	for range 3 {
		a.passes(1)
		a.settle()
	}
	if err := ops.Stop(a.ctx, a.l, x.ID, "stop"); err != nil {
		t.Fatal(err)
	}
	a.passes(2)
	t.Logf("a: x is %s, jobs/x %v", a.state_(x.ID), a.hasJob(x.ID))
	a.sync()
	b.sync()
	if err := ops.Retry(b.ctx, b.l, x.ID); err != nil {
		t.Fatalf("retry on b: %v", err)
	}
	b.sync()
	a.sync()
	for range 3 {
		a.passes(1)
		a.settle()
	}
	t.Logf("a: x is %s, jobs/x %v", a.state_(x.ID), a.hasJob(x.ID))
	if _, err := ops.Answer(a.ctx, a.l, x.ID, "q2", "yes"); err != nil {
		t.Logf("answer: %v", err)
	}
	a.runToEnd(x.ID)
	a.sync()
	b.sync()
	a.sync()
	t.Logf("b: x is %s", b.state_(x.ID))
	if b.state_(x.ID) != ledger.StateDone {
		t.Logf("a log:\n%s", a.recentLog())
	}
	out, _ := exec.Command("git", "-C", a.mirrorPath(), "for-each-ref", "refs/norman/claims").CombinedOutput() //nolint:gosec // a mirror under t.TempDir
	t.Logf("mirror claims:\n%s", out)
	if b.state_(x.ID) != ledger.StateDone || len(out) > 0 {
		t.Fatalf("x must end done on both nodes with no claim left")
	}
}



// norman stop does not fail because the server's sync fetches the mirror at the same moment.
func TestSharedStopDuringTheServersSync(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "ask", Body: "x", Node: "b"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	fails := 0
	var sample string
	for i := range 20 {
		if _, err := ops.New(b.ctx, b.l, ops.NewOptions{Workflow: "one", Body: fmt.Sprint(i), Node: "b"}); err != nil {
			t.Fatal(err)
		}
		if _, err := b.l.SyncMain(b.ctx); err != nil {
			t.Fatal(err)
		}
		a.startSync()
		// The stop fetches first; a stop that gets past the fetch is undone by failing on a later
		// line, so the loop keeps going with x queued.
		err := ops.Stop(a.ctx, a.l, ledger.ShortID(x.ID)+"-missing", "x")
		if err != nil && strings.Contains(err.Error(), "checking which node runs issue") {
			fails++
			sample = err.Error()
		}
		a.settle()
	}
	t.Logf("%d of 20 stops failed on the fetch; one: %s", fails, sample)
	if fails > 0 {
		t.Fatalf("norman stop failed on the server's own fetch, with the mirror reachable")
	}
}

// A claim that fetches the mirror while the server's sync does is not taken for a mirror failure,
// so the node neither gives the claim back nor stops claiming for mirrorRetry.
func TestSharedClaimDuringTheServersSync(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	hits := 0
	for i := range 15 {
		x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "ask", Body: fmt.Sprint(i)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ops.New(b.ctx, b.l, ops.NewOptions{Workflow: "one", Body: fmt.Sprint(i), Node: "b"}); err != nil {
			t.Fatal(err)
		}
		if _, err := b.l.SyncMain(b.ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := a.l.SyncMain(a.ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := ops.New(b.ctx, b.l, ops.NewOptions{Workflow: "one", Body: fmt.Sprint(i) + "b", Node: "b"}); err != nil {
			t.Fatal(err)
		}
		if _, err := b.l.SyncMain(b.ctx); err != nil {
			t.Fatal(err)
		}
		cur, _, _ := a.l.Current(a.ctx, x.ID)
		a.srv.mu.Lock()
		a.srv.shared.claimErr = time.Time{}
		a.srv.mu.Unlock()
		a.startSync()
		a.srv.claimShared(a.ctx, cur)
		a.settle()
		a.srv.mu.Lock()
		backoff := !a.srv.shared.claimErr.IsZero()
		a.srv.mu.Unlock()
		if backoff {
			hits++
		}
		if err := ops.Stop(a.ctx, a.l, x.ID, "next"); err != nil {
			t.Logf("stop: %v", err)
		}
	}
	t.Logf("claim backoff after %d of 15 rounds", hits)
	t.Logf("a log:\n%s", a.recentLog())
	if hits > 0 {
		t.Fatalf("a's own sync made its claim look like a mirror failure")
	}
}

// Several issues filed on both nodes; syncs and passes run in a random order. No job id may have
// jobs/<id> on both nodes, and every issue must end done on both.
func TestSharedRandomInterleaving(t *testing.T) {
	for seed := int64(1); seed <= 2; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed)) //nolint:gosec // a seeded order of test steps, not a secret
			a, b := newSharedEnvs(t, nil)
			nodes := []*env{a, b}
			var ids []string
			for i := range 6 {
				e := nodes[rng.Intn(2)]
				spec := []string{"any", "a", "b", "!a", "!b", ""}[rng.Intn(6)]
				subject := ""
				if rng.Intn(2) == 0 {
					subject = fmt.Sprintf("o/r#%d", i+1)
				}
				x, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "one", Subject: subject, Body: "x", Node: spec})
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, x.ID)
			}
			check := func(step int, what string) {
				for _, id := range ids {
					if a.hasJob(id) && b.hasJob(id) {
						t.Fatalf("step %d (%s): %s has jobs/<id> on both nodes", step, what, ledger.ShortID(id))
					}
				}
			}
			for step := range 120 {
				e := nodes[rng.Intn(2)]
				var what string
				switch rng.Intn(4) {
				case 0:
					what = e.l.Node + ".sync"
					e.startSync()
					e.settle()
				case 1:
					what = e.l.Node + ".startSync+pass"
					e.startSync()
					e.srv.Pass(e.ctx)
					e.settle()
				case 2:
					what = e.l.Node + ".pass"
					e.srv.Pass(e.ctx)
				default:
					what = e.l.Node + ".pass+settle"
					e.srv.Pass(e.ctx)
					e.settle()
				}
				check(step, what)
			}
			for range 20 {
				for _, e := range nodes {
					// The backoff of TestSharedClaimDuringTheServersSync is not what this test looks at.
					e.srv.mu.Lock()
					e.srv.shared.claimErr = time.Time{}
					e.srv.mu.Unlock()
					e.sync()
					e.passes(1)
					e.settle()
				}
				check(-1, "drain")
			}
			for _, e := range nodes {
				e.sync()
			}
			for _, id := range ids {
				for _, e := range nodes {
					if st := e.state_(id); st != ledger.StateDone {
						t.Errorf("%s is %s on %s", ledger.ShortID(id), st, e.l.Node)
					}
				}
				evs, _ := a.l.JobEvents(a.ctx, id)
				n := 0
				for _, ev := range evs {
					if ev.Type == ledger.EvIssueStarted {
						n++
					}
				}
				if n != 1 {
					t.Errorf("%s started %d times", ledger.ShortID(id), n)
				}
			}
			for _, e := range nodes {
				if strings.Contains(e.recentLog(), "merge job branch") {
					t.Errorf("%s: a merge failed", e.l.Node)
				}
			}
			if out, _ := exec.Command("git", "-C", a.mirrorPath(), "for-each-ref", "refs/norman/claims").CombinedOutput(); len(out) > 0 { //nolint:gosec // a mirror under t.TempDir
				t.Errorf("claims left on the mirror after every issue ended:\n%s", out)
			}
			if t.Failed() {
				for _, id := range ids {
					is, _, _ := a.l.Current(a.ctx, id)
					t.Logf("issue %s node=%q subject=%q", ledger.ShortID(id), is.Node, is.Subject)
				}
				for _, e := range nodes {
					out, _ := e.l.Repo.Git(e.ctx, "for-each-ref", "--format=%(refname) %(objectname:short)", "refs/norman/claims", "refs/norman/mirror/claims", "refs/norman/jobs")
					t.Logf("%s refs:\n%s", e.l.Node, out)
					e.srv.mu.Lock()
					t.Logf("%s shared state: %+v", e.l.Node, e.srv.shared)
					e.srv.mu.Unlock()
				}
				out, _ := exec.Command("git", "-C", a.mirrorPath(), "for-each-ref", "refs/norman/claims").CombinedOutput() //nolint:gosec // a mirror under t.TempDir
				t.Logf("mirror claims:\n%s", out)
				t.Logf("a log:\n%s", a.recentLog())
				t.Logf("b log:\n%s", b.recentLog())
			}
		})
	}
}
