package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// claimThenFetchFails stages, after history ran on a, a's own claimShared with the race
// stillQueued exists for (b claims, runs and releases x between the fetch and the push of a's claim)
// and a mirror that a cannot fetch from right after its push, so stillQueued returns an error.
// It returns whether a started x.
func claimThenFetchFails(t *testing.T, history func(a, b *env, id string)) (started bool) {
	t.Helper()
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "x", Node: "any"})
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
	a.srv.mu.Lock()
	t.Logf("shared.own[x] on a after the history: %v", a.srv.shared.own[x.ID])
	a.srv.mu.Unlock()

	release := holdNextPush(t, mirror)
	defer release()
	a.srv.Pass(a.ctx) // startJob calls claimShared, whose claim push is slow on its way
	for deadline := time.Now().Add(20 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(mirror, "entered")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the claim push never reached the mirror")
		}
		time.Sleep(10 * time.Millisecond)
	}
	b.runToEnd(x.ID)
	b.sync()
	b.sync()
	if c := mirrorClaim(t, mirror, ledger.JobClaimRef(x.ID)); c != "" {
		t.Fatalf("b must have released its claim: %s", c)
	}
	// a's push still gets through, and then a cannot fetch for a moment.
	if out, err := exec.Command("git", "--git-dir", a.l.Path, "config", "remote.mirror.uploadpack", "false").CombinedOutput(); err != nil { //nolint:gosec // a ledger under t.TempDir
		t.Fatalf("%v %s", err, out)
	}
	release()
	a.settle()
	if out, err := exec.Command("git", "--git-dir", a.l.Path, "config", "--unset", "remote.mirror.uploadpack").CombinedOutput(); err != nil { //nolint:gosec // a ledger under t.TempDir
		t.Fatalf("%v %s", err, out)
	}
	local, _ := a.l.Repo.Resolve(a.ctx, ledger.JobClaimRef(x.ID))
	t.Logf("x on b: %s; x on a's main: %s; a's local claim kept: %v; claim on the mirror: %s", b.state_(x.ID), a.state_(x.ID), local != "", mirrorClaim(t, mirror, ledger.JobClaimRef(x.ID)))
	t.Logf("a's log:\n%s", a.recentLog())

	for round := range 2 {
		for range 3 {
			a.srv.syncShared(a.ctx)
			a.srv.Pass(a.ctx)
			a.settle()
			if a.hasJob(x.ID) {
				// What the second run leaves behind.
				for range 6 {
					a.srv.Pass(a.ctx)
					a.settle()
				}
				_, serr := a.l.SyncMain(a.ctx)
				for range 3 {
					a.srv.Pass(a.ctx)
					a.settle()
				}
				t.Logf("after a ran x too: jobs/x still on a: %v; sync of a's main: %v", a.hasJob(x.ID), serr)
				t.Logf("a's log:\n%s", a.recentLog())
				return true
			}
		}
		if round == 0 {
			// mirrorRetry passes, and claimShared may run again.
			a.srv.mu.Lock()
			a.srv.shared.claimErr = time.Time{}
			a.srv.mu.Unlock()
		}
	}
	return false
}

// After the server once checked a claim of x that it then lost to a stop and a retry, a new claim
// whose check against the mirror fails does not start x. b ran x to the end in the meantime.
func TestSharedNoStartAfterStillQueuedFailed(t *testing.T) {
	for _, tt := range []struct {
		name    string
		history func(a, b *env, id string)
	}{
		{"control: the server never claimed x before", stoppedByTheStopItself},
		{"claimed, stopped before the start, retried", stoppedBeforeStartThenRetried},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if claimThenFetchFails(t, tt.history) {
				t.Error("a started x, which b already ran to the end, though stillQueued failed for the claim")
			}
		})
	}
}
