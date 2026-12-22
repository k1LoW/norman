package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// A pass starts no job while a stop holds the start lock, so the stop cancels on the branch the job
// is on when it commits (#45).
func TestStartWaitsForAStop(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/ask/main.ts": askOnce})
	id := e.file("ask", "")
	unlock, err := e.l.LockIssues(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	e.passes(2)
	if sha, _ := e.l.Repo.Resolve(e.ctx, ledger.JobRef(id)); sha != "" {
		t.Fatal("a job must not start while a stop holds the start lock")
	}
	unlock()
	e.passes(2)
	if sha, _ := e.l.Repo.Resolve(e.ctx, ledger.JobRef(id)); sha == "" {
		t.Fatal("the job starts once the stop let go")
	}
}

// norman stop on a takes the job claim while a's server passes over the issue. The server does not
// start the job the stop is canceling, and b never runs it either (#45, #46).
func TestSharedServerDoesNotStartTheJobAStopClaims(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "ask", Body: "x", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	mirror := a.l.Mirror(a.ctx)
	release := holdNextPush(t, mirror)
	defer release()
	stopped := make(chan error, 1)
	go func() { stopped <- ops.Stop(a.ctx, a.l, x.ID, "not needed") }()
	for deadline := time.Now().Add(20 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(mirror, "entered")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the stop's claim push never reached the mirror")
		}
		time.Sleep(10 * time.Millisecond)
	}
	a.passes(2)
	a.settle()
	if a.hasJob(x.ID) {
		t.Fatal("a must not start the job while a stop of it runs")
	}
	release()
	if err := <-stopped; err != nil {
		t.Fatalf("stop on a: %v", err)
	}
	for range 3 {
		a.sync()
		a.passes(1)
		a.settle()
		b.sync()
		b.passes(1)
		b.settle()
	}
	if a.hasJob(x.ID) || b.hasJob(x.ID) {
		t.Fatal("a stopped issue must not run on any node")
	}
	for _, e := range []*env{a, b} {
		if got := e.state_(x.ID); got != ledger.StateCanceled {
			t.Fatalf("x on %s is %s, want canceled", e.l.Node, got)
		}
	}
}

// A claim left by a stop that never finished is checked against the mirror before a job runs on it,
// and the job then runs on that node alone.
func TestSharedClaimLeftByAStopIsCheckedBeforeStart(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "ask", Body: "x", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	// What a stop killed after its claim and before its cancel leaves behind.
	if ok, err := a.l.ClaimShared(a.ctx, []string{ledger.JobClaimRef(x.ID)}, x.ID); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	for range 4 {
		a.sync()
		a.passes(1)
		a.settle()
		b.sync()
		b.passes(1)
		b.settle()
		if a.hasJob(x.ID) && b.hasJob(x.ID) {
			t.Fatal("x runs on both nodes")
		}
	}
	if !a.hasJob(x.ID) {
		a.dump(x.ID)
		t.Fatal("a must run x on the claim once it checked it")
	}
}
