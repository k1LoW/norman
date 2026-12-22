package ops

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
)

// The subject claim of an issue norman stop canceled on main is released even when the stop is
// interrupted with Ctrl-C after the cancel, since a second stop is refused as already canceled.
func TestReleaseSubjectSurvivesAnInterrupt(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	l, err := ledger.Init(ctx, filepath.Join(t.TempDir(), "ledger.git"), trueExe(t), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Commit(ctx, ledger.MainRef, ledger.CommitOptions{}, func(tx *ledger.Tx) error {
		tx.Put("workflows/one/main.ts", []byte("export default function () {}\n"))
		tx.SetMessage("add workflow\n")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	is, err := New(ctx, l, NewOptions{Workflow: "one", Subject: "ENG-1", Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	ref, _ := ledger.SubjectClaimRef("one", "ENG-1")
	if ok, err := ClaimFor(ctx, l, ref, is.ID); err != nil || !ok {
		t.Fatalf("setup: %v %v", ok, err)
	}
	interrupted, cancel := context.WithCancel(ctx)
	cancel()
	releaseSubject(interrupted, l, is.ID)
	if owner, _, _ := l.ClaimOwner(ctx, ref); owner != "" {
		t.Errorf("the subject claim is still held: %q", owner)
	}
}
