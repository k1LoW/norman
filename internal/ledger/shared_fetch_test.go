package ledger

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

// Fetches of one ledger at the same moment, such as the sync's and a claim's right after another
// node pushed, all succeed.
func TestConcurrentFetchMirror(t *testing.T) {
	ctx := context.Background()
	a, b := newSharedPair(t)
	var failed []error
	rounds := 30
	for i := range rounds {
		// Another node pushes main and takes a claim, as it does when it files and starts a job.
		if _, err := b.Commit(ctx, MainRef, CommitOptions{}, func(tx *Tx) error {
			tx.Put(fmt.Sprintf("notes/%d.md", i), []byte("x"))
			tx.SetMessage("note\n")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := b.SyncMain(ctx); err != nil {
			t.Fatal(err)
		}
		id := newIssue(t).ID
		if ok, err := b.ClaimShared(ctx, []string{JobClaimRef(id)}, id); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		// On a, the sync and a claim fetch at the same moment.
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for g := range 2 {
			wg.Go(func() { errs[g] = a.FetchMirror(ctx) })
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				failed = append(failed, err)
			}
		}
	}
	t.Logf("%d of %d rounds had a FetchMirror fail", len(failed), rounds)
	if len(failed) > 0 {
		t.Fatalf("first failure: %v", failed[0])
	}
}

// A fetch succeeds while the sync records the main it has just pushed, as when a claim fetches
// right after a command changed main.
func TestFetchMirrorWhileSyncMainPushes(t *testing.T) {
	ctx := context.Background()
	a, _ := newSharedPair(t)
	for i := range 30 {
		if _, err := a.Commit(ctx, MainRef, CommitOptions{}, func(tx *Tx) error {
			tx.Put(fmt.Sprintf("notes/%d.md", i), []byte("x"))
			tx.SetMessage("note\n")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := a.SyncMain(ctx)
			done <- err
		}()
		for syncing := true; syncing; {
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
				syncing = false
			default:
				if err := a.FetchMirror(ctx); err != nil {
					t.Fatalf("round %d: %v", i, err)
				}
			}
		}
	}
}
