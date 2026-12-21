package server

import (
	"os"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// norman clean of a job that ran on another node is refused there and names that node, so the
// worktree, its claim and the record of both stay on the node that holds them.
func TestSharedCleanKeepsWorktreesOfAnotherNode(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	repo := advRepo(t)
	a.push(map[string]string{"workflows/hold/main.ts": advHold, "workflows/late/main.ts": advLate})
	a.sync()
	x := a.file("hold", "")
	for range 6 {
		a.passes(1)
		a.settle()
	}
	if err := ops.Stop(a.ctx, a.l, x, "look at it later"); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		a.passes(1)
		a.settle()
		a.sync()
	}
	is, _, _ := a.l.Current(a.ctx, x)
	if is.State != ledger.StateCanceled || len(is.Worktrees) != 1 || a.hasJob(x) {
		a.dump(x)
		t.Fatalf("setup: x must be canceled on a and keep its worktree: %s %+v", is.State, is.Worktrees)
	}
	wt := is.Worktrees[0]
	claim := ledger.WorktreeClaimRef(wt.Repo, wt.Branch)
	t.Logf("x is %s on a (node %q), worktree %s", is.State, is.Node, wt.Path)
	t.Logf("job claim on the mirror:      %q", mirrorClaim(t, a.mirrorPath(), ledger.JobClaimRef(x)))
	t.Logf("worktree claim on the mirror: %q", mirrorClaim(t, a.mirrorPath(), claim))

	// b is another machine, whose disk has neither a's repository nor the worktree.
	b.sync()
	if err := os.Rename(repo, repo+".on-a"); err != nil {
		t.Fatal(err)
	}
	advGhq(t, "")
	err := b.srv.Clean(b.ctx, x, time.Time{})
	if rerr := os.Rename(repo+".on-a", repo); rerr != nil {
		t.Fatal(rerr)
	}
	advGhq(t, repo)
	t.Logf("norman clean x on b: err=%v", err)
	b.sync()
	a.sync()
	a.passes(1)
	a.settle()
	a.sync()

	is, _, _ = a.l.Current(a.ctx, x)
	_, statErr := os.Stat(wt.Path)
	owner, _, _ := a.l.ClaimOwner(a.ctx, claim)
	t.Logf("on a after syncing: recorded worktrees: %+v", is.Worktrees)
	t.Logf("on a: the worktree directory still exists: %v", statErr == nil)
	t.Logf("on a: local owner of the worktree claim: %q", owner)
	t.Logf("worktree claim on the mirror: %q", mirrorClaim(t, a.mirrorPath(), claim))
	cerr := a.srv.Clean(a.ctx, x, time.Time{})
	t.Logf("norman clean x on a: err=%v", cerr)

	// Another job on a wants the same worktree.
	z := a.file("late", "")
	for range 4 {
		a.passes(1)
		a.settle()
	}
	a.advAnswer(z)
	for range 3 {
		a.passes(1)
		a.settle()
	}
	t.Logf("a later job on a asking for the same worktree: %s", advWorktreeResult(t, a, z))

	// a's server restarts, and recover releases a claim that no record stands for.
	a.srv.recover(a.ctx)
	a.sync()
	_, statErr2 := os.Stat(wt.Path)
	owner2, _, _ := a.l.ClaimOwner(a.ctx, claim)
	t.Logf("after a restart of a's server: local owner of the worktree claim: %q, on the mirror: %q, the worktree directory still exists: %v", owner2, mirrorClaim(t, a.mirrorPath(), claim), statErr2 == nil)

	if err == nil && (statErr == nil || owner != "") {
		t.Fatalf("clean on b succeeded and recorded the worktree as gone, but a still has it (dir: %v, claim owner: %q)", statErr == nil, owner)
	}
}
