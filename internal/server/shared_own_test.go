package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// checkedThenRetried leaves a's server with an earlier checked claim of x in own while a holds no
// claim of x and x is queued again.
func checkedThenRetried(t *testing.T, a, b *env, x string) {
	t.Helper()
	a.srv.Pass(a.ctx) // claimShared takes and checks x's claim in the background
	a.settle()
	a.srv.mu.Lock()
	own := a.srv.shared.own[x]
	a.srv.mu.Unlock()
	if own == "" {
		t.Fatal("setup: a's server must have checked its claim of x")
	}
	if err := ops.Stop(a.ctx, a.l, x, "not now"); err != nil {
		t.Fatal(err)
	}
	a.sync()
	a.sync()
	if sha, _ := a.l.Repo.Resolve(a.ctx, ledger.JobClaimRef(x)); sha != "" {
		t.Fatal("setup: a must have released x's claim once the mirror had the cancel")
	}
	if err := ops.Retry(a.ctx, a.l, x); err != nil {
		t.Fatal(err)
	}
	giveBackTheRetrysClaim(a, x)
	a.sync()
	b.sync()
	a.srv.mu.Lock()
	own = a.srv.shared.own[x]
	a.srv.mu.Unlock()
	t.Logf("a: own[x]=%v after stop, release and retry; x is %s", own, a.state_(x))
}

// A claim left by a stop that never finished is checked by claimShared and stillQueued before a job
// starts on it, even when the server once checked an earlier claim of the same issue.
func TestSharedStartChecksAStopsClaim(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "ask", Body: "x", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	checkedThenRetried(t, a, b, x.ID)
	// What a stop cut off between its claim and its cancel leaves behind.
	if ok, err := a.l.ClaimShared(a.ctx, []string{ledger.JobClaimRef(x.ID)}, x.ID); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	a.srv.Pass(a.ctx) // one pass, no settle
	a.srv.mu.Lock()
	claiming := a.srv.shared.claiming
	a.srv.mu.Unlock()
	a.settle()
	if a.hasJob(x.ID) && claiming != x.ID {
		t.Fatalf("a started x on the stop's claim in the first pass, without claimShared and stillQueued (claiming=%q)", ledger.ShortID(claiming))
	}
}

// The same, where b ran x to the end while the stop's claim push was on its way. The push's lease on
// an absent ref still holds once b's claim is swept, so a gets the claim with a stale view of the
// mirror's main, and the check keeps a from running x again.
func TestSharedStoppedJobDoesNotRunTwice(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "x", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	checkedThenRetried(t, a, b, x.ID)

	mirror := a.l.Mirror(a.ctx)
	release := holdNextPush(t, mirror)
	defer release()
	// a norman stop of x on a, cut off right after its claim, before it fetches again.
	claimed := make(chan error, 1)
	go func() {
		ok, err := a.l.ClaimShared(a.ctx, []string{ledger.JobClaimRef(x.ID)}, x.ID)
		if err == nil && !ok {
			err = os.ErrExist
		}
		claimed <- err
	}()
	for deadline := time.Now().Add(20 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(mirror, "entered")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the stop's claim push never reached the mirror")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// b claims x, runs it to the end, pushes the end and gives the claim back.
	b.runToEnd(x.ID)
	b.sync()
	b.sync()
	b.sync()
	release()
	if err := <-claimed; err != nil {
		t.Fatalf("the stop's claim: %v", err)
	}
	t.Logf("x on b: %s", b.state_(x.ID))
	a.srv.Pass(a.ctx)
	a.settle()
	evs, _ := a.l.JobEvents(a.ctx, x.ID)
	n := 0
	for _, ev := range evs {
		if ev.Type == ledger.EvIssueStarted {
			n++
		}
	}
	if a.hasJob(x.ID) {
		t.Logf("a started x (issue.started on a's jobs/x history: %d) though b ran it to %s", n, b.state_(x.ID))
		a.runToEnd(x.ID)
		_, err := a.l.SyncMain(a.ctx)
		t.Errorf("x ran on b and then on a; a's main after a's run: %s; a's SyncMain: %v", a.state_(x.ID), err)
	}
}

