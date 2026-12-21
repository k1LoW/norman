package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// holdNextPush makes the next push the mirror receives wait in pre-receive, before the mirror
// checks the leases, until the returned func is called. It stands in for the round trip of a
// push to a remote mirror. Later pushes go through at once.
func holdNextPush(t *testing.T, mirror string) (release func()) {
	t.Helper()
	hook := "#!/bin/sh\ncat >/dev/null\nif [ -f slow ]; then rm -f slow; touch entered; n=0; while [ -f gate ] && [ $n -lt 600 ]; do sleep 0.1; n=$((n+1)); done; fi\nexit 0\n"
	if err := os.WriteFile(filepath.Join(mirror, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil { //nolint:gosec
		t.Fatal(err)
	}
	for _, f := range []string{"slow", "gate"} {
		if err := os.WriteFile(filepath.Join(mirror, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return func() { _ = os.Remove(filepath.Join(mirror, "gate")) }
}



// Stopping, from a node whose main is behind, an issue another node already ran to the end must
// not leave main unable to sync.
func TestSharedStopCatchesUpBeforeCanceling(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "x", Node: "b"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	b.runToEnd(x.ID)
	b.sync() // the mirror has x's end and b releases its claim
	b.sync()
	stopErr := ops.Stop(a.ctx, a.l, x.ID, "from a")
	t.Logf("stop on a: %v", stopErr)
	// Stop fetched the mirror, and what it fetched already says x is done.
	mm, _ := a.l.Repo.Resolve(a.ctx, ledger.MirrorMainRef)
	onMirror, err := a.l.IssueAt(a.ctx, mm, x.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("x on a's copy of the mirror's main right after stop: %s", onMirror.State)
	_, err = a.l.SyncMain(a.ctx)
	t.Logf("sync on a: %v", err)
	if err != nil {
		t.Fatalf("a's main must still sync after stop: %v", err)
	}
}

// A claim push cut off, as when the server shuts down mid-push, must not leave a local job
// claim that lets this node start the job without holding it on the mirror.
func TestSharedInterruptedClaimLeavesNoLocalClaim(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "ask", Body: "x", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	release := holdNextPush(t, a.l.Mirror(a.ctx))
	// The context ends while the push waits, as when the server shuts down mid-claim.
	ctx, cancel := context.WithTimeout(a.ctx, time.Second)
	ok, err := a.l.ClaimShared(ctx, []string{ledger.JobClaimRef(x.ID)}, x.ID)
	cancel()
	release()
	local, _ := a.l.Repo.Resolve(a.ctx, ledger.JobClaimRef(x.ID))
	t.Logf("interrupted claim: ok=%v err=%v; local claim left: %q", ok, err, local)

	// a starts again as Run does, with claimRunningJobs and recover, then syncs and passes.
	if err := a.srv.claimRunningJobs(a.ctx); err != nil {
		t.Fatal(err)
	}
	a.srv.recover(a.ctx)
	a.sync()
	a.srv.Pass(a.ctx)
	a.settle()
	// b, which may run x too, takes it on the mirror, where nobody holds it.
	for range 3 {
		b.srv.Pass(b.ctx)
		b.settle()
		b.sync()
	}
	t.Logf("a has job: %v, b has job: %v", a.hasJob(x.ID), b.hasJob(x.ID))
	if a.hasJob(x.ID) && b.hasJob(x.ID) {
		t.Fatal("x runs on both a and b")
	}
}

// Stopping an issue between its claim and its start must not keep its subject from the next
// issue on that subject.
func TestSharedStopAfterClaimReleasesSubject(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Subject: "o/r#1", Body: "x", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	a.srv.Pass(a.ctx) // claims x and its subject in the background
	a.settle()
	if err := ops.Stop(a.ctx, a.l, x.ID, "changed my mind"); err != nil {
		t.Fatal(err)
	}
	y, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Subject: "o/r#1", Body: "y", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	for range 6 {
		a.sync()
		b.sync()
		a.srv.Pass(a.ctx)
		a.settle()
		b.srv.Pass(b.ctx)
		b.settle()
	}
	ref, _ := ledger.SubjectClaimRef("one", "o/r#1")
	job, node, _, _ := a.l.ClaimInfo(a.ctx, ledger.MirrorClaimRef(ref))
	t.Logf("subject claim on the mirror: job=%s node=%q (x=%s)", ledger.ShortID(job), node, ledger.ShortID(x.ID))
	if a.state_(y.ID) == ledger.StateQueued && b.state_(y.ID) == ledger.StateQueued {
		t.Fatal("y stays queued on both nodes behind the subject claim of canceled x")
	}
}

// A job that fails at start because its workflow is gone must not keep its subject claim.
func TestSharedMissingWorkflowReleasesSubject(t *testing.T) {
	a, _ := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Subject: "o/r#1", Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.l.Commit(a.ctx, ledger.MainRef, ledger.CommitOptions{}, func(tx *ledger.Tx) error {
		tx.Delete("workflows/one/main.ts")
		tx.SetMessage("remove one\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		a.sync()
		a.srv.Pass(a.ctx)
		a.settle()
	}
	if st := a.state_(x.ID); st != ledger.StateFailed {
		t.Fatalf("x must fail for its missing workflow, got %s", st)
	}
	a.push(map[string]string{"workflows/one/main.ts": oneCommand})
	y, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Subject: "o/r#1", Body: "y"})
	if err != nil {
		t.Fatal(err)
	}
	for range 6 {
		a.sync()
		a.srv.Pass(a.ctx)
		a.settle()
	}
	ref, _ := ledger.SubjectClaimRef("one", "o/r#1")
	job, node, _, _ := a.l.ClaimInfo(a.ctx, ref)
	t.Logf("subject claim: job=%s node=%q (x=%s)", ledger.ShortID(job), node, ledger.ShortID(x.ID))
	if st := a.state_(y.ID); st != ledger.StateDone {
		t.Errorf("y must run once x failed, got %s", st)
	}
	// A restart's recover does release it.
	a.srv.recover(a.ctx)
	for range 3 {
		a.sync()
		a.srv.Pass(a.ctx)
		a.settle()
	}
	t.Logf("after recover: y is %s", a.state_(y.ID))
}

// The same steps on a ledger that is not shared, for comparison.
func TestSingleNodeMissingWorkflowReleasesSubject(t *testing.T) {
	a := newEnv(t)
	a.push(map[string]string{"workflows/one/main.ts": oneCommand})
	x := a.file("one", "o/r#1")
	_, err := a.l.Commit(a.ctx, ledger.MainRef, ledger.CommitOptions{}, func(tx *ledger.Tx) error {
		tx.Delete("workflows/one/main.ts")
		tx.SetMessage("remove one\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	a.passes(2)
	if st := a.state_(x); st != ledger.StateFailed {
		t.Fatalf("x must fail for its missing workflow, got %s", st)
	}
	a.push(map[string]string{"workflows/one/main.ts": oneCommand})
	y := a.file("one", "o/r#1")
	a.passes(4)
	if st := a.state_(y); st != ledger.StateDone {
		t.Fatalf("y must run once x failed, got %s", st)
	}
}

