package ledger

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A claim push the mirror declines for a reason other than another claim is an error, even while
// this node's own older claim of the same job is still on the mirror.
func TestDeclinedClaimPushIsAnError(t *testing.T) {
	ctx := context.Background()
	a, _ := newSharedPair(t)
	id := newIssue(t).ID
	ref := JobClaimRef(id)
	if ok, err := a.ClaimShared(ctx, []string{ref}, id); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	old := mustResolveRef(ctx, a, ref)
	if err := a.Release(ctx, ref); err != nil {
		t.Fatal(err)
	}
	// The second claim is made later, so its commit differs from the first.
	base := a.Now()
	a.Now = func() time.Time { return base.Add(time.Minute) }

	mirror := a.Mirror(ctx)
	hook := filepath.Join(mirror, "hooks", "pre-receive")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho 'the mirror takes no pushes right now' >&2\nexit 1\n"), 0o755); err != nil { //nolint:gosec
		t.Fatal(err)
	}
	ok, err := a.ClaimShared(ctx, []string{ref}, id)
	t.Logf("ClaimShared while the mirror declines every push: ok=%v err=%v", ok, err)
	t.Logf("claim on the mirror is still this node's first one: %v", mirrorRef(t, a, ref) != "" && mustResolveRef(ctx, a, MirrorClaimRef(ref)) == old)

	// The same declined push for a claim nobody has on the mirror, for comparison.
	other := newIssue(t).ID
	ok2, err2 := a.ClaimShared(ctx, []string{JobClaimRef(other)}, other)
	t.Logf("control, a claim that is not on the mirror: ok=%v err=%.120v", ok2, err2)

	if err == nil {
		t.Fatalf("a push the mirror declined must be an error, as in the control; ClaimShared reported the claim as held by someone else (ok=%v, err=nil)", ok)
	}
}
