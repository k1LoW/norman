package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// slowFetch makes every fetch of l's mirror wait in upload-pack while the file slow exists in the
// returned directory, and touches entered there when one starts waiting.
func slowFetch(ctx context.Context, t *testing.T, l *ledger.Ledger, secs int) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "upload-pack")
	body := "#!/bin/sh\nd=" + dir + "\nif [ -f $d/slow ]; then touch $d/entered; sleep " + strconv.Itoa(secs) + "; fi\nexec git upload-pack \"$@\"\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil { //nolint:gosec // a test hook under t.TempDir
		t.Fatal(err)
	}
	if _, err := l.Repo.Git(ctx, "config", "remote.mirror.uploadpack", script); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "slow"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A clean that recorded issue.cleaned on main and then failed in its teardown keeps the issue's
// claim until main on the mirror has the clean. Another node cannot retry the issue meanwhile,
// and no main conflicts.
func TestSharedFailedCleanKeepsItsClaimUntilTheMirrorHasIt(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "x", Node: "any", State: ledger.StateProposed})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	if err := ops.Stop(a.ctx, a.l, x.ID, "stop"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		a.sync()
		b.sync()
	}
	unlock, err := a.l.LockIssues(a.ctx)
	if err != nil {
		t.Fatal(err)
	}
	cerr := ops.Clean(a.ctx, a.l, x.ID, time.Time{}, func(*ledger.Issue) (ops.Remains, error) {
		return ops.Remains{}, errors.New("herdr unreachable")
	}, nil)
	unlock()
	if cerr == nil {
		t.Fatal("setup: the clean must fail in its teardown")
	}
	// A sync that was under way sweeps what has no local ref.
	if err := a.l.SweepClaims(a.ctx); err != nil {
		t.Fatal(err)
	}
	if err := ops.Retry(b.ctx, b.l, x.ID); err == nil {
		t.Error("b retried x while a's clean of it was only on a's main")
	}
	for _, e := range []*env{b, a, b, a} {
		if _, err := e.l.SyncMain(e.ctx); err != nil {
			t.Fatalf("node %s: %v", e.l.Node, err)
		}
	}
}

// A pass does not wait for norman clean while the clean waits on a slow mirror.
func TestSharedCleanDoesNotHoldThePassWhileTheMirrorIsSlow(t *testing.T) {
	a, _ := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "ask", Body: "x", Node: "a"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	for range 4 {
		a.passes(1)
		a.settle()
	}
	if err := ops.Stop(a.ctx, a.l, x.ID, "later"); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		a.passes(1)
		a.settle()
		a.sync()
	}
	if st := a.state_(x.ID); st != ledger.StateCanceled || a.hasJob(x.ID) {
		t.Fatalf("setup: x is %s, job=%v", st, a.hasJob(x.ID))
	}
	dir := slowFetch(a.ctx, t, a.l, 8)
	done := make(chan error, 1)
	go func() { done <- a.srv.Clean(a.ctx, x.ID, time.Time{}) }()
	waitFile(t, filepath.Join(dir, "entered"))
	time.Sleep(200 * time.Millisecond)
	t0 := time.Now()
	a.srv.Pass(a.ctx)
	took := time.Since(t0)
	_ = os.Remove(filepath.Join(dir, "slow"))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if took > 2*time.Second {
		t.Errorf("a pass took %v while norman clean waited on the mirror", took.Round(100*time.Millisecond))
	}
}

// A norman approve interrupted after it took the claim gives the claim back on the mirror, so the
// other node can approve or stop the issue.
func TestSharedInterruptedApproveGivesTheClaimBack(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "x", Node: "any", State: ledger.StateProposed})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	cli, err := ledger.Open(a.ctx, a.l.Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cli.Repo.Close)
	cli.Node = "a"
	// The fetch after the claim hangs, as over a slow network.
	dir := t.TempDir()
	script := filepath.Join(dir, "upload-pack")
	body := "#!/bin/sh\nd=" + dir + "\nn=$(cat $d/count 2>/dev/null || echo 0); n=$((n+1)); echo $n > $d/count\nif [ $n -eq 2 ]; then touch $d/entered; sleep 30; fi\nexec git upload-pack \"$@\"\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil { //nolint:gosec // a test hook under t.TempDir
		t.Fatal(err)
	}
	if _, err := cli.Repo.Git(a.ctx, "config", "remote.mirror.uploadpack", script); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(a.ctx)
	defer cancel()
	approved := make(chan error, 1)
	go func() { approved <- ops.Approve(ctx, cli, x.ID) }()
	waitFile(t, filepath.Join(dir, "entered"))
	cancel() // Ctrl-C
	if err := <-approved; err == nil {
		t.Fatal("setup: the approve must be cut off")
	}
	if _, err := cli.Repo.Git(a.ctx, "config", "--unset", "remote.mirror.uploadpack"); err != nil {
		t.Fatal(err)
	}
	if c := mirrorClaim(t, a.mirrorPath(), ledger.JobClaimRef(x.ID)); c != "" {
		t.Errorf("the interrupted approve left its claim on the mirror: %s", c)
	}
	if err := ops.Approve(b.ctx, b.l, x.ID); err != nil {
		t.Errorf("b cannot approve x: %v", err)
	}
}

// A claim that a command killed on a proposed issue left behind is released by the node's syncs,
// so the other node can act on the issue.
func TestSharedClaimAKilledCommandLeftOnAProposedIssueIsReleased(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "x", Node: "any", State: ledger.StateProposed})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	// What a norman approve killed right after its claim leaves.
	if ok, err := a.l.ClaimShared(a.ctx, []string{ledger.JobClaimRef(x.ID)}, x.ID); err != nil || !ok {
		t.Fatalf("setup: %v %v", ok, err)
	}
	for range 2 {
		a.sync()
	}
	if c := mirrorClaim(t, a.mirrorPath(), ledger.JobClaimRef(x.ID)); c != "" {
		t.Errorf("a's syncs kept the claim of a proposed issue no command acts on: %s", c)
	}
	if err := ops.Approve(b.ctx, b.l, x.ID); err != nil {
		t.Errorf("b cannot approve x: %v", err)
	}
}

// A command refused for the issue's state gives back the claim it took, on the mirror at once,
// so another node starts the issue without waiting for this node's next sync.
func TestSharedRefusedCommandGivesTheClaimBackAtOnce(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "x", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	if err := ops.Retry(b.ctx, b.l, x.ID); err == nil {
		t.Fatal("setup: a retry of a queued issue must be refused")
	}
	if c := mirrorClaim(t, a.mirrorPath(), ledger.JobClaimRef(x.ID)); c != "" {
		t.Errorf("the refused retry left its claim on the mirror: %s", c)
	}
	for range 4 {
		a.sync()
		a.passes(1)
		a.settle()
	}
	if st := a.state_(x.ID); st != ledger.StateDone {
		t.Errorf("x is %s on a, which had nothing else to run", st)
	}
}

// A command refused on a node whose main conflicts with the mirror's, where no sync runs to sweep,
// leaves no claim that keeps the other node from the issue.
func TestSharedCommandOnAConflictedNodeGivesTheClaimBack(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "x", Node: "any", State: ledger.StateProposed})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	// Both machines edit the same workflow file, and b reaches the mirror first.
	b.push(map[string]string{"workflows/ask/main.ts": askOnce + "// edited on b\n"})
	b.sync()
	a.push(map[string]string{"workflows/ask/main.ts": askOnce + "// edited on a\n"})
	a.startSync()
	a.settle()
	a.srv.mu.Lock()
	syncErr := a.srv.shared.err
	a.srv.mu.Unlock()
	if !strings.Contains(syncErr, "merge them by hand") {
		t.Fatalf("setup: a must be in conflict with the mirror, got %q", syncErr)
	}
	if err := ops.Approve(a.ctx, a.l, x.ID); err == nil {
		t.Fatal("setup: the approve on a must be refused while a's main diverges")
	}
	if c := mirrorClaim(t, a.mirrorPath(), ledger.JobClaimRef(x.ID)); c != "" {
		t.Errorf("the refused approve left its claim on the mirror: %s", c)
	}
	if err := ops.Approve(b.ctx, b.l, x.ID); err != nil {
		t.Errorf("b cannot approve x: %v", err)
	}
}

// An approve on a node with no free slot leaves an issue that any node may run to a node that is
// idle.
func TestSharedApproveOnABusyNodeLeavesTheIssueToAnIdleNode(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "x", Node: "any", State: ledger.StateProposed})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	b.srv.Cfg.Limits.Concurrency = 0 // every slot of b is taken
	if err := ops.Approve(b.ctx, b.l, x.ID); err != nil {
		t.Fatal(err)
	}
	for range 6 {
		b.sync()
		b.passes(1)
		b.settle()
		a.sync()
		a.passes(1)
		a.settle()
	}
	if st := a.state_(x.ID); st != ledger.StateDone {
		t.Errorf("x may run on any node and a is idle, but x is %s", st)
	}
}

// A command waiting for the issue lock that another command holds stops on Ctrl-C.
func TestIssueLockWaitStopsOnCtrlC(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneCommand})
	x, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "one", Body: "x", State: ledger.StateProposed})
	if err != nil {
		t.Fatal(err)
	}
	other, err := ledger.Open(e.ctx, e.l.Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(other.Repo.Close)
	unlock, err := other.LockIssues(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() { done <- ops.Approve(ctx, e.l, x.ID) }()
	time.Sleep(200 * time.Millisecond)
	cancel() // Ctrl-C
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("want context.Canceled, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("norman approve still waits 5s after Ctrl-C")
	}
}
