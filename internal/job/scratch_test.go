package job

import (
	"os"
	"path/filepath"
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
