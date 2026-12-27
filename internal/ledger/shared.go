package ledger

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/k1LoW/norman/internal/gitx"
)

// A shared ledger is one ledger used from several machines (nodes). Each node keeps its own bare
// repo, and the mirror is where they meet. main is merged there, and claims are taken there with
// leased pushes, which are compare-and-swap on the mirror's refs.
const (
	JobClaimsPrefix = ClaimsPrefix + "jobs/"
	// MirrorHeadsPrefix and MirrorClaimsPrefix hold what the last fetch saw on the mirror. They
	// are kept apart from main and refs/norman/claims, which stay this node's own.
	MirrorHeadsPrefix  = "refs/norman/mirror/heads/"
	MirrorMainRef      = MirrorHeadsPrefix + "main"
	MirrorClaimsPrefix = "refs/norman/mirror/claims/"
	NodesPrefix        = "refs/norman/nodes/"
)

// JobClaimRef is the claim a node takes before it starts job id, so that no other node starts it.
func JobClaimRef(id string) string { return JobClaimsPrefix + id }

// MirrorClaimRef is where the last fetch put the mirror's copy of a claim ref.
func MirrorClaimRef(ref string) string {
	return MirrorClaimsPrefix + strings.TrimPrefix(ref, ClaimsPrefix)
}

// Shared reports whether the ledger is shared with other nodes through its mirror.
func (l *Ledger) Shared(ctx context.Context) bool {
	return l.Node != "" && l.Mirror(ctx) != ""
}

var nodeNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// ValidNodeName reports whether name can name a node. "any" is taken by the affinity of the same
// name, and the name is a ref path component.
func ValidNodeName(name string) bool {
	return nodeNameRe.MatchString(name) && name != NodeAny
}

// NodeAny lets any node run an issue. "!<name>" lets any node but <name> run it.
const NodeAny = "any"

// ValidNodeSpec reports whether spec is an issue's node affinity, one of "", "any", "<name>" and
// "!<name>".
func ValidNodeSpec(spec string) bool {
	if spec == "" || spec == NodeAny {
		return true
	}
	return ValidNodeName(strings.TrimPrefix(spec, "!"))
}

// NodeAllows reports whether node may run an issue whose affinity is spec. An issue without one,
// such as one filed before the ledger was shared, may run anywhere; the job claim still lets
// only one node run it.
func NodeAllows(spec, node string) bool {
	switch {
	case spec == "" || spec == NodeAny:
		return true
	case strings.HasPrefix(spec, "!"):
		return spec[1:] != node
	}
	return spec == node
}

// FetchMirror copies the mirror's branches and claims into MirrorHeadsPrefix and
// MirrorClaimsPrefix.
//
// A fetch fails with "cannot lock ref" when another writes the same tracking ref meanwhile, though
// the mirror answered, so every write of a tracking ref takes the fetch turn of lockFetch.
func (l *Ledger) FetchMirror(ctx context.Context) error {
	unlock, err := l.lockFetch()
	if err != nil {
		return err
	}
	defer unlock()
	_, err = l.mirrorGit(ctx, "fetch", "--quiet", "--no-tags", "--prune", "--no-write-fetch-head", mirrorRemote,
		"+refs/heads/*:"+MirrorHeadsPrefix+"*", "+"+ClaimsPrefix+"*:"+MirrorClaimsPrefix+"*")
	return err
}

// lockFetch takes fetchMu and the ledger's fetch lock file, so that writers of the tracking refs
// take turns, in this process and with others such as a norman stop.
func (l *Ledger) lockFetch() (func(), error) {
	l.fetchMu.Lock()
	unlock, err := lockFile(filepath.Join(l.Path, "norman-fetch.lock"))
	if err != nil {
		l.fetchMu.Unlock()
		return nil, err
	}
	return func() {
		unlock()
		l.fetchMu.Unlock()
	}, nil
}

// tryLockFetch is lockFetch that returns ok false at once when the fetch turn is taken.
func (l *Ledger) tryLockFetch() (func(), bool, error) {
	if !l.fetchMu.TryLock() {
		return nil, false, nil
	}
	unlock, ok, err := tryLockFile(filepath.Join(l.Path, "norman-fetch.lock"))
	if err != nil || !ok {
		l.fetchMu.Unlock()
		return nil, false, err
	}
	return func() {
		unlock()
		l.fetchMu.Unlock()
	}, true, nil
}

// trackPushed sets the tracking ref ref from old to the pushed value next, or deletes it when next
// is "". It is best effort, because the next fetch writes what the mirror has, so it skips a fetch
// turn that is taken. A fetch can wait minutes for the mirror, and callers hold the claim lock, or
// have a deadline for what they do next.
func (l *Ledger) trackPushed(ctx context.Context, ref, next, old string) {
	unlock, ok, err := l.tryLockFetch()
	if err != nil || !ok {
		return
	}
	defer unlock()
	if next == "" {
		_ = l.Repo.DeleteRef(ctx, ref, old)
		return
	}
	_ = l.Repo.UpdateRef(ctx, ref, next, old)
}

// lockClaims takes claimMu and the ledger's claim lock file.
func (l *Ledger) lockClaims() (func(), error) {
	l.claimMu.Lock()
	unlock, err := lockFile(filepath.Join(l.Path, "norman-claims.lock"))
	if err != nil {
		l.claimMu.Unlock()
		return nil, err
	}
	return func() {
		unlock()
		l.claimMu.Unlock()
	}, nil
}

// rejected reports whether a push failed because a ref on the mirror was not what the push
// expected, as opposed to failing to reach it. The client refuses a ref that already differs in
// what the mirror advertised, and the mirror itself refuses one that changes while the push is
// on its way.
func rejected(err error) bool {
	var ge *gitx.Error
	if !errors.As(err, &ge) {
		return false
	}
	for _, m := range []string{"[rejected]", "atomic push failed", "atomic transaction failed", "incorrect old value", "cannot lock ref", "reference already exists"} {
		if strings.Contains(ge.Stderr, m) {
			return true
		}
	}
	return false
}

// ClaimShared takes every claim ref in refs for jobID, on the mirror and then on this ledger, or
// none of them. A claim jobID already holds counts as taken. It returns false when another job or
// another node holds one of them.
//
// A local claim ref is written only once the mirror has the claim, so the server may start a job
// on its local claim alone. A push that ends without an answer can leave a claim on the mirror and
// none here, and SweepClaims deletes it.
func (l *Ledger) ClaimShared(ctx context.Context, refs []string, jobID string) (bool, error) {
	unlock, err := l.lockClaims()
	if err != nil {
		return false, err
	}
	defer unlock()
	if err := l.FetchMirror(ctx); err != nil {
		return false, err
	}
	type plan struct{ local, remote, next string }
	plans := map[string]*plan{}
	args := []string{"push", "--quiet", "--atomic", mirrorRemote}
	var specs []string
	var fresh string
	for _, ref := range refs {
		job, node, local, err := l.ClaimInfo(ctx, ref)
		if err != nil {
			return false, err
		}
		if local != "" && job != jobID {
			return false, nil
		}
		remote, err := l.Repo.Resolve(ctx, MirrorClaimRef(ref))
		if err != nil {
			return false, err
		}
		p := &plan{local: local, remote: remote}
		plans[ref] = p
		// A claim taken before the ledger was shared names no node, and the other checks would
		// read it as someone else's, so it is taken again under this node's name.
		held := local != "" && node == l.Node
		if held && remote == local {
			p.next = local
			continue
		}
		if remote != "" {
			rjob, rnode, err := l.claimAt(ctx, remote)
			if err != nil {
				return false, err
			}
			// A claim of this node with no local ref was released here, or was pushed by a claim
			// that never finished, so it is this node's to take again whatever job it names.
			mine := rnode == l.Node && (rjob == jobID || local == "")
			if !mine {
				if local != "" {
					// The mirror gives it to someone else, so the local copy is stale.
					_ = l.Repo.DeleteRef(ctx, ref, local)
				}
				return false, nil
			}
		}
		if held {
			p.next = local
		} else {
			if fresh == "" {
				if fresh, err = l.claimCommit(ctx, jobID); err != nil {
					return false, err
				}
			}
			p.next = fresh
		}
		args = append(args, "--force-with-lease="+ref+":"+remote)
		specs = append(specs, p.next+":"+ref)
	}
	if len(specs) > 0 {
		if _, err := l.mirrorGit(ctx, append(args, specs...)...); err != nil {
			won, lost, lerr := l.pushOutcome(ctx, refs, func(ref string) (string, string) { return plans[ref].next, plans[ref].remote })
			switch {
			case lerr != nil:
				return false, errors.Join(err, lerr)
			case lost || rejected(err):
				return false, nil
			case !won:
				return false, err
			}
		}
	}
	for _, ref := range refs {
		p := plans[ref]
		if p.next != p.local {
			if err := l.Repo.UpdateRef(ctx, ref, p.next, p.local); err != nil {
				return false, err
			}
		}
		if p.next != p.remote {
			l.trackPushed(ctx, MirrorClaimRef(ref), p.next, p.remote)
		}
	}
	return true, nil
}

// pushOutcome reads what a failed claim push left on the mirror. The words git prints for a push
// that lost differ between transports, so the refs themselves say what happened. The push went
// through (won) when every ref holds the commit it pushed. Another claim took one of them (lost)
// when a ref holds neither that commit nor the one the push leased against. Anything else means
// the push did not reach the mirror.
func (l *Ledger) pushOutcome(ctx context.Context, refs []string, want func(string) (next, lease string)) (won, lost bool, err error) {
	out, err := l.mirrorGit(ctx, append([]string{"ls-remote", mirrorRemote}, refs...)...)
	if err != nil {
		return false, false, err
	}
	got := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		if sha, ref, ok := strings.Cut(line, "\t"); ok {
			got[ref] = sha
		}
	}
	won = true
	for _, ref := range refs {
		next, lease := want(ref)
		switch got[ref] {
		case next:
		case lease:
			won = false
		default:
			won, lost = false, true
		}
	}
	return won, lost, nil
}

func mustResolveRef(ctx context.Context, l *Ledger, ref string) string {
	sha, _ := l.Repo.Resolve(ctx, ref)
	return sha
}

// SweepClaims deletes the claims on the mirror that name this node but have no local ref. Release
// leaves them there, and so does a claim push that ended without an answer. It reads what the
// last FetchMirror saw.
func (l *Ledger) SweepClaims(ctx context.Context) error {
	unlock, err := l.lockClaims()
	if err != nil {
		return err
	}
	defer unlock()
	refs, err := l.Repo.ForEachRef(ctx, strings.TrimSuffix(MirrorClaimsPrefix, "/"))
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range refs {
		ref := ClaimsPrefix + strings.TrimPrefix(r.Name, MirrorClaimsPrefix)
		if local, _ := l.Repo.Resolve(ctx, ref); local != "" {
			continue
		}
		_, node, err := l.claimAt(ctx, r.SHA)
		if err != nil || node != l.Node {
			continue
		}
		if _, err := l.mirrorGit(ctx, "push", "--quiet", mirrorRemote, "--force-with-lease="+ref+":"+r.SHA, ":"+ref); err != nil && !rejected(err) {
			errs = append(errs, err)
			continue
		}
		_ = l.Repo.DeleteRef(ctx, r.Name, r.SHA)
	}
	return errors.Join(errs...)
}

// GiveBack deletes a claim jobID holds, on the mirror and then here, for a command that took it and
// changed nothing. Left to SweepClaims, the claim would keep every other node from the issue until
// this node's next sync, which never comes while its main conflicts with the mirror's. The push is
// best effort and short, because the command is failing anyway and may have been interrupted, and
// a claim it does not delete on the mirror is still swept once the local ref is gone.
func (l *Ledger) GiveBack(ctx context.Context, ref, jobID string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), giveBackTimeout)
	defer cancel()
	unlock, err := l.lockClaims()
	if err != nil {
		return err
	}
	defer unlock()
	owner, sha, err := l.ClaimOwner(ctx, ref)
	if err != nil || owner != jobID {
		return err
	}
	var errs []error
	if _, err := l.mirrorGit(ctx, "push", "--quiet", mirrorRemote, "--force-with-lease="+ref+":"+sha, ":"+ref); err == nil {
		l.trackPushed(ctx, MirrorClaimRef(ref), "", sha)
	} else if !rejected(err) {
		errs = append(errs, err)
	}
	if err := l.Repo.DeleteRef(ctx, ref, sha); err != nil && !errors.Is(err, gitx.ErrRefConflict) {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

const giveBackTimeout = 10 * time.Second

// ReleaseFinishedClaims releases this node's job and subject claims that no job of this node is
// about to start on: those of an issue that ended, those of an issue that is not queued, such as one
// a killed norman approve left, and those of a queued issue whose job claim keep does not report as
// the one the server took to start it. A command leaves its claim behind on success, and kept, it
// would hold a queued issue on this node while another node with a free slot could run it. It does
// so only once main on the mirror has main here, because the job claim is all that keeps another
// node, whose main may not have the change yet, from starting the job again or changing the issue
// on its own main. Worktree claims are left to the job's own teardown, which keeps them for a failed
// job until norman clean.
func (l *Ledger) ReleaseFinishedClaims(ctx context.Context, keep func(id, sha string) bool) error {
	// A command holding the issue lock may be acting on one of these claims; the next sync
	// releases what is left.
	unlock, ok, err := l.TryLockIssues()
	if err != nil || !ok {
		return err
	}
	defer unlock()
	head, err := l.Repo.Resolve(ctx, MainRef)
	if err != nil {
		return err
	}
	mirror, err := l.Repo.Resolve(ctx, MirrorMainRef)
	if err != nil {
		return err
	}
	if mirror == "" || !l.Repo.IsAncestor(ctx, head, mirror) {
		return nil
	}
	refs, err := l.Repo.ForEachRef(ctx, strings.TrimSuffix(JobClaimsPrefix, "/"), strings.TrimSuffix(ClaimsPrefix+"subjects/", "/"))
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range refs {
		id, _, err := l.claimAt(ctx, r.SHA)
		if err != nil || id == "" {
			continue
		}
		if sha, _ := l.Repo.Resolve(ctx, JobRef(id)); sha != "" {
			continue
		}
		if is, err := l.IssueAt(ctx, head, id); err == nil && is.State == StateQueued && keep != nil {
			if _, sha, _ := l.ClaimOwner(ctx, JobClaimRef(id)); sha != "" && keep(id, sha) {
				continue
			}
		}
		if err := l.ReleaseOwned(ctx, r.Name, id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ErrMainConflict means main here and main on the mirror changed the same files differently.
var ErrMainConflict = errors.New("main on the mirror and main here changed the same files; merge them by hand")

// SyncMain brings main here and main on the mirror together. It fast-forwards main here, pushes
// main, or merges the two and pushes the merge. changed reports whether main here moved.
func (l *Ledger) SyncMain(ctx context.Context) (changed bool, err error) {
	for range maxRetries {
		if err := l.FetchMirror(ctx); err != nil {
			return changed, err
		}
		local, err := l.Repo.Resolve(ctx, MainRef)
		if err != nil {
			return changed, err
		}
		remote, err := l.Repo.Resolve(ctx, MirrorMainRef)
		if err != nil {
			return changed, err
		}
		next := local
		switch {
		case remote == local:
			return changed, nil
		case remote != "" && l.Repo.IsAncestor(ctx, local, remote):
			if err := l.Repo.UpdateRef(ctx, MainRef, remote, local); err != nil {
				if errors.Is(err, gitx.ErrRefConflict) {
					continue
				}
				return changed, err
			}
			return true, nil
		case remote != "" && !l.Repo.IsAncestor(ctx, remote, local):
			tree, conflict, err := l.Repo.MergeTree(ctx, local, remote)
			if err != nil {
				return changed, err
			}
			if conflict {
				return changed, ErrMainConflict
			}
			next, err = l.Repo.CommitTree(ctx, tree, []string{local, remote}, "merge main from the mirror\n", l.Now().Truncate(time.Second))
			if err != nil {
				return changed, err
			}
			if err := l.Repo.UpdateRef(ctx, MainRef, next, local); err != nil {
				if errors.Is(err, gitx.ErrRefConflict) {
					continue
				}
				return changed, err
			}
			changed = true
		}
		if err := l.PushMirror(ctx); err != nil {
			if rejected(err) {
				continue
			}
			// The words of a lost push differ between transports, so a mirror whose main moved
			// since the fetch is taken as one that another node pushed to first.
			if ferr := l.FetchMirror(ctx); ferr != nil {
				return changed, err
			}
			if moved, _ := l.Repo.Resolve(ctx, MirrorMainRef); moved != remote {
				continue
			}
			return changed, err
		}
		l.trackPushed(ctx, MirrorMainRef, next, remote)
		return changed, nil
	}
	return changed, fmt.Errorf("gave up syncing main after %d tries", maxRetries)
}

// PushHeartbeat tells the other nodes that this node is alive.
func (l *Ledger) PushHeartbeat(ctx context.Context, version string) error {
	tree, err := l.Repo.BuildTree(ctx, "", nil)
	if err != nil {
		return err
	}
	now := l.Now()
	sha, err := l.Repo.CommitTree(ctx, tree, nil, fmt.Sprintf("node %s\n\nnode: %s\nat: %s\nversion: %s\n", l.Node, l.Node, now.UTC().Format(time.RFC3339), version), now)
	if err != nil {
		return err
	}
	_, err = l.mirrorGit(ctx, "push", "--quiet", mirrorRemote, "+"+sha+":"+NodesPrefix+l.Node)
	return err
}
