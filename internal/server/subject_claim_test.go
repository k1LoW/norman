package server

import (
	"testing"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// runsWithin runs passes until issue id leaves queued, and reports whether it did.
func (e *env) runsWithin(id string, rounds int) bool {
	for range rounds {
		e.passes(1)
		e.settle()
		if e.state_(id) != ledger.StateQueued {
			return true
		}
	}
	return false
}

// A start given up because norman stop canceled the issue after the pass listed it leaves the
// subject free, and the next issue for the subject starts.
func TestStartGivenUpForAStoppedIssueReleasesTheSubjectClaim(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneCommand})
	x := e.file("one", "ENG-1")
	listed, _, err := e.l.Current(e.ctx, x)
	if err != nil {
		t.Fatal(err)
	}
	if err := ops.Stop(e.ctx, e.l, x, "not needed"); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.startJob(e.ctx, listed); err != nil {
		t.Fatal(err)
	}
	if e.hasJob(x) {
		t.Fatal("setup: the canceled issue must not start")
	}
	ref, _ := ledger.SubjectClaimRef("one", "ENG-1")
	if owner, _, _ := e.l.ClaimOwner(e.ctx, ref); owner != "" {
		t.Errorf("the canceled issue holds the subject claim: %q", owner)
	}
	y := e.file("one", "ENG-1")
	if !e.runsWithin(y, 6) {
		t.Error("the next issue for the subject never starts")
	}
}

// norman stop of a retried issue while it is queued releases the subject claim the retry took,
// and the next issue for the subject starts.
func TestStopOfARetriedQueuedIssueReleasesTheSubjectClaim(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": failingCommand})
	x := e.file("one", "ENG-1")
	for range 6 {
		e.passes(1)
		e.settle()
	}
	if st := e.state_(x); st != ledger.StateFailed {
		e.dump(x)
		t.Fatalf("setup: x must fail, got %s", st)
	}
	e.srv.Cfg.Limits.Concurrency = 0 // keep the retried issue queued
	if err := ops.Retry(e.ctx, e.l, x); err != nil {
		t.Fatal(err)
	}
	ref, _ := ledger.SubjectClaimRef("one", "ENG-1")
	if owner, _, _ := e.l.ClaimOwner(e.ctx, ref); owner != x {
		t.Fatalf("setup: the retry must take the subject claim, got %q", owner)
	}
	if err := ops.Stop(e.ctx, e.l, x, "not needed"); err != nil {
		t.Fatal(err)
	}
	if owner, _, _ := e.l.ClaimOwner(e.ctx, ref); owner != "" {
		t.Errorf("the stopped issue holds the subject claim: %q", owner)
	}
	e.srv.Cfg.Limits.Concurrency = 4
	y := e.file("one", "ENG-1")
	if !e.runsWithin(y, 6) {
		t.Error("the next issue for the subject never starts")
	}
}

// A retried issue whose workflow is gone fails without a job and leaves the subject free, and the
// next issue for the subject starts.
func TestRetriedIssueFailedForAMissingWorkflowReleasesTheSubjectClaim(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": failingCommand})
	x := e.file("one", "ENG-1")
	for range 6 {
		e.passes(1)
		e.settle()
	}
	if st := e.state_(x); st != ledger.StateFailed {
		e.dump(x)
		t.Fatalf("setup: x must fail, got %s", st)
	}
	if _, err := e.l.Commit(e.ctx, ledger.MainRef, ledger.CommitOptions{}, func(tx *ledger.Tx) error {
		tx.Delete("workflows/one/main.ts")
		tx.SetMessage("remove workflow\n")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := ops.Retry(e.ctx, e.l, x); err != nil {
		t.Fatal(err)
	}
	e.passes(2)
	e.settle()
	if st := e.state_(x); st != ledger.StateFailed || e.hasJob(x) {
		t.Fatalf("setup: x must fail without a job, got %s", st)
	}
	ref, _ := ledger.SubjectClaimRef("one", "ENG-1")
	if owner, _, _ := e.l.ClaimOwner(e.ctx, ref); owner != "" {
		t.Errorf("the failed issue holds the subject claim: %q", owner)
	}
	e.push(map[string]string{"workflows/one/main.ts": oneCommand})
	y := e.file("one", "ENG-1")
	if !e.runsWithin(y, 6) {
		t.Error("the next issue for the subject never starts")
	}
}
