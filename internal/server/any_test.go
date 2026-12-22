package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/herdr"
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

// emptyTimeoutFlow gives a poll branch a timeout that is an empty string.
const emptyTimeoutFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.any([w.wait.poll(["cat", String(w.params.f)], { every: "1m", timeout: "", until: () => false })]);
}`

// timerParamFlow races a question against a timer whose duration comes from a param.
const timerParamFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.any([w.wait.ask("go?"), w.wait.timer(String(w.params.after))]);
}`

// askThenAgentFlow races a question against messages, then runs an agent with a 1h timeout.
const askThenAgentFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.any([w.wait.ask("go?", ["yes"]), w.wait.messages()]);
  w.agent({ prompt: "work", timeout: "1h" });
}`

// pollThenPollFlow lets a poll win over a question, then keeps running on another poll.
const pollThenPollFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.any([
    w.wait.ask("first?", ["yes"]),
    w.wait.poll(["cat", String(w.params.f)], { every: "1m", until: (o: { state: string }) => o.state !== "OPEN" }),
  ]);
  w.poll(["true"], { every: "1h", timeout: "10h", until: () => false });
}`

// timerThenAskFlow puts a timer before a question.
const timerThenAskFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  const r = w.any([w.wait.timer("1h"), w.wait.ask("go?", ["yes"])]);
  w.command(["sh", "-c", "printf '%s' \"$1\" > \"$2\"", "sh", r.index + ":" + r.value, String(w.params.log)]);
}`

// pollThenAskFlow puts a poll before a question.
const pollThenAskFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  const r = w.any([
    w.wait.poll(["cat", String(w.params.f)], { every: "1m", until: (o: { state: string }) => o.state !== "OPEN" }),
    w.wait.ask("go?", ["yes"]),
  ]);
  const got = r.index === 1 ? r.value : r.value.outputs.state;
  w.command(["sh", "-c", "printf '%s' \"$1\" > \"$2\"", "sh", r.index + ":" + got, String(w.params.log)]);
}`

// messagesThenAskFlow puts messages before a question, and reads the messages afterwards.
const messagesThenAskFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  const r = w.any([w.wait.messages(), w.wait.ask("go?", ["yes"])]);
  w.command(["sh", "-c", "printf '%s\\n' \"$1\" >> \"$2\"", "sh", "won:" + r.index, String(w.params.log)]);
  const ms = w.messages();
  w.command(["sh", "-c", "printf '%s\\n' \"$1\" >> \"$2\"", "sh", "later:" + ms.map((m) => m.text).join(","), String(w.params.log)]);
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

func TestAnyAnswerCommittedBeforeTheFinishWins(t *testing.T) {
	e := newEnv(t)
	id, marker, log := e.anyJob(askOrPollFlow, map[string]any{})
	e.passes(2)
	stale, err := job.Load(e.ctx, e.l, id)
	if err != nil {
		t.Fatal(err)
	}
	qs := stale.OpenQuestions()
	if len(qs) != 1 {
		e.dump(id)
		t.Fatalf("want one open question, got %d", len(qs))
	}
	// The answer lands after the server loaded the job, while it decides that the poll won.
	if _, err := ops.Answer(e.ctx, e.l, id, qs[0].QID, "1"); err != nil {
		t.Fatal(err)
	}
	st := stale.InFlight()
	var a job.AnyArgs
	if err := json.Unmarshal(st.Args, &a); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.finishAny(e.ctx, stale, st, a, 1, CommandResult{OK: true, Status: "succeeded", Outputs: json.RawMessage(`{"state":"MERGED"}`)}); err != nil {
		t.Fatal(err)
	}
	v, _ := job.Load(e.ctx, e.l, id)
	if !v.Steps[0].InFlight() {
		e.dump(id)
		t.Fatalf("the poll must not win over an answered question with a lower index: %s", v.Steps[0].Finished.Result)
	}
	_ = os.WriteFile(marker, []byte(`{"state":"MERGED"}`), 0o600)
	e.later(2 * time.Minute)
	e.passes(3)
	if got := readLog(t, log); got != "0:yes" {
		e.dump(id)
		t.Fatalf("the answer must win: %q", got)
	}
}

func TestAnyEmptyTimeoutFailsTheStep(t *testing.T) {
	e := newEnv(t)
	id, _, _ := e.anyJob(emptyTimeoutFlow, map[string]any{})
	e.passes(2)
	if got := e.state_(id); got != ledger.StateFailed {
		e.dump(id)
		t.Fatalf("an empty timeout must fail the step, got %s", got)
	}
}

func TestAnyDurationWithJunkFailsTheStep(t *testing.T) {
	for _, after := range []string{"30md", "1h30d", "72hd", "3dd"} {
		t.Run(after, func(t *testing.T) {
			e := newEnv(t)
			id, _, _ := e.anyJob(timerParamFlow, map[string]any{"after": after})
			e.passes(2)
			if got := e.state_(id); got != ledger.StateFailed {
				e.dump(id)
				t.Fatalf("timer(%q) must fail the step, got %s", after, got)
			}
		})
	}
}

func TestAnyWithdrawnQuestionDoesNotStopTheNextAgentTimeout(t *testing.T) {
	e := newEnv(t)
	e.reply = func(dir, prompt string) any { return nil }
	e.fake.OnKeys = func(p *herdr.FakePane, keys []string) {
		if strings.Join(keys, " ") == "ctrl+c ctrl+c" {
			p.Kind, p.Name, p.Status = "", "", herdr.StatusUnknown
		}
	}
	// Commit times have one-second resolution. The question, its withdrawal and the agent's
	// start fall in the same second, which is when the withdrawn question used to be counted.
	base := time.Now().Truncate(time.Second)
	e.l.Now = func() time.Time { return base }
	id, _, _ := e.anyJob(askThenAgentFlow, map[string]any{})
	e.passes(2)
	if _, err := ops.Tell(e.ctx, e.l, id, "never mind"); err != nil {
		t.Fatal(err)
	}
	e.passes(2)
	v, _ := job.Load(e.ctx, e.l, id)
	if st := v.InFlight(); st == nil || st.Kind != job.KindAgent {
		e.dump(id)
		t.Fatal("want the agent in flight")
	}
	e.l.Now = time.Now
	now := time.Now()
	e.srv.Now = func() time.Time { return now.Add(2 * time.Hour) }
	e.passes(1)
	e.srv.Now = func() time.Time { return now.Add(2*time.Hour + 5*time.Second) }
	e.passes(2)
	if got := e.state_(id); got != ledger.StateFailed {
		e.dump(id)
		t.Fatalf("an agent with timeout 1h must time out after 2h, got %s", got)
	}
}

func TestAnyAnswerToAWithdrawnQuestionSaysSo(t *testing.T) {
	e := newEnv(t)
	id, marker, _ := e.anyJob(pollThenPollFlow, map[string]any{})
	e.passes(2)
	qs := e.openQuestions(id)
	if len(qs) != 1 {
		e.dump(id)
		t.Fatal("want one open question")
	}
	_ = os.WriteFile(marker, []byte(`{"state":"MERGED"}`), 0o600)
	e.later(2 * time.Minute)
	e.passes(2)
	if got := e.state_(id); got != ledger.StateRunning {
		e.dump(id)
		t.Fatalf("want running on the next poll, got %s", got)
	}
	_, err := ops.Answer(e.ctx, e.l, id, qs[0].QID, "1")
	if err == nil || !strings.Contains(err.Error(), "withdrawn") {
		t.Fatalf("norman answer must say the question was withdrawn, got %v", err)
	}
}

func TestAnyAnswerWinsOverATimerBeforeIt(t *testing.T) {
	e := newEnv(t)
	id, _, log := e.anyJob(timerThenAskFlow, map[string]any{})
	e.passes(2)
	qs := e.openQuestions(id)
	if len(qs) != 1 {
		e.dump(id)
		t.Fatalf("want one open question, got %d", len(qs))
	}
	if _, err := ops.Answer(e.ctx, e.l, id, qs[0].QID, "1"); err != nil {
		t.Fatal(err)
	}
	e.later(2 * time.Hour)
	e.passes(3)
	if got := readLog(t, log); got != "1:yes" {
		e.dump(id)
		t.Fatalf("an answered question must win over a timer before it: %q", got)
	}
}

func TestAnyAnswerCommittedBeforeTheFinishWinsOverAPollBeforeIt(t *testing.T) {
	e := newEnv(t)
	id, _, log := e.anyJob(pollThenAskFlow, map[string]any{})
	e.passes(2)
	stale, err := job.Load(e.ctx, e.l, id)
	if err != nil {
		t.Fatal(err)
	}
	qs := stale.OpenQuestions()
	if len(qs) != 1 {
		e.dump(id)
		t.Fatalf("want one open question, got %d", len(qs))
	}
	if _, err := ops.Answer(e.ctx, e.l, id, qs[0].QID, "1"); err != nil {
		t.Fatal(err)
	}
	st := stale.InFlight()
	var a job.AnyArgs
	if err := json.Unmarshal(st.Args, &a); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.finishAny(e.ctx, stale, st, a, 0, CommandResult{OK: true, Status: "succeeded", Outputs: json.RawMessage(`{"state":"MERGED"}`)}); err != nil {
		t.Fatal(err)
	}
	v, _ := job.Load(e.ctx, e.l, id)
	if !v.Steps[0].InFlight() {
		e.dump(id)
		t.Fatalf("the poll must not win over an answered question: %s", v.Steps[0].Finished.Result)
	}
	e.passes(3)
	if got := readLog(t, log); got != "1:yes" {
		e.dump(id)
		t.Fatalf("the answer must win: %q", got)
	}
}

func TestAnyAnswerWinsOverMessagesAndLeavesThemPending(t *testing.T) {
	e := newEnv(t)
	id, _, log := e.anyJob(messagesThenAskFlow, map[string]any{})
	e.passes(2)
	qs := e.openQuestions(id)
	if len(qs) != 1 {
		e.dump(id)
		t.Fatalf("want one open question, got %d", len(qs))
	}
	if _, err := ops.Answer(e.ctx, e.l, id, qs[0].QID, "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := ops.Tell(e.ctx, e.l, id, "late note"); err != nil {
		t.Fatal(err)
	}
	e.passes(4)
	if got := readLog(t, log); got != "won:1\nlater:late note\n" {
		e.dump(id)
		t.Fatalf("the answer must win and the message must be received once later: %q", got)
	}
}

func TestAnySecondAnswerBeforeTheFinishIsRefused(t *testing.T) {
	e := newEnv(t)
	id, _, log := e.anyJob(twoAsksFlow, map[string]any{})
	e.passes(2)
	qs := e.openQuestions(id)
	if len(qs) != 2 {
		e.dump(id)
		t.Fatalf("want two open questions, got %d", len(qs))
	}
	if _, err := ops.Answer(e.ctx, e.l, id, qs[1].QID, "1"); err != nil {
		t.Fatal(err)
	}
	// No pass runs in between, so the step has not finished yet.
	if got := e.state_(id); got != ledger.StateRunning {
		t.Fatalf("the first answer decides the any, want running, got %s", got)
	}
	_, err := ops.Answer(e.ctx, e.l, id, qs[0].QID, "1")
	if err == nil || !strings.Contains(err.Error(), "withdrawn") {
		t.Fatalf("an answer to the other question must be refused as withdrawn, got %v", err)
	}
	e.passes(3)
	if got := readLog(t, log); got != "1:b1" {
		e.dump(id)
		t.Fatalf("the first answer must win: %q", got)
	}
	v, _ := job.Load(e.ctx, e.l, id)
	if !strings.Contains(v.Issue.Body, "withdrawn") {
		t.Fatalf("the issue body must note the withdrawal:\n%s", v.Issue.Body)
	}
}

// TestAnyCommitsNoResultOfAPollThatDidNotWin runs a poll check that finds until true and stops
// there, as a crash before the commit would, then lets an answer win.
func TestAnyCommitsNoResultOfAPollThatDidNotWin(t *testing.T) {
	e := newEnv(t)
	id, marker, log := e.anyJob(askOrPollFlow, map[string]any{})
	e.passes(2)
	qs := e.openQuestions(id)
	if len(qs) != 1 {
		e.dump(id)
		t.Fatalf("want one open question, got %d", len(qs))
	}
	_ = os.WriteFile(marker, []byte(`{"state":"MERGED"}`), 0o600)
	v, _ := job.Load(e.ctx, e.l, id)
	st := v.InFlight()
	var a job.AnyArgs
	_ = json.Unmarshal(st.Args, &a)
	if r, _, _, err := e.srv.anyPoll(e.ctx, v, st, 1, a.Branches[1].Args, time.Now().Add(2*time.Minute), nil); err != nil || r == nil {
		t.Fatalf("want the check to find until true: %v %v", r, err)
	}
	_ = os.WriteFile(marker, []byte(`{"state":"OPEN"}`), 0o600)
	if _, err := ops.Answer(e.ctx, e.l, id, qs[0].QID, "1"); err != nil {
		t.Fatal(err)
	}
	e.passes(3)
	if got := readLog(t, log); got != "0:yes" {
		e.dump(id)
		t.Fatalf("want the answer to win, got %q", got)
	}
	_, head, _ := e.l.Head(e.ctx, id)
	if b, ok, _ := e.l.Repo.ReadFile(e.ctx, head, "jobs/"+id+"/steps/0/result.json"); ok {
		t.Fatalf("the any the answer won must not keep a poll's result.json:\n%s", b)
	}
}

// rerunAnyFlow lets a retry run a finished any again: the command fails and is caught, and the
// workflow throws after the any when its poll won.
const rerunAnyFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  try { w.command(["test", "-f", String(w.params.ok)]); } catch (e) {}
  const r = w.any([
    w.wait.poll(["cat", String(w.params.f)], { every: "1m", until: (o: { state: string }) => o.state !== "OPEN" }),
    w.wait.ask("go?", ["yes"]),
  ]);
  if (r.index === 0) throw new Error("merged");
}`

func TestAnyRerunWonByAnAnswerKeepsNoResultOfTheEarlierPoll(t *testing.T) {
	e := newEnv(t)
	okFile := filepath.Join(t.TempDir(), "ok")
	id, marker, _ := e.anyJob(rerunAnyFlow, map[string]any{"ok": okFile})
	_ = os.WriteFile(marker, []byte(`{"state":"MERGED"}`), 0o600)
	e.passes(4)
	if got := e.state_(id); got != ledger.StateFailed {
		e.dump(id)
		t.Fatalf("want failed by the throw, got %s", got)
	}
	_ = os.WriteFile(marker, []byte(`{"state":"OPEN"}`), 0o600)
	_ = os.WriteFile(okFile, nil, 0o600)
	e.retry(id)
	qs := e.openQuestions(id)
	if len(qs) != 1 {
		e.dump(id)
		t.Fatalf("want the any to run again and ask, got %d open questions", len(qs))
	}
	if _, err := ops.Answer(e.ctx, e.l, id, qs[0].QID, "1"); err != nil {
		t.Fatal(err)
	}
	e.passes(3)
	if got := e.state_(id); got != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", got)
	}
	_, head, _ := e.l.Head(e.ctx, id)
	if b, ok, _ := e.l.Repo.ReadFile(e.ctx, head, "jobs/"+id+"/steps/1/result.json"); ok {
		t.Fatalf("the any the answer won must not keep the result.json of the earlier run's poll:\n%s", b)
	}
}

// badCwdFlow gives a poll branch a cwd that cannot be made and an interval shorter than the
// server's 10s tick, beside a question and a deadline.
const badCwdFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  const r = w.any([
    w.wait.poll(["true"], { every: "5s", until: () => false, cwd: String(w.params.f) + "/sub" }),
    w.wait.ask("go?", ["yes"]),
    w.wait.timer("1m"),
  ]);
  w.command(["sh", "-c", "printf '%s' \"$1\" > \"$2\"", "sh", String(r.index), String(w.params.log)]);
}`

func TestAnyPollThatCannotRunLeavesTheOtherBranchesWaiting(t *testing.T) {
	e := newEnv(t)
	id, _, log := e.anyJob(badCwdFlow, map[string]any{})
	base := time.Now()
	var off time.Duration
	e.srv.Now = func() time.Time { return base.Add(off) }
	asked := false
	for range 12 {
		off += 10 * time.Second
		e.srv.Pass(e.ctx)
		if len(e.openQuestions(id)) > 0 {
			asked = true
		}
	}
	if !asked {
		e.dump(id)
		t.Fatal("want the question asked while the poll cannot run")
	}
	if got := readLog(t, log); got != "2" {
		e.dump(id)
		t.Fatalf("want the timer to win, got %q", got)
	}
}

func TestAnyQuestionWithdrawnByAnAnswerIsNotedAtOnce(t *testing.T) {
	e := newEnv(t)
	id, _, _ := e.anyJob(twoAsksFlow, map[string]any{})
	e.passes(2)
	qs := e.openQuestions(id)
	if len(qs) != 2 {
		e.dump(id)
		t.Fatalf("want two open questions, got %d", len(qs))
	}
	if _, err := ops.Answer(e.ctx, e.l, id, qs[1].QID, "1"); err != nil {
		t.Fatal(err)
	}
	if err := ops.Stop(e.ctx, e.l, id, "test"); err != nil {
		t.Fatal(err)
	}
	e.passes(2)
	is, _, err := e.l.Current(e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(is.Body, "withdrawn"); n != 1 {
		t.Fatalf("want the withdrawal of %s noted once, got %d:\n%s", qs[0].QID, n, is.Body)
	}
}

func TestAnyQuestionWithdrawnByAnAnswerIsNotedOnceWhenTheStepFinishes(t *testing.T) {
	e := newEnv(t)
	id, _, _ := e.anyJob(twoAsksFlow, map[string]any{})
	e.passes(2)
	qs := e.openQuestions(id)
	if _, err := ops.Answer(e.ctx, e.l, id, qs[1].QID, "1"); err != nil {
		t.Fatal(err)
	}
	e.passes(3)
	v, _ := job.Load(e.ctx, e.l, id)
	if n := strings.Count(v.Issue.Body, "withdrawn"); n != 1 {
		t.Fatalf("want the withdrawal noted once, got %d:\n%s", n, v.Issue.Body)
	}
}

func TestAskBackOnAWithdrawnQuestionSaysSo(t *testing.T) {
	e := newEnv(t)
	id, marker, _ := e.anyJob(pollThenPollFlow, map[string]any{})
	e.passes(2)
	qs := e.openQuestions(id)
	if len(qs) != 1 {
		e.dump(id)
		t.Fatal("want one open question")
	}
	_ = os.WriteFile(marker, []byte(`{"state":"MERGED"}`), 0o600)
	e.later(2 * time.Minute)
	e.passes(3)
	err := ops.AskBack(e.ctx, e.l, id, qs[0].QID, "why?")
	if err == nil || !strings.Contains(err.Error(), "withdrawn") {
		t.Fatalf("want askback refused as withdrawn, got %v", err)
	}
}

// throwingUntilFlow has a poll whose until throws on one state.
const throwingUntilFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  const r = w.any([
    w.wait.ask("go?", ["yes"]),
    w.wait.poll(["cat", String(w.params.f)], { every: "1m", until: (o: { state: string }) => { if (o.state === "BOOM") throw new Error("boom"); return false; } }),
  ]);
  w.command(["sh", "-c", "printf '%s' \"$1\" > \"$2\"", "sh", r.index + ":" + r.value, String(w.params.log)]);
}`

// TestAnyAnswerWinsOverAnUntilThatThrows lets an answer land after the server loaded the job, in
// the pass in which the poll's until throws.
func TestAnyAnswerWinsOverAnUntilThatThrows(t *testing.T) {
	e := newEnv(t)
	id, marker, log := e.anyJob(throwingUntilFlow, map[string]any{})
	e.passes(2)
	stale, _ := job.Load(e.ctx, e.l, id)
	qs := stale.OpenQuestions()
	if len(qs) != 1 {
		e.dump(id)
		t.Fatalf("want one open question, got %d", len(qs))
	}
	if _, err := ops.Answer(e.ctx, e.l, id, qs[0].QID, "1"); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(marker, []byte(`{"state":"BOOM"}`), 0o600)
	e.later(2 * time.Minute)
	if _, err := e.srv.stepAny(e.ctx, stale, stale.InFlight()); err != nil {
		t.Fatal(err)
	}
	e.passes(3)
	if got := readLog(t, log); got != "0:yes" {
		e.dump(id)
		t.Fatalf("want the accepted answer to win, got %q", got)
	}
}
