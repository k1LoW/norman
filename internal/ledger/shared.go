package ledger

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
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
func (l *Ledger) FetchMirror(ctx context.Context) error {
	_, err := l.mirrorGit(ctx, "fetch", "--quiet", "--no-tags", "--prune", "--no-write-fetch-head", mirrorRemote,
		"+refs/heads/*:"+MirrorHeadsPrefix+"*", "+"+ClaimsPrefix+"*:"+MirrorClaimsPrefix+"*")
	return err
}

// rejected reports whether a push failed because a ref on the mirror was not what the push
// expected, as opposed to failing to reach it.
func rejected(err error) bool {
	var ge *gitx.Error
	if !errors.As(err, &ge) {
		return false
	}
	return strings.Contains(ge.Stderr, "[rejected]") || strings.Contains(ge.Stderr, "atomic push failed")
}

// ClaimShared takes every claim ref in refs for jobID, on this ledger and on the mirror, or none
// of them. A claim jobID already holds counts as taken. It returns false when another job or
// another node holds one of them.
//
// The claim is written here before it is pushed, so that a claim on the mirror that names this
// node always has its local ref while it is in use; SweepClaims relies on that.
func (l *Ledger) ClaimShared(ctx context.Context, refs []string, jobID string) (bool, error) {
	if err := l.FetchMirror(ctx); err != nil {
		return false, err
	}
	local := map[string]string{}
	var created []string
	undo := func() {
		for _, r := range created {
			_ = l.Repo.DeleteRef(ctx, r, local[r])
		}
	}
	var sha string
	for _, ref := range refs {
		owner, cur, err := l.ClaimOwner(ctx, ref)
		if err != nil {
			undo()
			return false, err
		}
		if cur != "" {
			if owner != jobID {
				undo()
				return false, nil
			}
			local[ref] = cur
			continue
		}
		if sha == "" {
			if sha, err = l.claimCommit(ctx, jobID); err != nil {
				undo()
				return false, err
			}
		}
		if err := l.Repo.UpdateRef(ctx, ref, sha, ""); err != nil {
			undo()
			if errors.Is(err, gitx.ErrRefConflict) {
				return false, nil
			}
			return false, err
		}
		local[ref] = sha
		created = append(created, ref)
	}

	args := []string{"push", "--quiet", "--atomic", mirrorRemote}
	var specs []string
	for _, ref := range refs {
		remote, err := l.Repo.Resolve(ctx, MirrorClaimRef(ref))
		if err != nil {
			undo()
			return false, err
		}
		switch remote {
		case local[ref]:
			continue
		case "":
			args = append(args, "--force-with-lease="+ref+":")
		default:
			job, node, err := l.claimAt(ctx, remote)
			if err != nil {
				undo()
				return false, err
			}
			if job != jobID || node != l.Node {
				undo()
				// A claim this ledger held that the mirror gives to someone else is not ours.
				if !slices.Contains(created, ref) {
					_ = l.Repo.DeleteRef(ctx, ref, local[ref])
				}
				return false, nil
			}
			args = append(args, "--force-with-lease="+ref+":"+remote)
		}
		specs = append(specs, local[ref]+":"+ref)
	}
	if len(specs) == 0 {
		return true, nil
	}
	if _, err := l.mirrorGit(ctx, append(args, specs...)...); err != nil {
		undo()
		if rejected(err) {
			return false, nil
		}
		return false, err
	}
	for _, ref := range refs {
		_ = l.Repo.UpdateRef(ctx, MirrorClaimRef(ref), local[ref], mustResolveRef(ctx, l, MirrorClaimRef(ref)))
	}
	return true, nil
}

func mustResolveRef(ctx context.Context, l *Ledger, ref string) string {
	sha, _ := l.Repo.Resolve(ctx, ref)
	return sha
}

const releaseTimeout = 30 * time.Second

// releaseOnMirror deletes a claim on the mirror while it still points to sha. A failure is only
// logged, since the local claim is deleted anyway and SweepClaims deletes what is left on the mirror.
func (l *Ledger) releaseOnMirror(ctx context.Context, ref, sha string) {
	if !l.Shared(ctx) {
		return
	}
	// Shorter than mirrorTimeout, because the server releases within a pass and SweepClaims
	// finishes what this gives up on.
	ctx, cancel := context.WithTimeout(ctx, releaseTimeout)
	defer cancel()
	_, err := l.mirrorGit(ctx, "push", "--quiet", mirrorRemote, "--force-with-lease="+ref+":"+sha, ":"+ref)
	if err != nil && !rejected(err) {
		l.Log.Warn("releasing a claim on the mirror failed; it is retried later", "ref", ref, "err", err)
		return
	}
	_ = l.Repo.DeleteRef(ctx, MirrorClaimRef(ref), mustResolveRef(ctx, l, MirrorClaimRef(ref)))
}

// SweepClaims deletes the claims on the mirror that name this node but no longer have a local
// ref, which a release that could not reach the mirror leaves behind. It reads what the last
// FetchMirror saw.
func (l *Ledger) SweepClaims(ctx context.Context) error {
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

// ReleaseFinishedJobClaims releases this node's job claims whose job will not run again. It does
// so only once main on the mirror has the job's end, because the claim is all that keeps another
// node, whose main may still show the issue as queued, from starting the job again.
func (l *Ledger) ReleaseFinishedJobClaims(ctx context.Context) error {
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
	refs, err := l.Repo.ForEachRef(ctx, strings.TrimSuffix(JobClaimsPrefix, "/"))
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range refs {
		id := strings.TrimPrefix(r.Name, JobClaimsPrefix)
		if sha, _ := l.Repo.Resolve(ctx, JobRef(id)); sha != "" {
			continue
		}
		if is, err := l.IssueAt(ctx, head, id); err == nil && Active(is.State) {
			continue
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
			return changed, err
		}
		_ = l.Repo.UpdateRef(ctx, MirrorMainRef, next, remote)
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
