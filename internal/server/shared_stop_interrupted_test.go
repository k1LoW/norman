package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// A norman stop interrupted with Ctrl-C after it took the claim leaves that claim, and the server
// checks it against the mirror before it starts a job on it, even after it once checked an earlier
// claim of the same issue. Here b ran x to the end while the stop's claim push was on its way, so x
// never runs on a.
func TestSharedInterruptedStopDoesNotRunTwice(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "x", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	checkedThenRetried(t, a, b, x.ID)

	// The CLI process.
	cli, err := ledger.Open(a.ctx, a.l.Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cli.Repo.Close)
	cli.Node = "a"
	// The third fetch of the mirror by the CLI (runningElsewhere, ClaimShared, then Stop's own)
	// hangs, as over a slow network.
	dir := t.TempDir()
	script := filepath.Join(dir, "upload-pack")
	body := "#!/bin/sh\nd=" + dir + "\nn=$(cat $d/count 2>/dev/null || echo 0); n=$((n+1)); echo $n > $d/count\nif [ $n -eq 3 ]; then touch $d/entered3; sleep 30; fi\nexec git upload-pack \"$@\"\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil { //nolint:gosec
		t.Fatal(err)
	}
	if _, err := cli.Repo.Git(a.ctx, "config", "remote.mirror.uploadpack", script); err != nil {
		t.Fatal(err)
	}
	mirror := a.l.Mirror(a.ctx)
	release := holdNextPush(t, mirror)
	defer release()
	ctx, cancel := context.WithCancel(a.ctx)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- ops.Stop(ctx, cli, x.ID, "not needed") }()
	waitFile(t, filepath.Join(mirror, "entered"))
	// b claims x, runs it to the end, pushes the end and gives the claim back.
	b.runToEnd(x.ID)
	b.sync()
	b.sync()
	b.sync()
	release()
	waitFile(t, filepath.Join(dir, "entered3"))
	cancel() // Ctrl-C
	t.Logf("stop on a: %v", <-stopped)
	if _, err := cli.Repo.Git(a.ctx, "config", "--unset", "remote.mirror.uploadpack"); err != nil {
		t.Fatal(err)
	}
	owner, _, _ := a.l.ClaimOwner(a.ctx, ledger.JobClaimRef(x.ID))
	t.Logf("a's local job claim after the interrupted stop: %q; x on b: %s; x on a: %s", ledger.ShortID(owner), b.state_(x.ID), a.state_(x.ID))
	a.srv.Pass(a.ctx)
	a.settle()
	if a.hasJob(x.ID) {
		a.runToEnd(x.ID)
		_, err := a.l.SyncMain(a.ctx)
		t.Errorf("x ran to the end on b and then started on a; a's SyncMain afterwards: %v", err)
	}
}
