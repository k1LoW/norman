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
	// The ledger's clock moves too, so that the question at the end is asked now rather than
	// 72 minutes ago, which would park it at once.
	at := func() time.Time { return time.Now().Add(72 * time.Minute) }
	e.srv.Now, e.l.Now = at, at
	// A result file carries the real time, and would pass for one from before the step.
	prompt := e.fake.OnPrompt
	e.fake.OnPrompt = func(p *herdr.FakePane, text string) {
		prompt(p, text)
		if m := resultPathRe.FindStringSubmatch(text); m != nil {
			written := at().Add(time.Second)
			if err := os.Chtimes(filepath.Join(m[1], "result.json"), written, written); err != nil {
				t.Error(err)
			}
		}
	}
	e.passes(2)
	if cur := e.view(id).InFlight(); cur == nil || cur.Kind != job.KindAsk {
		e.dump(id)
		t.Fatal("the resumed step's result must be taken, up to the question at the end")
	}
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
}

func TestLongWaitOnAnAskIsParked(t *testing.T) {
	e := newEnv(t)
	id, marker := e.parkJob(map[string]any{})
	e.setPoll(marker, "MERGED")
	e.later(2 * time.Minute)
	e.passes(2)
	before := e.view(id).Issue
	if before.State != ledger.StateWaiting || len(before.Panes) == 0 {
		e.dump(id)
		t.Fatalf("setup: want waiting with panes open, got %s", before.State)
	}
	// The clock runs from the question, not from the start of the step before it.
	e.later(50 * time.Minute)
	e.passes(1)
	e.wantOpen(id, before)
	e.later(70 * time.Minute)
	e.passes(1)
	e.wantParked(id, before, 1)
	if _, err := ops.Answer(e.ctx, e.l, id, "q1", "yes"); err != nil {
		t.Fatal(err)
	}
	e.passes(1)
	if got := e.state_(id); got != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", got)
	}
}

// needsHumanFlow has a worker ask a question and finish once it is answered.
const needsHumanFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.agent({ prompt: "work", timeout: "100h" });
}`

func askWhichWay(q string) any {
	return map[string]any{"status": "needs_human", "summary": "?", "questions": []any{map[string]any{"question": q}}}
}

// needsHumanJob runs a needsHumanFlow job until its worker waits for an answer to q1. reply
// answers every prompt after the first.
func (e *env) needsHumanJob(reply func(prompt string) any) (string, *[]claudeRun) {
	e.t.Helper()
	runs := e.claudeRuns()
	e.push(map[string]string{"workflows/nh/main.ts": needsHumanFlow})
	turn := 0
	e.reply = func(_, prompt string) any {
		turn++
		if turn == 1 {
			return askWhichWay("which way?")
		}
		return reply(prompt)
	}
	id := e.file("nh", "")
	e.passes(3)
	if v := e.view(id); v.Issue.State != ledger.StateWaiting || len(v.Issue.Panes) == 0 {
		e.dump(id)
		e.t.Fatal("setup: the worker must wait for an answer with its pane open")
	}
	return id, runs
}

func TestLongWaitForAWorkersAnswerIsParkedAndTheAnswerResumes(t *testing.T) {
	e := newEnv(t)
	id, runs := e.needsHumanJob(func(string) any { return map[string]any{"status": "succeeded", "summary": "ok"} })
	before := e.view(id).Issue

	e.later(50 * time.Minute)
	e.passes(1)
	e.wantOpen(id, before)

	e.later(70 * time.Minute)
	e.passes(1)
	e.wantParked(id, before, 1)
	// The question stays open, and the gone claude is not brought back for it.
	e.passes(2)
	e.wantParked(id, before, 1)
	if len(*runs) != 1 {
		e.dump(id)
		t.Fatalf("a parked worker must not be resumed before the answer: %s", flags(*runs))
	}

	if _, err := ops.Answer(e.ctx, e.l, id, "q1", "B"); err != nil {
		t.Fatal(err)
	}
	e.passes(2)
	if got := flags(*runs); got != "--session-id --resume" || (*runs)[1].session != (*runs)[0].session {
		e.dump(id)
		t.Fatalf("the answer must resume the same session once: %+v", *runs)
	}
	wantOnlyPrompt(t, (*runs)[1], "The human answered.\n- q1 (which way?): B\n")
	v := e.view(id)
	if v.Parked || v.Issue.State != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done and no longer parked, got %s, parked %v", v.Issue.State, v.Parked)
	}
}

func TestAskBackToAParkedWorkerResumesItAndItsNewQuestionWaits(t *testing.T) {
	e := newEnv(t)
	id, runs := e.needsHumanJob(func(prompt string) any {
		if strings.HasPrefix(prompt, "The human asks back about q1. why?") {
			return askWhichWay("which way, now with facts?")
		}
		return map[string]any{"status": "succeeded", "summary": "ok"}
	})
	before := e.view(id).Issue
	e.later(70 * time.Minute)
	e.passes(1)
	e.wantParked(id, before, 1)

	e.later(0)
	if err := ops.AskBack(e.ctx, e.l, id, "q1", "why?"); err != nil {
		t.Fatal(err)
	}
	e.passes(2)
	if got := flags(*runs); got != "--session-id --resume" || (*runs)[1].session != (*runs)[0].session {
		e.dump(id)
		t.Fatalf("the ask-back must resume the same session once: %+v", *runs)
	}
	wantOnlyPrompt(t, (*runs)[1], "The human asks back about q1. why?")
	v := e.view(id)
	if open := v.OpenQuestions(); v.Parked || len(open) != 1 || open[0].QID != "q2" {
		e.dump(id)
		t.Fatalf("the reply must wait as q2 with the resumed claude open: parked %v, %+v", v.Parked, open)
	}

	// The new question is parked in turn.
	resumed := v.Issue
	e.later(70 * time.Minute)
	e.passes(1)
	e.wantParked(id, resumed, 2)
	if _, err := ops.Answer(e.ctx, e.l, id, "q2", "B"); err != nil {
		t.Fatal(err)
	}
	e.passes(2)
	if got := flags(*runs); got != "--session-id --resume --resume" {
		e.dump(id)
		t.Fatalf("starts: %s", got)
	}
	wantOnlyPrompt(t, (*runs)[2], "The human answered.\n- q2 (which way, now with facts?): B\n")
	if got := e.state_(id); got != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", got)
	}
}

func TestWaitThatNeedsItsClaudeIsNotParked(t *testing.T) {
	t.Run("a worker stopped without a result", func(t *testing.T) {
		e := newEnv(t)
		e.push(map[string]string{"workflows/nh/main.ts": needsHumanFlow})
		e.reply = func(string, string) any { return nil }
		id := e.file("nh", "")
		e.passes(1)
		pane := e.view(id).Issue.Panes[0]
		e.fake.SetStatus(pane, herdr.StatusIdle)
		e.passes(1)
		before := e.view(id).Issue
		if q := e.view(id).OpenQuestions(); before.State != ledger.StateWaiting || len(q) != 1 || q[0].Source != "no_result" {
			e.dump(id)
			t.Fatalf("setup: want a no_result question, got %s", before.State)
		}
		e.later(70 * time.Minute)
		e.passes(1)
		e.wantOpen(id, before)
	})
	t.Run("a human talks to the worker", func(t *testing.T) {
		e := newEnv(t)
		id, _ := e.needsHumanJob(func(string) any { return nil })
		before := e.view(id).Issue
		e.fake.SetStatus(before.Panes[0], herdr.StatusWorking)
		e.later(70 * time.Minute)
		e.passes(1)
		e.wantOpen(id, before)
	})
	t.Run("the worker stopped at a screen during the wait", func(t *testing.T) {
		e := newEnv(t)
		id, _ := e.needsHumanJob(func(string) any { return nil })
		before := e.view(id).Issue
		e.fake.SetStatus(before.Panes[0], herdr.StatusBlocked)
		e.later(70 * time.Minute)
		e.passes(1)
		e.wantOpen(id, before)
	})
	t.Run("an ask-back is being answered", func(t *testing.T) {
		e := newEnv(t)
		id, _ := e.needsHumanJob(func(string) any { return nil })
		if err := ops.AskBack(e.ctx, e.l, id, "q1", "why?"); err != nil {
			t.Fatal(err)
		}
		e.passes(1)
		before := e.view(id).Issue
		pane := e.fake.Panes[before.Panes[0]]
		if len(pane.Prompts) != 2 {
			e.dump(id)
			t.Fatalf("setup: the ask-back must be delivered: %q", pane.Prompts)
		}
		// The claude went idle without writing its reply yet.
		e.fake.SetStatus(before.Panes[0], herdr.StatusIdle)
		e.srv.NoResult = 100 * time.Hour
		e.later(70 * time.Minute)
		e.passes(1)
		e.wantOpen(id, before)
	})
}

func TestParkedWorkerWithAPaneLeftOpenIsNotResumed(t *testing.T) {
	e := newEnv(t)
	id, runs := e.needsHumanJob(func(string) any { return nil })
	v := e.view(id)
	extra, err := e.fake.SplitPane(e.ctx, v.Issue.Panes[0], herdr.SplitDown, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ops.Emit(e.ctx, e.l, v.Ref, ledger.CommitOptions{}, ledger.EvIssueTold, id, "", job.ToldData{Text: "extra"}, func(tx *ledger.Tx, is *ledger.Issue) error {
		addPane(is, extra)
		return tx.PutIssue(is)
	}); err != nil {
		t.Fatal(err)
	}
	before := e.view(id).Issue
	// Another job in the workspace keeps the park from closing the whole workspace in one call.
	e.push(map[string]string{"workflows/one/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ prompt: "work", timeout: "100h" }); }`})
	e.reply = func(string, string) any { return nil }
	e.file("one", "")
	e.passes(1)
	*runs = (*runs)[:1]
	stuck := &stuckPane{Fake: e.fake, pane: extra}
	e.srv.H = stuck
	e.later(70 * time.Minute)
	e.passes(2)
	v = e.view(id)
	if v.Parked || !slices.Equal(v.Issue.Panes, []string{extra}) || parkedEvents(v) != 1 || len(*runs) != 1 {
		e.dump(id)
		t.Fatalf("the worker's pane must be closed and not reopened: panes %v, starts %s", v.Issue.Panes, flags(*runs))
	}
	stuck.pane = ""
	e.passes(1)
	e.wantParked(id, before, 2)
	if len(*runs) != 1 {
		t.Fatalf("starts: %s", flags(*runs))
	}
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

// promptRefusingHerdr refuses a prompt to a blocked agent, as Herdr does and the Fake does not.
type promptRefusingHerdr struct{ *herdr.Fake }

func (h *promptRefusingHerdr) Prompt(ctx context.Context, target, text string) error {
	if ag, ok, _ := h.GetAgent(ctx, target); ok && ag.Status == herdr.StatusBlocked {
		return &herdr.APIError{Method: "agent.prompt", Code: "agent_blocked", Message: target}
	}
	return h.Fake.Prompt(ctx, target, text)
}

// parkedThenResumed parks a needsHumanJob and has every resumed claude changed by resumed.
func (e *env) parkedThenResumed(reply func(string) any, resumed func(*herdr.FakePane)) (string, *[]claudeRun) {
	e.t.Helper()
	id, runs := e.needsHumanJob(reply)
	before := e.view(id).Issue
	e.later(70 * time.Minute)
	e.passes(1)
	e.wantParked(id, before, 1)
	// A clock that stands still would keep a resumed claude within its grace for good.
	e.srv.Now = time.Now
	start := e.fake.OnStart
	e.fake.OnStart = func(p *herdr.FakePane, args []string) {
		start(p, args)
		if args[0] == "--resume" {
			resumed(p)
		}
	}
	e.srv.H = &promptRefusingHerdr{e.fake}
	return id, runs
}

func stopAtScreen(p *herdr.FakePane) {
	p.Status, p.Screen = herdr.StatusBlocked, "Adding a new directory\n Yes, add it\n No"
}

func (e *env) wantOpenQuestions(id string, want ...string) {
	e.t.Helper()
	var got []string
	for _, q := range e.view(id).OpenQuestions() {
		got = append(got, q.QID+" "+q.Source)
	}
	if !slices.Equal(got, want) {
		e.dump(id)
		e.t.Fatalf("open questions: got %q, want %q", got, want)
	}
}

func (e *env) answer(id, qid, answer string) {
	e.t.Helper()
	if _, err := ops.Answer(e.ctx, e.l, id, qid, answer); err != nil {
		e.t.Fatal(err)
	}
}

func TestAnswerSurvivesAScreenThatStopsTheResume(t *testing.T) {
	e := newEnv(t)
	id, runs := e.parkedThenResumed(func(string) any { return map[string]any{"status": "succeeded", "summary": "ok"} }, stopAtScreen)
	e.answer(id, "q1", "B")
	e.passes(2)
	e.wantOpenQuestions(id, "q2 blocked")

	pane := (*runs)[1].pane
	e.fake.SetStatus(pane.ID, herdr.StatusIdle)
	e.answer(id, "q2", ops.AnswerRetry)
	e.passes(2)
	wantOnlyPrompt(t, (*runs)[1], "The human answered.\n- q1 (which way?): B\n\nResume")
	if got := e.state_(id); got != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", got)
	}
}

func TestAskBackSurvivesAScreenThatStopsTheResume(t *testing.T) {
	reply := func(prompt string) any {
		if strings.HasPrefix(prompt, "The human asks back about q1. why?") {
			return askWhichWay("which way, now with facts?")
		}
		return map[string]any{"status": "succeeded", "summary": "ok"}
	}
	ask := func(t *testing.T) (*env, string, *[]claudeRun) {
		t.Helper()
		e := newEnv(t)
		id, runs := e.parkedThenResumed(reply, stopAtScreen)
		if err := ops.AskBack(e.ctx, e.l, id, "q1", "why?"); err != nil {
			t.Fatal(err)
		}
		e.passes(3)
		e.wantOpenQuestions(id, "q1 needs_human", "q2 blocked")
		return e, id, runs
	}

	t.Run("retry delivers it", func(t *testing.T) {
		e, id, runs := ask(t)
		e.fake.SetStatus((*runs)[1].pane.ID, herdr.StatusIdle)
		e.answer(id, "q2", ops.AnswerRetry)
		e.passes(3)
		wantOnlyPrompt(t, (*runs)[1], "The human asks back about q1. why?\nAnswer it")
		e.wantOpenQuestions(id, "q3 needs_human")
		e.answer(id, "q3", "B")
		e.passes(3)
		if got := e.state_(id); got != ledger.StateDone || flags(*runs) != "--session-id --resume" {
			e.dump(id)
			t.Fatalf("want done after one resume, got %s, %s", got, flags(*runs))
		}
	})
	// The human clears the screen first, so the ask-back is on its way when the screen's question
	// gets its answer.
	for _, answer := range []string{ops.AnswerRetry, ops.AnswerStop} {
		t.Run("answered after its delivery with "+answer, func(t *testing.T) {
			e := newEnv(t)
			id, runs := e.parkedThenResumed(func(string) any { return nil }, stopAtScreen)
			if err := ops.AskBack(e.ctx, e.l, id, "q1", "why?"); err != nil {
				t.Fatal(err)
			}
			e.passes(3)
			e.srv.NoResult = 100 * time.Hour
			e.fake.SetStatus((*runs)[1].pane.ID, herdr.StatusIdle)
			e.passes(1)
			e.answer(id, "q2", answer)
			e.passes(2)
			wantOnlyPrompt(t, (*runs)[1], "The human asks back about q1. why?")
			want := ledger.StateWaiting
			if answer == ops.AnswerStop {
				want = ledger.StateCanceled
			}
			if got := e.state_(id); got != want {
				e.dump(id)
				t.Fatalf("want %s, got %s", want, got)
			}
		})
	}
	t.Run("stop stops the job", func(t *testing.T) {
		e, id, _ := ask(t)
		e.answer(id, "q2", ops.AnswerStop)
		e.passes(3)
		if got := e.state_(id); got != ledger.StateCanceled {
			e.dump(id)
			t.Fatalf("want canceled, got %s", got)
		}
	})
}

func TestResumeThatDoesNotComeBackFailsTheStep(t *testing.T) {
	exit := func(p *herdr.FakePane) { p.Kind, p.Name, p.Status = "", "", herdr.StatusUnknown }
	for _, tt := range []struct {
		name string
		act  func(e *env, id string)
	}{
		{"with an answer to deliver", func(e *env, id string) { e.answer(id, "q1", "B") }},
		{"with an ask-back to deliver", func(e *env, id string) {
			if err := ops.AskBack(e.ctx, e.l, id, "q1", "why?"); err != nil {
				e.t.Fatal(err)
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			id, runs := e.parkedThenResumed(func(string) any { return nil }, exit)
			tt.act(e, id)
			e.passes(6)
			e.wantOpenQuestions(id)
			if got := e.state_(id); got != ledger.StateFailed || flags(*runs) != "--session-id --resume" {
				e.dump(id)
				t.Fatalf("want failed after one resume, got %s, %s", got, flags(*runs))
			}
		})
	}
}

func TestAWaitMadeFromALateJudgedResultOutlivesAClaudeStillComingUp(t *testing.T) {
	e := newEnv(t)
	e.srv.Grace = time.Hour
	id, runs := e.needsHumanJob(func(string) any { return askWhichWay("again?") })
	// The deadline of the step passes while its question is open, as when the result was judged late.
	v := e.view(id)
	e.srv.Now = func() time.Time { return v.Steps[0].Started.Add(200 * time.Hour) }
	e.srv.Grace = 0
	e.passes(1)
	e.wantParked(id, v.Issue, 1)
	if err := ops.AskBack(e.ctx, e.l, id, "q1", "why?"); err != nil {
		t.Fatal(err)
	}
	e.srv.Grace = 1000 * time.Hour
	e.fake.Undetected = true
	e.passes(2)
	if got := e.view(id).Steps[0].Finished; got != nil {
		e.dump(id)
		t.Fatalf("the step ended before the ask-back reached claude: %s", got.Reason)
	}
	(*runs)[1].pane.Kind = "claude"
	e.passes(1)
	wantOnlyPrompt(t, (*runs)[1], "The human asks back about q1. why?")
}

func TestLongWaitOnAnAskOfAnAnyIsParked(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/any/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.agent({ prompt: "work", timeout: "100h" });
  w.any([w.wait.ask("ship?", ["yes"]), w.wait.messages()]);
}`})
	e.reply = succeed
	id := e.file("any", "")
	e.passes(3)
	before := e.view(id).Issue
	if before.State != ledger.StateWaiting || len(before.Panes) == 0 {
		e.dump(id)
		t.Fatalf("setup: want waiting with panes open, got %s", before.State)
	}
	e.later(70 * time.Minute)
	e.passes(1)
	e.wantParked(id, before, 1)
	e.answer(id, "q1", "yes")
	e.passes(2)
	if got := e.state_(id); got != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", got)
	}
}

func TestAFailedStepsAskBackDoesNotReachTheNextStep(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/two/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.agent({ prompt: "work", timeout: "100h", allowFailure: true });
  w.agent({ prompt: "report", timeout: "100h" });
  w.ask("done?", ["yes"]);
}`})
	runs := e.claudeRuns()
	e.reply = func(_, prompt string) any {
		if strings.HasPrefix(prompt, "work") {
			return askWhichWay("which way?")
		}
		return map[string]any{"status": "succeeded", "summary": "ok"}
	}
	id := e.file("two", "")
	e.passes(3)
	before := e.view(id).Issue
	e.later(70 * time.Minute)
	e.passes(1)
	e.wantParked(id, before, 1)
	e.srv.Now = time.Now
	start := e.fake.OnStart
	e.fake.OnStart = func(p *herdr.FakePane, args []string) {
		start(p, args)
		if args[0] == "--resume" {
			p.Kind, p.Name, p.Status = "", "", herdr.StatusUnknown
		}
	}
	if err := ops.AskBack(e.ctx, e.l, id, "q1", "why?"); err != nil {
		t.Fatal(err)
	}
	e.passes(8)
	v := e.view(id)
	if len(*runs) != 3 || len(v.Steps) < 2 || v.Steps[1].Finished == nil || v.Steps[1].Finished.Status != "succeeded" {
		e.dump(id)
		t.Fatalf("the step after the failed one must succeed: %s", flags(*runs))
	}
}

func TestAResumeThatExitsBehindAScreenFailsTheStep(t *testing.T) {
	e := newEnv(t)
	id, runs := e.parkedThenResumed(func(string) any { return nil }, stopAtScreen)
	e.answer(id, "q1", "B")
	e.passes(2)
	e.wantOpenQuestions(id, "q2 blocked")
	e.fake.ExitAgent((*runs)[1].pane.ID)
	e.passes(6)
	e.wantOpenQuestions(id)
	if got := e.state_(id); got != ledger.StateFailed || flags(*runs) != "--session-id --resume" {
		e.dump(id)
		t.Fatalf("want failed after one resume, got %s, %s", got, flags(*runs))
	}
}

// lostLookupHerdr fails one agent lookup and the pane listing that backs it up.
type lostLookupHerdr struct {
	*herdr.Fake
	agent, panes bool
}

func (h *lostLookupHerdr) GetAgent(ctx context.Context, target string) (herdr.Agent, bool, error) { //nostyle:getters
	if h.agent {
		h.agent = false
		return herdr.Agent{}, false, errors.New("no answer")
	}
	return h.Fake.GetAgent(ctx, target)
}

func (h *lostLookupHerdr) ListPanes(ctx context.Context, ws string) ([]herdr.Pane, error) {
	if h.panes {
		h.panes = false
		return nil, errors.New("no answer")
	}
	return h.Fake.ListPanes(ctx, ws)
}

func TestALostLookupDoesNotFailAResumedStep(t *testing.T) {
	e := newEnv(t)
	id, runs := e.parkedThenResumed(func(string) any { return map[string]any{"status": "succeeded", "summary": "ok"} }, func(*herdr.FakePane) {})
	// The resumed claude does not take the prompt yet, so the answer is still to be delivered.
	e.fake.PromptNotReady = 100
	e.answer(id, "q1", "B")
	e.passes(2)
	if len(*runs) != 2 || len((*runs)[1].pane.Prompts) != 0 {
		e.dump(id)
		t.Fatalf("setup: want a resumed claude not yet prompted: %s", flags(*runs))
	}
	e.fake.PromptNotReady = 0
	e.srv.H = &lostLookupHerdr{Fake: e.fake, agent: true, panes: true}
	e.passes(3)
	wantOnlyPrompt(t, (*runs)[1], "The human answered.\n- q1 (which way?): B\n")
	if got := e.state_(id); got != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", got)
	}
}

func TestStopAnsweredToAScreenStopsTheJob(t *testing.T) {
	for _, cleared := range []bool{true, false} {
		name := "with the screen still up"
		if cleared {
			name = "after the screen was cleared"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id, runs := e.parkedThenResumed(func(string) any { return nil }, stopAtScreen)
			e.answer(id, "q1", ops.AnswerRetry)
			e.passes(2)
			e.wantOpenQuestions(id, "q2 blocked")
			if cleared {
				e.fake.SetStatus((*runs)[1].pane.ID, herdr.StatusIdle)
			}
			e.answer(id, "q2", ops.AnswerStop)
			e.passes(3)
			if got := e.state_(id); got != ledger.StateCanceled || len((*runs)[1].pane.Prompts) != 0 {
				e.dump(id)
				t.Fatalf("want canceled with no prompt, got %s, %q", got, (*runs)[1].pane.Prompts)
			}
		})
	}
}
