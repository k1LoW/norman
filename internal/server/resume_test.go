package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k1LoW/norman/internal/herdr"
	"github.com/k1LoW/norman/internal/job"
)

func (e *env) view(id string) *job.View {
	e.t.Helper()
	v, err := job.Load(e.ctx, e.l, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return v
}

// claudeRun is one start of claude. Its pane can still be looked at once it is closed.
type claudeRun struct {
	flag, session string
	pane          *herdr.FakePane
}

func (e *env) claudeRuns() *[]claudeRun {
	var out []claudeRun
	e.fake.OnStart = func(p *herdr.FakePane, args []string) {
		out = append(out, claudeRun{flag: args[0], session: sessionArg(args), pane: p})
	}
	return &out
}

func flags(runs []claudeRun) string {
	var out []string
	for _, r := range runs {
		out = append(out, r.flag)
	}
	return strings.Join(out, " ")
}

func wantOnlyPrompt(t *testing.T, r claudeRun, prefix string) {
	t.Helper()
	if len(r.pane.Prompts) != 1 || !strings.HasPrefix(r.pane.Prompts[0], prefix) {
		t.Fatalf("want one prompt starting with %q, got %q", prefix, r.pane.Prompts)
	}
}

func succeed(string, string) any { return map[string]any{"status": "succeeded", "summary": "ok"} }

// resumeFlow has a second step on the session of the first, between questions that let a test act
// before each.
const resumeFlow = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  const s = w.session();
  w.agent({ label: "plan", prompt: "plan it", session: s });
  w.ask("go on?", ["yes"]);
  w.agent({ label: "fix", prompt: "fix it", session: s });
  w.ask("done?", ["yes"]);
}`

// resumeJob runs a resumeFlow job until its second step is about to start with the claude of the
// first one gone.
func (e *env) resumeJob() (string, *[]claudeRun) {
	e.t.Helper()
	runs := e.claudeRuns()
	e.push(map[string]string{"workflows/sh/main.ts": resumeFlow})
	e.reply = succeed
	id := e.file("sh", "")
	e.passes(2)
	e.fake.ExitAgent((*runs)[0].pane.ID)
	e.advAnswer(id)
	return id, runs
}

func TestStepResumedOnASharedSessionGetsItsOwnPrompt(t *testing.T) {
	e := newEnv(t)
	id, runs := e.resumeJob()
	e.passes(2)
	if got := flags(*runs); got != "--session-id --resume" {
		e.dump(id)
		t.Fatalf("starts: %s", got)
	}
	wantOnlyPrompt(t, (*runs)[1], "fix it\n")
}

func TestStepThatHadItsPromptIsToldToResume(t *testing.T) {
	t.Run("recorded", func(t *testing.T) {
		e := newEnv(t)
		id, runs := e.resumeJob()
		e.reply = func(string, string) any { return nil }
		e.passes(1)
		for i := 1; i <= 2; i++ {
			e.fake.ExitAgent((*runs)[i].pane.ID)
			e.passes(1)
			if got := flags(*runs); got != "--session-id --resume"+strings.Repeat(" --resume", i) {
				e.dump(id)
				t.Fatalf("starts: %s", got)
			}
			wantOnlyPrompt(t, (*runs)[i+1], "Resume the interrupted work")
		}
	})
	t.Run("sent before a crash kept it off the record", func(t *testing.T) {
		e := newEnv(t)
		id, runs := e.resumeJob()
		for len(*runs) < 2 {
			e.srv.Pass(e.ctx)
		}
		writeTranscript(t, (*runs)[1].session, e.view(id).InFlight().Attempt)
		e.fake.ExitAgent((*runs)[1].pane.ID)
		e.passes(1)
		if len(*runs) != 3 {
			e.dump(id)
			t.Fatalf("starts: %s", flags(*runs))
		}
		wantOnlyPrompt(t, (*runs)[2], "Resume the interrupted work")
	})
}

func writeTranscript(t *testing.T, session, text string) {
	t.Helper()
	dir := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "x")
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // CLAUDE_CONFIG_DIR is a t.TempDir set by the test
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, session+".jsonl"), []byte(text+"\n"), 0o600); err != nil { //nolint:gosec // a test transcript under t.TempDir
		t.Fatal(err)
	}
}

func TestStepStartsAfreshOnlyWhenItsTranscriptIsLost(t *testing.T) {
	for _, tt := range []struct {
		name       string
		transcript bool
		want       string
	}{
		{"lost", false, "--session-id --resume --session-id"},
		{"kept", true, "--session-id --resume --resume"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			id, runs := e.resumeJob()
			if tt.transcript {
				writeTranscript(t, (*runs)[0].session, "plan it")
			}
			start := e.fake.OnStart
			e.fake.OnStart = func(p *herdr.FakePane, args []string) {
				start(p, args)
				if len(*runs) == 2 { // claude finds nothing to resume and exits
					p.Kind, p.Name, p.Status = "", "", herdr.StatusUnknown
				}
			}
			e.passes(2)
			if got := flags(*runs); got != tt.want {
				e.dump(id)
				t.Fatalf("starts: got %s, want %s", got, tt.want)
			}
			if (*runs)[2].session != (*runs)[0].session {
				t.Fatalf("the session must stay the same: %+v", *runs)
			}
			wantOnlyPrompt(t, (*runs)[2], "fix it\n")
		})
	}
}
