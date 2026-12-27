package ops

import (
	"context"
	"errors"
	"fmt"

	"github.com/k1LoW/norman/internal/ledger"
)

// runningElsewhere returns the node that holds the job claim of issue id on a shared ledger, when
// that is another node. Only that node may write the issue while it holds the claim, since a change
// made here would conflict with the job's branch when it merges. With fetch it asks the mirror first;
// without, it reads what the server last fetched.
func runningElsewhere(ctx context.Context, l *ledger.Ledger, id string, fetch bool) (string, error) {
	if !l.Shared(ctx) {
		return "", nil
	}
	if sha, _ := l.Repo.Resolve(ctx, ledger.JobRef(id)); sha != "" {
		return "", nil
	}
	if fetch {
		if err := l.FetchMirror(ctx); err != nil {
			return "", fmt.Errorf("checking which node runs issue %s: %w", id, err)
		}
	}
	_, node, sha, err := l.ClaimInfo(ctx, ledger.MirrorClaimRef(ledger.JobClaimRef(id)))
	if err != nil || sha == "" || node == l.Node {
		return "", err
	}
	return node, nil
}

// underClaim runs fn, which changes issue id on main, under the issue's job claim on a shared
// ledger. Another node that changed the issue on its own main at the same time would make the two
// mains conflict, and the claim lets one node at a time change it. After the claim the mirror is
// fetched again and main here caught up, because the claim may have been free only because another
// node changed the issue and released it.
//
// A command that fails before it changed main gives back a claim it took, on the mirror too, or
// the other nodes could not act on the issue until this node's next sync. One that changed main,
// even if it fails afterwards like a clean whose teardown fails, leaves the claim to
// ReleaseFinishedClaims, which releases it once main on the mirror has the change. Given back
// earlier, another node could change the issue on a main that lacks the change. The caller holds
// the issue lock, so the server neither starts a job nor releases the claim meanwhile.
//
// within wraps the part that changes main, for a caller that must hold its own lock there but not
// while the claim is taken on the mirror.
func underClaim(ctx context.Context, l *ledger.Ledger, id string, fn func() error) error {
	return underClaimWithin(ctx, l, id, nil, fn)
}

func underClaimWithin(ctx context.Context, l *ledger.Ledger, id string, within func(func() error) error, fn func() error) error {
	if within == nil {
		within = func(f func() error) error { return f() }
	}
	if !l.Shared(ctx) {
		return within(fn)
	}
	held, _, _ := l.ClaimOwner(ctx, ledger.JobClaimRef(id))
	ok, err := l.ClaimShared(ctx, []string{ledger.JobClaimRef(id)}, id)
	if err != nil {
		return fmt.Errorf("taking the claim of issue %s on the mirror: %w", id, err)
	}
	if !ok {
		return fmt.Errorf("issue %s is held by another node; do this there", id)
	}
	// Read without ctx's cancel, so that a Ctrl-C does not hide whether main changed.
	bg := context.WithoutCancel(ctx)
	before, _ := l.Repo.Resolve(bg, ledger.MainRef)
	err = func() error {
		if err := l.FetchMirror(ctx); err != nil {
			return err
		}
		if err := catchUp(ctx, l); err != nil {
			return err
		}
		// catchUp may have moved main; only a change after this point is the command's own.
		before, _ = l.Repo.Resolve(bg, ledger.MainRef)
		return within(fn)
	}()
	if err != nil && held != id {
		// The server may commit on main meanwhile for other issues, and then the claim is kept
		// for ReleaseFinishedClaims, which is only later, not wrong.
		if after, _ := l.Repo.Resolve(bg, ledger.MainRef); after == before {
			_ = l.GiveBack(ctx, ledger.JobClaimRef(id), id)
		}
	}
	return err
}

// catchUp moves main here up to the mirror's main that runningElsewhere fetched, so that a command
// changes the issue as the other nodes left it. Changing it on a main that is behind, such as
// canceling an issue another node already finished, would conflict with the mirror's main.
func catchUp(ctx context.Context, l *ledger.Ledger) error {
	if !l.Shared(ctx) {
		return nil
	}
	remote, err := l.Repo.Resolve(ctx, ledger.MirrorMainRef)
	if err != nil {
		return err
	}
	local, err := l.Repo.Resolve(ctx, ledger.MainRef)
	if err != nil {
		return err
	}
	switch {
	case remote == "" || l.Repo.IsAncestor(ctx, remote, local):
		return nil
	case l.Repo.IsAncestor(ctx, local, remote):
		if err := l.Repo.UpdateRef(ctx, ledger.MainRef, remote, local); err != nil {
			return fmt.Errorf("catching main up with the mirror: %w; try again", err)
		}
		return nil
	}
	return errors.New("main here and on the mirror both have changes the other lacks; try again once the server has synced, or merge them if it reports a conflict")
}

// ranOn returns the node that last started issue id's job, as its issue.started at rev records, or
// "" when no node was named.
func ranOn(ctx context.Context, l *ledger.Ledger, rev, id string) (string, error) {
	evs, err := l.EventsAt(ctx, rev, id)
	if err != nil {
		return "", err
	}
	node := ""
	for _, ev := range evs {
		if ev.Type != ledger.EvIssueStarted {
			continue
		}
		var d struct {
			Node string `json:"node"`
		}
		if err := ev.Decode(&d); err == nil {
			node = d.Node
		}
	}
	return node, nil
}

// RanElsewhere returns the node, other than this one, that holds the panes and worktrees of issue
// id's job, so that it can be cleaned only there, or "" when this node can clean it.
func RanElsewhere(ctx context.Context, l *ledger.Ledger, id string) (string, error) {
	return ranElsewhere(ctx, l, mustResolve(ctx, l, ledger.MainRef), id)
}

// ranElsewhere returns the node that last ran issue id's job when that is another node. The panes,
// worktrees and job directory the job left are on that node.
func ranElsewhere(ctx context.Context, l *ledger.Ledger, rev, id string) (string, error) {
	if !l.Shared(ctx) {
		return "", nil
	}
	node, err := ranOn(ctx, l, rev, id)
	if err != nil || node == l.Node {
		return "", err
	}
	return node, nil
}

func noRunningJob(ctx context.Context, l *ledger.Ledger, id string) error {
	if node, _ := runningElsewhere(ctx, l, id, false); node != "" {
		return fmt.Errorf("issue %s runs on node %s; do this there", id, node)
	}
	return fmt.Errorf("issue %s has no running job", id)
}
