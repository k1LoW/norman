package gitx

import (
	"os"
	"os/exec"
	"path/filepath"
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
	// The git process dies on its own, as when something outside norman kills it.
	if err := r.reader.cmd.Process.Kill(); err != nil {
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
	read := func() *exec.Cmd {
		t.Helper()
		if got, ok, err := r.ReadFile(t.Context(), sha, "file"); err != nil || !ok || string(got) != "x" {
			t.Fatalf("ReadFile = %q, %v, %v", got, ok, err)
		}
		return r.reader.cmd
	}
	if first := read(); first == nil || read() != first {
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
