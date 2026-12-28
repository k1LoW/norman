package ops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/k1LoW/norman/internal/config"
	"github.com/k1LoW/norman/internal/ledger"
)

// Remains holds the panes, tab and worktrees that a teardown could not close.
type Remains struct {
	Panes     []string
	Tab       string
	Worktrees []ledger.Worktree
}

// Clean retires a failed or canceled job and closes what it left open. issue.cleaned is recorded
// on main before the teardown, because the commit is the only point where clean and a retry from
// another process exclude each other. Once it lands a retry is refused, and a retry that landed
// first makes it fail before anything is closed. After the teardown issue.cleaned is recorded
// again with only what is still open, so the issue never lists a pane or worktree that is gone
// and never drops one that is still there. Running clean again retries what was left.
//
// A non-zero before is the --older-than cutoff. It is checked again in the retiring commit,
// because the job may have been retried and failed anew since it was selected.
//
// The caller holds the issue lock, and on a shared ledger the issue's job claim is taken for it.
// within wraps the commits and the teardown but not the claim, so that a caller may hold a lock
// of its own there without holding it while the mirror answers. It may be nil.
func Clean(ctx context.Context, l *ledger.Ledger, id string, before time.Time, teardown func(*ledger.Issue) (Remains, error), within func(func() error) error) error {
	return underClaimWithin(ctx, l, id, within, func() error { return clean(ctx, l, id, before, teardown) })
}

func clean(ctx context.Context, l *ledger.Ledger, id string, before time.Time, teardown func(*ledger.Issue) (Remains, error)) error {
	is, last, cleaned, err := cleanable(ctx, l, id)
	if err != nil {
		return err
	}
	if !before.IsZero() && !last.Before(before) {
		return fmt.Errorf("issue %s ended after the cutoff", id)
	}
	if !cleaned {
		_, err = Emit(ctx, l, ledger.MainRef, ledger.CommitOptions{}, ledger.EvIssueCleaned, id, is.Subject, nil, func(tx *ledger.Tx, cur *ledger.Issue) error {
			if cur.State != ledger.StateFailed && cur.State != ledger.StateCanceled {
				return fmt.Errorf("issue %s is %s", id, cur.State)
			}
			if !before.IsZero() {
				last, _, err := lastEvent(tx.Context(), l, tx.Base, id)
				if err != nil {
					return err
				}
				if !last.Before(before) {
					return fmt.Errorf("issue %s ended after the cutoff", id)
				}
			}
			cur.Body = ledger.AppendToSection(cur.Body, ledger.SectionDecisions, fmt.Sprintf("- %s cleaned", ledger.Timestamp(tx.Time)))
			is = cur
			return tx.PutIssue(cur)
		})
		if err != nil {
			return err
		}
	}
	left, terr := teardown(is)
	if is.Subject != "" {
		// A job stopped while queued after a retry never reaches finalize. norman stop releases its
		// subject claim on one machine, but a shared ledger releases it only once the mirror has the
		// cancel, and a stop before that change kept it, so a cleaned job would never release it
		// otherwise.
		ref, _ := ledger.SubjectClaimRef(is.Workflow, is.Subject)
		if err := l.ReleaseOwned(ctx, ref, id); err != nil {
			terr = errors.Join(terr, fmt.Errorf("release claim %s: %w", ref, err))
		}
	}
	if !slices.Equal(left.Panes, is.Panes) || left.Tab != is.Tab || !slices.Equal(left.Worktrees, is.Worktrees) {
		_, err = Emit(ctx, l, ledger.MainRef, ledger.CommitOptions{}, ledger.EvIssueCleaned, id, is.Subject, nil, func(tx *ledger.Tx, cur *ledger.Issue) error {
			cur.Panes, cur.Tab, cur.Worktrees = left.Panes, left.Tab, left.Worktrees
			return tx.PutIssue(cur)
		})
		if err != nil {
			return errors.Join(terr, err)
		}
	}
	if terr != nil {
		return fmt.Errorf("issue %s is not fully cleaned; run clean again: %w", id, terr)
	}
	return nil
}

const endedPoll = 100 * time.Millisecond

// WaitEnded waits until the server has ended canceled job id and merged its branch, which is when
// the job can be cleaned. It returns at once for an issue that has no job branch.
func WaitEnded(ctx context.Context, l *ledger.Ledger, id string, timeout time.Duration) error {
	// time.Now rather than l.Now, which is the clock of commit times.
	deadline := time.Now().Add(timeout)
	for {
		sha, err := l.Repo.Resolve(ctx, ledger.JobRef(id))
		// Checked before sha, because a git call cut off by ctx reads as "no such ref".
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if sha == "" {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("the server is still ending the job after %s", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(endedPoll):
		}
	}
}

// CleanCutoff returns the time before which a job must have ended to be cleaned by
// --older-than. A duration that is not positive would put the cutoff at or after now and select
// jobs that just ended, so it is refused.
func CleanCutoff(now time.Time, olderThan string) (time.Time, error) {
	d, err := config.ParseDuration(olderThan)
	if err != nil {
		return time.Time{}, err
	}
	if d <= 0 {
		return time.Time{}, fmt.Errorf("invalid duration %q: must be positive", olderThan)
	}
	return now.Add(-d), nil
}

// CleanableBefore lists the failed or canceled issues, not yet cleaned or with something left
// open by an earlier clean, whose last event is before t.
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
		_, last, _, err := cleanable(ctx, l, is.ID)
		if err != nil {
			continue
		}
		if last.Before(t) {
			ids = append(ids, is.ID)
		}
	}
	return ids, nil
}

// cleanable returns the issue on main, the time of its last event other than issue.cleaned and
// whether it was cleaned before, or why it cannot be cleaned. A job branch that still exists
// means the server has not finished ending the job. A cleaned issue can be cleaned again only
// while it records something still open or still holds its subject claim.
func cleanable(ctx context.Context, l *ledger.Ledger, id string) (*ledger.Issue, time.Time, bool, error) {
	if sha, _ := l.Repo.Resolve(ctx, ledger.JobRef(id)); sha != "" {
		return nil, time.Time{}, false, fmt.Errorf("issue %s still has a job branch; wait for it to finish", id)
	}
	head := mustResolve(ctx, l, ledger.MainRef)
	is, err := l.IssueAt(ctx, head, id)
	if err != nil {
		return nil, time.Time{}, false, err
	}
	if is.State != ledger.StateFailed && is.State != ledger.StateCanceled {
		return nil, time.Time{}, false, fmt.Errorf("issue %s is %s; only failed or canceled issues can be cleaned", id, is.State)
	}
	if node, err := ranElsewhere(ctx, l, head, id); err != nil {
		return nil, time.Time{}, false, err
	} else if node != "" {
		return nil, time.Time{}, false, fmt.Errorf("issue %s ran on node %s, which holds its panes and worktrees; clean it there", id, node)
	}
	last, cleaned, err := lastEvent(ctx, l, head, id)
	if err != nil {
		return nil, time.Time{}, false, err
	}
	if cleaned && len(is.Panes) == 0 && is.Tab == "" && len(is.Worktrees) == 0 && !holdsSubject(ctx, l, is) {
		return nil, time.Time{}, false, fmt.Errorf("issue %s was already cleaned", id)
	}
	return is, last, cleaned, nil
}

func holdsSubject(ctx context.Context, l *ledger.Ledger, is *ledger.Issue) bool {
	ref, ok := ledger.SubjectClaimRef(is.Workflow, is.Subject)
	if !ok {
		return false
	}
	owner, _, _ := l.ClaimOwner(ctx, ref)
	return owner == is.ID
}

// lastEvent returns the time of the last event for id at rev other than issue.cleaned, and
// whether issue.cleaned is among them. A clean that left something open must not restart the
// --older-than wait.
func lastEvent(ctx context.Context, l *ledger.Ledger, rev, id string) (time.Time, bool, error) {
	evs, err := l.EventsAt(ctx, rev, id)
	if err != nil {
		return time.Time{}, false, err
	}
	var last time.Time
	cleaned := false
	for _, e := range evs {
		if e.Type == ledger.EvIssueCleaned {
			cleaned = true
			continue
		}
		if e.Time.After(last) {
			last = e.Time
		}
	}
	return last, cleaned, nil
}

// ErrCleaned is returned for a job that was cleaned and so cannot be retried.
var ErrCleaned = errors.New("cleaned")

func errCleaned(id string) error {
	return fmt.Errorf("issue %s was %w; file a new issue instead", id, ErrCleaned)
}

// wasCleaned reports whether issue.cleaned is recorded for id at rev.
func wasCleaned(ctx context.Context, l *ledger.Ledger, rev, id string) (bool, error) {
	_, cleaned, err := lastEvent(ctx, l, rev, id)
	return cleaned, err
}
