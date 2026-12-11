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
	const newExe = "/new/bin/norman"
	current := func(exe string) func(dir, h string) string {
		return func(dir, h string) string { return hookScript(dir, exe, h) }
	}
	legacy := func(exe string) func(dir, h string) string {
		return func(dir, h string) string {
			return "#!/bin/sh\nexec " + shellQuote(exe) + " hook " + h + " --ledger " + shellQuote(dir) + "\n"
		}
	}
	fixed := func(script string) func(dir, h string) string {
		return func(string, string) string { return script }
	}
	tests := []struct {
		name string
		// pre and post give each hook's content; nil leaves the hook missing.
		pre, post func(dir, h string) string
		// rewritten tells, per hook, whether it must end up naming newExe.
		preRewritten, postRewritten bool
	}{
		{"current hooks naming a removed norman", current(gone), current(gone), true, true},
		{"hooks from before the PATH fallback naming a removed norman", legacy(gone), legacy(gone), true, true},
		{"hooks naming a working norman", current(working), current(working), false, false},
		{"a sync interrupted after the first hook", current(working), current(gone), false, true},
		{"a missing hook next to a stale one", nil, current(gone), false, true},
		{"a custom hook with an exe line", fixed("#!/bin/sh\nexe='/removed/custom-validator'\nexec \"$exe\" --strict\n"), current(gone), false, true},
		{"a custom hook with an exec line", fixed("#!/bin/sh\nexec /gone/custom\n"), current(gone), false, true},
		{"hooks written for another ledger", func(_, h string) string { return hookScript("/other.git", gone, h) }, current(gone), false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "pantry.git")
			if err := os.MkdirAll(filepath.Join(dir, "hooks"), 0o750); err != nil {
				t.Fatal(err)
			}
			before := map[string]string{}
			for h, f := range map[string]func(dir, h string) string{"pre-receive": tt.pre, "post-receive": tt.post} {
				if f == nil {
					continue
				}
				before[h] = f(dir, h)
				if err := os.WriteFile(filepath.Join(dir, "hooks", h), []byte(before[h]), 0o755); err != nil { //nolint:gosec // an executable test hook
					t.Fatal(err)
				}
			}
			changed, err := RepairHooks(dir, newExe)
			if err != nil {
				t.Fatal(err)
			}
			if want := tt.preRewritten || tt.postRewritten; changed != want {
				t.Fatalf("changed %v, want %v", changed, want)
			}
			for h, rewritten := range map[string]bool{"pre-receive": tt.preRewritten, "post-receive": tt.postRewritten} {
				after, err := os.ReadFile(filepath.Join(dir, "hooks", h))
				switch {
				case rewritten:
					if string(after) != hookScript(dir, newExe, h) {
						t.Fatalf("%s %q, want it to name %s", h, after, newExe)
					}
				case before[h] == "":
					if err == nil {
						t.Fatalf("a missing %s was created: %q", h, after)
					}
				case string(after) != before[h]:
					t.Fatalf("%s rewritten: %q", h, after)
				}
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

func TestSyncHooksLeavesHooksNormanDidNotWrite(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pantry.git")
	if err := os.MkdirAll(filepath.Join(dir, "hooks"), 0o750); err != nil {
		t.Fatal(err)
	}
	custom := "#!/bin/sh\nexe='/old/bin/norman'\nexec \"$exe\" hook pre-receive --ledger " + shellQuote(dir) + " && ./extra-check\n"
	if err := os.WriteFile(filepath.Join(dir, "hooks", "pre-receive"), []byte(custom), 0o755); err != nil { //nolint:gosec // an executable test hook
		t.Fatal(err)
	}
	changed, err := SyncHooks(dir, "/new/bin/norman")
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("a custom hook and a missing hook must be left alone")
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "hooks", "pre-receive")); string(got) != custom {
		t.Fatalf("custom hook rewritten: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "hooks", "post-receive")); err == nil {
		t.Fatal("a missing hook was created")
	}
}

func TestRepairHooksThroughAnotherPathToTheLedger(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "data", "pantry.git")
	if err := os.MkdirAll(filepath.Join(real, "hooks"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "data"), filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	if err := WriteHooks(real, filepath.Join(base, "gone", "norman")); err != nil {
		t.Fatal(err)
	}
	changed, err := RepairHooks(filepath.Join(base, "link", "pantry.git"), "/new/bin/norman")
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("hooks of the same ledger opened through a symlink must be repaired")
	}
	for _, h := range []string{"pre-receive", "post-receive"} {
		got, _ := os.ReadFile(filepath.Join(real, "hooks", h))
		if string(got) != hookScript(real, "/new/bin/norman", h) {
			t.Fatalf("%s %q, want it to name the new norman and keep the ledger path it had", h, got)
		}
	}
}

func TestHooksCountAsExecutableOnlyWhenThisUserMayRunThem(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pantry.git")
	if err := os.MkdirAll(filepath.Join(dir, "hooks"), 0o750); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "norman")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}
	if err := WriteHooks(dir, exe); err != nil {
		t.Fatal(err)
	}
	// Execute bits for the group and others only: git, run as the owner, skips such a hook.
	p := filepath.Join(dir, "hooks", "pre-receive")
	if err := os.Chmod(p, 0o611); err != nil {
		t.Fatal(err)
	}
	changed, err := SyncHooks(dir, exe)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("a hook the owner cannot run must be rewritten")
	}
	if !executable(p) {
		t.Fatal("the rewritten hook is not executable")
	}

	if err := os.Chmod(exe, 0o611); err != nil {
		t.Fatal(err)
	}
	changed, err = RepairHooks(dir, "/new/bin/norman")
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("hooks naming a norman this user cannot run must be repaired")
	}
	if got, _ := os.ReadFile(p); string(got) != hookScript(dir, "/new/bin/norman", "pre-receive") {
		t.Fatalf("pre-receive %q", got)
	}
}

func TestRepairHooksWithNewlinesInPaths(t *testing.T) {
	for _, legacyFormat := range []bool{false, true} {
		dir := filepath.Join(t.TempDir(), "pan\ntry's.git")
		if err := os.MkdirAll(filepath.Join(dir, "hooks"), 0o750); err != nil {
			t.Fatal(err)
		}
		gone := filepath.Join(t.TempDir(), "gone\nnorman")
		for _, h := range []string{"pre-receive", "post-receive"} {
			script := hookScript(dir, gone, h)
			if legacyFormat {
				script = legacyHookScript(dir, gone, h)
			}
			if err := os.WriteFile(filepath.Join(dir, "hooks", h), []byte(script), 0o755); err != nil { //nolint:gosec // an executable test hook
				t.Fatal(err)
			}
		}
		changed, err := RepairHooks(dir, "/new/bin/norman")
		if err != nil {
			t.Fatal(err)
		}
		if !changed {
			t.Fatalf("legacy %v: hooks whose paths hold a newline must be repaired", legacyFormat)
		}
		for _, h := range []string{"pre-receive", "post-receive"} {
			if got, _ := os.ReadFile(filepath.Join(dir, "hooks", h)); string(got) != hookScript(dir, "/new/bin/norman", h) {
				t.Fatalf("legacy %v: %s %q", legacyFormat, h, got)
			}
		}
	}
}
