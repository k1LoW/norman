package server

import (
	"testing"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// A retry of one canceled issue on both nodes changes main on one of them only, so the mains still
// sync.
func TestSharedRetryOnBothNodesDoesNotConflict(t *testing.T) {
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
	ra := ops.Retry(a.ctx, a.l, x.ID)
	rb := ops.Retry(b.ctx, b.l, x.ID)
	t.Logf("retry on a: %v; retry on b: %v", ra, rb)
	if ra == nil && rb == nil {
		t.Fatal("only one of two retries of one issue may change main")
	}
	for _, e := range []*env{a, b, a, b} {
		if _, err := e.l.SyncMain(e.ctx); err != nil {
			t.Fatalf("node %s: %v", e.l.Node, err)
		}
	}
}

// A stop on a and an approve on b of one proposed issue change main on one node only.
func TestSharedStopAgainstApproveDoesNotConflict(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "x", Node: "any", State: ledger.StateProposed})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	sa := ops.Stop(a.ctx, a.l, x.ID, "stop")
	ab := ops.Approve(b.ctx, b.l, x.ID)
	t.Logf("stop on a: %v; approve on b: %v", sa, ab)
	if sa == nil && ab == nil {
		t.Fatal("a stop and an approve of one issue must not both change main")
	}
	for _, e := range []*env{a, b, a, b} {
		if _, err := e.l.SyncMain(e.ctx); err != nil {
			t.Fatalf("node %s: %v", e.l.Node, err)
		}
	}
}
