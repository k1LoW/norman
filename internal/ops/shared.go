package ops

import (
	"context"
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

func noRunningJob(ctx context.Context, l *ledger.Ledger, id string) error {
	if node, _ := runningElsewhere(ctx, l, id, false); node != "" {
		return fmt.Errorf("issue %s runs on node %s; do this there", id, node)
	}
	return fmt.Errorf("issue %s has no running job", id)
}
