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

// tellFlow waits on a poll that wakes on messages and writes each message it receives to a log,
// then goes back to waiting.
const tellFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  if (w.params.ask) w.ask("go?", ["yes"]);
  for (;;) {
    const r = w.poll(["cat", String(w.params.f)], { every: "1m", timeout: "1h", state: "external", wakeOnMessage: true, until: (o: { state: string }) => o.state === "MERGED" });
    if (!r.messages) break;
    for (const m of r.messages) {
      w.command(["sh", "-c", "printf '%s\\n' \"$1\" >> \"$2\"", "sh", m.text, String(w.params.log)]);
    }
  }
}`

func (e *env) tellJob(params map[string]any) (id, marker, log string) {
	e.t.Helper()
	dir := e.t.TempDir()
	marker, log = filepath.Join(dir, "state"), filepath.Join(dir, "log")
	_ = os.WriteFile(marker, []byte(`{"state":"OPEN"}`), 0o600)
	e.push(map[string]string{"workflows/t/main.ts": tellFlow})
	params["f"], params["log"] = marker, log
	is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "t", Params: params, Body: "x"})
	if err != nil {
		e.t.Fatal(err)
	}
	return is.ID, marker, log
}

// later moves the server's clock past the next poll check.
func (e *env) later(d time.Duration) {
	now := time.Now()
	e.srv.Now = func() time.Time { return now.Add(d) }
}

func readLog(t *testing.T, p string) string {
	t.Helper()
	b, _ := os.ReadFile(p)
	return string(b)
}

func TestTellWakesAPollAndTheJobGoesBackToWaiting(t *testing.T) {
	e := newEnv(t)
	id, marker, log := e.tellJob(map[string]any{})
	e.passes(2)
	if got := e.state_(id); got != ledger.StateExternal {
		e.dump(id)
		t.Fatalf("want external, got %s", got)
	}
	if _, err := ops.Tell(e.ctx, e.l, id, "rename that flag"); err != nil {
		t.Fatal(err)
	}
	// The poll is not due for another minute, and the message still wakes it.
	e.passes(3)
	if got := readLog(t, log); got != "rename that flag\n" {
		e.dump(id)
		t.Fatalf("the workflow must receive the message once: %q", got)
	}
	if got := e.state_(id); got != ledger.StateExternal {
		e.dump(id)
		t.Fatalf("want external again after handling the message, got %s", got)
	}
	v, err := job.Load(e.ctx, e.l, id)
	if err != nil {
		t.Fatal(err)
	}
	if p := v.PendingMessages(); len(p) != 0 {
		t.Fatalf("a received message must not be pending: %+v", p)
	}
	_ = os.WriteFile(marker, []byte(`{"state":"MERGED"}`), 0o600)
	e.later(2 * time.Minute)
	e.passes(3)
	if got := e.state_(id); got != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", got)
	}
	if got := readLog(t, log); got != "rename that flag\n" {
		t.Fatalf("a message must be received once: %q", got)
	}
}

func TestMessageToldBeforeThePollWakesIt(t *testing.T) {
	e := newEnv(t)
	id, _, log := e.tellJob(map[string]any{"ask": true})
	e.passes(2)
	if got := e.state_(id); got != ledger.StateWaiting {
		e.dump(id)
		t.Fatalf("want waiting, got %s", got)
	}
	if _, err := ops.Tell(e.ctx, e.l, id, "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := ops.Tell(e.ctx, e.l, id, "second"); err != nil {
		t.Fatal(err)
	}
	v, _ := job.Load(e.ctx, e.l, id)
	if _, err := ops.Answer(e.ctx, e.l, id, v.OpenQuestions()[0].QID, "yes"); err != nil {
		t.Fatal(err)
	}
	e.passes(4)
	if got := readLog(t, log); got != "first\nsecond\n" {
		e.dump(id)
		t.Fatalf("messages told before the poll must reach it in order: %q", got)
	}
}

func TestPollWithoutWakeOnMessageKeepsWaiting(t *testing.T) {
	e := newEnv(t)
	marker := filepath.Join(t.TempDir(), "state")
	_ = os.WriteFile(marker, []byte(`{"state":"OPEN"}`), 0o600)
	e.push(map[string]string{"workflows/p/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.poll(["cat", String(w.params.f)], { every: "1m", timeout: "1h", state: "external", until: (o: { state: string }) => o.state === "MERGED" });
  const ms = w.messages();
  w.command(["test", String(ms.length), "=", "1"]);
}`})
	is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "p", Params: map[string]any{"f": marker}, Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	e.passes(2)
	if _, err := ops.Tell(e.ctx, e.l, is.ID, "later"); err != nil {
		t.Fatal(err)
	}
	e.passes(3)
	if got := e.state_(is.ID); got != ledger.StateExternal {
		e.dump(is.ID)
		t.Fatalf("a poll without wakeOnMessage must keep waiting, got %s", got)
	}
	_ = os.WriteFile(marker, []byte(`{"state":"MERGED"}`), 0o600)
	e.later(2 * time.Minute)
	e.passes(3)
	if got := e.state_(is.ID); got != ledger.StateDone {
		e.dump(is.ID)
		t.Fatalf("w.messages() must return the message told during the poll, got %s", got)
	}
}

func TestRetryKeepsWhatAKeptStepReceived(t *testing.T) {
	e := newEnv(t)
	flag := filepath.Join(t.TempDir(), "flag")
	e.push(map[string]string{"workflows/m/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.ask("go?", ["yes"]);
  const ms = w.messages();
  w.command(["sh", "-c", "test -e \"$1\" && test \"$2\" = hello", "sh", String(w.params.flag), ms.map((m) => m.text).join(",")]);
}`})
	is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "m", Params: map[string]any{"flag": flag}, Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	e.passes(2)
	if _, err := ops.Tell(e.ctx, e.l, is.ID, "hello"); err != nil {
		t.Fatal(err)
	}
	v, _ := job.Load(e.ctx, e.l, is.ID)
	if _, err := ops.Answer(e.ctx, e.l, is.ID, v.OpenQuestions()[0].QID, "yes"); err != nil {
		t.Fatal(err)
	}
	e.passes(4)
	if got := e.state_(is.ID); got != ledger.StateFailed {
		e.dump(is.ID)
		t.Fatalf("want failed without the flag, got %s", got)
	}
	_ = os.WriteFile(flag, nil, 0o600)
	if err := ops.Retry(e.ctx, e.l, is.ID); err != nil {
		t.Fatal(err)
	}
	e.passes(4)
	if got := e.state_(is.ID); got != ledger.StateDone {
		e.dump(is.ID)
		t.Fatalf("the message received by a kept step must be returned again on replay, got %s", got)
	}
}

func TestTellRefusesAJobThatIsNotRunning(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/q/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.command(["true"]);
}`})
	is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "q", Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ops.Tell(e.ctx, e.l, is.ID, "too early"); err == nil || !strings.Contains(err.Error(), "no running job") {
		t.Fatalf("a queued job must be refused: %v", err)
	}
	e.passes(3)
	if got := e.state_(is.ID); got != ledger.StateDone {
		e.dump(is.ID)
		t.Fatalf("want done, got %s", got)
	}
	if _, err := ops.Tell(e.ctx, e.l, is.ID, "too late"); err == nil {
		t.Fatal("a done job must be refused")
	}
}

func TestWokenPollReturnsTheOutputsOfACheck(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	marker, log := filepath.Join(dir, "state"), filepath.Join(dir, "log")
	_ = os.WriteFile(marker, []byte(`{"state":"OPEN"}`), 0o600)
	e.push(map[string]string{"workflows/p/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.ask("go?", ["yes"]);
  const r = w.poll(["cat", String(w.params.f)], { every: "1m", timeout: "1h", state: "external", wakeOnMessage: true, until: (o: { state: string }) => o.state === "MERGED" });
  w.command(["sh", "-c", "printf '%s' \"$1\" > \"$2\"", "sh", JSON.stringify({ outputs: r.outputs, n: (r.messages || []).length }), String(w.params.log)]);
}`})
	is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "p", Params: map[string]any{"f": marker, "log": log}, Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	e.passes(2)
	if _, err := ops.Tell(e.ctx, e.l, is.ID, "m1"); err != nil {
		t.Fatal(err)
	}
	v, _ := job.Load(e.ctx, e.l, is.ID)
	if _, err := ops.Answer(e.ctx, e.l, is.ID, v.OpenQuestions()[0].QID, "yes"); err != nil {
		t.Fatal(err)
	}
	e.passes(5)
	if got := readLog(t, log); got != `{"outputs":{"state":"OPEN"},"n":1}` {
		e.dump(is.ID)
		t.Fatalf("a poll woken before its first check must wait for that check: %q", got)
	}
}

func TestTellDoesNotNotifyTheHumanAgain(t *testing.T) {
	e := newEnv(t)
	id, _, log := e.tellJob(map[string]any{})
	e.passes(2)
	notices := len(e.fake.Notices)
	if _, err := ops.Tell(e.ctx, e.l, id, "rename that flag"); err != nil {
		t.Fatal(err)
	}
	e.passes(3)
	if got := readLog(t, log); got != "rename that flag\n" {
		t.Fatalf("not received: %q", got)
	}
	if got := e.fake.Notices[notices:]; len(got) != 0 {
		t.Fatalf("a message needs no human, got notices %q", got)
	}
}
