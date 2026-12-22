package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// leftoverClaimAfterHistory stages, after history ran on a, the case of
// TestSharedClaimLeftByAStopIsCheckedBeforeStart (a stop killed after its claim) with the one race
// stillQueued exists for, where b claims, runs and releases x between the fetch and the push of that
// claim. It returns whether a started x.
func leftoverClaimAfterHistory(t *testing.T, workflow string, history func(a, b *env, id string), restart bool) (started bool) {
	t.Helper()
	a, b := newSharedEnvs(t, nil)
	if workflow != "one" {
		a.push(map[string]string{"workflows/" + workflow + "/main.ts": oneCommand})
	}
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: workflow, Body: "x", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	history(a, b, x.ID)
	a.sync()
	a.sync()
	b.sync()
	if a.state_(x.ID) != ledger.StateQueued || b.state_(x.ID) != ledger.StateQueued {
		t.Fatalf("x must be queued on both after the history: a=%s b=%s", a.state_(x.ID), b.state_(x.ID))
	}
	mirror := a.l.Mirror(a.ctx)
	if c := mirrorClaim(t, mirror, ledger.JobClaimRef(x.ID)); c != "" {
		t.Fatalf("the history must leave no claim on the mirror: %s", c)
	}
	if sha, _ := a.l.Repo.Resolve(a.ctx, ledger.JobClaimRef(x.ID)); sha != "" {
		t.Fatal("the history must leave no local claim on a")
	}
	a.srv.mu.Lock()
	t.Logf("shared.own[x] on a after the history: %v", a.srv.shared.own[x.ID])
	a.srv.mu.Unlock()

	// What a stop killed after its claim and before its cancel leaves behind, with the claim's
	// push slow on its way to the mirror.
	release := holdNextPush(t, mirror)
	defer release()
	type res struct {
		ok  bool
		err error
	}
	claimed := make(chan res, 1)
	go func() {
		ok, err := a.l.ClaimShared(a.ctx, []string{ledger.JobClaimRef(x.ID)}, x.ID)
		claimed <- res{ok, err}
	}()
	for deadline := time.Now().Add(20 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(mirror, "entered")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the claim push never reached the mirror")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Meanwhile b claims x, runs it to the end, pushes the end and releases its claim.
	b.runToEnd(x.ID)
	b.sync()
	b.sync()
	if c := mirrorClaim(t, mirror, ledger.JobClaimRef(x.ID)); c != "" {
		t.Fatalf("b must have released its claim: %s", c)
	}
	release()
	if r := <-claimed; r.err != nil || !r.ok {
		t.Fatalf("the leftover claim: %v %v", r.ok, r.err)
	}
	t.Logf("x on b: %s; x on a's main: %s; claim on the mirror: %s", b.state_(x.ID), a.state_(x.ID), mirrorClaim(t, mirror, ledger.JobClaimRef(x.ID)))

	if restart {
		a.srv.mu.Lock()
		a.srv.shared.own = nil // what a restarted server knows
		a.srv.mu.Unlock()
	}
	// The loop of Run runs syncShared, which does nothing within sharedInterval of the last sync
	// while main is unchanged, and then Pass.
	for range 3 {
		a.srv.syncShared(a.ctx)
		a.srv.Pass(a.ctx)
		a.settle()
		if a.hasJob(x.ID) {
			return true
		}
	}
	return false
}

// giveBackTheRetrysClaim releases the job claim a retry on a keeps for a's server, and sweeps it off
// the mirror, so that another node may take the issue. What follows checks that any later claim is
// checked before a job starts on it, whatever a's server knew of earlier ones.
func giveBackTheRetrysClaim(a *env, id string) {
	a.t.Helper()
	if err := a.l.ReleaseOwned(a.ctx, ledger.JobClaimRef(id), id); err != nil {
		a.t.Fatal(err)
	}
	a.sync()
}

func stoppedBeforeStartThenRetried(a, _ *env, id string) {
	a.t.Helper()
	// One pass takes and checks the claim; the job is not started yet.
	a.srv.Pass(a.ctx)
	a.settle()
	if a.hasJob(id) {
		a.t.Fatal("one pass must only claim")
	}
	if err := ops.Stop(a.ctx, a.l, id, "not now"); err != nil {
		a.t.Fatal(err)
	}
	a.sync()
	a.sync()
	if err := ops.Retry(a.ctx, a.l, id); err != nil {
		a.t.Fatal(err)
	}
	giveBackTheRetrysClaim(a, id)
}

func failedForMissingWorkflowThenRetried(a, _ *env, id string) {
	a.t.Helper()
	// The workflow is taken off main, as a rename or a revert would, before x starts.
	if _, err := a.l.Commit(a.ctx, ledger.MainRef, ledger.CommitOptions{}, func(tx *ledger.Tx) error {
		tx.Delete("workflows/later/main.ts")
		tx.SetMessage("remove workflow\n")
		return nil
	}); err != nil {
		a.t.Fatal(err)
	}
	a.sync()
	for range 3 {
		a.srv.Pass(a.ctx)
		a.settle()
	}
	if got := a.state_(id); got != ledger.StateFailed {
		a.t.Fatalf("x must fail for its missing workflow, got %s", got)
	}
	a.push(map[string]string{"workflows/later/main.ts": oneCommand})
	a.sync()
	a.sync()
	if err := ops.Retry(a.ctx, a.l, id); err != nil {
		a.t.Fatal(err)
	}
	giveBackTheRetrysClaim(a, id)
}

func stoppedByTheStopItself(a, _ *env, id string) {
	a.t.Helper()
	// The server never claimed x, so shared.own never had it.
	if err := ops.Stop(a.ctx, a.l, id, "not now"); err != nil {
		a.t.Fatal(err)
	}
	a.sync()
	a.sync()
	if err := ops.Retry(a.ctx, a.l, id); err != nil {
		a.t.Fatal(err)
	}
	giveBackTheRetrysClaim(a, id)
}

// A claim a killed stop left behind is checked before a job starts on it, whatever the server knew of
// earlier claims of the issue, so x, which b ran to the end, never runs on a.
func TestSharedStartChecksAClaimAfterRetry(t *testing.T) {
	for _, tt := range []struct {
		name     string
		workflow string
		history  func(a, b *env, id string)
		restart  bool
	}{
		{"control: the server never claimed x before", "one", stoppedByTheStopItself, false},
		{"control: claimed, stopped, retried, then the server restarted", "one", stoppedBeforeStartThenRetried, true},
		{"claimed, stopped before the start, retried", "one", stoppedBeforeStartThenRetried, false},
		{"claimed, failed for a missing workflow, retried", "later", failedForMissingWorkflowThenRetried, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if leftoverClaimAfterHistory(t, tt.workflow, tt.history, tt.restart) {
				t.Error("a started x, which b already ran to the end, on a claim stillQueued never checked")
			}
		})
	}
}
