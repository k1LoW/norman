package ledger

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func isolateGit(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func newLedger(t *testing.T) *Ledger {
	t.Helper()
	isolateGit(t)
	ctx := context.Background()
	l, err := Init(ctx, filepath.Join(t.TempDir(), "ledger.git"), "/bin/true", time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func newIssue(t *testing.T) *Issue {
	id, _ := uuid.NewV7()
	return &Issue{ID: id.String(), Workflow: "adhoc", State: StateQueued, CreatedBy: "human", Body: "do something\n"}
}

func createIssue(t *testing.T, l *Ledger, is *Issue) {
	t.Helper()
	_, err := l.Commit(context.Background(), MainRef, CommitOptions{}, func(tx *Tx) error {
		if err := tx.PutIssue(is); err != nil {
			return err
		}
		ev, err := NewEvent(EvIssueCreated, is.ID, is.Subject, map[string]any{"request": Request(is.Body), "workflow": is.Workflow})
		if err != nil {
			return err
		}
		tx.SetEvent(ev)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestInitRefusesNonEmpty(t *testing.T) {
	isolateGit(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(context.Background(), dir, "/bin/true", time.Now()); err == nil {
		t.Fatal("expected error for non-empty path")
	}
}

func TestOpenRejectsNonLedger(t *testing.T) {
	isolateGit(t)
	if _, err := Open(context.Background(), t.TempDir()); err == nil {
		t.Fatal("expected error for a non-repo")
	}
}

func TestIssueRoundTrip(t *testing.T) {
	l := newLedger(t)
	is := newIssue(t)
	is.Subject = "o/r#1"
	createIssue(t, l, is)
	got, ref, err := l.Current(context.Background(), is.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ref != MainRef || got.Subject != "o/r#1" || got.State != StateQueued || Request(got.Body) != "do something" {
		t.Fatalf("unexpected issue: %+v (ref %s)", got, ref)
	}
	evs, err := l.JobEvents(context.Background(), is.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Type != EvIssueCreated {
		t.Fatalf("events: %+v", evs)
	}
}

func TestIssueChangeRequiresEvent(t *testing.T) {
	l := newLedger(t)
	is := newIssue(t)
	_, err := l.Commit(context.Background(), MainRef, CommitOptions{}, func(tx *Tx) error {
		return tx.PutIssue(is)
	})
	if err == nil || !strings.Contains(err.Error(), "event") {
		t.Fatalf("expected event requirement error, got %v", err)
	}
}

func TestInvalidFrontmatterRejected(t *testing.T) {
	l := newLedger(t)
	is := newIssue(t)
	is.State = "bogus"
	_, err := l.Commit(context.Background(), MainRef, CommitOptions{}, func(tx *Tx) error {
		return tx.PutIssue(is)
	})
	if err == nil {
		t.Fatal("expected schema error")
	}
}

func TestCommitRetriesOnConflict(t *testing.T) {
	l := newLedger(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Go(func() {
			is := newIssue(t)
			is.Body = strings.Repeat("x", i+1)
			createIssue(t, l, is)
		})
	}
	wg.Wait()
	issues, err := l.ListIssues(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 5 {
		t.Fatalf("want 5 issues, got %d", len(issues))
	}
}

func TestClaim(t *testing.T) {
	l := newLedger(t)
	ctx := context.Background()
	ref, _ := SubjectClaimRef("review", "o/r#1")
	ok, err := l.Claim(ctx, ref, "job-a")
	if err != nil || !ok {
		t.Fatalf("first claim: %v %v", ok, err)
	}
	ok, err = l.Claim(ctx, ref, "job-b")
	if err != nil || ok {
		t.Fatalf("second claim should fail: %v %v", ok, err)
	}
	owner, _, err := l.ClaimOwner(ctx, ref)
	if err != nil || owner != "job-a" {
		t.Fatalf("owner %q %v", owner, err)
	}
	if err := l.Release(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if ok, _ := l.Claim(ctx, ref, "job-b"); !ok {
		t.Fatal("claim after release should succeed")
	}
}

func TestResolveShortID(t *testing.T) {
	l := newLedger(t)
	is := newIssue(t)
	createIssue(t, l, is)
	got, err := l.ResolveID(context.Background(), ShortID(is.ID))
	if err != nil || got != is.ID {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestAppendToSection(t *testing.T) {
	body := "request\n"
	body = AppendToSection(body, SectionAnswers, "- a1")
	body = AppendToSection(body, SectionQuestions, "- q1")
	body = AppendToSection(body, SectionDecisions, "- d1")
	body = AppendToSection(body, SectionQuestions, "- q2")
	want := "request\n## Decisions\n- d1\n## Questions\n- q1\n- q2\n## Answers\n- a1\n"
	if body != want {
		t.Fatalf("got:\n%s\nwant:\n%s", body, want)
	}
	if Request(body) != "request" {
		t.Fatalf("request: %q", Request(body))
	}
}

func TestNormalizeSubject(t *testing.T) {
	for in, want := range map[string]string{
		"o/r#12":                               "o/r#12",
		"https://github.com/o/r/pull/12":       "o/r#12",
		"https://github.com/o/r/issues/3":      "o/r#3",
		"https://github.com/o/r/pull/12/files": "o/r#12",
	} {
		got, err := NormalizeSubject(in)
		if err != nil || got != want {
			t.Errorf("%s: got %q %v", in, got, err)
		}
	}
	if _, err := NormalizeSubject("nope"); err == nil {
		t.Error("expected error")
	}
}

func TestEventShaped(t *testing.T) {
	if _, ok := EventShaped("fix workflow\n\nsome text"); ok {
		t.Error("plain commit is not an event")
	}
	ev, _ := NewEvent(EvIssueApproved, "01937c4e-7a1b-7c3d-9e2f-5a6b7c8d9e0f", "", nil)
	msg, _ := ev.Message()
	got, ok, err := ParseEventMessage(msg)
	if !ok || err != nil || got.Type != EvIssueApproved {
		t.Fatalf("%v %v %+v", ok, err, got)
	}
	bad := strings.Replace(msg, `"version":1`, `"version":9`, 1)
	if _, ok, err := ParseEventMessage(bad); !ok || err == nil {
		t.Fatalf("unknown version must be event-shaped but invalid: %v %v", ok, err)
	}
}

func TestWorktreesRoundTrip(t *testing.T) {
	is := newIssue(t)
	is.Worktrees = []Worktree{{Repo: "o/r", Branch: "b", Path: "/p"}}
	if err := is.Validate(); err != nil {
		t.Fatal(err)
	}
	b, err := is.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "  - repo: o/r\n    branch: b\n    path: /p\n") {
		t.Fatalf("unexpected YAML:\n%s", b)
	}
	got, err := ParseIssue(b)
	if err != nil || len(got.Worktrees) != 1 || got.Worktrees[0].Path != "/p" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestReleaseOwned(t *testing.T) {
	l := newLedger(t)
	ctx := context.Background()
	ref := ClaimsPrefix + "worktrees/o/r/b"
	if ok, err := l.Claim(ctx, ref, "job-a"); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if err := l.ReleaseOwned(ctx, ref, "job-b"); err != nil {
		t.Fatal(err)
	}
	if owner, _, _ := l.ClaimOwner(ctx, ref); owner != "job-a" {
		t.Fatalf("a claim held by another job must be kept: %q", owner)
	}
	if err := l.ReleaseOwned(ctx, ref, "job-a"); err != nil {
		t.Fatal(err)
	}
	if owner, _, _ := l.ClaimOwner(ctx, ref); owner != "" {
		t.Fatalf("the owner's claim must be released: %q", owner)
	}
	if err := l.ReleaseOwned(ctx, ref, "job-a"); err != nil {
		t.Fatalf("releasing a missing claim is harmless: %v", err)
	}
}
