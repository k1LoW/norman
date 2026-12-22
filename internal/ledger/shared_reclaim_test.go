package ledger

import (
	"context"
	"testing"
)

// A job takes a worktree claim another job of the same node released, before the sync deletes the
// old claim on the mirror, as on one machine.
func TestSameNodeReclaimAfterRelease(t *testing.T) {
	ctx := context.Background()
	ref := WorktreeClaimRef("o/r", "b")

	t.Run("single machine", func(t *testing.T) {
		l := newLedger(t)
		y, z := newIssue(t).ID, newIssue(t).ID
		if ok, err := l.Claim(ctx, ref, y); err != nil || !ok {
			t.Fatalf("y: %v %v", ok, err)
		}
		if err := l.ReleaseOwned(ctx, ref, y); err != nil {
			t.Fatal(err)
		}
		ok, err := l.Claim(ctx, ref, z)
		t.Logf("single machine: z claims the worktree y released: ok=%v err=%v", ok, err)
		if !ok {
			t.Fatal("z must get the claim")
		}
	})
	t.Run("shared", func(t *testing.T) {
		a, _ := newSharedPair(t)
		y, z := newIssue(t).ID, newIssue(t).ID
		if ok, err := a.Claim(ctx, ref, y); err != nil || !ok {
			t.Fatalf("y: %v %v", ok, err)
		}
		if err := a.ReleaseOwned(ctx, ref, y); err != nil {
			t.Fatal(err)
		}
		ok, err := a.Claim(ctx, ref, z)
		t.Logf("shared, same node, before the sweep: z claims the worktree y released: ok=%v err=%v", ok, err)
		if !ok {
			t.Fatal("z, a job of the same node, must get the claim y released")
		}
	})
}
