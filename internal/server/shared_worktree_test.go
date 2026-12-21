package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

const advHold = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.worktree({ repo: "o/r", branch: "b" });
  w.ask("done?", ["yes", "no"]);
}`

const advLate = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.ask("go?", ["yes", "no"]);
  w.worktree({ repo: "o/r", branch: "b", existing: true });
  w.ask("end?", ["yes", "no"]);
}`

// advRepo makes a git repo and a ghq that finds it as o/r.
func advRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", repo},
		{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init"},
		{"-C", repo, "remote", "add", "origin", repo},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ghq"), []byte("#!/bin/sh\n[ \"$1\" = list ] && echo "+shellQuote(repo)+"\nexit 0\n"), 0o755); err != nil { //nolint:gosec
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return repo
}

func (e *env) advAnswer(id string) {
	e.t.Helper()
	v, _ := job.Load(e.ctx, e.l, id)
	qs := v.OpenQuestions()
	if len(qs) != 1 {
		e.dump(id)
		e.t.Fatalf("questions of %s: %+v", ledger.ShortID(id), qs)
	}
	if _, err := ops.Answer(e.ctx, e.l, id, qs[0].QID, "yes"); err != nil {
		e.t.Fatal(err)
	}
}

func advWorktreeResult(t *testing.T, e *env, id string) string {
	t.Helper()
	evs, err := e.l.JobEvents(e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Type == ledger.EvStepFinished && strings.Contains(string(ev.Data), `"claimed"`) {
			return string(ev.Data)
		}
	}
	return "(no finished worktree step)"
}

// advTwoJobsOneWorktree runs y, which holds worktree o/r b and ends, and then lets z, already
// running on the same node, ask for the same worktree. step runs passes the way the node does.
func advTwoJobsOneWorktree(t *testing.T, e *env, step func()) (y, z string) {
	t.Helper()
	y = e.file("hold", "")
	z = e.file("late", "")
	for range 6 {
		step()
	}
	got := advWorktreeResult(t, e, y)
	if !strings.Contains(got, `"claimed":true`) {
		e.dump(y)
		t.Fatalf("setup: y must hold the worktree: %s", got)
	}
	t.Logf("y worktree step: %s", got)
	// y ends and gives the worktree back; z goes on to its worktree step.
	e.advAnswer(y)
	for range 3 {
		step()
	}
	if e.state_(y) != ledger.StateDone {
		e.dump(y)
		t.Fatalf("setup: y must be done, is %s", e.state_(y))
	}
	owner, _, _ := e.l.ClaimOwner(e.ctx, ledger.WorktreeClaimRef("o/r", "b"))
	t.Logf("y is done; local owner of the worktree claim: %q", owner)
	e.advAnswer(z)
	for range 3 {
		step()
	}
	return y, z
}

// A worktree released by a finished job is given to a later job of the same node, even before the
// sync deletes the old claim on the mirror.
func TestSharedWorktreeAfterAJobOfTheSameNode(t *testing.T) {
	t.Run("single machine", func(t *testing.T) {
		e := newEnv(t)
		advRepo(t)
		e.push(map[string]string{"workflows/hold/main.ts": advHold, "workflows/late/main.ts": advLate})
		_, z := advTwoJobsOneWorktree(t, e, func() { e.passes(1) })
		got := advWorktreeResult(t, e, z)
		t.Logf("single machine: z worktree step: %s", got)
		if !strings.Contains(got, `"claimed":true`) {
			t.Fatalf("z must get the worktree: %s", got)
		}
	})
	t.Run("shared", func(t *testing.T) {
		a, _ := newSharedEnvs(t, nil)
		advRepo(t)
		a.push(map[string]string{"workflows/hold/main.ts": advHold, "workflows/late/main.ts": advLate})
		a.sync()
		_, z := advTwoJobsOneWorktree(t, a, func() { a.passes(1); a.settle() })
		got := advWorktreeResult(t, a, z)
		t.Logf("shared: z worktree step: %s", got)
		t.Logf("worktree claim on the mirror: %q", mirrorClaim(t, a.mirrorPath(), ledger.WorktreeClaimRef("o/r", "b")))
		// The loop goes on; the step result does not change.
		for range 3 {
			a.sync()
			a.passes(1)
			a.settle()
		}
		got = advWorktreeResult(t, a, z)
		t.Logf("shared, after later syncs: z worktree step: %s", got)
		t.Logf("worktree claim on the mirror after later syncs: %q", mirrorClaim(t, a.mirrorPath(), ledger.WorktreeClaimRef("o/r", "b")))
		if !strings.Contains(got, `"claimed":true`) {
			t.Fatalf("z must get the worktree a finished job of the same node released: %s", got)
		}
	})
}
