package ledger

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestMirrorRelaysMainWithoutForcing(t *testing.T) {
	l := newLedger(t)
	ctx := context.Background()
	if l.Mirror(ctx) != "" {
		t.Fatal("a new ledger has no mirror")
	}
	gh := filepath.Join(t.TempDir(), "gh.git")
	if out, err := exec.Command("git", "init", "--quiet", "--bare", gh).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if err := l.SetMirror(ctx, gh); err != nil {
		t.Fatal(err)
	}
	if err := l.PushMirror(ctx); err != nil {
		t.Fatal(err)
	}
	head, _ := l.Repo.Resolve(ctx, MainRef)
	if got, err := l.MirrorHead(ctx); err != nil || got != head {
		t.Fatalf("mirror main %q (%v), want %q", got, err, head)
	}

	// Someone pushed to the mirror directly: the relay reports it instead of overwriting.
	other := newLedger(t)
	if _, err := other.Commit(ctx, MainRef, CommitOptions{}, func(tx *Tx) error {
		tx.Put("workflows/y/main.ts", []byte("export default function () {}\n"))
		tx.SetMessage("y\n")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", other.Path, "push", "--quiet", "--force", gh, "main").CombinedOutput(); err != nil { //nolint:gosec // paths under t.TempDir
		t.Fatalf("%v %s", err, out)
	}
	if _, err := l.Commit(ctx, MainRef, CommitOptions{}, func(tx *Tx) error {
		tx.Put("workflows/x/main.ts", []byte("export default function () {}\n"))
		tx.SetMessage("x\n")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := l.PushMirror(ctx); err == nil {
		t.Fatal("a diverged mirror must not be overwritten")
	}

	if err := l.SetMirror(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if l.Mirror(ctx) != "" {
		t.Fatal("unset must remove the mirror")
	}
	if err := l.SetMirror(ctx, ""); err != nil {
		t.Fatal("unsetting twice must be harmless")
	}
}

func TestPushMirrorReturnsWhenCanceledWithAStalledTransport(t *testing.T) {
	l := newLedger(t)
	t.Setenv("GIT_ALLOW_PROTOCOL", "ext")
	// The transport and a child of it hang and hold git's pipes.
	hang := filepath.Join(t.TempDir(), "hang")
	if err := os.WriteFile(hang, []byte("#!/bin/sh\nsleep 60 &\nsleep 60\n"), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}
	if err := l.SetMirror(context.Background(), "ext::"+hang); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := l.PushMirror(ctx); err == nil {
		t.Fatal("a canceled push must fail")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("push returned %s after cancel", d)
	}
}
