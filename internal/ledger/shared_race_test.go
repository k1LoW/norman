package ledger

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// holdOnePush installs a pre-receive hook on the mirror that keeps the next push waiting until
// release is called, as a slow network would. Later pushes pass. held reports that the push waits.
func holdOnePush(t *testing.T, mirror string) (held func(), release func()) {
	t.Helper()
	hook := `#!/bin/sh
dir="` + mirror + `"
cat >/dev/null
if mv "$dir/hold" "$dir/holding" 2>/dev/null; then
  while [ -f "$dir/holding" ]; do sleep 0.05; done
fi
exit 0
`
	if err := os.MkdirAll(filepath.Join(mirror, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mirror, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil { //nolint:gosec // a test script
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mirror, "hold"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	held = func() {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(filepath.Join(mirror, "holding")); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("no push is waiting")
	}
	return held, func() { _ = os.Remove(filepath.Join(mirror, "holding")) }
}

// Two nodes push main at the same moment. The one that loses must fetch, merge and push again, as
// it does when the mirror moved before its push began.
func TestSyncMainLosesAPushRace(t *testing.T) {
	ctx := context.Background()
	a, b := newSharedPair(t)
	x, y := newIssue(t), newIssue(t)
	createIssue(t, a, x)
	createIssue(t, b, y)

	held, release := holdOnePush(t, a.Mirror(ctx))
	defer release()
	done := make(chan error, 1)
	go func() {
		_, err := a.SyncMain(ctx)
		done <- err
	}()
	held()
	if _, err := b.SyncMain(ctx); err != nil {
		t.Fatalf("b syncs while a's push waits: %v", err)
	}
	release()
	err := <-done
	if err != nil {
		t.Logf("rejected(err) = %v", rejected(err))
		t.Fatalf("a lost a push race and gave up instead of merging: %v", err)
	}
	head := mustResolveRef(ctx, a, MainRef)
	for _, is := range []*Issue{x, y} {
		if _, err := a.IssueAt(ctx, head, is.ID); err != nil {
			t.Fatal(err)
		}
	}
}

// Two nodes claim the same job at the same moment. The one that loses must be told so, not that
// the mirror failed.
func TestClaimSharedLosesAPushRace(t *testing.T) {
	ctx := context.Background()
	a, b := newSharedPair(t)
	id := newIssue(t).ID

	held, release := holdOnePush(t, a.Mirror(ctx))
	defer release()
	type res struct {
		ok  bool
		err error
	}
	done := make(chan res, 1)
	go func() {
		ok, err := a.ClaimShared(ctx, []string{JobClaimRef(id)}, id)
		done <- res{ok, err}
	}()
	held()
	if ok, err := b.ClaimShared(ctx, []string{JobClaimRef(id)}, id); err != nil || !ok {
		t.Fatalf("b claims while a's push waits: %v %v", ok, err)
	}
	release()
	r := <-done
	if r.ok {
		t.Fatal("a must not win")
	}
	if r.err != nil {
		t.Fatalf("a lost the claim to b, and ClaimShared reports a mirror failure instead of (false, nil): %v", r.err)
	}
}
