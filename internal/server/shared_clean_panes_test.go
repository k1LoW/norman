package server

import (
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

const failingCommand = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.command(["false"]);
}`

// norman clean of a job that failed on another node is refused, so that node can still close the
// panes the job left there.
func TestSharedCleanIsRefusedOnAnotherNode(t *testing.T) {
	a, b := newSharedEnvs(t, func(a *env) {
		a.push(map[string]string{"workflows/f/main.ts": failingCommand})
	})
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "f", Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	for range 5 {
		a.passes(1)
		a.settle()
	}
	if got := a.state_(x.ID); got != ledger.StateFailed {
		a.dump(x.ID)
		t.Fatalf("setup: want failed on a, got %s", got)
	}
	is, _, _ := a.l.Current(a.ctx, x.ID)
	if len(is.Panes) == 0 {
		t.Fatalf("setup: a failed job keeps its pane: %+v", is)
	}
	a.sync()
	a.sync()
	b.sync()

	ids, _ := ops.CleanableBefore(b.ctx, b.l, time.Now().Add(time.Hour))
	t.Logf("b's clean --older-than lists %v (x is %s)", ids, x.ID)
	berr := b.srv.Clean(b.ctx, x.ID, time.Time{})
	t.Logf("clean on b: %v", berr)
	b.sync()
	a.sync()
	aerr := a.srv.Clean(a.ctx, x.ID, time.Time{})
	t.Logf("clean on a afterwards: %v", aerr)
	after, _, _ := a.l.Current(a.ctx, x.ID)
	t.Logf("x on a's main after the sync: panes %v tab %q", after.Panes, after.Tab)
	t.Logf("panes still open on a: %d", len(a.fake.Panes))
	if berr == nil {
		t.Errorf("b cleaned a job that ran on node a")
	}
	if len(a.fake.Panes) != 0 {
		t.Errorf("the job's panes on a are never closed")
	}
}
