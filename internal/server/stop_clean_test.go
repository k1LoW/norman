package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/herdr"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

func TestStopCleanWaitsForARunningJob(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return nil }
	e.fake.OnKeys = func(p *herdr.FakePane, keys []string) {
		if strings.Join(keys, " ") == "ctrl+c ctrl+c" {
			p.Kind, p.Name, p.Status = "", "", herdr.StatusUnknown
		}
	}
	id := e.file("one", "")
	e.passes(2)
	if err := ops.Stop(e.ctx, e.l, id, "test"); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- ops.WaitEnded(e.ctx, e.l, id, time.Minute) }()
	e.passes(2)
	if err := <-waited; err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err != nil {
		t.Fatal(err)
	}
	evs, err := e.l.EventsAt(e.ctx, ledger.MainRef, id)
	if err != nil {
		t.Fatal(err)
	}
	if got := evs[len(evs)-1].Type; got != ledger.EvIssueCleaned {
		t.Fatalf("want issue.cleaned last, got %s", got)
	}
	if err := ops.Retry(e.ctx, e.l, id); !errors.Is(err, ops.ErrCleaned) {
		t.Fatalf("a cleaned job must not be retried: %v", err)
	}
}

func TestStopCleanWaitTimesOutWhileTheJobIsNotEnded(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return nil }
	id := e.file("one", "")
	e.passes(2)
	if err := ops.Stop(e.ctx, e.l, id, "test"); err != nil {
		t.Fatal(err)
	}
	if err := ops.WaitEnded(e.ctx, e.l, id, 200*time.Millisecond); err == nil {
		t.Fatal("the wait must fail while the job branch is there")
	}
	is, _, err := e.l.Current(e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if is.State != ledger.StateCanceled || len(is.Panes) != 1 {
		t.Fatalf("the job stays stopped with its pane: %s %v", is.State, is.Panes)
	}
	evs, err := e.l.EventsAt(e.ctx, ledger.MainRef, id)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(evs, func(ev ledger.EventCommit) bool { return ev.Type == ledger.EvIssueCleaned }) {
		t.Fatal("issue.cleaned must not be recorded")
	}
}

func TestStopCleanDoesNotWaitWithoutAJobBranch(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	id := e.file("one", "")
	if err := ops.Stop(e.ctx, e.l, id, "test"); err != nil {
		t.Fatal(err)
	}
	if err := ops.WaitEnded(e.ctx, e.l, id, 0); err != nil {
		t.Fatal(err)
	}
}

func TestStopCleanWaitReportsACanceledContext(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return nil }
	id := e.file("one", "")
	e.passes(2)
	ctx, cancel := context.WithCancel(e.ctx)
	cancel()
	if err := ops.WaitEnded(ctx, e.l, id, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}
