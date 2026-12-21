package server

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// The same failure and retry on one machine, for comparison.
func TestRetryOnOneNodeClosesPanes(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "flag")
	e := newEnv(t)
	e.push(map[string]string{"workflows/g/main.ts": fmt.Sprintf(`
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.command(["test", "-e", %q]);
}`, flag)})
	id := e.file("g", "")
	e.passes(4)
	if got := e.state_(id); got != ledger.StateFailed {
		t.Fatalf("setup: want failed, got %s", got)
	}
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e.retry(id)
	e.passes(6)
	t.Logf("x is %s; panes still open: %d", e.state_(id), len(e.fake.Panes))
	if e.state_(id) != ledger.StateDone || len(e.fake.Panes) != 0 {
		t.Fatalf("a retried job ends done with its panes closed")
	}
}

// An issue for any node that failed on a is retried from b. It runs again on a, which closes the
// pane the failed attempt left once the job is done.
func TestSharedRetryClosesPanesOnTheNodeThatRan(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "flag")
	wf := fmt.Sprintf(`
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.command(["test", "-e", %q]);
}`, flag)
	a, b := newSharedEnvs(t, func(a *env) {
		a.push(map[string]string{"workflows/g/main.ts": wf})
	})
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "g", Body: "x", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	for range 5 {
		a.passes(1)
		a.settle()
	}
	if got := a.state_(x.ID); got != ledger.StateFailed {
		a.dump(x.ID)
		t.Fatalf("setup: want failed on a, got %s", got)
	}
	open := len(a.fake.Panes)
	a.sync()
	a.sync()
	b.sync()
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ops.Retry(b.ctx, b.l, x.ID); err != nil {
		t.Fatalf("retry on b: %v", err)
	}
	b.sync()
	a.sync()
	for range 3 {
		b.passes(1)
		b.settle()
	}
	if b.hasJob(x.ID) {
		t.Fatal("a retry runs on the node that ran the job, not on b")
	}
	a.runToEnd(x.ID)
	a.sync()
	is, _, _ := a.l.Current(a.ctx, x.ID)
	t.Logf("panes open on a after the failure: %d; x is %s with panes %v; panes still open on a: %d", open, is.State, is.Panes, len(a.fake.Panes))
	if len(a.fake.Panes) != 0 {
		t.Errorf("the pane the failed attempt left on a is never closed, and the issue no longer records it")
	}
}
