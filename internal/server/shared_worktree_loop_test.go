package server

import (
	"strings"
	"testing"
)

// The same as TestSharedWorktreeAfterAJobOfTheSameNode, driven the way Server.Run drives it, with
// syncShared in the background and then Pass, and y and z answered at the same moment.
func TestSharedWorktreeAfterAJobOfTheSameNodeRunLoop(t *testing.T) {
	a, _ := newSharedEnvs(t, nil)
	advRepo(t)
	a.push(map[string]string{"workflows/hold/main.ts": advHold, "workflows/late/main.ts": advLate})
	a.sync()
	loop := func() { a.srv.syncShared(a.ctx); a.srv.Pass(a.ctx) }
	y := a.file("hold", "")
	z := a.file("late", "")
	for range 20 {
		loop()
		a.settle()
	}
	if got := advWorktreeResult(t, a, y); !strings.Contains(got, `"claimed":true`) {
		a.dump(y)
		t.Fatalf("setup: y must hold the worktree: %s", got)
	}
	a.sync()
	a.advAnswer(y)
	a.advAnswer(z)
	for range 12 {
		loop()
	}
	a.settle()
	t.Logf("y is %s", a.state_(y))
	got := advWorktreeResult(t, a, z)
	t.Logf("z worktree step: %s", got)
	if !strings.Contains(got, `"claimed":true`) {
		t.Fatalf("z must get the worktree a finished job of the same node released: %s", got)
	}
}
