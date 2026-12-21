package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// askOrPollFlow asks a question while a poll watches the marker, and logs which branch won.
const askOrPollFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  const r = w.any([
    w.wait.ask("post the findings?", ["yes", "no"]),
    w.wait.poll(["cat", String(w.params.f)], {
      every: "1m",
      timeout: w.params.timeout ? String(w.params.timeout) : undefined,
      until: (o: { state: string }) => o.state !== "OPEN",
    }),
  ]);
  const got = r.index === 0 ? r.value : r.value.outputs.state;
  w.command(["sh", "-c", "printf '%s' \"$1\" > \"$2\"", "sh", r.index + ":" + got, String(w.params.log)]);
}`

// allFailFlow races two polls that both time out, and logs how many failures the error carries.
const allFailFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  try {
    w.any([
      w.wait.poll(["cat", String(w.params.f)], { every: "1m", timeout: "1h", until: () => false }),
      w.wait.poll(["cat", String(w.params.f)], { every: "1m", timeout: "2h", until: () => false }),
    ]);
  } catch (e) {
    w.command(["sh", "-c", "printf '%s' \"$1\" > \"$2\"", "sh", String((e as { errors: unknown[] }).errors.length), String(w.params.log)]);
    throw e;
  }
}`

// messagesFlow logs each message it receives until an hour passes without one.
const messagesFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  for (;;) {
    const r = w.any([w.wait.messages(), w.wait.timer("1h")]);
    if (r.index === 1) return;
    for (const m of r.value) {
      w.command(["sh", "-c", "printf '%s\\n' \"$1\" >> \"$2\"", "sh", m.text, String(w.params.log)]);
    }
  }
}`

// twoAsksFlow asks two questions at once and logs which was answered first.
const twoAsksFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  const r = w.any([w.wait.ask("a?", ["a1"]), w.wait.ask("b?", ["b1"])]);
  w.command(["sh", "-c", "printf '%s' \"$1\" > \"$2\"", "sh", r.index + ":" + r.value, String(w.params.log)]);
}`

func (e *env) anyJob(src string, params map[string]any) (id, marker, log string) {
	e.t.Helper()
	dir := e.t.TempDir()
	marker, log = filepath.Join(dir, "state"), filepath.Join(dir, "log")
	_ = os.WriteFile(marker, []byte(`{"state":"OPEN"}`), 0o600)
	e.push(map[string]string{"workflows/t/main.ts": src})
	params["f"], params["log"] = marker, log
	is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "t", Params: params, Body: "x"})
	if err != nil {
		e.t.Fatal(err)
	}
	return is.ID, marker, log
}

func (e *env) openQuestions(id string) []*job.QState {
	e.t.Helper()
	v, err := job.Load(e.ctx, e.l, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return v.OpenQuestions()
}

func TestAnyPollWinsAndWithdrawsTheQuestion(t *testing.T) {
	e := newEnv(t)
	id, marker, log := e.anyJob(askOrPollFlow, map[string]any{})
	e.passes(2)
	if got := e.state_(id); got != ledger.StateWaiting {
		e.dump(id)
		t.Fatalf("want waiting, got %s", got)
	}
	qs := e.openQuestions(id)
	if len(qs) != 1 {
		t.Fatalf("want one open question, got %d", len(qs))
	}
	qid := qs[0].QID
	_ = os.WriteFile(marker, []byte(`{"state":"MERGED"}`), 0o600)
	e.later(2 * time.Minute)
	e.passes(3)
	if got := e.state_(id); got != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", got)
	}
	if got := readLog(t, log); got != "1:MERGED" {
		t.Fatalf("the poll must win: %q", got)
	}
	v, err := job.Load(e.ctx, e.l, id)
	if err != nil {
		t.Fatal(err)
	}
	q := v.Question(qid)
	if q == nil || !q.Withdrawn || q.Open() || q.Answered {
		t.Fatalf("the question must be withdrawn, not answered: %+v", q)
	}
	if !strings.Contains(v.Issue.Body, "withdrawn") {
		t.Fatalf("the issue body must note the withdrawal:\n%s", v.Issue.Body)
	}
}

func TestAnyAnswerWins(t *testing.T) {
	e := newEnv(t)
	id, _, log := e.anyJob(askOrPollFlow, map[string]any{})
	e.passes(2)
	qs := e.openQuestions(id)
	if len(qs) != 1 {
		e.dump(id)
		t.Fatalf("want one open question, got %d", len(qs))
	}
	if _, err := ops.Answer(e.ctx, e.l, id, qs[0].QID, "1"); err != nil {
		t.Fatal(err)
	}
	e.passes(3)
	if got := e.state_(id); got != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", got)
	}
	if got := readLog(t, log); got != "0:yes" {
		t.Fatalf("the answer must win: %q", got)
	}
}

func TestAnyTimedOutPollDropsOutAndTheQuestionStays(t *testing.T) {
	e := newEnv(t)
	id, _, log := e.anyJob(askOrPollFlow, map[string]any{"timeout": "1h"})
	e.passes(2)
	e.later(2 * time.Hour)
	e.passes(3)
	if got := e.state_(id); got != ledger.StateWaiting {
		e.dump(id)
		t.Fatalf("a timed out poll must leave the question waiting, got %s", got)
	}
	qs := e.openQuestions(id)
	if len(qs) != 1 {
		t.Fatalf("want one open question, got %d", len(qs))
	}
	if _, err := ops.Answer(e.ctx, e.l, id, qs[0].QID, "no"); err != nil {
		t.Fatal(err)
	}
	e.passes(3)
	if got := readLog(t, log); got != "0:no" {
		e.dump(id)
		t.Fatalf("the answer must win: %q", got)
	}
}

func TestAnyFailsWhenEveryBranchFails(t *testing.T) {
	e := newEnv(t)
	id, _, log := e.anyJob(allFailFlow, map[string]any{})
	e.passes(2)
	if got := e.state_(id); got != ledger.StateRunning {
		e.dump(id)
		t.Fatalf("want running while a poll is left, got %s", got)
	}
	e.later(3 * time.Hour)
	e.passes(3)
	if got := e.state_(id); got != ledger.StateFailed {
		e.dump(id)
		t.Fatalf("want failed, got %s", got)
	}
	if got := readLog(t, log); got != "2" {
		t.Fatalf("the error must carry each branch's failure: %q", got)
	}
}

func TestAnyRetryRunsTheFailedAnyAgain(t *testing.T) {
	e := newEnv(t)
	id, _, _ := e.anyJob(allFailFlow, map[string]any{})
	e.later(3 * time.Hour)
	e.passes(3)
	if got := e.state_(id); got != ledger.StateFailed {
		e.dump(id)
		t.Fatalf("want failed, got %s", got)
	}
	if err := ops.Retry(e.ctx, e.l, id); err != nil {
		t.Fatal(err)
	}
	e.passes(3)
	evs, _ := e.l.JobEvents(e.ctx, id)
	started := 0
	for _, ev := range evs {
		if ev.Type == ledger.EvStepStarted {
			started++
		}
	}
	if started != 4 {
		e.dump(id)
		t.Fatalf("the failed any and the step after it must run again: %d step.started", started)
	}
}

func TestAnyWithTwoQuestionsTakesTheFirstAnswer(t *testing.T) {
	e := newEnv(t)
	id, _, log := e.anyJob(twoAsksFlow, map[string]any{})
	e.passes(2)
	qs := e.openQuestions(id)
	if len(qs) != 2 || qs[0].Question.Question != "a?" || qs[1].Question.Question != "b?" {
		e.dump(id)
		t.Fatalf("want both questions in branch order: %+v", qs)
	}
	if _, err := ops.Answer(e.ctx, e.l, id, qs[1].QID, "1"); err != nil {
		t.Fatal(err)
	}
	e.passes(3)
	if got := e.state_(id); got != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", got)
	}
	if got := readLog(t, log); got != "1:b1" {
		t.Fatalf("the answered branch must win: %q", got)
	}
	v, _ := job.Load(e.ctx, e.l, id)
	if q := v.Question(qs[0].QID); q == nil || !q.Withdrawn {
		t.Fatalf("the other question must be withdrawn: %+v", q)
	}
}

func TestAnyMessagesBranchReceivesEachMessageOnce(t *testing.T) {
	e := newEnv(t)
	id, _, log := e.anyJob(messagesFlow, map[string]any{})
	e.passes(2)
	if _, err := ops.Tell(e.ctx, e.l, id, "rename that flag"); err != nil {
		t.Fatal(err)
	}
	e.passes(4)
	if got := readLog(t, log); got != "rename that flag\n" {
		e.dump(id)
		t.Fatalf("the workflow must receive the message once: %q", got)
	}
	if got := e.state_(id); got != ledger.StateRunning {
		e.dump(id)
		t.Fatalf("want running while waiting again, got %s", got)
	}
	e.later(2 * time.Hour)
	e.passes(3)
	if got := e.state_(id); got != ledger.StateDone {
		e.dump(id)
		t.Fatalf("the timer must win, got %s", got)
	}
	if got := readLog(t, log); got != "rename that flag\n" {
		t.Fatalf("a message must be received once: %q", got)
	}
}

func TestAnyInvalidDurationFailsTheStep(t *testing.T) {
	e := newEnv(t)
	id, _, _ := e.anyJob(`
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.any([w.wait.ask("go?"), w.wait.timer("72hours")]);
}`, map[string]any{})
	e.passes(2)
	if got := e.state_(id); got != ledger.StateFailed {
		e.dump(id)
		t.Fatalf("a typo in a deadline must fail the step, got %s", got)
	}
	if qs := e.openQuestions(id); len(qs) != 0 {
		t.Fatalf("nothing must be asked: %+v", qs)
	}
}

func TestAnyAsksAgainAfterARetry(t *testing.T) {
	e := newEnv(t)
	id, _, log := e.anyJob(askOrPollFlow, map[string]any{})
	e.passes(2)
	first := e.openQuestions(id)
	if len(first) != 1 {
		e.dump(id)
		t.Fatalf("want one open question, got %d", len(first))
	}
	if err := ops.Stop(e.ctx, e.l, id, "test"); err != nil {
		t.Fatal(err)
	}
	e.passes(2)
	if err := ops.Retry(e.ctx, e.l, id); err != nil {
		e.dump(id)
		t.Fatal(err)
	}
	e.passes(2)
	qs := e.openQuestions(id)
	if len(qs) != 1 || qs[0].QID == first[0].QID {
		e.dump(id)
		t.Fatalf("the retry must ask again with a new question: %+v", qs)
	}
	if _, err := ops.Answer(e.ctx, e.l, id, first[0].QID, "yes"); err == nil {
		t.Fatal("the question of the run before the retry must not take an answer")
	}
	if _, err := ops.Answer(e.ctx, e.l, id, qs[0].QID, "yes"); err != nil {
		t.Fatal(err)
	}
	e.passes(3)
	if got := readLog(t, log); got != "0:yes" {
		e.dump(id)
		t.Fatalf("the answer must win: %q", got)
	}
}
