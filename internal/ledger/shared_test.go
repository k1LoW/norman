package ledger

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// newSharedPair returns two nodes, a and b, sharing one ledger through a bare mirror, as after
// norman init on the second machine.
func newSharedPair(t *testing.T) (a, b *Ledger) {
	t.Helper()
	ctx := context.Background()
	a = newLedger(t)
	a.Node = "a"
	mirror := filepath.Join(t.TempDir(), "mirror.git")
	if out, err := exec.Command("git", "init", "--quiet", "--bare", mirror).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if err := a.SetMirror(ctx, mirror); err != nil {
		t.Fatal(err)
	}
	if err := a.PushMirror(ctx); err != nil {
		t.Fatal(err)
	}
	bPath := filepath.Join(t.TempDir(), "ledger.git")
	if out, err := exec.Command("git", "clone", "--quiet", "--bare", mirror, bPath).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	b, err := Open(ctx, bPath)
	if err != nil {
		t.Fatal(err)
	}
	b.Node = "b"
	b.Now = a.Now
	if err := b.SetMirror(ctx, mirror); err != nil {
		t.Fatal(err)
	}
	return a, b
}

func mirrorRef(t *testing.T, l *Ledger, ref string) string {
	t.Helper()
	sha, err := l.mirrorGit(context.Background(), "ls-remote", mirrorRemote, ref)
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

func TestClaimSharedLetsOneNodeWin(t *testing.T) {
	ctx := context.Background()
	a, b := newSharedPair(t)
	subject, _ := SubjectClaimRef("review", "o/r#1")
	x, y := newIssue(t).ID, newIssue(t).ID

	if ok, err := a.ClaimShared(ctx, []string{JobClaimRef(x), subject}, x); err != nil || !ok {
		t.Fatalf("a claims %v %v", ok, err)
	}
	if job, node, _, _ := a.ClaimInfo(ctx, subject); job != x || node != "a" {
		t.Fatalf("local claim names %q on %q", job, node)
	}
	if ok, err := b.ClaimShared(ctx, []string{JobClaimRef(x), subject}, x); err != nil || ok {
		t.Fatalf("b must not take a's job: %v %v", ok, err)
	}
	// The subject is taken, so the job claim taken together with it is not kept either.
	if ok, err := b.ClaimShared(ctx, []string{JobClaimRef(y), subject}, y); err != nil || ok {
		t.Fatalf("b must not take a's subject: %v %v", ok, err)
	}
	if sha, _ := b.Repo.Resolve(ctx, JobClaimRef(y)); sha != "" {
		t.Fatal("a lost claim must leave no local ref")
	}
	if mirrorRef(t, b, JobClaimRef(y)) != "" {
		t.Fatal("a lost claim must leave nothing on the mirror")
	}

	// A claim the job already holds, such as the subject claim norman retry takes, counts.
	if ok, err := a.ClaimShared(ctx, []string{JobClaimRef(x), subject}, x); err != nil || !ok {
		t.Fatalf("a holds both already: %v %v", ok, err)
	}

	if err := a.Release(ctx, subject); err != nil {
		t.Fatal(err)
	}
	if err := a.FetchMirror(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.SweepClaims(ctx); err != nil {
		t.Fatal(err)
	}
	if mirrorRef(t, a, subject) != "" {
		t.Fatal("the sweep after a release must delete the claim on the mirror")
	}
	if ok, err := b.ClaimShared(ctx, []string{JobClaimRef(y), subject}, y); err != nil || !ok {
		t.Fatalf("b takes the released subject: %v %v", ok, err)
	}
}

func TestClaimSharedFailsOffline(t *testing.T) {
	ctx := context.Background()
	a, _ := newSharedPair(t)
	if err := a.SetMirror(ctx, filepath.Join(t.TempDir(), "gone.git")); err != nil {
		t.Fatal(err)
	}
	id := newIssue(t).ID
	if ok, err := a.ClaimShared(ctx, []string{JobClaimRef(id)}, id); err == nil || ok {
		t.Fatalf("an unreachable mirror must fail the claim: %v %v", ok, err)
	}
	if sha, _ := a.Repo.Resolve(ctx, JobClaimRef(id)); sha != "" {
		t.Fatal("a failed claim must leave no local ref")
	}
}

func TestSweepClaimsDeletesWhatAReleaseLeft(t *testing.T) {
	ctx := context.Background()
	a, b := newSharedPair(t)
	id := newIssue(t).ID
	if ok, err := a.ClaimShared(ctx, []string{JobClaimRef(id)}, id); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	other := newIssue(t).ID
	if ok, err := b.ClaimShared(ctx, []string{JobClaimRef(other)}, other); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	// A release that could not reach the mirror deleted only the local ref.
	sha, _ := a.Repo.Resolve(ctx, JobClaimRef(id))
	if err := a.Repo.DeleteRef(ctx, JobClaimRef(id), sha); err != nil {
		t.Fatal(err)
	}
	if err := a.FetchMirror(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.SweepClaims(ctx); err != nil {
		t.Fatal(err)
	}
	if mirrorRef(t, a, JobClaimRef(id)) != "" {
		t.Fatal("sweep must delete a's leftover claim")
	}
	if mirrorRef(t, a, JobClaimRef(other)) == "" {
		t.Fatal("sweep must keep another node's claim")
	}
}

func TestSyncMain(t *testing.T) {
	ctx := context.Background()
	a, b := newSharedPair(t)

	x := newIssue(t)
	createIssue(t, a, x)
	if _, err := a.SyncMain(ctx); err != nil {
		t.Fatal(err)
	}
	if changed, err := b.SyncMain(ctx); err != nil || !changed {
		t.Fatalf("b fast-forwards: %v %v", changed, err)
	}
	if _, err := b.IssueAt(ctx, mustResolveRef(ctx, b, MainRef), x.ID); err != nil {
		t.Fatal(err)
	}

	// Both file an issue, and the two mains merge.
	y, z := newIssue(t), newIssue(t)
	createIssue(t, a, y)
	createIssue(t, b, z)
	if _, err := a.SyncMain(ctx); err != nil {
		t.Fatal(err)
	}
	if changed, err := b.SyncMain(ctx); err != nil || !changed {
		t.Fatalf("b merges: %v %v", changed, err)
	}
	if _, err := a.SyncMain(ctx); err != nil {
		t.Fatal(err)
	}
	for _, l := range []*Ledger{a, b} {
		head := mustResolveRef(ctx, l, MainRef)
		if head != mirrorRef(t, l, MainRef)[:40] {
			t.Fatalf("node %s is not in sync with the mirror", l.Node)
		}
		for _, is := range []*Issue{x, y, z} {
			if _, err := l.IssueAt(ctx, head, is.ID); err != nil {
				t.Fatalf("node %s: %v", l.Node, err)
			}
		}
	}

	// Both change the same issue, and nothing is pushed until a human merges.
	for _, l := range []*Ledger{a, b} {
		if _, err := l.Commit(ctx, MainRef, CommitOptions{}, func(tx *Tx) error {
			is, err := tx.Issue(x.ID)
			if err != nil {
				return err
			}
			is.Body = "changed on " + l.Node + "\n"
			if err := tx.PutIssue(is); err != nil {
				return err
			}
			ev, err := NewEvent(EvIssueApproved, x.ID, "", nil)
			if err != nil {
				return err
			}
			tx.SetEvent(ev)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.SyncMain(ctx); err != nil {
		t.Fatal(err)
	}
	before := mustResolveRef(ctx, b, MainRef)
	if _, err := b.SyncMain(ctx); !errors.Is(err, ErrMainConflict) {
		t.Fatalf("want ErrMainConflict, got %v", err)
	}
	if mustResolveRef(ctx, b, MainRef) != before {
		t.Fatal("a conflicting sync must leave main as it was")
	}
}

func TestReleaseFinishedClaimsWaitsForMainOnTheMirror(t *testing.T) {
	ctx := context.Background()
	a, b := newSharedPair(t)
	x := newIssue(t)
	createIssue(t, a, x)
	if _, err := a.SyncMain(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.ClaimShared(ctx, []string{JobClaimRef(x.ID)}, x.ID); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	starting := func(string, string) bool { return true }
	if err := a.ReleaseFinishedClaims(ctx, starting); err != nil {
		t.Fatal(err)
	}
	if mirrorRef(t, a, JobClaimRef(x.ID)) == "" {
		t.Fatal("a queued issue keeps the job claim the server starts it on")
	}

	// The job ends on a's main, which the mirror does not have yet.
	if _, err := a.Commit(ctx, MainRef, CommitOptions{}, func(tx *Tx) error {
		is, err := tx.Issue(x.ID)
		if err != nil {
			return err
		}
		is.State = StateDone
		if err := tx.PutIssue(is); err != nil {
			return err
		}
		ev, err := NewEvent(EvIssueDone, x.ID, "", map[string]any{})
		if err != nil {
			return err
		}
		tx.SetEvent(ev)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.ReleaseFinishedClaims(ctx, starting); err != nil {
		t.Fatal(err)
	}
	if mirrorRef(t, a, JobClaimRef(x.ID)) == "" {
		t.Fatal("the claim must stay until the mirror has the job's end")
	}
	if ok, _ := b.ClaimShared(ctx, []string{JobClaimRef(x.ID)}, x.ID); ok {
		t.Fatal("b must not start x while a holds it")
	}

	if _, err := a.SyncMain(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.ReleaseFinishedClaims(ctx, starting); err != nil {
		t.Fatal(err)
	}
	if err := a.SweepClaims(ctx); err != nil {
		t.Fatal(err)
	}
	if mirrorRef(t, a, JobClaimRef(x.ID)) != "" {
		t.Fatal("the claim is released once the mirror has the job's end")
	}
}

func TestReleaseFinishedClaimsReleasesAQueuedIssueNoJobStartsOn(t *testing.T) {
	ctx := context.Background()
	a, b := newSharedPair(t)
	x := newIssue(t)
	createIssue(t, a, x)
	if _, err := a.SyncMain(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.ClaimShared(ctx, []string{JobClaimRef(x.ID)}, x.ID); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	if err := a.ReleaseFinishedClaims(ctx, func(string, string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	if err := a.SweepClaims(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := b.ClaimShared(ctx, []string{JobClaimRef(x.ID)}, x.ID); err != nil || !ok {
		t.Fatalf("b can take the claim of a queued issue no job of a starts on: %v %v", ok, err)
	}
}

func TestGiveBackDeletesTheClaimOnTheMirror(t *testing.T) {
	ctx := context.Background()
	a, _ := newSharedPair(t)
	x := newIssue(t)
	createIssue(t, a, x)
	if ok, err := a.ClaimShared(ctx, []string{JobClaimRef(x.ID)}, x.ID); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	if err := a.GiveBack(ctx, JobClaimRef(x.ID), "other"); err != nil {
		t.Fatal(err)
	}
	if mirrorRef(t, a, JobClaimRef(x.ID)) == "" {
		t.Fatal("a claim another job holds is not given back")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := a.GiveBack(canceled, JobClaimRef(x.ID), x.ID); err != nil {
		t.Fatal(err)
	}
	if mirrorRef(t, a, JobClaimRef(x.ID)) != "" {
		t.Fatal("the claim is deleted on the mirror at once, even for a command that was interrupted")
	}
	if local, _ := a.Repo.Resolve(ctx, JobClaimRef(x.ID)); local != "" {
		t.Fatal("the claim is deleted here")
	}
}

func TestNodeAllows(t *testing.T) {
	tests := []struct {
		spec, node string
		want       bool
	}{
		{"", "a", true},
		{"any", "a", true},
		{"a", "a", true},
		{"a", "b", false},
		{"!a", "a", false},
		{"!a", "b", true},
	}
	for _, tt := range tests {
		if got := NodeAllows(tt.spec, tt.node); got != tt.want {
			t.Errorf("NodeAllows(%q, %q) = %v, want %v", tt.spec, tt.node, got, tt.want)
		}
	}
}

func TestIssueNodeRoundTrips(t *testing.T) {
	for _, spec := range []string{"", "any", "a", "!a"} {
		is := newIssue(t)
		is.Node = spec
		b, err := is.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		got, err := ParseIssue(b)
		if err != nil {
			t.Fatalf("%q: %v\n%s", spec, err, b)
		}
		if got.Node != spec {
			t.Fatalf("node %q read back as %q\n%s", spec, got.Node, b)
		}
		if spec == "" && strings.Contains(string(b), "node:") {
			t.Fatalf("an empty node must be left out\n%s", b)
		}
	}
}

func TestPushOutcomeReadsTheMirror(t *testing.T) {
	ctx := context.Background()
	a, b := newSharedPair(t)
	x, y := newIssue(t).ID, newIssue(t).ID
	if ok, err := b.ClaimShared(ctx, []string{JobClaimRef(x)}, x); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	if ok, err := a.ClaimShared(ctx, []string{JobClaimRef(y)}, y); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	mine := mustResolveRef(ctx, a, JobClaimRef(y))
	tests := []struct {
		name      string
		refs      []string
		want      string
		won, lost bool
	}{
		{"the push went through", []string{JobClaimRef(y)}, mine, true, false},
		{"another node holds it", []string{JobClaimRef(x)}, mine, false, true},
		{"nothing is there", []string{JobClaimRef(newIssue(t).ID)}, mine, false, false},
	}
	for _, tt := range tests {
		won, lost, err := a.pushOutcome(ctx, tt.refs, func(string) (string, string) { return tt.want, "" })
		if err != nil || won != tt.won || lost != tt.lost {
			t.Errorf("%s: won=%v lost=%v err=%v, want won=%v lost=%v", tt.name, won, lost, err, tt.won, tt.lost)
		}
	}
}
