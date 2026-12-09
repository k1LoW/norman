package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

func (e *env) waitItems(since time.Time, kind, issue string) []ops.WaitItem {
	e.t.Helper()
	items, err := ops.HumanItems(e.ctx, e.l, since, nil, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []ops.WaitItem
	for _, it := range items {
		if it.Kind == kind && it.Issue == issue {
			out = append(out, it)
		}
	}
	return out
}

func TestWaitReportsAJobThatFailsAgainAfterARetry(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/f/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.command(["sh", "-c", "test -e " + String(w.params.flag)]);
}`})
	flag := filepath.Join(t.TempDir(), "flag")
	is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "f", Params: map[string]any{"flag": flag}, Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	e.passes(4)
	first := e.waitItems(time.Now(), "failed", is.ID)
	if len(first) != 1 || first[0].ID == is.ID {
		t.Fatalf("want one failed item named by its event, got %v", first)
	}
	known := []string{first[0].ID}
	if err := ops.Retry(e.ctx, e.l, is.ID); err != nil {
		t.Fatal(err)
	}
	e.passes(4)
	if e.state_(is.ID) != ledger.StateFailed {
		t.Fatalf("want failed again, got %s", e.state_(is.ID))
	}
	again := e.waitItems(time.Now(), "failed", is.ID)
	if len(again) != 1 || ops.Known(known, again[0]) {
		t.Fatalf("the second failure must not be hidden by the first one's id %v: %v", known, again)
	}
}

func TestWaitKeepsAnExternalJobsIDWhileItPolls(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/p/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.poll(["cat", String(w.params.f)], { every: "1m", timeout: "1h", state: "external", until: (o: { state: string }) => o.state === "MERGED" });
}`})
	marker := filepath.Join(t.TempDir(), "state")
	_ = os.WriteFile(marker, []byte(`{"state":"OPEN"}`), 0o600)
	is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "p", Params: map[string]any{"f": marker}, Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	id := is.ID
	e.passes(3)
	if e.state_(id) != ledger.StateExternal {
		t.Fatalf("want external, got %s", e.state_(id))
	}
	first := e.waitItems(time.Now(), "external", id)
	polled := func() int {
		evs, _ := e.l.JobEvents(e.ctx, id)
		n := 0
		for _, ev := range evs {
			if ev.Type == ledger.EvStepPolled {
				n++
			}
		}
		return n
	}
	before := polled()
	// The pull request moves without being merged, so the poll records a new output.
	_ = os.WriteFile(marker, []byte(`{"state":"REVIEWED"}`), 0o600)
	now := time.Now()
	e.srv.Now = func() time.Time { return now.Add(2 * time.Minute) }
	e.passes(3)
	if polled() <= before || e.state_(id) != ledger.StateExternal {
		t.Fatalf("the poll must run again and stay external: %d -> %d polls, %s", before, polled(), e.state_(id))
	}
	later := e.waitItems(time.Now(), "external", id)
	if len(first) != 1 || len(later) != 1 || first[0].ID != later[0].ID {
		t.Fatalf("an external wait must keep its id while it polls: %v then %v", first, later)
	}
	if first[0].ID == id {
		t.Fatalf("an external item's id must name the step that started the wait, not the issue: %s", first[0].ID)
	}
}

func TestWaitReportsADoneJobFromTheLedger(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/ok/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.command(["true"]);
}`})
	before := time.Now().Add(-time.Second)
	id := e.file("ok", "")
	e.passes(4)
	if e.state_(id) != ledger.StateDone {
		t.Fatalf("want done, got %s", e.state_(id))
	}
	// No wait ran while the job finished, as between two waits or across a server restart.
	got := e.waitItems(before, "done", id)
	if len(got) != 1 || got[0].Workflow != "ok" {
		t.Fatalf("want the done job from the ledger, with its workflow, got %v", got)
	}
	if items, err := ops.HumanItems(e.ctx, e.l, before, []string{got[0].ID}, nil); err != nil || len(items) != 0 {
		t.Fatalf("a known done job must be left out, got %v %v", items, err)
	}
	if got := e.waitItems(time.Now().Add(2*time.Second), "done", id); len(got) != 0 {
		t.Fatalf("a job done before --since must not be reported, got %v", got)
	}
}
