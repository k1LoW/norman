package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func newRepo(t *testing.T) *Repo {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "r.git")
	if out, err := exec.Command("git", "init", "--quiet", "--bare", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	r := Open(dir)
	t.Cleanup(r.Close)
	return r
}

// keepsGit reports whether the git of this machine lets one be kept for reads. An older one, as
// before 2.42, does not name its config files.
func keepsGit(t *testing.T) bool {
	t.Helper()
	err := exec.Command("git", "var", "GIT_CONFIG_GLOBAL").Run()
	var ee *exec.ExitError
	return !errors.As(err, &ee) || ee.ExitCode() != 129
}

func commit(t *testing.T, r *Repo, parent, msg string, changes ...Change) string {
	t.Helper()
	var parents []string
	if parent != "" {
		parents = []string{parent}
	}
	tree, err := r.BuildTree(t.Context(), parent, changes)
	if err != nil {
		t.Fatal(err)
	}
	sha, err := r.CommitTree(t.Context(), tree, parents, msg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

func TestReadsSeeWhatAnotherProcessWrote(t *testing.T) {
	const ref = "refs/heads/main"
	r := newRepo(t)
	other := Open(r.Dir)
	t.Cleanup(other.Close)

	resolve := func(want string) {
		t.Helper()
		if got, err := r.Resolve(t.Context(), ref); err != nil || got != want {
			t.Fatalf("Resolve = %q, %v; want %q", got, err, want)
		}
	}
	messages := func(want int) {
		t.Helper()
		if cs, err := r.Log(t.Context(), ref, "", false); err != nil || len(cs) != want {
			t.Fatalf("Log = %d commits, %v; want %d", len(cs), err, want)
		}
	}
	resolve("")
	first := commit(t, other, "", "first")
	if err := other.UpdateRef(t.Context(), ref, first, ""); err != nil {
		t.Fatal(err)
	}
	resolve(first)
	messages(1)
	second := commit(t, other, first, "second")
	if err := other.UpdateRef(t.Context(), ref, second, first); err != nil {
		t.Fatal(err)
	}
	resolve(second)
	messages(2)
	// Moves the ref to packed-refs and the objects to a pack.
	if _, err := other.Git(t.Context(), "gc", "--quiet", "--prune=now"); err != nil {
		t.Fatal(err)
	}
	resolve(second)
	if err := other.DeleteRef(t.Context(), ref, second); err != nil {
		t.Fatal(err)
	}
	resolve("")
}

func TestResolveTellsABrokenRefFromAMissingOne(t *testing.T) {
	r := newRepo(t)
	if err := os.WriteFile(filepath.Join(r.Dir, "refs", "heads", "broken"), []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if sha, err := r.Resolve(t.Context(), "refs/heads/missing"); sha != "" || err != nil {
			t.Errorf("Resolve of a missing ref = %q, %v", sha, err)
		}
		if sha, err := r.Resolve(t.Context(), "refs/heads/broken"); err == nil {
			t.Errorf("Resolve of a broken ref = %q; want an error", sha)
		}
	}
}

func TestReadFile(t *testing.T) {
	r := newRepo(t)
	files := map[string]string{"empty": "", "a b.txt": "no newline", "dir/bin": "\x00\n\nx missing\n"}
	var changes []Change
	for p, c := range files {
		changes = append(changes, Change{Path: p, Data: []byte(c)})
	}
	sha := commit(t, r, "", "files", changes...)

	check := func() {
		t.Helper()
		for p, want := range files {
			if got, ok, err := r.ReadFile(t.Context(), sha, p); err != nil || !ok || string(got) != want {
				t.Errorf("ReadFile(%q) = %q, %v, %v; want %q", p, got, ok, err, want)
			}
		}
		if _, ok, err := r.ReadFile(t.Context(), sha, "nothing"); ok || err != nil {
			t.Errorf("ReadFile of a missing path = %v, %v", ok, err)
		}
		if _, ok, err := r.ReadFile(t.Context(), sha, "dir"); ok || err == nil {
			t.Errorf("ReadFile of a directory = %v, %v; want an error", ok, err)
		}
	}
	check()
	r.Close()
	check()
	if !keepsGit(t) {
		return
	}
	// The git process dies on its own, as when something outside norman kills it.
	if err := r.reader.git.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestReadsKeepOneGitThatWarnsAsItStarts(t *testing.T) {
	r := newRepo(t)
	sha := commit(t, r, "", "files", Change{Path: "file", Data: []byte("x")})
	config := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(config, []byte("[core]\n\tfsyncObjectFiles = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.Env = []string{"GIT_CONFIG_GLOBAL=" + config}
	read := func() *batch {
		t.Helper()
		if got, ok, err := r.ReadFile(t.Context(), sha, "file"); err != nil || !ok || string(got) != "x" {
			t.Fatalf("ReadFile = %q, %v, %v", got, ok, err)
		}
		return r.reader.git
	}
	if first := read(); (first != nil) != keepsGit(t) || read() != first {
		t.Error("the git kept for reads was given up")
	}
}

func TestReadsDoNotTakeANameForAShorterOne(t *testing.T) {
	r := newRepo(t)
	sha := commit(t, r, "", "files",
		Change{Path: "a", Data: []byte("plain")},
		Change{Path: "a\r", Data: []byte("with CR")},
		Change{Path: "b", Data: []byte("plain")})
	if got, ok, err := r.ReadFile(t.Context(), sha, "a\r"); err != nil || !ok || string(got) != "with CR" {
		t.Errorf("ReadFile = %q, %v, %v", got, ok, err)
	}
	for _, p := range []string{"b\r", "b\x00c"} {
		if ok, err := r.Exists(t.Context(), sha, p); err != nil || ok {
			t.Errorf("Exists(%q) = %v, %v", p, ok, err)
		}
	}
}

func TestReadsFailForARepositoryThatIsGone(t *testing.T) {
	const ref = "refs/heads/main"
	r := newRepo(t)
	sha := commit(t, r, "", "first", Change{Path: "file", Data: []byte("x")})
	if err := r.UpdateRef(t.Context(), ref, sha, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Log(t.Context(), sha, "", false); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Resolve(t.Context(), ref); err != nil || got != sha {
		t.Fatalf("Resolve = %q, %v", got, err)
	}
	if err := os.Rename(r.Dir, r.Dir+".away"); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Resolve(t.Context(), ref); err == nil {
		t.Errorf("Resolve = %q; want an error", got)
	}
	if cs, err := r.Log(t.Context(), sha, "", false); err == nil {
		t.Errorf("Log = %d commits; want an error", len(cs))
	}
	if err := os.Rename(r.Dir+".away", r.Dir); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Resolve(t.Context(), ref); err != nil || got != sha {
		t.Errorf("Resolve after it is back = %q, %v", got, err)
	}
}

func TestReadsSeeReplacedAndPrunedCommits(t *testing.T) {
	r := newRepo(t)
	first := commit(t, r, "", "first", Change{Path: "file", Data: []byte("x")})
	second := commit(t, r, first, "second")
	git := func(args ...string) {
		t.Helper()
		if _, err := r.Git(t.Context(), args...); err != nil {
			t.Fatal(err)
		}
	}
	logged := func(rev string, want int) {
		t.Helper()
		cs, err := r.Log(t.Context(), rev, "", false)
		if want == 0 && err == nil {
			t.Errorf("Log = %d commits; want an error", len(cs))
		} else if want != 0 && (err != nil || len(cs) != want) {
			t.Errorf("Log = %d commits, %v; want %d", len(cs), err, want)
		}
	}
	message := func(want string) {
		t.Helper()
		if c, err := r.CommitInfo(t.Context(), second); err != nil || strings.TrimSpace(c.Message) != want {
			t.Errorf("CommitInfo = %q, %v; want %q", c.Message, err, want)
		}
	}
	logged(second, 2)
	message("second")
	git("replace", second, first)
	logged(second, 1)
	message("first")
	// A replace ref that is packed is removed by rewriting packed-refs alone.
	git("pack-refs", "--all")
	message("first")
	git("replace", "-d", second)
	logged(second, 2)
	message("second")

	// A loose object.
	git("prune", "--expire=now")
	logged(second, 0)

	// A packed one, which the git kept for reads has open.
	third := commit(t, r, "", "third", Change{Path: "file", Data: []byte("y")})
	git("update-ref", "refs/heads/main", third)
	git("repack", "-adq")
	logged(third, 1)
	if ok, err := r.Exists(t.Context(), third, "file"); err != nil || !ok {
		t.Fatalf("Exists = %v, %v", ok, err)
	}
	git("update-ref", "-d", "refs/heads/main")
	git("-c", "gc.reflogExpire=now", "-c", "gc.reflogExpireUnreachable=now", "gc", "--quiet", "--prune=now")
	logged(third, 0)
	if ok, err := r.Exists(t.Context(), third, "file"); err != nil || ok {
		t.Errorf("Exists of a pruned commit = %v, %v", ok, err)
	}
}

func TestListTreeFailsForANestedTreeThatIsGone(t *testing.T) {
	r := newRepo(t)
	sha := commit(t, r, "", "files", Change{Path: "dir/sub/file", Data: []byte("x")})
	if es, err := r.ListTree(t.Context(), sha, "dir", true); err != nil || len(es) != 1 {
		t.Fatalf("ListTree = %v, %v", es, err)
	}
	tree, err := r.Git(t.Context(), "rev-parse", sha+":dir/sub")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(r.Dir, "objects", tree[:2], tree[2:])); err != nil {
		t.Fatal(err)
	}
	if es, err := r.ListTree(t.Context(), sha, "dir", true); err == nil {
		t.Errorf("ListTree = %v; want an error", es)
	}
}

func TestListTreeFailsForATreeThatIsGone(t *testing.T) {
	for _, tt := range []struct {
		dir, tree string
	}{
		{"", "^{tree}"},
		{"dir", ":dir"},
	} {
		t.Run(fmt.Sprintf("dir=%q", tt.dir), func(t *testing.T) {
			r := newRepo(t)
			sha := commit(t, r, "", "files", Change{Path: "dir/file", Data: []byte("x")})
			if es, err := r.ListTree(t.Context(), sha, tt.dir, true); err != nil || len(es) != 1 {
				t.Fatalf("ListTree = %v, %v", es, err)
			}
			tree, err := r.Git(t.Context(), "rev-parse", sha+tt.tree)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(r.Dir, "objects", tree[:2], tree[2:])); err != nil {
				t.Fatal(err)
			}
			if es, err := r.ListTree(t.Context(), sha, tt.dir, true); err == nil {
				t.Errorf("ListTree = %v; want an error", es)
			}
		})
	}
}

func TestReadFileFailsForADamagedBlob(t *testing.T) {
	r := newRepo(t)
	// Short enough that git's complaint about it is longer than the blob.
	sha := commit(t, r, "", "files", Change{Path: "file", Data: []byte(strings.Repeat("a", 40))})
	blob, err := r.Git(t.Context(), "rev-parse", sha+":file")
	if err != nil {
		t.Fatal(err)
	}
	object := filepath.Join(r.Dir, "objects", blob[:2], blob[2:])
	b, err := os.ReadFile(object)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)-1] ^= 0xff // the checksum
	if err := os.Chmod(object, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(object, b, 0o600); err != nil { //nolint:gosec // an object of the test repository
		t.Fatal(err)
	}
	for range 2 {
		if got, ok, err := r.ReadFile(t.Context(), sha, "file"); ok || err == nil {
			t.Errorf("ReadFile = %q, %v, %v; want an error", got, ok, err)
		}
	}
}

func TestReadsDoNotWaitWhenAnyRefExists(t *testing.T) {
	r := newRepo(t)
	sha := commit(t, r, "", "first")
	// A name the git kept for reads once asked for, expecting no answer but "missing".
	if err := r.UpdateRef(t.Context(), "refs/norman/startup", sha, ""); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if got, err := r.Resolve(ctx, "refs/norman/startup"); err != nil || got != sha {
		t.Errorf("Resolve = %q, %v; want %q", got, err, sha)
	}
}

// Each change is to a file that a running git does not read again, or to one that its output
// depends on.
func TestReadsAnswerAsAGitStartedForThem(t *testing.T) {
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, change := range map[string]func(t *testing.T, r *Repo, global, first, second string){
		"shallow": func(t *testing.T, r *Repo, _, _, second string) {
			write(t, filepath.Join(r.Dir, "shallow"), second+"\n")
		},
		"grafts": func(t *testing.T, r *Repo, _, _, second string) {
			write(t, filepath.Join(r.Dir, "info", "grafts"), second+"\n")
		},
		"global config": func(t *testing.T, _ *Repo, global, _, _ string) {
			write(t, global, "[core]\n\tuseReplaceRefs = false\n")
		},
		"replace ref written in place": func(t *testing.T, r *Repo, _, first, second string) {
			write(t, filepath.Join(r.Dir, "refs", "replace", second), second+"\n")
		},
		"removed ancestor": func(t *testing.T, r *Repo, _, first, _ string) {
			if err := os.Remove(filepath.Join(r.Dir, "objects", first[:2], first[2:])); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			global := filepath.Join(t.TempDir(), "gitconfig")
			write(t, global, "")
			r := newRepo(t)
			r.Env = []string{"GIT_CONFIG_GLOBAL=" + global}
			first := commit(t, r, "", "first", Change{Path: "file", Data: []byte("one")})
			second := commit(t, r, first, "second", Change{Path: "file", Data: []byte("two")})
			if name == "global config" || name == "replace ref written in place" {
				if _, err := r.Git(t.Context(), "replace", second, first); err != nil {
					t.Fatal(err)
				}
			}
			read := func(r *Repo) string {
				data, ok, err := r.ReadFile(t.Context(), second, "file")
				cs, lerr := r.Log(t.Context(), second, "", false)
				return fmt.Sprintf("%q %v %v, log of %d %v", data, ok, err != nil, len(cs), lerr != nil)
			}
			own := func() string {
				o := Open(r.Dir)
				o.Env = r.Env
				defer o.Close()
				return read(o)
			}
			before := read(r)
			change(t, r, global, first, second)
			want := own()
			if want == before {
				t.Fatalf("the change makes no difference: %s", want)
			}
			if got := read(r); got != want {
				t.Errorf("read = %s; want %s", got, want)
			}
		})
	}
}

func TestReadsSeeAnAlternateRemoved(t *testing.T) {
	other := newRepo(t)
	sha := commit(t, other, "", "files", Change{Path: "file", Data: []byte("x")})
	r := newRepo(t)
	alternates := filepath.Join(r.Dir, "objects", "info", "alternates")
	if err := os.WriteFile(alternates, []byte(filepath.Join(other.Dir, "objects")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.Exists(t.Context(), sha, "file"); err != nil || !ok {
		t.Fatalf("Exists = %v, %v", ok, err)
	}
	if err := os.Remove(alternates); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.Exists(t.Context(), sha, "file"); err != nil || ok {
		t.Errorf("Exists = %v, %v; want false", ok, err)
	}
}

func TestReadsKeepOneGitThatWarnsAtEveryLookup(t *testing.T) {
	r := newRepo(t)
	sha := commit(t, r, "", "files", Change{Path: "file", Data: []byte("x")})
	for _, ext := range []string{".idx", ".pack"} {
		p := filepath.Join(r.Dir, "objects", "pack", "pack-"+sha+ext)
		if err := os.WriteFile(p, []byte("garbage"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func() *batch {
		t.Helper()
		if got, ok, err := r.ReadFile(t.Context(), sha, "file"); err != nil || !ok || string(got) != "x" {
			t.Fatalf("ReadFile = %q, %v, %v", got, ok, err)
		}
		return r.reader.git
	}
	if first := read(); (first != nil) != keepsGit(t) || read() != first {
		t.Error("the git kept for reads was given up")
	}
}

func TestADroppedRepoLeavesNoGit(t *testing.T) {
	if !keepsGit(t) {
		t.Skip("no git is kept")
	}
	dir := newRepo(t).Dir
	git := func() *exec.Cmd {
		r := Open(dir)
		if _, err := r.Resolve(t.Context(), "refs/heads/main"); err != nil {
			t.Fatal(err)
		}
		return r.reader.git.cmd
	}()
	// The process is reaped by the cleanup, so waiting for it here would race with that.
	for range 100 {
		runtime.GC()
		if err := git.Process.Signal(syscall.Signal(0)); errors.Is(err, os.ErrProcessDone) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Error("the git kept for reads is still there")
}

func TestReadsFailForAConfigThatCannotBeRead(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads a file of any mode")
	}
	r := newRepo(t)
	sha := commit(t, r, "", "first")
	if err := r.UpdateRef(t.Context(), "refs/heads/main", sha, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Resolve(t.Context(), "refs/heads/main"); err != nil || got != sha {
		t.Fatalf("Resolve = %q, %v", got, err)
	}
	config := filepath.Join(r.Dir, "config")
	if err := os.Chmod(config, 0); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Resolve(t.Context(), "refs/heads/main"); err == nil {
		t.Errorf("Resolve = %q; want an error", got)
	}
}

func TestAReadStopsWaitingWhenItsContextIsDone(t *testing.T) {
	r := newRepo(t)
	// Another read that does not finish.
	if !r.reader.lock(t.Context()) {
		t.Fatal("cannot lock")
	}
	defer r.reader.unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		// What it answers is that of a git started with a done context, which is not the matter here.
		_, _ = r.Resolve(ctx, "HEAD")
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Resolve still waits")
	}
}

func TestReadsKeepNoGitForObjectsElsewhere(t *testing.T) {
	r := newRepo(t)
	sha := commit(t, r, "", "first")
	resolve := func() {
		t.Helper()
		if got, err := r.Resolve(t.Context(), sha); err != nil || got != sha {
			t.Fatalf("Resolve = %q, %v", got, err)
		}
	}
	resolve()
	if (r.reader.git != nil) != keepsGit(t) {
		t.Fatalf("a git is kept: %v", r.reader.git != nil)
	}
	r.Env = []string{"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + t.TempDir()}
	resolve()
	if r.reader.git != nil {
		t.Error("a git is kept")
	}
}

func TestReadsFailForAConfigOutsideTheRepositoryThatIsBroken(t *testing.T) {
	for _, tt := range []struct {
		name, broken string
	}{
		{"the global config", "global"},
		{"an included file", "included"},
		{"a file included by an included one", "nested"},
		{"a file that an include names before it is there", "absent"},
		{"a file included on a condition that does not hold", "unmet"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, content string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write("global", "[include]\n\tpath = included\n\tpath = absent\n[includeIf \"onbranch:other\"]\n\tpath = unmet\n")
			write("included", "[include]\n\tpath = nested\n")
			write("nested", "")
			write("unmet", "")
			r := newRepo(t)
			sha := commit(t, r, "", "first")
			r.Env = []string{"GIT_CONFIG_GLOBAL=" + filepath.Join(dir, "global")}
			if got, err := r.Resolve(t.Context(), sha); err != nil || got != sha {
				t.Fatalf("Resolve = %q, %v", got, err)
			}
			git := r.reader.git
			if (git != nil) != keepsGit(t) {
				t.Fatalf("a git is kept: %v", git != nil)
			}
			if _, err := r.Resolve(t.Context(), sha); err != nil || r.reader.git != git {
				t.Fatalf("the git is not kept: %v", err)
			}
			if tt.broken == "unmet" {
				// A new git does not read it, so the reader only has to start over.
				write(tt.broken, "[x]\n\ty = 1\n")
				if _, err := r.Resolve(t.Context(), sha); err != nil || keepsGit(t) && r.reader.git == git {
					t.Errorf("the git is still kept: %v", err)
				}
				return
			}
			write(tt.broken, "broken [\n")
			if got, err := r.Resolve(t.Context(), sha); err == nil {
				t.Errorf("Resolve = %q; want an error", got)
			}
		})
	}
}

func TestReadsFailForAPackThatCannotBeRead(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads a file of any mode")
	}
	r := newRepo(t)
	sha := commit(t, r, "", "files", Change{Path: "file", Data: []byte("x")})
	if err := r.UpdateRef(t.Context(), "refs/heads/main", sha, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Git(t.Context(), "repack", "-adq"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Git(t.Context(), "prune-packed", "-q"); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := r.ReadFile(t.Context(), sha, "file"); err != nil || !ok || string(got) != "x" {
		t.Fatalf("ReadFile = %q, %v, %v", got, ok, err)
	}
	packs, err := filepath.Glob(filepath.Join(r.Dir, "objects", "pack", "*.pack"))
	if err != nil || len(packs) != 1 {
		t.Fatalf("packs = %v, %v", packs, err)
	}
	if err := os.Chmod(packs[0], 0); err != nil {
		t.Fatal(err)
	}
	if got, ok, _ := r.ReadFile(t.Context(), sha, "file"); ok {
		t.Errorf("ReadFile = %q; want nothing", got)
	}
}

func TestReadsTellEveryGlobalConfigFile(t *testing.T) {
	home := t.TempDir()
	r := newRepo(t)
	// A value that reads like a line of the list of all variables.
	r.Env = []string{"HOME=" + home, "XDG_CONFIG_HOME=", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=x.y", "GIT_CONFIG_VALUE_0=1\nGIT_CONFIG_GLOBAL=/forged"}
	paths, known, err := r.configFiles(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !known {
		t.Skip("git does not name its config files")
	}
	for _, p := range []string{filepath.Join(home, ".gitconfig"), filepath.Join(home, ".config", "git", "config")} {
		if !slices.Contains(paths, p) {
			t.Errorf("configFiles = %q; want %s", paths, p)
		}
	}
	if slices.Contains(paths, "/forged") {
		t.Errorf("configFiles = %q", paths)
	}
	r.Env = []string{"HOME=" + home + "\nx"}
	if _, known, err := r.configFiles(t.Context()); err != nil || known {
		t.Errorf("configFiles with a newline in HOME: known = %v, %v", known, err)
	}
}

func TestReadsSeeAConfigThatChangesWhileItsFilesAreListed(t *testing.T) {
	r := newRepo(t)
	if _, known, err := r.configFiles(t.Context()); err != nil || !known {
		t.Skipf("git does not name its config files: %v", err)
	}
	sha := commit(t, r, "", "first")
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("global", "[include]\n\tpath = a\n", 0o600)
	write("next", "[include]\n\tpath = b\n", 0o600)
	write("a", "", 0o600)
	write("b", "", 0o600)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	// A git that switches the include right after it has first listed the config.
	write("git", fmt.Sprintf(`#!/bin/sh
%[1]q "$@"
s=$?
if [ "$1" = config ] && [ -e %[2]q ]; then mv %[2]q %[3]q; fi
exit $s
`, git, filepath.Join(dir, "next"), filepath.Join(dir, "global")), 0o700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	r.Env = []string{"GIT_CONFIG_GLOBAL=" + filepath.Join(dir, "global")}
	resolve := func() {
		t.Helper()
		if got, err := r.Resolve(t.Context(), sha); err != nil || got != sha {
			t.Fatalf("Resolve = %q, %v", got, err)
		}
	}
	resolve()
	resolve()
	write("b", "broken [\n", 0o600)
	if got, err := r.Resolve(t.Context(), sha); err == nil {
		t.Errorf("Resolve = %q; want an error", got)
	}
}
