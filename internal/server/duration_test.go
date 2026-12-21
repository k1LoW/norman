package server

import (
	"strings"
	"testing"

	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

func TestStepWithAnUnparseableDurationFailsAtOnce(t *testing.T) {
	tests := []struct {
		name string
		call string
		want string
	}{
		{"poll timeout", `w.poll(["true"], { every: "1m", timeout: "1hd", until: () => false })`, `invalid timeout "1hd"`},
		{"poll every", `w.poll(["true"], { every: "1x", timeout: "1h", until: () => false })`, `invalid every "1x"`},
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
