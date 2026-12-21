package server

import (
	"os"
	"testing"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// A retried issue runs again on the node that ran it, where its worktree and job directory are,
// even when its affinity lets any node run it.
func TestSharedRetryStaysWithItsWorktree(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	repo := advRepo(t)
	a.push(map[string]string{"workflows/hold/main.ts": advHold})
	a.sync()
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "hold", Body: "x", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	for range 6 {
		a.passes(1)
		a.settle()
	}
	if err := ops.Stop(a.ctx, a.l, x.ID, "later"); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		a.passes(1)
		a.settle()
		a.sync()
	}
	is, _, _ := a.l.Current(a.ctx, x.ID)
	if is.State != ledger.StateCanceled || len(is.Worktrees) != 1 {
		a.dump(x.ID)
		t.Fatalf("setup: x must be canceled on a and keep its worktree: %s %+v", is.State, is.Worktrees)
	}
	wt := is.Worktrees[0]
	claim := ledger.WorktreeClaimRef(wt.Repo, wt.Branch)
	t.Logf("x canceled on a; worktree %s; worktree claim on the mirror: %q", wt.Path, mirrorClaim(t, a.mirrorPath(), claim))

	if err := ops.Retry(a.ctx, a.l, x.ID); err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()

	// b is another machine, whose disk has neither a's repository nor the worktree.
	if err := os.Rename(repo, repo+".on-a"); err != nil {
		t.Fatal(err)
	}
	advGhq(t, "")
	for range 4 {
		b.passes(1)
		b.settle()
		b.sync()
	}
	started := b.hasJob(x.ID)
	t.Logf("after the retry b runs x: %v (%s)", started, b.state_(x.ID))
	if started {
		bis, _, _ := b.l.Current(b.ctx, x.ID)
		_, statErr := os.Stat(bis.Worktrees[0].Path)
		t.Logf("b's record of x lists worktree %s; it exists on b's disk: %v", bis.Worktrees[0].Path, statErr == nil)
		t.Logf("worktree steps recorded on b's job branch: %s", advWorktreeResult(t, b, x.ID))
		b.advAnswer(x.ID)
		for range 4 {
			b.passes(1)
			b.settle()
			b.sync()
		}
		t.Logf("x on b: %s", b.state_(x.ID))
	}
	if err := os.Rename(repo+".on-a", repo); err != nil {
		t.Fatal(err)
	}
	advGhq(t, repo)
	a.sync()
	a.passes(1)
	a.settle()
	a.sync()

	ais, _, _ := a.l.Current(a.ctx, x.ID)
	_, statErr := os.Stat(wt.Path)
	owner, _, _ := a.l.ClaimOwner(a.ctx, claim)
	t.Logf("on a: x is %s, recorded worktrees %+v, the worktree directory still exists: %v, local owner of its claim: %q", ais.State, ais.Worktrees, statErr == nil, owner)
	t.Logf("worktree claim on the mirror: %q", mirrorClaim(t, a.mirrorPath(), claim))
	// a's server restarts, and recover releases a claim that no record stands for.
	a.srv.recover(a.ctx)
	a.sync()
	_, statErr2 := os.Stat(wt.Path)
	owner2, _, _ := a.l.ClaimOwner(a.ctx, claim)
	t.Logf("after a restart of a's server: local owner of the worktree claim: %q, on the mirror: %q, the worktree directory still exists: %v", owner2, mirrorClaim(t, a.mirrorPath(), claim), statErr2 == nil)
	if started {
		t.Fatalf("x went on on b, whose disk does not have the worktree x works in")
	}
}
