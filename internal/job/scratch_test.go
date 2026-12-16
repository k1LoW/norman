package job

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRemoveScratchKeepsStepsAndRemovesReadOnlyTrees(t *testing.T) {
	p := Paths{State: t.TempDir()}
	dir := p.JobDir("j")
	write := func(rel, content string) {
		t.Helper()
		f := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("steps/0/result.json", "{}")
	write("steps/0/report.html", "<p>")
	write("target/x", "12345")
	write("gomod/pkg@v1/a.go", "package a")
	write("note.txt", "abc")
	// A Go module cache leaves its directories without write permission.
	ro := []string{filepath.Join(dir, "gomod", "pkg@v1"), filepath.Join(dir, "gomod")}
	for _, d := range ro {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, d := range ro {
			_ = os.Chmod(d, 0o755)
		}
	})
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	scratch, steps, err := p.DiskUsage("j")
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(len("12345") + len("package a") + len("abc")); scratch != want {
		t.Fatalf("scratch bytes: got %d, want %d", scratch, want)
	}
	if want := int64(len("{}") + len("<p>")); steps != want {
		t.Fatalf("steps bytes: got %d, want %d", steps, want)
	}

	if err := p.RemoveScratch("j"); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("the job directory itself must stay: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "steps" {
		t.Fatalf("only steps/ must be left, got %v", entries)
	}
	for _, f := range []string{"steps/0/result.json", "steps/0/report.html"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Fatalf("%s must be kept: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(outside, "f")); err != nil {
		t.Fatalf("a symlink's target must not be removed: %v", err)
	}
	if err := p.RemoveScratch("j"); err != nil {
		t.Fatalf("removing again must succeed: %v", err)
	}
	if scratch, _, _ := p.DiskUsage("j"); scratch != 0 {
		t.Fatalf("scratch bytes after removal: %d", scratch)
	}
}

func TestRemoveScratchOfAMissingJobDir(t *testing.T) {
	p := Paths{State: t.TempDir()}
	if err := p.RemoveScratch("gone"); err != nil {
		t.Fatalf("a missing job directory is not an error: %v", err)
	}
	if _, _, err := p.DiskUsage("gone"); err == nil {
		t.Fatal("the size of a missing job directory must be an error")
	}
}

func TestRemoveScratchRefusesAnIDThatIsNotOneJob(t *testing.T) {
	p := Paths{State: t.TempDir()}
	keep := filepath.Join(p.JobDir("other"), "x")
	if err := os.MkdirAll(filepath.Dir(keep), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keep, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", ".", "..", "other/.."} {
		if err := p.RemoveScratch(id); err == nil {
			t.Fatalf("id %q must be refused", id)
		}
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("another job's files must be kept: %v", err)
	}
}

func TestDiskUsageCountsAHardLinkedFileOnce(t *testing.T) {
	p := Paths{State: t.TempDir()}
	dir := p.JobDir("j")
	deps := filepath.Join(dir, "target", "debug", "deps")
	if err := os.MkdirAll(deps, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deps, "bin"), make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(deps, "bin"), filepath.Join(dir, "target", "debug", "bin")); err != nil {
		t.Fatal(err)
	}
	if scratch, _, err := p.DiskUsage("j"); err != nil || scratch != 1000 {
		t.Fatalf("scratch = %d, %v; want 1000", scratch, err)
	}
}

func TestRemoveScratchOfAJobDirWithoutWritePermission(t *testing.T) {
	p := Paths{State: t.TempDir()}
	dir := p.JobDir("j")
	if err := os.MkdirAll(filepath.Join(dir, "target"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "big"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if err := p.RemoveScratch("j"); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("left: %v", entries)
	}
}

func TestRemoveScratchKeepsLinkedWorktrees(t *testing.T) {
	p := Paths{State: t.TempDir()}
	dir := p.JobDir("j")
	repo := t.TempDir()
	wt := filepath.Join(dir, "nest", "wt")
	for _, args := range [][]string{
		{"init", "-q", repo},
		{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init"},
		{"-C", repo, "worktree", "add", "-q", "-b", "b", wt},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(wt, "work"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "nest", "junk")
	if err := os.WriteFile(other, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "target"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := p.RemoveScratch("j"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(wt, "work")); err != nil {
		t.Fatalf("uncommitted work in a worktree must survive: %v", err)
	}
	for _, gone := range []string{other, filepath.Join(dir, "target")} {
		if _, err := os.Stat(gone); err == nil {
			t.Fatalf("%s must be removed", gone)
		}
	}
	if out, err := exec.Command("git", "-C", repo, "worktree", "list", "--porcelain").CombinedOutput(); err != nil || strings.Contains(string(out), "prunable") {
		t.Fatalf("no stale registration: %v %s", err, out)
	}
}

func addWorktree(t *testing.T, repo, wt string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-q", repo},
		{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init"},
		{"-C", repo, "worktree", "add", "-q", "-b", "b", wt},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(wt, "work"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveScratchRefusesAJobDirThatIsALink(t *testing.T) {
	p := Paths{State: t.TempDir()}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p.JobDir("j")), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, p.JobDir("j")); err != nil {
		t.Fatal(err)
	}
	if err := p.RemoveScratch("j"); err == nil {
		t.Fatal("a job directory that is a symlink must be refused")
	}
	if _, err := os.Stat(filepath.Join(outside, "f")); err != nil {
		t.Fatalf("the link's target must not be touched: %v", err)
	}
}

func TestRemoveScratchKeepsTheRepositoryHoldingAKeptWorktree(t *testing.T) {
	p := Paths{State: t.TempDir()}
	dir := p.JobDir("j")
	repo := filepath.Join(dir, "clone")
	wt := filepath.Join(repo, ".worktrees", "wt")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	addWorktree(t, repo, wt)
	if err := os.WriteFile(filepath.Join(dir, "junk"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.RemoveScratch("j"); err != nil {
		t.Fatal(err)
	}
	for _, kept := range []string{filepath.Join(repo, ".git", "HEAD"), filepath.Join(wt, "work")} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("%s must be kept: %v", kept, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "junk")); err == nil {
		t.Fatal("scratch outside the repository must be removed")
	}
	if out, err := exec.Command("git", "-C", repo, "worktree", "list", "--porcelain").CombinedOutput(); err != nil || strings.Contains(string(out), "prunable") {
		t.Fatalf("no stale registration: %v %s", err, out)
	}
}

func TestRemoveScratchKeepsAWorktreeWhoseMarkerCannotBeRead(t *testing.T) {
	p := Paths{State: t.TempDir()}
	dir := p.JobDir("j")
	wt := filepath.Join(dir, "wt")
	addWorktree(t, t.TempDir(), wt)
	marker := filepath.Join(wt, ".git")
	if err := os.Chmod(marker, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(marker, 0o600) })
	if err := p.RemoveScratch("j"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(wt, "work")); err != nil {
		t.Fatalf("a checkout whose marker cannot be read must be kept: %v", err)
	}
}

func TestRemoveScratchKeepsAWorktreeBelowAnUnreadableDirectory(t *testing.T) {
	p := Paths{State: t.TempDir()}
	dir := p.JobDir("j")
	hidden := filepath.Join(dir, "hidden")
	wt := filepath.Join(hidden, "wt")
	if err := os.MkdirAll(hidden, 0o755); err != nil {
		t.Fatal(err)
	}
	addWorktree(t, t.TempDir(), wt)
	if err := os.Chmod(hidden, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hidden, 0o755) })
	if err := p.RemoveScratch("j"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hidden, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(wt, "work")); err != nil {
		t.Fatalf("a checkout below an unreadable directory must be kept: %v", err)
	}
}

func TestDiskUsageReportsAFileSharedWithStepsAsSteps(t *testing.T) {
	p := Paths{State: t.TempDir()}
	dir := p.JobDir("j")
	for _, d := range []string{"build", "steps/0"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "steps", "0", "bin"), make([]byte, 500), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, "steps", "0", "bin"), filepath.Join(dir, "build", "bin")); err != nil {
		t.Fatal(err)
	}
	scratch, steps, err := p.DiskUsage("j")
	if err != nil || scratch != 0 || steps != 500 {
		t.Fatalf("scratch=%d steps=%d err=%v; want 0, 500", scratch, steps, err)
	}
}

func TestRemoveScratchKeepsAWorktreeInADirectoryThatCannotBeSearched(t *testing.T) {
	p := Paths{State: t.TempDir()}
	dir := p.JobDir("j")
	wt := filepath.Join(dir, "wt")
	addWorktree(t, t.TempDir(), wt)
	// Mode 0400 lets the directory be listed but not searched, so its .git cannot be looked up.
	if err := os.Chmod(wt, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(wt, 0o755) })
	if err := p.RemoveScratch("j"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(wt, "work")); err != nil {
		t.Fatalf("a checkout that cannot be searched must be kept: %v", err)
	}
}
