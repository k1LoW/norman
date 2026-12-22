package server

import (
	"strings"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
	"github.com/k1LoW/norman/internal/workflow"
)

func TestStepWithAnUnparseableDurationFailsAtOnce(t *testing.T) {
	tests := []struct {
		name string
		call string
		want string
	}{
		{"poll timeout", `w.poll(["true"], { every: "1m", timeout: "1hd", until: () => false })`, `invalid timeout "1hd"`},
		{"poll every", `w.poll(["true"], { every: "1x", timeout: "1h", until: () => false })`, `invalid every "1x"`},
		{"poll empty timeout", `w.poll(["true"], { every: "1m", timeout: "", until: () => false })`, `invalid timeout ""`},
		{"poll empty every", `w.poll(["true"], { every: "", timeout: "1h", until: () => false })`, `invalid every ""`},
		{"command timeout", `w.command(["true"], { timeout: "30md" })`, `invalid timeout "30md"`},
		{"agent timeout", `w.agent({ prompt: "work", timeout: "1h30d" })`, `invalid timeout "1h30d"`},
		{"agent timeout in a shared session", `const s = w.session(); w.agent({ prompt: "one", session: s }); w.agent({ prompt: "two", session: s, timeout: "1hd" })`, `invalid timeout "1hd"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.reply = func(string, string) any { return map[string]any{"status": "succeeded", "summary": "done"} }
			e.push(map[string]string{"workflows/t/main.ts": "import type { Workflow } from \"norman\";\nexport default function (w: Workflow) { " + tt.call + "; }"})
			is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "t", Params: map[string]any{}, Body: "x"})
			if err != nil {
				t.Fatal(err)
			}
			e.passes(6)
			if got := e.state_(is.ID); got != ledger.StateFailed {
				e.dump(is.ID)
				t.Fatalf("want failed, got %s", got)
			}
			v, _ := job.Load(e.ctx, e.l, is.ID)
			if f := v.Steps[len(v.Steps)-1].Finished; f == nil || !strings.Contains(f.Reason, tt.want) {
				e.dump(is.ID)
				t.Fatalf("want the step failed with %s", tt.want)
			}
		})
	}
}

// TestPollStartedBeforeTheCheck records a poll's step.started as a server would have, with checks
// that have all failed so far, and then runs passes. A server from before the duration check
// recorded no checked mark, and a server stopped right after step.started recorded one.
func TestPollStartedBeforeTheCheck(t *testing.T) {
	tests := []struct {
		name    string
		checked bool
		want    string
	}{
		{"by an older server keeps running", false, ledger.StateRunning},
		{"by a server stopped before failing it fails", true, ledger.StateFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.push(map[string]string{"workflows/t/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.poll(["false"], { every: "1m", timeout: "1hd", until: () => false });
}`})
			is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "t", Params: map[string]any{}, Body: "x"})
			if err != nil {
				t.Fatal(err)
			}
			cur, _, _ := e.l.Current(e.ctx, is.ID)
			if err := e.srv.startJob(e.ctx, cur); err != nil {
				t.Fatal(err)
			}
			v, _ := job.Load(e.ctx, e.l, is.ID)
			b, err := e.srv.Loader.Load(e.ctx, v.Issue.WorkflowRev, v.Issue.Workflow)
			if err != nil {
				t.Fatal(err)
			}
			env, err := e.srv.env(e.ctx, v)
			if err != nil {
				t.Fatal(err)
			}
			n := workflow.Replay(e.ctx, e.srv.Engine, b, env, v.StartedAt, v.Records(), nil).Next
			d := job.StartedData{Seq: n.Seq, Kind: n.Kind, ArgsHash: n.ArgsHash, Site: n.Site, Attempt: "a", Args: n.Args, Checked: tt.checked}
			if _, err := ops.Emit(e.ctx, e.l, v.Ref, ledger.CommitOptions{}, ledger.EvStepStarted, is.ID, is.Subject, d, nil); err != nil {
				t.Fatal(err)
			}
			e.later(10 * time.Minute)
			e.passes(3)
			if got := e.state_(is.ID); got != tt.want {
				e.dump(is.ID)
				t.Fatalf("want %s, got %s", tt.want, got)
			}
		})
	}
}

// TestSessionModelIsFixedByTheStepThatLaunchedClaude fails the first step of a session before
// claude runs, and gives the next step of the session another model.
func TestSessionModelIsFixedByTheStepThatLaunchedClaude(t *testing.T) {
	e := newEnv(t)
	e.reply = func(string, string) any { return map[string]any{"status": "succeeded", "summary": "done"} }
	e.push(map[string]string{"workflows/t/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  const s = w.session();
  w.agent({ prompt: "one", session: s, model: "opus", timeout: "1hd", allowFailure: true });
  w.agent({ prompt: "two", session: s, model: "sonnet" });
  w.agent({ prompt: "three", session: s, model: "opus" });
}`})
	is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "t", Params: map[string]any{}, Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	e.passes(8)
	v, _ := job.Load(e.ctx, e.l, is.ID)
	var reasons []string
	for _, st := range v.Steps {
		if st.Kind == job.KindAgent && st.Finished != nil {
			reasons = append(reasons, st.Finished.Reason)
		}
	}
	if len(reasons) != 3 || !strings.Contains(reasons[0], `invalid timeout "1hd"`) || reasons[1] != "" || reasons[2] != "a shared session cannot change model" {
		e.dump(is.ID)
		t.Fatalf("want the second step to fix the model, got %q", reasons)
	}
}
