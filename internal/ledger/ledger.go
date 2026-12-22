// Package ledger reads and writes the norman ledger, a bare git repo that is the only source of
// truth for issues and job history.
package ledger

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/k1LoW/norman/internal/gitx"
	"github.com/k1LoW/norman/internal/schema"
)

const (
	MainRef      = "refs/heads/main"
	JobsPrefix   = "refs/heads/jobs/"
	ClaimsPrefix = "refs/norman/claims/"
)

func JobRef(id string) string { return JobsPrefix + id }

// SubjectClaimRef is the claim ref for a workflow and a normalized subject; ok is false only for
// an empty subject.
func SubjectClaimRef(workflow, subject string) (string, bool) {
	if subject == "" {
		return "", false
	}
	base := ClaimsPrefix + "subjects/" + workflow + "/"
	if owner, repo, num, ok := SubjectParts(subject); ok && subject == owner+"/"+repo+"#"+num && refComponentOK(repo) && refComponentOK(owner) {
		return base + owner + "/" + repo + "/" + num, true
	}
	// Other subjects may hold anything a ref name cannot, and a comment of a PR nested under the
	// PR's ref would conflict with it as a directory. SubjectParts takes only owners that start
	// with a letter or digit, so _hash is never an owner.
	return fmt.Sprintf("%s_hash/%x", base, sha256.Sum256([]byte(subject))), true
}

// refComponentOK reports whether git takes a part of a GitHub subject, whose characters are
// already limited to letters, digits, "_", "." and "-", as a ref path component.
func refComponentOK(c string) bool {
	return !strings.HasPrefix(c, ".") && !strings.HasSuffix(c, ".") && !strings.HasSuffix(c, ".lock") && !strings.Contains(c, "..")
}

func WorktreeClaimRef(repo, branch string) string {
	return ClaimsPrefix + "worktrees/" + repo + "/" + branch
}

func ValidateFrontmatter(v any) error { return schema.ValidateIssue(v) }

type Ledger struct {
	Path string
	Repo *gitx.Repo
	// Now is the clock for commit times; tests replace it.
	Now func() time.Time
	Log *slog.Logger
	// Node names this machine when several machines share the ledger through its mirror. Empty
	// means the ledger is used from one machine only.
	Node string
	// claimMu, with the lock file lockClaims takes for other processes, keeps SweepClaims from
	// running while ClaimShared has pushed a claim and not yet written it here, which the sweep
	// would take for a claim left behind.
	claimMu sync.Mutex
	// fetchMu keeps the fetches of one process from writing the same tracking refs at once.
	fetchMu sync.Mutex
	// issuesMu, with the lock file of LockIssues, keeps the server from starting a job or
	// releasing a claim while a command changes an issue on main.
	issuesMu sync.Mutex
}

var ErrNotLedger = errors.New("not a norman ledger") //nostyle:repetition

// Open checks that path is a bare repo whose main tree has the ledger layout.
func Open(ctx context.Context, path string) (*Ledger, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	r := gitx.Open(abs)
	if !r.IsBare(ctx) {
		return nil, fmt.Errorf("%w: %s is not a bare git repository", ErrNotLedger, abs)
	}
	l := &Ledger{Path: abs, Repo: r, Now: time.Now, Log: slog.Default()}
	head, err := r.Resolve(ctx, MainRef)
	if err != nil {
		return nil, err
	}
	if head == "" {
		return nil, fmt.Errorf("%w: %s has no main branch", ErrNotLedger, abs)
	}
	for _, p := range []string{"issues", "workflows"} {
		if ok, _ := r.Exists(ctx, head, p); !ok {
			return nil, fmt.Errorf("%w: main of %s has no %s/", ErrNotLedger, abs, p)
		}
	}
	return l, nil
}

// Tx is one commit being prepared against the current head of a ref.
type Tx struct {
	l       *Ledger
	ctx     context.Context //nostyle:contexts
	Ref     string
	Head    string // "" when the ref does not exist yet
	Base    string // commit whose tree the changes apply to (Head, or the fork point)
	Time    time.Time
	changes []gitx.Change
	written map[string][]byte
	deleted map[string]bool
	event   *Event
	message string
	parents []string
}

func (tx *Tx) Context() context.Context { return tx.ctx }

// ReadFile reads a path as it will be after the changes staged so far.
func (tx *Tx) ReadFile(path string) ([]byte, bool, error) {
	if tx.deleted[path] {
		return nil, false, nil
	}
	if b, ok := tx.written[path]; ok {
		return b, true, nil
	}
	if tx.Base == "" {
		return nil, false, nil
	}
	return tx.l.Repo.ReadFile(tx.ctx, tx.Base, path)
}

func (tx *Tx) Put(path string, data []byte) {
	delete(tx.deleted, path)
	tx.written[path] = data
	tx.changes = append(tx.changes, gitx.Change{Path: path, Data: data})
}

func (tx *Tx) Delete(path string) {
	delete(tx.written, path)
	tx.deleted[path] = true
	tx.changes = append(tx.changes, gitx.Change{Path: path, Delete: true})
}

// Issue reads issue id at the base of the transaction.
func (tx *Tx) Issue(id string) (*Issue, error) {
	return tx.l.issueAt(tx.ctx, tx.Base, id, tx)
}

// PutIssue validates and stages an issue file at its Path.
func (tx *Tx) PutIssue(is *Issue) error {
	if err := is.Validate(); err != nil {
		return err
	}
	b, err := is.Marshal()
	if err != nil {
		return err
	}
	if is.Path == "" {
		is.Path = IssuePath(is.ID)
	}
	tx.Put(is.Path, b)
	return nil
}

// MoveIssue stages moving an issue file to a new path (used once, when it is archived as done).
func (tx *Tx) MoveIssue(is *Issue, newPath string) error {
	if is.Path != "" && is.Path != newPath {
		tx.Delete(is.Path)
	}
	is.Path = newPath
	return tx.PutIssue(is)
}

// SetEvent sets the event carried by this commit.
func (tx *Tx) SetEvent(e *Event) { tx.event = e }

// SetMessage sets the commit message for commits that carry no event (definitions, merges).
func (tx *Tx) SetMessage(m string) { tx.message = m }

func (tx *Tx) SetParents(p ...string) { tx.parents = p }

// ErrAbort lets a Tx function stop without committing and without being treated as a failure.
var ErrAbort = errors.New("aborted")

type CommitOptions struct {
	// CreateFrom is the commit a missing ref is created from (its tree is the base and it is the
	// parent). Without it, a missing ref is an error.
	CreateFrom string
	// MustNotExist creates the ref only when it does not exist yet.
	MustNotExist bool
}

const maxRetries = 30

// Commit runs fn against the current head of ref and commits the result with an expected-value
// update-ref. On a lost race it re-reads the head and runs fn again, so fn must decide from what
// it reads in tx whether the operation is still allowed.
func (l *Ledger) Commit(ctx context.Context, ref string, opts CommitOptions, fn func(tx *Tx) error) (string, error) {
	for range maxRetries {
		head, err := l.Repo.Resolve(ctx, ref)
		if err != nil {
			return "", err
		}
		if head != "" && opts.MustNotExist {
			return "", fmt.Errorf("%s already exists", ref)
		}
		base := head
		if head == "" {
			if opts.CreateFrom == "" {
				return "", fmt.Errorf("%s does not exist", ref)
			}
			base = opts.CreateFrom
		}
		tx := &Tx{
			l: l, ctx: ctx, Ref: ref, Head: head, Base: base,
			Time:    l.Now().Truncate(time.Second),
			written: map[string][]byte{}, deleted: map[string]bool{},
		}
		if err := fn(tx); err != nil {
			return "", err
		}
		sha, err := l.write(ctx, tx)
		if errors.Is(err, gitx.ErrRefConflict) {
			continue
		}
		return sha, err
	}
	return "", fmt.Errorf("gave up committing to %s after %d conflicts", ref, maxRetries)
}

// Claim takes a claim ref. It succeeds only when the ref does not exist yet. The claim points to
// a commit that names the job. A shared ledger takes the claim on the mirror too, and there a
// claim the job already holds counts as taken.
func (l *Ledger) Claim(ctx context.Context, ref, jobID string) (bool, error) {
	if l.Shared(ctx) {
		return l.ClaimShared(ctx, []string{ref}, jobID)
	}
	sha, err := l.claimCommit(ctx, jobID)
	if err != nil {
		return false, err
	}
	err = l.Repo.UpdateRef(ctx, ref, sha, "")
	if errors.Is(err, gitx.ErrRefConflict) {
		return false, nil
	}
	if err != nil {
		// update-ref with a zero old value fails when the ref exists.
		if cur, _ := l.Repo.Resolve(ctx, ref); cur != "" {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// ClaimOwner returns the job id a claim ref names, or "" when the ref does not exist.
func (l *Ledger) ClaimOwner(ctx context.Context, ref string) (string, string, error) {
	job, _, sha, err := l.ClaimInfo(ctx, ref)
	return job, sha, err
}

// ClaimInfo returns the job and the node a claim ref names. node is "" for a claim taken
// without a node name.
func (l *Ledger) ClaimInfo(ctx context.Context, ref string) (job, node, sha string, err error) {
	sha, err = l.Repo.Resolve(ctx, ref)
	if err != nil || sha == "" {
		return "", "", "", err
	}
	job, node, err = l.claimAt(ctx, sha)
	return job, node, sha, err
}

// Release deletes a claim ref. On a shared ledger only the local ref goes here, and SweepClaims
// deletes the claim on the mirror at the next sync, so a release never waits on the mirror. A job
// started in between finds no local claim and takes the claim again, under a new commit the sweep
// does not delete.
func (l *Ledger) Release(ctx context.Context, ref string) error {
	sha, err := l.Repo.Resolve(ctx, ref)
	if err != nil || sha == "" {
		return err
	}
	return l.Repo.DeleteRef(ctx, ref, sha)
}

// ReleaseOwned deletes a claim ref only while it still names jobID. The delete is checked against
// the commit that was read, so a claim another job takes in between is kept.
func (l *Ledger) ReleaseOwned(ctx context.Context, ref, jobID string) error {
	owner, sha, err := l.ClaimOwner(ctx, ref)
	if err != nil || owner != jobID {
		return err
	}
	if err := l.Repo.DeleteRef(ctx, ref, sha); err != nil && !errors.Is(err, gitx.ErrRefConflict) {
		return err
	}
	return nil
}

// IssueAt reads issue id at commit.
func (l *Ledger) IssueAt(ctx context.Context, commit, id string) (*Issue, error) {
	return l.issueAt(ctx, commit, id, nil)
}

// Head returns the ref that holds the current state of a job, jobs/<id> while it runs, main
// otherwise.
func (l *Ledger) Head(ctx context.Context, id string) (ref, sha string, err error) {
	sha, err = l.Repo.Resolve(ctx, JobRef(id))
	if err != nil {
		return "", "", err
	}
	if sha != "" {
		return JobRef(id), sha, nil
	}
	sha, err = l.Repo.Resolve(ctx, MainRef)
	return MainRef, sha, err
}

// Current reads the current state of issue id (from its job branch when one exists).
func (l *Ledger) Current(ctx context.Context, id string) (*Issue, string, error) {
	ref, sha, err := l.Head(ctx, id)
	if err != nil {
		return nil, "", err
	}
	is, err := l.IssueAt(ctx, sha, id)
	return is, ref, err
}

// DoneIssueAt reads issue id as archived by its issue.done commit sha. It finds the archive path
// among the files that commit changed, since walking issues/done grows with every finished job.
func (l *Ledger) DoneIssueAt(ctx context.Context, sha, id string) (*Issue, error) {
	out, err := l.Repo.Git(ctx, "diff-tree", "--no-commit-id", "--name-only", "-r", "--root", sha)
	if err != nil {
		return nil, err
	}
	for p := range strings.SplitSeq(out, "\n") {
		if !strings.HasPrefix(p, "issues/done/") || filepath.Base(p) != id+".md" {
			continue
		}
		b, ok, err := l.Repo.ReadFile(ctx, sha, p)
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		is, err := ParseIssue(b)
		if err != nil {
			return nil, err
		}
		is.Path = p
		return is, nil
	}
	return nil, fmt.Errorf("issue %s is not archived in %s", id, sha)
}

// ListIssues returns every issue, main's tree overlaid with the issue file at each jobs/* head.
func (l *Ledger) ListIssues(ctx context.Context) ([]*Issue, error) {
	return listIssues(ctx, l, true)
}

// ListUnarchivedIssues is ListIssues without the done archive under issues/done, which only
// grows, for callers that poll and never need a done issue.
func (l *Ledger) ListUnarchivedIssues(ctx context.Context) ([]*Issue, error) {
	return listIssues(ctx, l, false)
}

func listIssues(ctx context.Context, l *Ledger, archive bool) ([]*Issue, error) {
	head, err := l.Repo.Resolve(ctx, MainRef)
	if err != nil {
		return nil, err
	}
	entries, err := l.Repo.ListTree(ctx, head, "issues", archive)
	if err != nil {
		return nil, err
	}
	byID := map[string]*Issue{}
	for _, e := range entries {
		if !strings.HasSuffix(e.Path, ".md") {
			continue
		}
		b, ok, err := l.Repo.ReadFile(ctx, head, e.Path)
		if err != nil || !ok {
			continue
		}
		is, err := ParseIssue(b)
		if err != nil {
			l.Log.Warn("skip invalid issue", "path", e.Path, "err", err)
			continue
		}
		is.Path = e.Path
		byID[is.ID] = is
	}
	jobs, err := l.Repo.ForEachRef(ctx, strings.TrimSuffix(JobsPrefix, "/"))
	if err != nil {
		return nil, err
	}
	for _, r := range jobs {
		id := strings.TrimPrefix(r.Name, JobsPrefix)
		is, err := l.IssueAt(ctx, r.SHA, id)
		if err != nil {
			l.Log.Warn("skip job branch", "ref", r.Name, "err", err)
			continue
		}
		byID[id] = is
	}
	out := make([]*Issue, 0, len(byID))
	for _, is := range byID {
		out = append(out, is)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// ResolveID accepts a full UUID or the 8-digit short id. A short id that matches more than one
// unfinished issue is an error listing the candidates.
func (l *Ledger) ResolveID(ctx context.Context, idOrShort string) (string, error) {
	issues, err := l.ListIssues(ctx)
	if err != nil {
		return "", err
	}
	for _, is := range issues {
		if is.ID == idOrShort {
			return is.ID, nil
		}
	}
	var active, all []string
	for _, is := range issues {
		if ShortID(is.ID) == strings.ToLower(idOrShort) {
			all = append(all, is.ID)
			if Active(is.State) {
				active = append(active, is.ID)
			}
		}
	}
	switch {
	case len(active) == 1:
		return active[0], nil
	case len(active) > 1:
		return "", fmt.Errorf("short id %s matches several unfinished issues: %s", idOrShort, strings.Join(active, ", "))
	case len(all) == 1:
		return all[0], nil
	case len(all) > 1:
		return "", fmt.Errorf("short id %s matches several issues: %s", idOrShort, strings.Join(all, ", "))
	}
	return "", fmt.Errorf("issue %s not found", idOrShort)
}

// JobEvents returns the valid events of job id reachable from its current head, oldest first.
// Invalid event-shaped commits are logged and skipped (quarantined).
func (l *Ledger) JobEvents(ctx context.Context, id string) ([]EventCommit, error) {
	_, sha, err := l.Head(ctx, id)
	if err != nil {
		return nil, err
	}
	return l.EventsAt(ctx, sha, id)
}

// EventsSince returns the valid events of type typ committed at or after since, on main or on
// any job branch, in no particular order.
func (l *Ledger) EventsSince(ctx context.Context, typ string, since time.Time) ([]EventCommit, error) {
	// One walk over main and the job branches, stopped by commit date, keeps this cheap however
	// large the done archive grows. A job's issue.done is committed on its branch and merged
	// later, so main alone would miss it until then.
	out, err := l.Repo.Git(ctx, "log", "-z", "--format=%H%x01%ct%x01%B",
		fmt.Sprintf("--since=@%d", since.Unix()),
		"--fixed-strings", `--grep="type":"`+typ+`"`,
		MainRef, "--glob="+JobsPrefix+"*", "--")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var evs []EventCommit
	for rec := range strings.SplitSeq(out, "\x00") {
		f := strings.SplitN(strings.TrimLeft(rec, "\n"), "\x01", 3)
		if len(f) != 3 || seen[f[0]] {
			continue
		}
		seen[f[0]] = true
		sec, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			continue
		}
		t := time.Unix(sec, 0)
		if t.Before(since.Truncate(time.Second)) {
			continue
		}
		ev, ok, err := ParseEventMessage(f[2])
		if !ok || err != nil || ev.Type != typ {
			continue
		}
		evs = append(evs, EventCommit{Event: ev, SHA: f[0], Time: t})
	}
	return evs, nil
}

func (l *Ledger) EventsAt(ctx context.Context, rev, id string) ([]EventCommit, error) {
	commits, err := l.Repo.Log(ctx, rev, `"job":"`+id+`"`, false)
	if err != nil {
		return nil, err
	}
	var out []EventCommit
	for _, c := range commits {
		ev, ok, err := ParseEventMessage(c.Message)
		if !ok {
			continue
		}
		if err != nil {
			l.Log.Warn("quarantined invalid event", "commit", c.SHA, "err", err)
			continue
		}
		if ev.Job != id {
			continue
		}
		out = append(out, EventCommit{Event: ev, SHA: c.SHA, Time: c.Time})
	}
	return out, nil
}

func (tx *Tx) Ledger() *Ledger { return tx.l }

var ErrMergeConflict = errors.New("job branch does not merge cleanly into main")

// MergeJob merges jobs/<id> into main (a merge commit whose parents are main and the job
// branch, built with merge-tree) and then deletes the job branch.
func (l *Ledger) MergeJob(ctx context.Context, id string) error {
	ref := JobRef(id)
	for range maxRetries {
		jobHead, err := l.Repo.Resolve(ctx, ref)
		if err != nil {
			return err
		}
		if jobHead == "" {
			return nil
		}
		mainHead, err := l.Repo.Resolve(ctx, MainRef)
		if err != nil {
			return err
		}
		if l.Repo.IsAncestor(ctx, jobHead, mainHead) {
			return l.Repo.DeleteRef(ctx, ref, jobHead)
		}
		tree, conflict, err := l.Repo.MergeTree(ctx, mainHead, jobHead)
		if err != nil {
			return err
		}
		if conflict {
			return fmt.Errorf("%w: jobs/%s", ErrMergeConflict, id)
		}
		sha, err := l.Repo.CommitTree(ctx, tree, []string{mainHead, jobHead}, "merge jobs/"+id+"\n", l.Now().Truncate(time.Second))
		if err != nil {
			return err
		}
		if err := l.Repo.UpdateRef(ctx, MainRef, sha, mainHead); err != nil {
			if errors.Is(err, gitx.ErrRefConflict) {
				continue
			}
			return err
		}
		if err := l.Repo.DeleteRef(ctx, ref, jobHead); err != nil && !errors.Is(err, gitx.ErrRefConflict) {
			return err
		}
		return nil
	}
	return fmt.Errorf("gave up merging jobs/%s", id)
}

// LockIssues is held by a command that changes an issue on main (stop, retry, approve, clean) for
// as long as it acts, and by the server while it starts a job or releases the claims of finished
// issues. A stop that read no job branch would otherwise cancel on main while the job starts, and
// the job branch could never merge. On a shared ledger a command acts under the issue's job claim,
// which the server would otherwise release under it.
//
// It polls rather than blocks in flock, so that a command waiting behind another one, such as a
// clean closing slow panes, still stops on Ctrl-C.
func (l *Ledger) LockIssues(ctx context.Context) (func(), error) {
	for {
		unlock, ok, err := l.TryLockIssues()
		if err != nil {
			return nil, err
		}
		if ok {
			return unlock, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for another norman command to finish: %w", ctx.Err())
		case <-time.After(issuesLockPoll):
		}
	}
}

const issuesLockPoll = 50 * time.Millisecond

// TryLockIssues is LockIssues that returns ok false at once when the lock is held, so that the
// server never waits on a command that is talking to the mirror.
func (l *Ledger) TryLockIssues() (unlock func(), ok bool, err error) {
	if !l.issuesMu.TryLock() {
		return nil, false, nil
	}
	unlockFile, ok, err := tryLockFile(filepath.Join(l.Path, "norman-issues.lock"))
	if err != nil || !ok {
		l.issuesMu.Unlock()
		return nil, false, err
	}
	return func() {
		unlockFile()
		l.issuesMu.Unlock()
	}, true, nil
}

func (l *Ledger) write(ctx context.Context, tx *Tx) (string, error) {
	issueChanged := false
	for _, c := range tx.changes {
		if strings.HasPrefix(c.Path, "issues/") && strings.HasSuffix(c.Path, ".md") {
			issueChanged = true
		}
	}
	var msg string
	switch {
	case tx.event != nil:
		if err := tx.event.Validate(); err != nil {
			return "", err
		}
		m, err := tx.event.Message()
		if err != nil {
			return "", err
		}
		msg = m
	case issueChanged:
		return "", errors.New("an issue change must be committed together with its event")
	case tx.message != "":
		msg = tx.message
	default:
		return "", errors.New("commit has neither an event nor a message")
	}
	var baseTree string
	if tx.Base != "" {
		baseTree = tx.Base + "^{tree}"
	}
	tree, err := l.Repo.BuildTree(ctx, baseTree, tx.changes)
	if err != nil {
		return "", err
	}
	parents := tx.parents
	if parents == nil && tx.Base != "" {
		parents = []string{tx.Base}
	}
	sha, err := l.Repo.CommitTree(ctx, tree, parents, msg, tx.Time)
	if err != nil {
		return "", err
	}
	if err := l.Repo.UpdateRef(ctx, tx.Ref, sha, tx.Head); err != nil {
		return "", err
	}
	return sha, nil
}

// issueAt finds issue id at commit, looking at the active path first and then the done archive.
func (l *Ledger) issueAt(ctx context.Context, commit, id string, tx *Tx) (*Issue, error) {
	read := func(p string) ([]byte, bool, error) {
		if tx != nil {
			return tx.ReadFile(p)
		}
		return l.Repo.ReadFile(ctx, commit, p)
	}
	p := IssuePath(id)
	b, ok, err := read(p)
	if err != nil {
		return nil, err
	}
	if !ok {
		entries, err := l.Repo.ListTree(ctx, commit, "issues/done", true)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if filepath.Base(e.Path) == id+".md" {
				p = e.Path
				b, ok, err = read(p)
				if err != nil {
					return nil, err
				}
				break
			}
		}
	}
	if !ok {
		return nil, fmt.Errorf("issue %s not found", id)
	}
	is, err := ParseIssue(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	is.Path = p
	return is, nil
}

func (l *Ledger) claimCommit(ctx context.Context, jobID string) (string, error) {
	tree, err := l.Repo.BuildTree(ctx, "", nil)
	if err != nil {
		return "", err
	}
	msg := "claim " + jobID + "\n\njob: " + jobID + "\n"
	if l.Node != "" {
		// The server tells the claim it checked from a later one by its commit, and two claims of
		// one job made in the same second would otherwise be the same commit.
		msg += "node: " + l.Node + "\nnonce: " + uuid.NewString() + "\n"
	}
	return l.Repo.CommitTree(ctx, tree, nil, msg, l.Now())
}

func (l *Ledger) claimAt(ctx context.Context, sha string) (job, node string, err error) {
	c, err := l.Repo.CommitInfo(ctx, sha)
	if err != nil {
		return "", "", err
	}
	for line := range strings.SplitSeq(c.Message, "\n") {
		if v, ok := strings.CutPrefix(line, "job: "); ok {
			job = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(line, "node: "); ok {
			node = strings.TrimSpace(v)
		}
	}
	return job, node, nil
}
