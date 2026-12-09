package ops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
)

func isolate(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
}

// trueExe stands in for norman in the ledger's hooks, so every push is accepted.
func trueExe(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput() //nolint:gosec // test git commands
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func bare(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "gh.git")
	git(t, ".", "init", "--quiet", "--bare", "--initial-branch=main", p)
	return p
}

func TestSetUpEmptyRepoStartsFromTemplatesAndRelaysToOldOrigin(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	gh := bare(t)
	work := t.TempDir()
	git(t, work, "init", "--quiet")
	git(t, work, "remote", "add", "origin", gh)
	lp := filepath.Join(t.TempDir(), "pantry.git")

	res, err := SetUp(ctx, work, lp, trueExe(t), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if res.Imported || res.Mirror != gh || res.MirrorErr != nil {
		t.Fatalf("result: %+v", res)
	}
	if got := git(t, work, "remote", "get-url", "origin"); got != lp {
		t.Fatalf("origin must point to the ledger, got %s", got)
	}
	if _, err := os.Stat(filepath.Join(work, "workflows", "adhoc", "main.ts")); err != nil {
		t.Fatal("the templates must be checked out in the repo")
	}
	l, err := ledger.Open(ctx, lp)
	if err != nil {
		t.Fatal(err)
	}
	if l.Mirror(ctx) != gh {
		t.Fatalf("the old origin must become the mirror, got %q", l.Mirror(ctx))
	}
	if git(t, gh, "rev-parse", "main") != git(t, lp, "rev-parse", "main") {
		t.Fatal("the mirror must have the ledger's main")
	}
	if git(t, work, "rev-parse", "--abbrev-ref", "main@{upstream}") != "origin/main" {
		t.Fatal("main must track the ledger")
	}
}

func TestSetUpRepoWithCommitsBecomesTheLedger(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	// A ledger kept on GitHub, cloned on a new machine.
	src, err := ledger.Init(ctx, filepath.Join(t.TempDir(), "old.git"), trueExe(t), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	gh := bare(t)
	git(t, src.Path, "push", "--quiet", gh, "main")
	work := filepath.Join(t.TempDir(), "pantry")
	git(t, ".", "clone", "--quiet", gh, work)
	lp := filepath.Join(t.TempDir(), "pantry.git")

	res, err := SetUp(ctx, work, lp, trueExe(t), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !res.Imported || res.Mirror != gh {
		t.Fatalf("result: %+v", res)
	}
	if git(t, lp, "rev-parse", "main") != git(t, gh, "rev-parse", "main") {
		t.Fatal("the ledger must start from the repo's main")
	}
}

func TestSetUpEmptyRepoStartsFromALedgerOnOrigin(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	src, err := ledger.Init(ctx, filepath.Join(t.TempDir(), "old.git"), trueExe(t), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	gh := bare(t)
	git(t, src.Path, "push", "--quiet", gh, "main")
	// git init and git remote add, without fetching.
	work := t.TempDir()
	git(t, work, "init", "--quiet")
	git(t, work, "remote", "add", "origin", gh)
	lp := filepath.Join(t.TempDir(), "pantry.git")

	res, err := SetUp(ctx, work, lp, trueExe(t), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !res.Imported || res.MirrorErr != nil {
		t.Fatalf("result: %+v", res)
	}
	if git(t, lp, "rev-parse", "main") != git(t, gh, "rev-parse", "main") {
		t.Fatal("the ledger must start from origin's main, not the templates")
	}
}

func TestSetUpRelaysWherePushesWentAndLeavesNoOtherURL(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	fetchFrom, pushTo, extra := bare(t), bare(t), bare(t)
	work := t.TempDir()
	git(t, work, "init", "--quiet")
	git(t, work, "remote", "add", "origin", fetchFrom)
	git(t, work, "remote", "set-url", "--add", "origin", extra)
	git(t, work, "remote", "set-url", "--push", "origin", pushTo)
	git(t, work, "config", "remote.origin.push", "HEAD:refs/heads/master")
	lp := filepath.Join(t.TempDir(), "pantry.git")

	res, err := SetUp(ctx, work, lp, trueExe(t), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if res.Mirror != pushTo || res.MirrorErr != nil {
		t.Fatalf("mirror %q (%v), want the push URL %q", res.Mirror, res.MirrorErr, pushTo)
	}
	if got := git(t, work, "config", "--get-all", "remote.origin.url"); got != lp {
		t.Fatalf("origin urls %q, want only the ledger", got)
	}
	if got := git(t, work, "remote", "get-url", "--push", "--all", "origin"); got != lp {
		t.Fatalf("origin push urls %q, want only the ledger", got)
	}
	if out, err := exec.Command("git", "-C", work, "config", "--get-all", "remote.origin.push").Output(); err == nil {
		t.Fatalf("origin push refspec %q, want none", out)
	}
}

func TestSetUpStoresARelativeOriginAsAnAbsolutePath(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir()) // git reports the work tree with symlinks resolved
	if err != nil {
		t.Fatal(err)
	}
	git(t, root, "init", "--quiet", "--bare", "backup.git")
	work := filepath.Join(root, "pantry")
	git(t, root, "init", "--quiet", work)
	git(t, work, "remote", "add", "origin", "../backup.git")

	res, err := SetUp(ctx, work, filepath.Join(t.TempDir(), "pantry.git"), trueExe(t), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "backup.git")
	if res.Mirror != want || res.MirrorErr != nil {
		t.Fatalf("mirror %q (%v), want %q", res.Mirror, res.MirrorErr, want)
	}
}

func TestLocalURL(t *testing.T) {
	for url, want := range map[string]string{
		"../backup.git":                 "/work/backup.git",
		"backup.git":                    "/work/pantry/backup.git",
		"/srv/backup.git":               "/srv/backup.git",
		"git@github.com:you/pantry.git": "git@github.com:you/pantry.git",
		"https://github.com/you/pantry": "https://github.com/you/pantry",
		"file:///srv/backup.git":        "file:///srv/backup.git",
		"":                              "",
	} {
		if got := LocalURL(url, "/work/pantry"); got != want {
			t.Errorf("%q: got %q, want %q", url, got, want)
		}
	}
}

func TestSetUpFetchesMainThroughANarrowedRefspec(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	work := t.TempDir()
	git(t, work, "init", "--quiet")
	git(t, work, "remote", "add", "-t", "master", "origin", bare(t))

	if _, err := SetUp(ctx, work, filepath.Join(t.TempDir(), "pantry.git"), trueExe(t), time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := git(t, work, "rev-parse", "--abbrev-ref", "main@{upstream}"); got != "origin/main" {
		t.Fatalf("upstream %q", got)
	}
}

func TestSetUpThatFailsLeavesTheRepoAsItWas(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	gh := bare(t)
	work := t.TempDir()
	git(t, work, "init", "--quiet")
	git(t, work, "remote", "add", "origin", gh)
	git(t, work, "remote", "set-url", "--push", "origin", gh)
	before := git(t, work, "config", "--get-regexp", `^remote\.origin\.`)
	// An untracked file in the way of the templates makes the checkout fail.
	if err := os.MkdirAll(filepath.Join(work, "workflows", "adhoc"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "workflows", "adhoc", "main.ts"), []byte("mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lp := filepath.Join(t.TempDir(), "pantry.git")

	if _, err := SetUp(ctx, work, lp, trueExe(t), time.Now()); err == nil {
		t.Fatal("setup must fail when the templates cannot be checked out")
	}
	if got := git(t, work, "config", "--get-regexp", `^remote\.origin\.`); got != before {
		t.Fatalf("origin is now\n%s\nwant\n%s", got, before)
	}
	if _, err := os.Stat(lp); !os.IsNotExist(err) {
		t.Fatalf("the ledger must be removed so setup can run again: %v", err)
	}
}

func TestSetUpKeepsMainWhenHEADIsOnAnOrphanBranch(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	work := t.TempDir()
	git(t, work, "init", "--quiet", "--initial-branch=main")
	git(t, work, "commit", "--quiet", "--allow-empty", "-m", "unpushed")
	tip := git(t, work, "rev-parse", "main")
	git(t, work, "switch", "--quiet", "--orphan", "scratch")
	lp := filepath.Join(t.TempDir(), "pantry.git")

	if _, err := SetUp(ctx, work, lp, trueExe(t), time.Now()); err == nil || !strings.Contains(err.Error(), "git switch main") {
		t.Fatalf("want a hint to switch to main, got %v", err)
	}
	if got := git(t, work, "rev-parse", "main"); got != tip {
		t.Fatal("main must keep its commits")
	}
}

func TestSetUpRefusesAnOriginThatIsALedgerByFileURL(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	old, err := ledger.Init(ctx, filepath.Join(t.TempDir(), "old.git"), trueExe(t), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	git(t, work, "init", "--quiet")
	git(t, work, "remote", "add", "origin", "file://"+old.Path)

	if _, err := SetUp(ctx, work, filepath.Join(t.TempDir(), "pantry.git"), trueExe(t), time.Now()); err == nil || !strings.Contains(err.Error(), "already the ledger") {
		t.Fatalf("a file URL to a ledger must be refused, got %v", err)
	}
}

func TestSetUpRefusesARepoThatIsNotALedger(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	work := t.TempDir()
	git(t, work, "init", "--quiet", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "--quiet", "-m", "x")
	lp := filepath.Join(t.TempDir(), "pantry.git")

	_, err := SetUp(ctx, work, lp, trueExe(t), time.Now())
	if err == nil {
		t.Fatal("a repo without issues/ and workflows/ must be refused")
	}
	if msg := err.Error(); strings.Contains(msg, lp) || !strings.Contains(msg, "no commits") {
		t.Fatalf("the message must say where init starts from, not name the removed ledger: %s", msg)
	}
	if _, err := os.Stat(lp); !os.IsNotExist(err) {
		t.Fatal("the half-made ledger must be removed")
	}
	if out, _ := exec.Command("git", "-C", work, "remote").Output(); strings.TrimSpace(string(out)) != "" {
		t.Fatal("the repo's remotes must be left alone")
	}
}

func TestSetUpWithoutOriginHasNoMirror(t *testing.T) {
	isolate(t)
	work := t.TempDir()
	git(t, work, "init", "--quiet")
	res, err := SetUp(context.Background(), work, filepath.Join(t.TempDir(), "p.git"), trueExe(t), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if res.Mirror != "" {
		t.Fatalf("no origin means no mirror, got %q", res.Mirror)
	}
}

func TestSetUpNeedsAGitRepo(t *testing.T) {
	isolate(t)
	if _, err := SetUp(context.Background(), t.TempDir(), filepath.Join(t.TempDir(), "p.git"), trueExe(t), time.Now()); err == nil || !strings.Contains(err.Error(), "git init") {
		t.Fatalf("want a hint to run git init, got %v", err)
	}
}

func TestSplitRemoteURL(t *testing.T) {
	tests := []struct {
		url               string
		host, owner, repo string
		ok                bool
	}{
		{"git@github.com:you/norman-pantry.git", "github.com", "you", "norman-pantry", true},
		{"https://github.com/you/norman-pantry.git", "github.com", "you", "norman-pantry", true},
		{"https://github.com/you/norman-pantry", "github.com", "you", "norman-pantry", true},
		{"ssh://git@github.com/you/norman-pantry.git", "github.com", "you", "norman-pantry", true},
		{"ssh://git@ghe.example.com:2222/org/pantry.git", "ghe.example.com", "org", "pantry", true},
		{"git@gitlab.com:group-a/team/pantry.git", "gitlab.com", "group-a/team", "pantry", true},
		{"/tmp/gh.git", "", "", "", false},
		{"git@host:../../../../tmp/pantry.git", "", "", "", false},
		{"https://host/you/./pantry", "", "", "", false},
		{"https://host/you//pantry", "", "", "", false},
		{"..:you/pantry", "", "", "", false},
	}
	for _, tt := range tests {
		host, owner, repo, ok := splitRemoteURL(tt.url)
		if host != tt.host || owner != tt.owner || repo != tt.repo || ok != tt.ok {
			t.Errorf("%s: got %q %q %q %v", tt.url, host, owner, repo, ok)
		}
	}
}

func TestDefaultLedgerPathFollowsOrigin(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	work := filepath.Join(t.TempDir(), "pantry")
	git(t, ".", "init", "--quiet", work)
	if got, _ := DefaultLedgerPath(ctx, work, "/base"); got != filepath.Join("/base", "local", "pantry.git") {
		t.Fatalf("without origin: %s", got)
	}
	git(t, work, "remote", "add", "origin", "git@github.com:you/norman-pantry.git")
	if got, _ := DefaultLedgerPath(ctx, work, "/base"); got != filepath.Join("/base", "github.com", "you", "norman-pantry.git") {
		t.Fatalf("with origin: %s", got)
	}
	git(t, work, "remote", "set-url", "origin", "git@host:../../../../tmp/pantry.git")
	if got, _ := DefaultLedgerPath(ctx, work, "/base"); got != filepath.Join("/base", "local", "pantry.git") {
		t.Fatalf("with dot segments: %s", got)
	}
	git(t, work, "remote", "set-url", "origin", "git@gitlab.com:group-a/team/pantry.git")
	if got, _ := DefaultLedgerPath(ctx, work, "/base"); got != filepath.Join("/base", "gitlab.com", "group-a", "team", "pantry.git") {
		t.Fatalf("with a nested namespace: %s", got)
	}
}

func TestRestoreOriginWorksAfterCancel(t *testing.T) {
	isolate(t)
	work := t.TempDir()
	git(t, work, "init", "--quiet")
	git(t, work, "remote", "add", "origin", "git@github.com:you/pantry.git")
	saved := git(t, work, "config", "--get-regexp", `^remote\.origin\.`)
	git(t, work, "remote", "set-url", "origin", "/somewhere/else.git")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	restoreOrigin(ctx, work, saved)
	if got := git(t, work, "config", "--get-regexp", `^remote\.origin\.`); got != saved {
		t.Fatalf("origin is\n%s\nwant\n%s", got, saved)
	}
}
