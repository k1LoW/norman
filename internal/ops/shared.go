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
