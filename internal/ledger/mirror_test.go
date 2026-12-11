package ledger

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

func TestHooksPassPathsLiterally(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "$(touch INJECTED) `touch INJECTED` it's.git")
	if err := os.MkdirAll(filepath.Join(dir, "hooks"), 0o750); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "args")
	exe := filepath.Join(t.TempDir(), "norman $(x)")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \""+out+"\"\n"), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}
	if err := WriteHooks(dir, exe); err != nil {
		t.Fatal(err)
	}
	run := exec.Command("sh", filepath.Join(dir, "hooks", "post-receive")) //nolint:gosec // a hook written by the test
	run.Dir = t.TempDir()
	if b, err := run.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	if got, _ := os.ReadFile(out); string(got) != "hook\npost-receive\n--ledger\n"+dir+"\n" {
		t.Fatalf("args %q", got)
	}
	if _, err := os.Stat(filepath.Join(run.Dir, "INJECTED")); err == nil {
		t.Fatal("the path was run as a command")
	}
}

func TestHooksFallBackToNormanOnPathWhenExeIsGone(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pantry.git")
	if err := os.MkdirAll(filepath.Join(dir, "hooks"), 0o750); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "args")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "norman"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \""+out+"\"\n"), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}
	if err := WriteHooks(dir, filepath.Join(t.TempDir(), "gone", "norman")); err != nil {
		t.Fatal(err)
	}
	run := exec.Command("sh", filepath.Join(dir, "hooks", "pre-receive")) //nolint:gosec // a hook written by the test
	run.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if b, err := run.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	if got, _ := os.ReadFile(out); string(got) != "hook\npre-receive\n--ledger\n"+dir+"\n" {
		t.Fatalf("args %q", got)
	}
}

func TestSyncHooksPointsStaleHooksAtExe(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pantry.git")
	if err := os.MkdirAll(filepath.Join(dir, "hooks"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := WriteHooks(dir, "/old/bin/norman"); err != nil {
		t.Fatal(err)
	}
	changed, err := SyncHooks(dir, "/new/bin/norman")
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("hooks that name another binary must be rewritten")
	}
	for _, h := range []string{"pre-receive", "post-receive"} {
		p := filepath.Join(dir, "hooks", h)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "'/new/bin/norman'") || strings.Contains(string(b), "/old/bin/norman") {
			t.Fatalf("%s %q", h, b)
		}
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm()&0o111 == 0 {
			t.Fatalf("%s is not executable", h)
		}
	}
	if changed, err := SyncHooks(dir, "/new/bin/norman"); err != nil || changed {
		t.Fatalf("hooks that already match must be left alone: %v %v", changed, err)
	}
}

func TestRepairHooksRewritesOnlyHooksWhoseNormanIsGone(t *testing.T) {
	working, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(t.TempDir(), "gone it's", "norman")
	oldFormat := func(exe, h, dir string) string {
		return "#!/bin/sh\nexec " + shellQuote(exe) + " hook " + h + " --ledger " + shellQuote(dir) + "\n"
	}
	tests := []struct {
		name    string
		write   func(dir string) error
		changed bool
	}{
		{"current hooks naming a removed norman", func(dir string) error { return WriteHooks(dir, gone) }, true},
		{"hooks from before the PATH fallback naming a removed norman", func(dir string) error {
			for _, h := range []string{"pre-receive", "post-receive"} {
				if err := os.WriteFile(filepath.Join(dir, "hooks", h), []byte(oldFormat(gone, h, dir)), 0o755); err != nil { //nolint:gosec // an executable test hook
					return err
				}
			}
			return nil
		}, true},
		{"hooks naming a working norman", func(dir string) error { return WriteHooks(dir, working) }, false},
		{"a missing hook", func(dir string) error {
			return os.Remove(filepath.Join(dir, "hooks", "post-receive"))
		}, false},
		{"hooks norman did not write", func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "hooks", "pre-receive"), []byte("#!/bin/sh\nexec /gone/custom\n"), 0o755) //nolint:gosec // an executable test hook
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "pantry.git")
			if err := os.MkdirAll(filepath.Join(dir, "hooks"), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := WriteHooks(dir, gone); err != nil {
				t.Fatal(err)
			}
			if err := tt.write(dir); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(filepath.Join(dir, "hooks", "pre-receive"))
			changed, err := RepairHooks(dir, "/new/bin/norman")
			if err != nil {
				t.Fatal(err)
			}
			if changed != tt.changed {
				t.Fatalf("changed %v, want %v", changed, tt.changed)
			}
			after, _ := os.ReadFile(filepath.Join(dir, "hooks", "pre-receive"))
			if tt.changed && !strings.Contains(string(after), "'/new/bin/norman'") {
				t.Fatalf("hook %q", after)
			}
			if !tt.changed && string(after) != string(before) {
				t.Fatalf("hook rewritten: %q", after)
			}
		})
	}
}

func TestSyncHooksNeverLeavesAPartialHook(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pantry.git")
	if err := os.MkdirAll(filepath.Join(dir, "hooks"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := WriteHooks(dir, "/old/bin/norman"); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "hooks", "pre-receive")
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	// A push that already opened the hook keeps reading a whole script.
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := SyncHooks(dir, "/new/bin/norman"); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("the open hook changed under its reader: %q", got)
	}
	ents, err := os.ReadDir(filepath.Join(dir, "hooks"))
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range ents {
		if strings.HasPrefix(ent.Name(), ".") {
			t.Fatalf("left %s behind", ent.Name())
		}
	}
}
