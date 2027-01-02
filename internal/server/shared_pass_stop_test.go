package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/herdr"
	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// A pass that delivers a "stop" answer to a running job must not wait for a norman stop of another
// issue that is talking to the mirror.
func TestSharedPassDoesNotWaitForAStopOfAnotherIssue(t *testing.T) {
	a, _ := newSharedEnvs(t, nil)
	a.push(map[string]string{"workflows/agent/main.ts": oneAgent})
	a.fake.OnStart = func(p *herdr.FakePane, _ []string) {
		p.Status, p.Screen = herdr.StatusBlocked, "Do you trust the files in this folder?"
	}
	y, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "agent", Body: "y", Node: "a"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	for range 4 {
		a.passes(1)
		a.settle()
	}
	v, err := job.Load(a.ctx, a.l, y.ID)
	if err != nil {
		t.Fatal(err)
	}
	qs := v.OpenQuestions()
	if v.Issue.State != ledger.StateWaiting || len(qs) != 1 {
		a.dump(y.ID)
		t.Fatalf("y must wait on its blocked question: %s", v.Issue.State)
	}
	a.sync()

	// x is queued and unclaimed. Its stop runs in another process, here another handle on the
	// same ledger, and its claim push is slow on its way to the mirror.
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "ask", Body: "x", Node: "b"})
	if err != nil {
		t.Fatal(err)
	}
	cli, err := ledger.Open(a.ctx, a.l.Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cli.Repo.Close)
	cli.Node = "a"
	mirror := a.l.Mirror(a.ctx)
	release := holdNextPush(t, mirror)
	defer release()
	stopped := make(chan error, 1)
	go func() { stopped <- ops.Stop(a.ctx, cli, x.ID, "norman stop") }()
	for deadline := time.Now().Add(20 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(mirror, "entered")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the stop's claim push never reached the mirror")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The human clears claude's dialog and answers stop to y's question. The next pass delivers it.
	for _, p := range a.fake.Panes {
		if p.Status == herdr.StatusBlocked {
			p.Status, p.Screen = herdr.StatusIdle, ""
		}
	}
	if _, err := ops.Answer(a.ctx, a.l, y.ID, qs[0].QID, ops.AnswerStop); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(a.ctx)
	defer cancel()
	begin := time.Now()
	passed := make(chan struct{})
	go func() {
		a.srv.Pass(ctx)
		close(passed)
	}()
	stalled := false
	select {
	case <-passed:
		t.Logf("the pass returned after %s while the stop of x still waits on the mirror", time.Since(begin).Round(time.Millisecond))
	case <-time.After(8 * time.Second):
		stalled = true
		t.Logf("the pass has not returned after %s; the stop of x still waits on the mirror", time.Since(begin).Round(time.Millisecond))
	}
	if stalled {
		// Shutting the server down does not get the pass back either.
		cancel()
		select {
		case <-passed:
			t.Logf("the pass returned %s after its context was canceled", time.Since(begin).Round(time.Millisecond))
		case <-time.After(4 * time.Second):
			t.Logf("the pass has still not returned %s in, 4s after its context was canceled", time.Since(begin).Round(time.Millisecond))
		}
	}
	release()
	if err := <-stopped; err != nil {
		t.Logf("stop of x: %v", err)
	}
	<-passed
	t.Logf("y after the pass: %s", func() string { v, _ := job.Load(a.ctx, a.l, y.ID); return v.Issue.State }())
	t.Logf("the pass returned %s in, once the mirror let the stop's push through", time.Since(begin).Round(time.Millisecond))
	if stalled {
		t.Fatal("a pass waited for a norman stop of another issue that was talking to the mirror")
	}
}
