package ledger

import (
	"context"
	"fmt"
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
	tests := []struct{ in, want string }{
		{"", ""},
		{"  ", ""},
		{"o/r#12", "o/r#12"},
		{" o/r#12\n", "o/r#12"},
		{"https://github.com/o/r/pull/12", "o/r#12"},
		{"https://github.com/o/r/issues/3", "o/r#3"},
		{"https://github.com/o/r/discussions/5", "o/r#5"},
		{"https://github.com/o/r/pull/12/files", "o/r#12"},
		{"https://github.com/o/r/pull/12/commits/0123abc", "o/r#12"},
		{"https://github.com/o/r/pull/12?w=1", "o/r#12"},
		{"http://ghe.example.com/o/r/issues/3", "o/r#3"},
		{"https://github.com/o/r/pull/14502#pullrequestreview-6274455645", "o/r#14502/pullrequestreview-6274455645"},
		{"https://github.com/o/r/pull/12/files#discussion_r1234", "o/r#12/discussion_r1234"},
		{"https://github.com/o/r/issues/3#issuecomment-45", "o/r#3/issuecomment-45"},
		{"https://github.com/o/r/discussions/5#discussioncomment-67", "o/r#5/discussioncomment-67"},
		{"https://github.com/o/r/pull/12?w=1#issuecomment-45", "o/r#12/issuecomment-45"},
		// Fragments that are not a comment, such as a file in the diff, are dropped.
		{"https://github.com/o/r/pull/12/files#diff-0123abc", "o/r#12"},
		{"https://github.com/o/r/pull/12#issuecomment-", "o/r#12"},
		{"https://github.com/o/r/pull/12#issuecomment-45x", "o/r#12"},
		{"o/r#12/issuecomment-45", "o/r#12/issuecomment-45"},
		// Anything else is kept as given.
		{"o/r#12/notes", "o/r#12/notes"},
		{"https://github.com/o/r", "https://github.com/o/r"},
		{"https://github.com/o/r/pull/12x", "https://github.com/o/r/pull/12x"},
		{"ENG-123", "ENG-123"},
		{"nope", "nope"},
		{"https://example.slack.com/archives/C01/p1700000000000000?thread_ts=1.2&cid=C01", "https://example.slack.com/archives/C01/p1700000000000000?thread_ts=1.2&cid=C01"},
		{"週次レポート", "週次レポート"},
	}
	for _, tt := range tests {
		got, err := NormalizeSubject(tt.in)
		if err != nil || got != tt.want {
			t.Errorf("%q: got %q %v, want %q", tt.in, got, err, tt.want)
			continue
		}
		if again, err := NormalizeSubject(got); err != nil || again != got {
			t.Errorf("%q: normalizing %q again gave %q %v", tt.in, got, again, err)
		}
	}
	for _, in := range []string{"a\nb", "a\rb", "a\tb", "a\x00b", "a\x1bb", "a\x7fb", "a\u0085b", "a\xffb"} {
		if got, err := NormalizeSubject(in); err == nil {
			t.Errorf("%q: want an error, got %q", in, got)
		}
	}
}

func TestSubjectParts(t *testing.T) {
	tests := []struct {
		in               string
		owner, repo, num string
		ok               bool
	}{
		{"o/r#12", "o", "r", "12", true},
		{"o/r#12/pullrequestreview-6", "o", "r", "12", true},
		{"o/r#12/discussion_r7", "o", "r", "12", true},
		{"o/r#12/notes", "", "", "", false},
		{"ENG-123", "", "", "", false},
		{"", "", "", "", false},
	}
	for _, tt := range tests {
		owner, repo, num, ok := SubjectParts(tt.in)
		if owner != tt.owner || repo != tt.repo || num != tt.num || ok != tt.ok {
			t.Errorf("%q: got %q %q %q %v", tt.in, owner, repo, num, ok)
		}
	}
}

func TestSubjectClaimRef(t *testing.T) {
	// Jobs that are already running hold their claims under this layout.
	if ref, ok := SubjectClaimRef("review", "o/r#12"); !ok || ref != "refs/norman/claims/subjects/review/o/r/12" {
		t.Fatalf("plain subject: %q %v", ref, ok)
	}
	if ref, ok := SubjectClaimRef("review", ""); ok {
		t.Fatalf("no subject has no claim: %q", ref)
	}
	l := newLedger(t)
	ctx := context.Background()
	seen := map[string]string{}
	// The plain subject is claimed first, so a comment of the same PR whose ref nested under it
	// could not be claimed.
	for i, s := range []string{
		"o/r#12",
		"o/r#12/pullrequestreview-6",
		"o/r#12/discussion_r7",
		"o/r#12/issuecomment-8",
		"o/r#12/discussioncomment-9",
		"o/r#12/notes",
		"ENG-123",
		"https://example.slack.com/archives/C01/p1700000000000000?thread_ts=1.2",
		"週次 レポート",
		"a..b~^:?*[\\@{.lock",
	} {
		ref, ok := SubjectClaimRef("review", s)
		if !ok {
			t.Fatalf("%q: no claim ref", s)
		}
		if other, dup := seen[ref]; dup {
			t.Fatalf("%q and %q share the claim ref %s", s, other, ref)
		}
		seen[ref] = s
		if ok, err := l.Claim(ctx, ref, fmt.Sprintf("job-%d", i)); !ok || err != nil {
			t.Fatalf("%q: claiming %s: %v %v", s, ref, ok, err)
		}
	}
	other, _ := SubjectClaimRef("triage", "ENG-123")
	if mine, _ := SubjectClaimRef("review", "ENG-123"); other == mine {
		t.Fatalf("workflows share the claim ref %s", mine)
	}
}

func TestFreeFormSubjectRoundTrip(t *testing.T) {
	for _, s := range []string{
		"ENG-123", "123", "1.5", "true", "no", "null", "~", "a: b", "x #y", "- x", "[a]", "{a}", "@h", "*s", "&a",
		"!t", "%p", "'q'", "\"q\"", "> x", "| x", "? x", "a\\b", "週次レポート", "a\u200bb", "flag \U0001F3F4\U000E0067\U000E0062\U000E007F",
		"https://example.slack.com/archives/C01/p1700000000000000?thread_ts=1.2&cid=C01",
		"o/r#12/issuecomment-45",
	} {
		is := newIssue(t)
		is.Subject, is.SubjectRaw = s, s
		if err := is.Validate(); err != nil {
			t.Errorf("%q: %v", s, err)
			continue
		}
		b, err := is.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		got, err := ParseIssue(b)
		if err != nil || got.Subject != s || got.SubjectRaw != is.SubjectRaw {
			t.Errorf("%q: got %+v %v from\n%s", s, got, err, b)
		}
	}
}

func TestSubjectMustBeNormalizedInTheIssueFile(t *testing.T) {
	is := newIssue(t)
	is.Subject = "https://github.com/o/r/pull/12#issuecomment-45"
	b, err := is.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseIssue(b); err == nil || !strings.Contains(err.Error(), `write "o/r#12/issuecomment-45"`) {
		t.Fatalf("want the normalized subject named, got %v", err)
	}
	is.Subject = "a\nb"
	if err := is.Validate(); err == nil {
		t.Fatal("a subject with a line break must be rejected")
	}
	// Issues filed before subject_raw existed have none.
	is.Subject, is.SubjectRaw = "o/r#12", ""
	b, _ = is.Marshal()
	if strings.Contains(string(b), "subject_raw") {
		t.Fatalf("an empty subject_raw must be left out of the file, which older schemas reject:\n%s", b)
	}
	if got, err := ParseIssue(b); err != nil || got.Subject != "o/r#12" || got.SubjectRaw != "" {
		t.Fatalf("%+v %v from\n%s", got, err, b)
	}
}

func TestSubjectRawMustNameTheSubject(t *testing.T) {
	tests := []struct {
		subject, raw string
		ok           bool
	}{
		{"o/r#12", "https://github.com/o/r/pull/12", true},
		{"o/r#12/issuecomment-45", "https://github.com/o/r/pull/12#issuecomment-45", true},
		{"o/r#12", " https://github.com/o/r/pull/12 ", true},
		{"o/r#12", "", true},
		{"", "https://github.com/o/r/pull/12", false},
		{"o/r#12", "https://github.com/evil/other/pull/9", false},
		{"o/r#12", "https://github.com/o/r/pull/12#issuecomment-45", false},
		{"o/r#12", "a\nb", false},
		{"ENG-123", "ENG-124", false},
	}
	for _, tt := range tests {
		is := newIssue(t)
		is.Subject, is.SubjectRaw = tt.subject, tt.raw
		b, err := is.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ParseIssue(b); (err == nil) != tt.ok {
			t.Errorf("subject %q, subject_raw %q: got %v, want ok=%v", tt.subject, tt.raw, err, tt.ok)
		}
	}
}

func TestOrgDiscussionIsNotARepoSubject(t *testing.T) {
	for _, in := range []string{
		"https://github.com/orgs/acme/discussions/5",
		"https://github.com/orgs/acme/discussions/5#discussioncomment-67",
		"https://github.com/ORGS/acme/discussions/5",
	} {
		got, err := NormalizeSubject(in)
		if err != nil || got != in {
			t.Errorf("%q: got %q %v, want it kept as given", in, got, err)
		}
		if _, _, _, ok := SubjectParts(got); ok {
			t.Errorf("%q: %q must not be a GitHub subject", in, got)
		}
	}
	if _, _, _, ok := SubjectParts("orgs/acme#5"); ok {
		t.Error("orgs/acme#5 must not be a GitHub subject")
	}
}

func TestSubjectClaimRefsDoNotCollide(t *testing.T) {
	l := newLedger(t)
	ctx := context.Background()
	hashed, _ := SubjectClaimRef("review", "ENG-123")
	shadow := strings.TrimPrefix(hashed, ClaimsPrefix+"subjects/review/") + "#1"
	for i, s := range []string{"ENG-123", shadow, "_x/r#1", ".o/r#1", "o/r.lock#1", "o/..#1", "o/r.#1", "release/v1.lock#2"} {
		ref, ok := SubjectClaimRef("review", s)
		if !ok {
			t.Fatalf("%q: no claim ref", s)
		}
		if ok, err := l.Claim(ctx, ref, fmt.Sprintf("job-%d", i)); !ok || err != nil {
			t.Errorf("%q: claiming %s: %v %v", s, ref, ok, err)
		}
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
