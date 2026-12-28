package server

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/config"
	"github.com/k1LoW/norman/internal/herdr"
	"github.com/k1LoW/norman/internal/hooks"
	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// parkFlow waits on a poll between two agent steps of one session. The question at the end keeps
// the job, and so its panes, for the test to look at. The timeouts are long because the tests move
// the server's clock while the steps start at the real time.
const parkFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  if (w.params.worktree) w.worktree({ repo: "o/r", branch: "b" });
  const s = w.session();
  w.agent({ label: "plan", prompt: "plan it", session: s, timeout: "100h" });
  if (w.params.command) w.command(["true"]);
  w.poll(["cat", String(w.params.f)], {
    every: "1m", timeout: "100h", state: w.params.internal ? undefined : "external",
    until: (o: { state: string }) => {
      if (o.state === "BROKEN") throw new Error("broken");
      return o.state === "MERGED";
    },
  });
  w.agent({ label: "fix", prompt: "fix it", session: s, timeout: "100h" });
  w.ask("done?", ["yes"]);
}`

// parkJob runs a parkFlow job until its poll waits. The poll reads marker.
func (e *env) parkJob(params map[string]any) (id, marker string) {
	e.t.Helper()
	marker = filepath.Join(e.t.TempDir(), "state")
	e.setPoll(marker, "OPEN")
	e.push(map[string]string{"workflows/park/main.ts": parkFlow})
	params["f"] = marker
	e.reply = succeed
	is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "park", Params: params, Body: "x"})
	if err != nil {
		e.t.Fatal(err)
	}
	e.passes(2)
	if v := e.view(is.ID); v.InFlight() == nil || !v.InFlight().HasPolled || len(v.Issue.Panes) == 0 {
		e.dump(is.ID)
		e.t.Fatal("setup: the job must wait on its poll with panes open")
	}
	return is.ID, marker
}

func (e *env) setPoll(marker, state string) {
	e.t.Helper()
	if err := os.WriteFile(marker, []byte(`{"state":"`+state+`"}`), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// wantParked checks that the job is parked, that nothing it had open before is left in Herdr or on
// the record, and that issue.parked was recorded events times.
func (e *env) wantParked(id string, before *ledger.Issue, events int) {
	e.t.Helper()
	v := e.view(id)
	if !v.Parked || len(v.Issue.Panes) != 0 || v.Issue.Tab != "" {
		e.dump(id)
		e.t.Fatalf("want parked with no pane and no tab recorded, got parked %v, panes %v, tab %q", v.Parked, v.Issue.Panes, v.Issue.Tab)
	}
	for _, p := range before.Panes {
		if e.fake.Panes[p] != nil {
			e.t.Fatalf("pane %s is still open", p)
		}
	}
	if _, ok := e.fake.Tabs[before.Tab]; ok {
		e.t.Fatalf("tab %s is still open", before.Tab)
	}
	if n := parkedEvents(v); n != events {
		e.dump(id)
		e.t.Fatalf("want %d issue.parked, got %d", events, n)
	}
}

func (e *env) wantOpen(id string, before *ledger.Issue) {
	e.t.Helper()
	v := e.view(id)
	if v.Parked || parkedEvents(v) != 0 || !slices.Equal(v.Issue.Panes, before.Panes) || v.Issue.Tab != before.Tab {
		e.dump(id)
		e.t.Fatal("the job must not be parked")
	}
	for _, p := range before.Panes {
		if e.fake.Panes[p] == nil {
			e.t.Fatalf("pane %s was closed", p)
		}
	}
}

func parkedEvents(v *job.View) int {
	n := 0
	for _, e := range v.Events {
		if e.Type == ledger.EvIssueParked {
			n++
		}
	}
	return n
}

func TestLongExternalWaitIsParkedAndTheNextStepResumes(t *testing.T) {
	e := newEnv(t)
	advRepo(t)
	runs := e.claudeRuns()
	id, marker := e.parkJob(map[string]any{"worktree": true})
	scratch := e.writeScratch(id)
	before := e.view(id).Issue

	e.later(50 * time.Minute)
	e.passes(1)
	e.wantOpen(id, before)

	e.later(70 * time.Minute)
	e.passes(2)
	e.wantParked(id, before, 1)
	is := e.view(id).Issue
	if len(is.Worktrees) != 1 || !exists(is.Worktrees[0].Path) || !exists(scratch) {
		t.Fatalf("the worktree and the scratch files must stay: %+v", is.Worktrees)
	}
	if owner, _, _ := e.l.ClaimOwner(e.ctx, ledger.WorktreeClaimRef("o/r", "b")); owner != id {
		t.Fatalf("the job must keep its claim: %q", owner)
	}

	e.setPoll(marker, "MERGED")
	e.later(72 * time.Minute)
	e.passes(2)
	if got := flags(*runs); got != "--session-id --resume" || (*runs)[1].session != (*runs)[0].session {
		e.dump(id)
		t.Fatalf("the next step must resume the same session once: %+v", *runs)
	}
	wantOnlyPrompt(t, (*runs)[1], "fix it\n")
	v := e.view(id)
	if v.Parked || !slices.Equal(v.Issue.Panes, []string{(*runs)[1].pane.ID}) || e.fake.Panes[v.Issue.Panes[0]] == nil || v.Issue.Tab == "" {
		e.dump(id)
		t.Fatalf("the new pane must be the only one recorded: %+v", v.Issue)
	}
}

func TestOnlyALongExternalPollIsParked(t *testing.T) {
	for _, tt := range []struct {
		name   string
		params map[string]any
		park   time.Duration
	}{
		{"parking is off", map[string]any{}, 0},
		{"the poll does not wait outside norman", map[string]any{"internal": true}, time.Hour},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.srv.Park = tt.park
			id, _ := e.parkJob(tt.params)
			before := e.view(id).Issue
			e.later(50 * time.Hour)
			e.passes(1)
			e.wantOpen(id, before)
		})
	}
	t.Run("the job waits for a human", func(t *testing.T) {
		e := newEnv(t)
		id, marker := e.parkJob(map[string]any{})
		e.setPoll(marker, "MERGED")
		e.later(2 * time.Minute)
		e.passes(2)
		before := e.view(id).Issue
		if before.State != ledger.StateWaiting {
			e.dump(id)
			t.Fatalf("setup: want waiting, got %s", before.State)
		}
		e.later(50 * time.Hour)
		e.passes(1)
		e.wantOpen(id, before)
	})
}

func TestBackgroundWorkHoldsOffParkingWhileItsClaudeRuns(t *testing.T) {
	e := newEnv(t)
	id, _ := e.parkJob(map[string]any{})
	before := e.view(id).Issue
	if err := job.WriteBackground(e.srv.Paths, before.Sessions[0], "an earlier attempt", []job.BackgroundTask{{Type: "shell"}}); err != nil {
		t.Fatal(err)
	}
	e.later(70 * time.Minute)
	e.passes(1)
	e.wantOpen(id, before)
	// The work died with the claude that ran it, and its record stays.
	e.fake.ExitAgent(before.Panes[0])
	e.passes(1)
	e.wantParked(id, before, 1)
}

func TestBackgroundWorkBegunDuringTheWaitHoldsOffParking(t *testing.T) {
	e := newEnv(t)
	id, _ := e.parkJob(map[string]any{})
	before := e.view(id).Issue
	// A human talks to the idle claude, and its Stop hook runs while the poll is in flight.
	stop := func(tasks string) {
		t.Helper()
		in := `{"session_id":"` + before.Sessions[0] + `","background_tasks":` + tasks + `}`
		var out bytes.Buffer
		if err := hooks.Stop(e.ctx, e.l, e.state, strings.NewReader(in), &out); err != nil {
			t.Fatal(err)
		}
		if out.Len() != 0 {
			t.Fatalf("a stop between steps must not be blocked: %s", out.String())
		}
	}
	stop(`[{"id":"b1","type":"shell"}]`)
	e.later(70 * time.Minute)
	e.passes(1)
	e.wantOpen(id, before)
	// The work reported back and claude ended its turn with nothing running.
	stop(`[]`)
	e.passes(1)
	e.wantParked(id, before, 1)
}

// A retry drops the step that ran the session from what replay sees, while its claude and pane stay.
func TestBackgroundWorkOfARewoundStepHoldsOffParking(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/rewind/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  const s = w.session();
  w.agent({ prompt: "plan it", session: s, timeout: "100h" });
}`})
	e.reply = func(string, string) any { return map[string]any{"status": "failed", "summary": "broken"} }
	id := e.file("rewind", "")
	e.passes(2)
	failed := e.view(id).Issue
	if failed.State != ledger.StateFailed || len(failed.Panes) != 1 || len(failed.Sessions) != 1 {
		e.dump(id)
		t.Fatalf("setup: want a failed job that keeps its pane: %+v", failed)
	}
	// A human has the claude of the failed job start work.
	var out bytes.Buffer
	in := `{"session_id":"` + failed.Sessions[0] + `","background_tasks":[{"id":"b1","type":"shell"}]}`
	if err := hooks.Stop(e.ctx, e.l, e.state, strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("a failed job's claude must not be blocked: %s", out.String())
	}
	e.push(map[string]string{"workflows/rewind/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  const s = w.session();
  w.poll(["echo", "{}"], { every: "1m", timeout: "100h", state: "external", until: () => false });
}`})
	if err := ops.Retry(e.ctx, e.l, id); err != nil {
		t.Fatal(err)
	}
	e.passes(2)
	before := e.view(id).Issue
	if before.State != ledger.StateExternal || !slices.Equal(before.Panes, failed.Panes) {
		e.dump(id)
		t.Fatalf("setup: want the retried job waiting on its poll with the old pane: %+v", before)
	}
	e.later(70 * time.Minute)
	e.passes(1)
	e.wantOpen(id, before)
}

// A claude started just before a crash is recorded on the job by the next launch, with no delivery
// to tell its session.
func TestBackgroundWorkHoldsOffParkingForAClaudeOfUnknownSession(t *testing.T) {
	e := newEnv(t)
	id, _ := e.parkJob(map[string]any{})
	v := e.view(id)
	known := v.Issue.Panes[0]
	adopted, err := e.fake.SplitPane(e.ctx, known, herdr.SplitDown, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	e.fake.Panes[adopted].Kind, e.fake.Panes[adopted].Status = "claude", herdr.StatusIdle
	// The event is one that leaves the job where it is.
	if _, err := ops.Emit(e.ctx, e.l, v.Ref, ledger.CommitOptions{}, ledger.EvIssueTold, id, "", job.ToldData{Text: "adopt"}, func(tx *ledger.Tx, is *ledger.Issue) error {
		addPane(is, adopted)
		return tx.PutIssue(is)
	}); err != nil {
		t.Fatal(err)
	}
	e.fake.ExitAgent(known)
	before := e.view(id).Issue
	record := func(tasks []job.BackgroundTask) {
		t.Helper()
		if err := job.WriteBackground(e.srv.Paths, before.Sessions[0], "", tasks); err != nil {
			t.Fatal(err)
		}
	}
	record([]job.BackgroundTask{{Type: "shell"}})
	e.later(70 * time.Minute)
	e.passes(1)
	e.wantOpen(id, before)
	record(nil)
	e.passes(1)
	e.wantParked(id, before, 1)
}

func TestPanesLostOutsideNormanAreNotToldAsParked(t *testing.T) {
	e := newEnv(t)
	id, _ := e.parkJob(map[string]any{})
	before := e.view(id).Issue
	for _, p := range before.Panes {
		if err := e.fake.ClosePane(e.ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	e.later(70 * time.Minute)
	e.passes(2)
	v := e.view(id)
	if v.Parked || parkedEvents(v) != 0 || !slices.Equal(v.Issue.Panes, before.Panes) || v.Issue.Tab != before.Tab {
		e.dump(id)
		t.Fatalf("the record of the lost panes must stay: parked %v, panes %v, tab %q", v.Parked, v.Issue.Panes, v.Issue.Tab)
	}
}

func TestWorkingClaudeHoldsOffParking(t *testing.T) {
	e := newEnv(t)
	id, _ := e.parkJob(map[string]any{})
	before := e.view(id).Issue
	e.fake.SetStatus(before.Panes[0], herdr.StatusWorking)
	e.later(70 * time.Minute)
	e.srv.H = &flakyListAgents{Fake: e.fake, fails: 1}
	e.passes(1)
	e.wantOpen(id, before)
	e.fake.SetStatus(before.Panes[0], herdr.StatusIdle)
	e.passes(1)
	e.wantParked(id, before, 1)
}

func TestPollThatFailsTheJobKeepsItsPanes(t *testing.T) {
	e := newEnv(t)
	id, marker := e.parkJob(map[string]any{})
	before := e.view(id).Issue
	e.setPoll(marker, "BROKEN")
	e.later(70 * time.Minute)
	e.passes(1)
	if got := e.state_(id); got != ledger.StateFailed {
		e.dump(id)
		t.Fatalf("setup: want failed, got %s", got)
	}
	e.wantOpen(id, before)
}

type stuckPane struct {
	*herdr.Fake
	pane string
}

func (s *stuckPane) ClosePane(ctx context.Context, id string) error {
	if id == s.pane {
		return errors.New("stuck")
	}
	return s.Fake.ClosePane(ctx, id)
}

func TestParkRecordsAPaneItCannotCloseAndLeavesOtherJobs(t *testing.T) {
	e := newEnv(t)
	id, _ := e.parkJob(map[string]any{"command": true})
	before := e.view(id).Issue
	if len(before.Panes) != 2 {
		t.Fatalf("setup: want the agent's and the command's pane: %v", before.Panes)
	}
	e.push(map[string]string{"workflows/one/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ prompt: "work", timeout: "100h" }); }`})
	e.reply = func(string, string) any { return nil } // the other job's claude keeps working
	other := e.file("one", "")
	e.passes(1)
	otherIssue := e.view(other).Issue
	if e.fake.Tabs[otherIssue.Tab].WorkspaceID != e.fake.Tabs[before.Tab].WorkspaceID {
		t.Fatal("setup: the jobs must share a workspace")
	}

	stuck := &stuckPane{Fake: e.fake, pane: before.Panes[1]}
	e.srv.H = stuck
	e.later(70 * time.Minute)
	e.passes(1)
	v := e.view(id)
	if v.Parked || !slices.Equal(v.Issue.Panes, before.Panes[1:]) || v.Issue.Tab != before.Tab || e.fake.Panes[before.Panes[0]] != nil {
		e.dump(id)
		t.Fatalf("the record must hold what is still open: panes %v, tab %q", v.Issue.Panes, v.Issue.Tab)
	}
	if n := parkedEvents(v); n != 1 {
		e.dump(id)
		t.Fatalf("a pane that stays stuck must not write an event every pass: %d", n)
	}

	stuck.pane = ""
	e.passes(1)
	e.wantParked(id, before, 2)
	e.wantOpen(other, otherIssue)
}

func TestStopDuringParkingKeepsTheRecordTruthful(t *testing.T) {
	e := newEnv(t)
	id, _ := e.parkJob(map[string]any{})
	e.srv.H = &retryDuringClose{Herdr: e.fake, fn: func() {
		if err := ops.Stop(e.ctx, e.l, id, "test"); err != nil {
			t.Error(err)
		}
	}}
	e.later(70 * time.Minute)
	e.passes(1)
	is := e.view(id).Issue
	if is.State != ledger.StateCanceled || len(is.Panes) != 0 || is.Tab != "" || len(e.fake.Panes) != 0 {
		e.dump(id)
		t.Fatalf("a job stopped while its panes are closed must not record them: %+v", is)
	}
}

func TestParkingAfterARestartDoesNotNotifyTheWaitAgain(t *testing.T) {
	e := newEnv(t)
	id, _ := e.parkJob(map[string]any{})
	before := e.view(id).Issue
	now := time.Now()
	e.srv = New(e.l, config.Default(), e.state, "/bin/true", e.fake, e.srv.Log)
	e.srv.started = now.Add(65 * time.Minute)
	at := func() time.Time { return now.Add(70 * time.Minute) }
	e.srv.Now, e.l.Now = at, at
	_, notices := e.fake.Snapshot()
	e.passes(1)
	e.wantParked(id, before, 1)
	if _, after := e.fake.Snapshot(); len(after) != len(notices) {
		t.Fatalf("parking is no news to the human: %q", after[len(notices):])
	}
}
