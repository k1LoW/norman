package server

import (
	"bytes"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/config"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

const askOnce = `
import { type Workflow } from "norman";
export default function (w: Workflow) {
  w.ask("go on?", ["yes", "no"]);
}
`

const oneCommand = `
import { type Workflow } from "norman";
export default function (w: Workflow) {
  w.command(["echo", "{}"]);
}
`

// newSharedEnvs returns two nodes, a and b, sharing one ledger through a bare mirror. before runs
// on a while its ledger is still its own.
func newSharedEnvs(t *testing.T, before func(a *env)) (a, b *env) {
	t.Helper()
	a = newEnv(t)
	a.push(map[string]string{"workflows/one/main.ts": oneCommand, "workflows/ask/main.ts": askOnce})
	if before != nil {
		before(a)
	}
	mirror := filepath.Join(t.TempDir(), "mirror.git")
	if out, err := exec.Command("git", "init", "--quiet", "--bare", mirror).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if err := a.l.SetMirror(a.ctx, mirror); err != nil {
		t.Fatal(err)
	}
	if err := a.l.PushMirror(a.ctx); err != nil {
		t.Fatal(err)
	}
	a.l.Node = "a"

	b = newEnv(t)
	path := filepath.Join(t.TempDir(), "ledger.git")
	if out, err := exec.Command("git", "clone", "--quiet", "--bare", mirror, path).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	l, err := ledger.Open(b.ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Repo.Close)
	l.Node = "b"
	if err := l.SetMirror(b.ctx, mirror); err != nil {
		t.Fatal(err)
	}
	b.l = l
	b.srv = New(l, config.Default(), b.state, "/bin/true", b.fake, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	b.srv.Grace, b.srv.NoResult, b.srv.started = 0, 0, time.Now()
	return a, b
}

// settle waits for the background sync and claim of the node to end.
func (e *env) settle() {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		e.srv.mu.Lock()
		busy := e.srv.shared.running || e.srv.shared.claiming != ""
		e.srv.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatal("the background sync or claim did not end")
}

// sync syncs main with the mirror and releases the claims no longer needed, as the loop does.
func (e *env) sync() {
	e.t.Helper()
	e.srv.mu.Lock()
	e.srv.shared.last = time.Time{}
	e.srv.shared.synced = ""
	e.srv.mu.Unlock()
	e.srv.syncShared(e.ctx)
	e.settle()
	e.srv.mu.Lock()
	err := e.srv.shared.err
	e.srv.mu.Unlock()
	if err != "" {
		e.t.Fatalf("node %s: sync: %s", e.l.Node, err)
	}
}

// run runs passes and waits for the claims they ask for, until the job is done.
func (e *env) runToEnd(id string) {
	e.t.Helper()
	for range 10 {
		e.passes(1)
		e.settle()
		if e.state_(id) == ledger.StateDone {
			return
		}
	}
	e.dump(id)
	e.t.Fatalf("node %s did not finish %s: %s", e.l.Node, id, e.state_(id))
}

func (e *env) hasJob(id string) bool {
	sha, _ := e.l.Repo.Resolve(e.ctx, ledger.JobRef(id))
	return sha != ""
}

func TestSharedLedgerRunsEachJobOnOneNode(t *testing.T) {
	a, b := newSharedEnvs(t, nil)

	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "x", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()

	// b claims x first; a, which may run it too, leaves it alone.
	b.passes(1)
	b.settle()
	a.sync()
	a.passes(1)
	a.settle()
	if a.hasJob(x.ID) {
		t.Fatal("a must not start a job b holds")
	}
	b.runToEnd(x.ID)

	// b released its claim once the mirror had x's end. a sees the claim gone before its main has
	// that end, and the claim it then takes is given back.
	b.sync()
	if err := a.l.FetchMirror(a.ctx); err != nil {
		t.Fatal(err)
	}
	if a.state_(x.ID) != ledger.StateQueued {
		t.Fatal("main on a must still show x queued for this case")
	}
	a.passes(1)
	a.settle()
	a.passes(1)
	a.settle()
	if a.hasJob(x.ID) {
		t.Fatal("a must not start x from a main that has not caught up")
	}
	if sha, _ := a.l.Repo.Resolve(a.ctx, ledger.JobClaimRef(x.ID)); sha != "" {
		t.Fatal("a must give back the claim it took for a job that already ran")
	}

	a.sync()
	a.passes(2)
	a.settle()
	if a.hasJob(x.ID) || a.state_(x.ID) != ledger.StateDone {
		t.Fatalf("a must see x done and leave it: %s", a.state_(x.ID))
	}
	if sha, _ := b.l.Repo.Resolve(b.ctx, ledger.JobClaimRef(x.ID)); sha != "" {
		t.Fatal("b must release x's job claim once the mirror has x's end")
	}
}

func TestSharedLedgerHonorsNodeAffinity(t *testing.T) {
	a, b := newSharedEnvs(t, nil)

	elsewhere, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "not here", Node: "!"})
	if err != nil {
		t.Fatal(err)
	}
	if elsewhere.Node != "!a" {
		t.Fatalf("! must mean every node but a, got %q", elsewhere.Node)
	}
	here, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "here"})
	if err != nil {
		t.Fatal(err)
	}
	if here.Node != "a" {
		t.Fatalf("an issue runs where it was filed by default, got %q", here.Node)
	}
	a.sync()
	b.sync()

	b.passes(2)
	b.settle()
	if b.hasJob(here.ID) {
		t.Fatal("b must not run an issue filed for a")
	}
	a.passes(2)
	a.settle()
	if a.hasJob(elsewhere.ID) {
		t.Fatal("a must not run an issue filed for every node but a")
	}
	b.runToEnd(elsewhere.ID)
	a.runToEnd(here.ID)
}

func TestSharedLedgerRefusesToStopAnotherNodesJob(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	// ask waits, so the job stays on b while a tries to stop it.
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "ask", Body: "x", Node: "b"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	for range 3 {
		b.passes(1)
		b.settle()
	}
	if !b.hasJob(x.ID) {
		b.dump(x.ID)
		t.Fatal("b must run x")
	}
	if err := ops.Stop(a.ctx, a.l, x.ID, "from a"); err == nil || !strings.Contains(err.Error(), "held by node b") {
		t.Fatalf("stopping b's job from a must be refused, got %v", err)
	}
	if _, err := ops.Answer(a.ctx, a.l, x.ID, "q1", "yes"); err == nil || !strings.Contains(err.Error(), "runs on node b") {
		t.Fatalf("answering b's job from a must name b, got %v", err)
	}
	if err := ops.Stop(b.ctx, b.l, x.ID, "from b"); err != nil {
		t.Fatalf("b stops its own job: %v", err)
	}
}

func TestSharedLedgerRetriesFromANodeTheAffinityExcludes(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Subject: "o/r#1", Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ops.Stop(a.ctx, a.l, x.ID, "not yet"); err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	if err := ops.Retry(b.ctx, b.l, x.ID); err != nil {
		t.Fatal(err)
	}
	ref, _ := ledger.SubjectClaimRef("one", "o/r#1")
	if sha, _ := b.l.Repo.Resolve(b.ctx, ref); sha != "" {
		t.Fatal("b must not take the subject claim for an issue only a may run")
	}
	b.sync()
	a.sync()
	a.runToEnd(x.ID)
}

func TestSharedLedgerKeepsAJobStartedBeforeSharing(t *testing.T) {
	var x string
	a, b := newSharedEnvs(t, func(a *env) {
		x = a.file("ask", "")
		a.passes(2)
		if !a.hasJob(x) {
			a.dump(x)
			t.Fatal("a must run x before the ledger is shared")
		}
	})
	if err := a.srv.claimRunningJobs(a.ctx); err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	b.passes(2)
	b.settle()
	if b.hasJob(x) {
		t.Fatal("b must not start a job a started before the ledger was shared")
	}
}
