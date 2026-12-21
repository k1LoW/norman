package server

import (
	"strings"
	"testing"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// With node.name in the config before the mirror is set under a server that runs a job, the job's
// subject and worktree claims reach the mirror too, so another node does not take its worktree.
func TestSharedNodeNameBeforeMirrorPublishesClaims(t *testing.T) {
	for _, tt := range []struct {
		name      string
		nodeFirst bool
	}{
		{"control: claims taken without a node name, as the existing tests do", false},
		{"node.name set before the mirror", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var x, repo string
			a, b := newSharedEnvs(t, func(a *env) {
				if tt.nodeFirst {
					a.l.Node = "a" // node.name is in the config; no mirror yet, so the ledger is not shared
				}
				repo = advRepo(t)
				a.push(map[string]string{"workflows/hold/main.ts": advHold})
				x = a.file("hold", "o/r#1")
				a.passes(2)
				if got := advWorktreeResult(t, a, x); !strings.Contains(got, `"claimed":true`) {
					a.dump(x)
					t.Fatalf("setup: x must hold the worktree before the ledger is shared: %s", got)
				}
			})
			advGhq(t, repo) // b's newEnv put its own empty ghq first
			mirror := a.mirrorPath()
			subject, _ := ledger.SubjectClaimRef("hold", "o/r#1")
			worktree := ledger.WorktreeClaimRef("o/r", "b")
			t.Logf("local subject claim on a:  %q", mirrorClaim(t, a.l.Path, subject))
			t.Logf("local worktree claim on a: %q", mirrorClaim(t, a.l.Path, worktree))

			// norman mirror set happened; the loop goes on, and a restart happens too.
			if err := a.srv.claimRunningJobs(a.ctx); err != nil {
				t.Fatal(err)
			}
			for range 5 {
				a.sync()
				a.passes(1)
				a.settle()
			}
			if !a.hasJob(x) {
				t.Fatal("setup: x must still run on a")
			}
			t.Logf("job claim on the mirror:      %q", mirrorClaim(t, mirror, ledger.JobClaimRef(x)))
			t.Logf("subject claim on the mirror:  %q", mirrorClaim(t, mirror, subject))
			t.Logf("worktree claim on the mirror: %q", mirrorClaim(t, mirror, worktree))

			// b runs another issue that wants the same worktree.
			b.sync()
			w, err := ops.New(b.ctx, b.l, ops.NewOptions{Workflow: "hold", Body: "w"})
			if err != nil {
				t.Fatal(err)
			}
			for range 5 {
				b.sync()
				b.passes(1)
				b.settle()
			}
			got := advWorktreeResult(t, b, w.ID)
			t.Logf("x still runs on a: %v (%s)", a.hasJob(x), a.state_(x))
			t.Logf("b's job worktree step: %s", got)
			t.Logf("worktree claim on the mirror now: %q", mirrorClaim(t, mirror, worktree))
			if mirrorClaim(t, mirror, subject) == "" {
				t.Errorf("the subject claim of a job running on a must be on the mirror")
			}
			if strings.Contains(got, `"claimed":true`) {
				t.Fatalf("b took the worktree that a job running on a holds")
			}
		})
	}
}
