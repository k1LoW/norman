package ops

import (
	"context"
	"fmt"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
)

// Clean closes what a failed or canceled job left open and records issue.cleaned on main with
// the issue's panes, tab and worktrees emptied. teardown closes them before the commit so that
// the recorded IDs stay truthful. When it fails nothing is recorded, and running clean again
// retries it.
func Clean(ctx context.Context, l *ledger.Ledger, id string, teardown func(*ledger.Issue) error) error {
	is, _, err := cleanable(ctx, l, id)
	if err != nil {
		return err
	}
	if err := teardown(is); err != nil {
		return fmt.Errorf("issue %s is not cleaned: %w", id, err)
	}
	_, err = Emit(ctx, l, ledger.MainRef, ledger.CommitOptions{}, ledger.EvIssueCleaned, id, is.Subject, nil, func(tx *ledger.Tx, cur *ledger.Issue) error {
		if cur.State != ledger.StateFailed && cur.State != ledger.StateCanceled {
			return fmt.Errorf("issue %s is %s", id, cur.State)
		}
		cur.Panes, cur.Tab, cur.Worktrees = nil, "", nil
		cur.Body = ledger.AppendToSection(cur.Body, ledger.SectionDecisions, fmt.Sprintf("- %s cleaned", ledger.Timestamp(tx.Time)))
		return tx.PutIssue(cur)
	})
	return err
}

// CleanableBefore lists the failed or canceled issues, not yet cleaned, that finished before t.
func CleanableBefore(ctx context.Context, l *ledger.Ledger, t time.Time) ([]string, error) {
	issues, err := l.ListUnarchivedIssues(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, is := range issues {
		if is.State != ledger.StateFailed && is.State != ledger.StateCanceled {
			continue
		}
		_, last, err := cleanable(ctx, l, is.ID)
		if err != nil {
			continue
		}
		if last.Before(t) {
			ids = append(ids, is.ID)
		}
	}
	return ids, nil
}

// cleanable returns the issue on main and the time of its last event, or why it cannot be
// cleaned. A job branch that still exists means the server has not finished ending the job.
func cleanable(ctx context.Context, l *ledger.Ledger, id string) (*ledger.Issue, time.Time, error) {
	if sha, _ := l.Repo.Resolve(ctx, ledger.JobRef(id)); sha != "" {
		return nil, time.Time{}, fmt.Errorf("issue %s still has a job branch; wait for it to finish", id)
	}
	head := mustResolve(ctx, l, ledger.MainRef)
	is, err := l.IssueAt(ctx, head, id)
	if err != nil {
		return nil, time.Time{}, err
	}
	if is.State != ledger.StateFailed && is.State != ledger.StateCanceled {
		return nil, time.Time{}, fmt.Errorf("issue %s is %s; only failed or canceled issues can be cleaned", id, is.State)
	}
	evs, err := l.EventsAt(ctx, head, id)
	if err != nil {
		return nil, time.Time{}, err
	}
	var last time.Time
	for _, e := range evs {
		if e.Type == ledger.EvIssueCleaned {
			return nil, time.Time{}, fmt.Errorf("issue %s was already cleaned", id)
		}
		if e.Time.After(last) {
			last = e.Time
		}
	}
	return is, last, nil
}
