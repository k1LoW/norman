// Package gitx wraps the git plumbing commands norman uses on the bare ledger repo.
package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const ZeroSHA = "0000000000000000000000000000000000000000"

var ErrRefConflict = errors.New("ref was updated concurrently")

type Repo struct {
	Dir string
	// Env is appended to every git invocation. pre-receive sets the quarantine variables here.
	Env []string

	reader reader
	memo   memo
}

func Open(dir string) *Repo { return &Repo{Dir: dir} }

type Error struct {
	Args   []string
	Stderr string
	Err    error
}

func (e *Error) Error() string {
	return fmt.Sprintf("git %s: %v: %s", strings.Join(e.Args, " "), e.Err, e.Stderr)
}

func (e *Error) Unwrap() error { return e.Err }

func (r *Repo) Git(ctx context.Context, args ...string) (string, error) {
	out, err := r.run(ctx, nil, nil, args...)
	return strings.TrimRight(string(out), "\n"), err
}

func (r *Repo) IsBare(ctx context.Context) bool {
	out, err := r.Git(ctx, "rev-parse", "--is-bare-repository")
	return err == nil && out == "true"
}

// Resolve returns the object a ref points to, or "" when the ref does not exist.
func (r *Repo) Resolve(ctx context.Context, ref string) (string, error) {
	if o, ok := r.read(ctx, "info", ref+"^{commit}"); ok {
		return o.sha, nil
	}
	out, err := r.run(ctx, nil, nil, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		var ge *Error
		if errors.As(err, &ge) && ge.Stderr == "" {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// ReadFile reads path at the given commit. ok is false when the path does not exist.
func (r *Repo) ReadFile(ctx context.Context, commit, path string) (data []byte, ok bool, err error) {
	if o, ok := r.read(ctx, "contents", commit+":"+path); ok && (o.sha == "" || o.typ == "blob") {
		return o.data, o.sha != "", nil
	}
	out, err := r.run(ctx, nil, nil, "cat-file", "blob", commit+":"+path)
	if err != nil {
		if exists, _ := r.Exists(ctx, commit, path); !exists {
			return nil, false, nil
		}
		return nil, false, err
	}
	return out, true, nil
}

func (r *Repo) Exists(ctx context.Context, commit, path string) (bool, error) {
	if o, ok := r.read(ctx, "info", commit+":"+path); ok {
		return o.sha != "", nil
	}
	_, err := r.run(ctx, nil, nil, "cat-file", "-e", commit+":"+path)
	return err == nil, nil
}

type TreeEntry struct {
	Mode, Type, SHA, Path string
}

// ListTree lists entries under dir at commit (recursively when recursive is true).
func (r *Repo) ListTree(ctx context.Context, commit, dir string, recursive bool) ([]TreeEntry, error) {
	args := []string{"ls-tree", "-z"}
	if recursive {
		args = append(args, "-r")
	}
	spec := commit
	if dir != "" {
		args = append(args, "--full-tree", commit, "--", strings.TrimSuffix(dir, "/")+"/")
	} else {
		args = append(args, spec)
	}
	// The tree can be gone while the commit is still there, so a kept list needs both.
	listed := commit + "^{tree}"
	if dir != "" {
		listed = commit + ":" + strings.TrimSuffix(dir, "/")
	}
	var out []byte
	var err error
	if o, ok := r.read(ctx, "info", listed); ok && o.sha != "" {
		out, err = r.runAt(ctx, []string{commit}, args...)
	} else {
		out, err = r.run(ctx, nil, nil, args...)
	}
	if err != nil {
		return nil, err
	}
	var entries []TreeEntry
	for rec := range strings.SplitSeq(string(out), "\x00") {
		if rec == "" {
			continue
		}
		meta, path, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		f := strings.Fields(meta)
		if len(f) != 3 {
			continue
		}
		entries = append(entries, TreeEntry{Mode: f[0], Type: f[1], SHA: f[2], Path: path})
	}
	return entries, nil
}

func (r *Repo) HashObject(ctx context.Context, data []byte) (string, error) {
	out, err := r.run(ctx, data, nil, "hash-object", "-w", "--stdin")
	return strings.TrimSpace(string(out)), err
}

// Change is one file operation for BuildTree. A nil Data with Delete set removes the path.
type Change struct {
	Path   string
	Data   []byte
	Delete bool
}

// BuildTree applies changes on top of base's tree and writes a new tree. It uses a throwaway
// GIT_INDEX_FILE so it never contends with any other index lock.
func (r *Repo) BuildTree(ctx context.Context, base string, changes []Change) (string, error) {
	f, err := os.CreateTemp("", "norman-index-*")
	if err != nil {
		return "", err
	}
	idx := f.Name()
	f.Close()
	os.Remove(idx)
	defer os.Remove(idx)
	env := []string{"GIT_INDEX_FILE=" + idx}
	if base != "" {
		if _, err := r.run(ctx, nil, env, "read-tree", base); err != nil {
			return "", err
		}
	} else {
		if _, err := r.run(ctx, nil, env, "read-tree", "--empty"); err != nil {
			return "", err
		}
	}
	var info bytes.Buffer
	for _, c := range changes {
		p := strings.TrimPrefix(filepath.ToSlash(c.Path), "/")
		if c.Delete {
			fmt.Fprintf(&info, "0 %s\t%s\n", ZeroSHA, p)
			continue
		}
		sha, err := r.HashObject(ctx, c.Data)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&info, "100644 %s\t%s\n", sha, p)
	}
	if info.Len() > 0 {
		if _, err := r.run(ctx, info.Bytes(), env, "update-index", "--index-info"); err != nil {
			return "", err
		}
	}
	out, err := r.run(ctx, nil, env, "write-tree")
	return strings.TrimSpace(string(out)), err
}

const (
	authorName  = "norman"
	authorEmail = "norman@localhost"
)

// CommitTree creates a commit with an explicit timestamp so that timestamps written into the
// issue body can match the commit time exactly.
func (r *Repo) CommitTree(ctx context.Context, tree string, parents []string, msg string, at time.Time) (string, error) {
	args := []string{"commit-tree", "--no-gpg-sign", tree}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	date := fmt.Sprintf("%d %s", at.Unix(), at.Format("-0700"))
	env := []string{
		"GIT_AUTHOR_NAME=" + authorName, "GIT_AUTHOR_EMAIL=" + authorEmail, "GIT_AUTHOR_DATE=" + date,
		"GIT_COMMITTER_NAME=" + authorName, "GIT_COMMITTER_EMAIL=" + authorEmail, "GIT_COMMITTER_DATE=" + date,
	}
	out, err := r.run(ctx, []byte(msg), env, args...)
	return strings.TrimSpace(string(out)), err
}

// UpdateRef moves ref to newSHA only if it currently points to oldSHA ("" means the ref must
// not exist). A lost race returns ErrRefConflict.
func (r *Repo) UpdateRef(ctx context.Context, ref, newSHA, oldSHA string) error {
	if oldSHA == "" {
		oldSHA = ZeroSHA
	}
	_, err := r.run(ctx, nil, nil, "update-ref", "-m", "norman", ref, newSHA, oldSHA)
	if err != nil {
		cur, rerr := r.Resolve(ctx, ref)
		if rerr == nil && cur != oldSHA && (cur != "" || oldSHA != ZeroSHA) {
			return fmt.Errorf("%w: %s", ErrRefConflict, ref)
		}
		return err
	}
	return nil
}

func (r *Repo) DeleteRef(ctx context.Context, ref, oldSHA string) error {
	_, err := r.run(ctx, nil, nil, "update-ref", "-d", ref, oldSHA)
	if err != nil {
		cur, _ := r.Resolve(ctx, ref)
		if cur != oldSHA {
			return fmt.Errorf("%w: %s", ErrRefConflict, ref)
		}
	}
	return err
}

type Ref struct {
	Name, SHA string
}

func (r *Repo) ForEachRef(ctx context.Context, patterns ...string) ([]Ref, error) {
	args := append([]string{"for-each-ref", "--format=%(objectname) %(refname)"}, patterns...)
	out, err := r.Git(ctx, args...)
	if err != nil {
		return nil, err
	}
	var refs []Ref
	for l := range strings.SplitSeq(out, "\n") {
		sha, name, ok := strings.Cut(l, " ")
		if ok {
			refs = append(refs, Ref{Name: name, SHA: sha})
		}
	}
	return refs, nil
}

// MergeTree computes the merged tree of two commits. conflict is true when they do not merge
// cleanly.
func (r *Repo) MergeTree(ctx context.Context, a, b string) (tree string, conflict bool, err error) {
	out, err := r.run(ctx, nil, nil, "merge-tree", "--write-tree", "--no-messages", a, b)
	first, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return first, true, nil
		}
		return "", false, err
	}
	return first, false, nil
}

type Commit struct {
	SHA     string
	Parents []string
	Time    time.Time
	Message string
}

// Log returns commits reachable from rev (in topological, oldest-first order), optionally only
// those whose message contains grep as a fixed string.
func (r *Repo) Log(ctx context.Context, rev, grep string, firstParent bool) ([]Commit, error) {
	args := []string{"log", "--reverse", "--topo-order", "-z", "--format=%H%x01%P%x01%ct%x01%cI%x01%B"}
	if firstParent {
		args = append(args, "--first-parent")
	}
	if grep != "" {
		args = append(args, "--fixed-strings", "--grep="+grep)
	}
	args = append(args, rev, "--")
	out, err := r.runAt(ctx, []string{rev}, args...)
	if err != nil {
		return nil, err
	}
	var cs []Commit
	for rec := range strings.SplitSeq(string(out), "\x00") {
		if strings.TrimSpace(rec) == "" {
			continue
		}
		f := strings.SplitN(rec, "\x01", 5)
		if len(f) != 5 {
			continue
		}
		t, err := time.Parse(time.RFC3339, f[3])
		if err != nil {
			sec, _ := strconv.ParseInt(f[2], 10, 64)
			t = time.Unix(sec, 0)
		}
		var parents []string
		if f[1] != "" {
			parents = strings.Fields(f[1])
		}
		cs = append(cs, Commit{SHA: strings.TrimSpace(f[0]), Parents: parents, Time: t, Message: f[4]})
	}
	return cs, nil
}

func (r *Repo) CommitInfo(ctx context.Context, sha string) (Commit, error) {
	out, err := r.runAt(ctx, []string{sha}, "show", "-s", "--format=%H%x01%P%x01%cI%x01%B", sha)
	if err != nil {
		return Commit{}, err
	}
	f := strings.SplitN(strings.TrimRight(string(out), "\n"), "\x01", 4)
	if len(f) != 4 {
		return Commit{}, fmt.Errorf("unexpected commit format for %s", sha)
	}
	t, _ := time.Parse(time.RFC3339, f[2])
	return Commit{SHA: f[0], Parents: strings.Fields(f[1]), Time: t, Message: f[3]}, nil
}

// IsAncestor reports whether a is an ancestor of b.
func (r *Repo) IsAncestor(ctx context.Context, a, b string) bool {
	_, err := r.runAt(ctx, []string{a, b}, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

// DiffNames lists paths changed between two commits (old may be "" for a root).
func (r *Repo) DiffNames(ctx context.Context, oldSHA, newSHA string) ([]string, error) {
	var out string
	var err error
	if oldSHA == "" || oldSHA == ZeroSHA {
		out, err = r.Git(ctx, "ls-tree", "-r", "--name-only", newSHA)
	} else {
		out, err = r.Git(ctx, "diff", "--name-only", "--no-renames", oldSHA, newSHA)
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for l := range strings.SplitSeq(out, "\n") {
		if l != "" {
			names = append(names, l)
		}
	}
	return names, nil
}

func (r *Repo) run(ctx context.Context, stdin []byte, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(), "GIT_DIR="+r.Dir)
	cmd.Env = append(cmd.Env, r.Env...)
	cmd.Env = append(cmd.Env, env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), &Error{Args: args, Stderr: strings.TrimSpace(stderr.String()), Err: err}
	}
	return stdout.Bytes(), nil
}
