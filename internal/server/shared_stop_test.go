package server

import (
	"path/filepath"
	"testing"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// b stops a queued issue nobody holds while a is about to claim it, with b's push of main still on
// its way. The issue never runs, and both mains keep syncing.
func TestSharedStopOnOneNodeWhileAnotherStarts(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "x", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	mirror := a.mirrorPath()

	// norman stop x on b. No node holds x yet, and b's loop syncs.
	if err := ops.Stop(b.ctx, b.l, x.ID, "from b"); err != nil {
		t.Fatalf("stop on b: %v", err)
	}
	t.Logf("x on b after stop: %s", b.state_(x.ID))
	release := holdNextPush(t, mirror)
	defer release()
	b.startSync()
	waitFile(t, filepath.Join(mirror, "entered"))

	// The pass on a that would start x, while b's push is still on its way.
	for range 4 {
		a.passes(1)
		a.settle()
	}
	t.Logf("while b's push of main is on its way: x on a is %s, job claim on the mirror: %q", a.state_(x.ID), mirrorClaim(t, mirror, ledger.JobClaimRef(x.ID)))
	release()
	b.settle()

	// Both loops go on.
	errOf := func(e *env) string {
		e.srv.mu.Lock()
		defer e.srv.mu.Unlock()
		return e.srv.shared.err
	}
	for i := range 3 {
		b.startSync()
		b.settle()
		a.startSync()
		a.settle()
		a.passes(1)
		a.settle()
		b.passes(1)
		b.settle()
		t.Logf("round %d: x on a: %s, x on b: %s, a sync err: %q, b sync err: %q", i, a.state_(x.ID), b.state_(x.ID), errOf(a), errOf(b))
	}
	t.Logf("job claim on the mirror at the end: %q", mirrorClaim(t, mirror, ledger.JobClaimRef(x.ID)))
	if a.state_(x.ID) != b.state_(x.ID) || errOf(a) != "" || errOf(b) != "" {
		t.Fatalf("a canceled issue ran, and the nodes no longer agree: a=%s b=%s a sync err=%q b sync err=%q", a.state_(x.ID), b.state_(x.ID), errOf(a), errOf(b))
	}
}
