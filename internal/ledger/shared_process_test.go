package ledger

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// secondHandle opens the ledger of l again, as another norman process of the same node does.
func secondHandle(t *testing.T, l *Ledger) *Ledger {
	t.Helper()
	o, err := Open(context.Background(), l.Path)
	if err != nil {
		t.Fatal(err)
	}
	o.Node, o.Now = l.Node, l.Now
	return o
}

// Fetches from two processes of one node, right after another node pushed, all succeed.
func TestFetchMirrorFromTwoProcesses(t *testing.T) {
	ctx := context.Background()
	a, b := newSharedPair(t)
	a2 := secondHandle(t, a)
	for range 15 {
		createIssue(t, b, newIssue(t))
		if _, err := b.SyncMain(ctx); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, l := range []*Ledger{a, a2} {
			wg.Go(func() { errs[i] = l.FetchMirror(ctx) })
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}

// A sweep from another process waits while a claim is between its push and its local write, so it
// never deletes the claim the other process is about to rely on.
func TestSweepWaitsForAClaimOfAnotherProcess(t *testing.T) {
	ctx := context.Background()
	a, _ := newSharedPair(t)
	a2 := secondHandle(t, a)
	mirror := a.Mirror(ctx)
	hook := "#!/bin/sh\ncat >/dev/null\nif [ -f \"" + mirror + "/hold\" ]; then touch \"" + mirror + "/held\"; while [ -f \"" + mirror + "/hold\" ]; do sleep 0.05; done; fi\nexit 0\n"
	if err := os.WriteFile(filepath.Join(mirror, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil { //nolint:gosec // a test hook
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mirror, "hold"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	id := newIssue(t).ID
	claimed := make(chan error, 1)
	go func() {
		ok, err := a.ClaimShared(ctx, []string{JobClaimRef(id)}, id)
		if err == nil && !ok {
			err = os.ErrInvalid
		}
		claimed <- err
	}()
	for deadline := time.Now().Add(20 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(mirror, "held")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the claim push never reached the mirror")
		}
		time.Sleep(10 * time.Millisecond)
	}
	swept := make(chan error, 1)
	go func() { swept <- a2.SweepClaims(ctx) }()
	select {
	case err := <-swept:
		t.Fatalf("the sweep ran while a claim of another process was on its way: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := os.Remove(filepath.Join(mirror, "hold")); err != nil {
		t.Fatal(err)
	}
	if err := <-claimed; err != nil {
		t.Fatal(err)
	}
	if err := <-swept; err != nil {
		t.Fatal(err)
	}
	if mirrorRef(t, a, JobClaimRef(id)) == "" {
		t.Fatal("the sweep deleted a claim that is held")
	}
}
