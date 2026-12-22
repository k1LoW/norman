package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/k1LoW/norman/internal/ledger"
)

const advAdopt = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.worktree({ repo: "o/r", branch: "b" });
  w.agent({ prompt: "work", timeout: "1h" });
  w.ask("end?", ["yes", "no"]);
}`

// A worktree the agent makes during its step is adopted at the step's end, so the job's teardown
// removes it. When the mirror does not answer at that moment, the step waits and adopts it once
// the mirror is back.
func TestSharedAdoptsWorktreeAfterTheMirrorBlinks(t *testing.T) {
	run := func(t *testing.T, e *env, repo string, blink bool) {
		t.Helper()
		e.push(map[string]string{"workflows/adopt/main.ts": advAdopt})
		if e.l.Shared(e.ctx) {
			e.sync()
		}
		mirror := e.l.Mirror(e.ctx)
		extra := filepath.Join(repo, ".worktrees", "c")
		e.reply = func(dir, prompt string) any {
			if out, err := exec.Command("git", "-C", repo, "worktree", "add", "-q", "-b", "c", extra).CombinedOutput(); err != nil { //nolint:gosec
				t.Logf("worktree add: %v %s", err, out)
			}
			if blink {
				// The mirror stops answering while the agent ends its step.
				if err := e.l.SetMirror(e.ctx, filepath.Join(t.TempDir(), "unreachable.git")); err != nil {
					t.Error(err)
				}
			}
			return map[string]any{"status": "succeeded", "summary": "made a worktree"}
		}
		id := e.file("adopt", "")
		for range 8 {
			e.passes(1)
			if e.l.Shared(e.ctx) {
				e.settle()
			}
		}
		if blink {
			if err := e.l.SetMirror(e.ctx, mirror); err != nil {
				t.Fatal(err)
			}
			// The step waited in flight while the mirror did not answer, and ends now.
			for range 4 {
				e.passes(1)
				e.settle()
			}
		}
		is, _, err := e.l.Current(e.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("state: %s, recorded worktrees: %+v", is.State, is.Worktrees)
		owner, _, _ := e.l.ClaimOwner(e.ctx, ledger.WorktreeClaimRef("o/r", "c"))
		t.Logf("owner of the claim of the worktree the agent made: %q", owner)
		if is.State != ledger.StateWaiting {
			e.dump(id)
			t.Fatalf("setup: the job must be past its agent step, waiting on the question: %s", is.State)
		}
		// The job ends; its teardown removes what it recorded.
		e.advAnswer(id)
		for range 6 {
			if e.l.Shared(e.ctx) {
				e.sync()
			}
			e.passes(1)
			if e.l.Shared(e.ctx) {
				e.settle()
			}
		}
		_, statErr := os.Stat(extra)
		t.Logf("job is %s; the worktree the agent made still exists: %v", e.state_(id), statErr == nil)
		if len(is.Worktrees) != 2 || statErr == nil {
			t.Fatalf("the worktree the agent made must be adopted and removed with the job")
		}
	}
	t.Run("single machine", func(t *testing.T) {
		e := newEnv(t)
		run(t, e, advRepo(t), false)
	})
	t.Run("shared, mirror answers", func(t *testing.T) {
		a, _ := newSharedEnvs(t, nil)
		run(t, a, advRepo(t), false)
	})
	t.Run("shared, mirror does not answer for a moment", func(t *testing.T) {
		a, _ := newSharedEnvs(t, nil)
		run(t, a, advRepo(t), true)
		t.Logf("a log:\n%s", a.recentLog())
	})
}
