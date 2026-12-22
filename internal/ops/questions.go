package ops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
)

// Answer texts with a special meaning for agent steps.
const (
	AnswerRetry      = "retry the step"
	AnswerStop       = "stop"
	AnswerPermission = "permission added, continue"
)

// OfferPermission adds AnswerPermission to the options of questions asked after a denial, so the
// human does not have to type it.
func OfferPermission(qs []job.Question) []job.Question {
	out := make([]job.Question, len(qs))
	for i, q := range qs {
		if !slices.Contains(q.Options, AnswerPermission) {
			q.Options = append(slices.Clone(q.Options), AnswerPermission)
		}
		out[i] = q
	}
	return out
}

// LoadTx builds the view of job id as of the commit tx builds on.
func LoadTx(tx *ledger.Tx, id string) (*job.View, error) {
	return loadTx(tx, id)
}

func loadTx(tx *ledger.Tx, id string) (*job.View, error) {
	l := tx.Ledger()
	evs, err := l.EventsAt(tx.Context(), tx.Base, id)
	if err != nil {
		return nil, err
	}
	is, err := tx.Issue(id)
	if err != nil {
		return nil, err
	}
	return job.Build(is, tx.Ref, tx.Base, evs), nil
}

// Wait records questions on the job branch, the issue goes to waiting, the questions get ids and
// are copied into the Questions section, all in one commit with issue.waiting. replaceOpen closes
// questions still open (an asked-back answer re-asks them).
func Wait(ctx context.Context, l *ledger.Ledger, id string, seq *int, source string, qs []job.Question, replaceOpen bool) ([]string, error) {
	if len(qs) == 0 {
		return nil, errors.New("no questions")
	}
	var qids []string
	ref := ledger.JobRef(id)
	_, err := l.Commit(ctx, ref, ledger.CommitOptions{}, func(tx *ledger.Tx) error {
		v, err := loadTx(tx, id)
		if err != nil {
			return err
		}
		is := v.Issue
		if !ledger.Active(is.State) {
			return fmt.Errorf("issue %s is %s", id, is.State)
		}
		next := v.NextQID()
		qids = nil
		data := job.WaitingData{Seq: seq, Source: source}
		if replaceOpen {
			for _, q := range v.OpenQuestions() {
				data.Replaces = append(data.Replaces, q.QID)
			}
		}
		ts := ledger.Timestamp(tx.Time)
		var lines []string
		for i, q := range qs {
			q.QID = "q" + strconv.Itoa(next+i)
			qids = append(qids, q.QID)
			data.Questions = append(data.Questions, q)
			lines = append(lines, job.FormatQuestion(ts, q))
		}
		for _, r := range data.Replaces {
			is.Body = appendUnderQuestion(is.Body, r, fmt.Sprintf("  - %s replaced after asking back (%s)", ts, strings.Join(qids, ", ")))
		}
		is.Body = ledger.AppendToSection(is.Body, ledger.SectionQuestions, lines...)
		is.State = ledger.StateWaiting
		if err := tx.PutIssue(is); err != nil {
			return err
		}
		ev, err := ledger.NewEvent(ledger.EvIssueWaiting, id, is.Subject, data)
		if err != nil {
			return err
		}
		tx.SetEvent(ev)
		return nil
	})
	return qids, err
}

// appendUnderQuestion inserts a sub-item after the question line for qid and its existing
// sub-items.
func appendUnderQuestion(body, qid, line string) string {
	lines := strings.Split(body, "\n")
	idx := -1
	for i, l := range lines {
		f := strings.Fields(l)
		if len(f) >= 3 && f[0] == "-" && (f[2] == qid || strings.HasPrefix(f[2], qid+":")) {
			idx = i
		}
	}
	if idx < 0 {
		return body
	}
	j := idx + 1
	for j < len(lines) && strings.HasPrefix(lines[j], "  ") {
		j++
	}
	out := append([]string{}, lines[:j]...)
	out = append(out, line)
	out = append(out, lines[j:]...)
	return strings.Join(out, "\n")
}

// NoteWithdrawn notes under the question qid in body that it was withdrawn, because another
// branch of its w.any() won.
func NoteWithdrawn(body, qid, ts string) string {
	return appendUnderQuestion(body, qid, fmt.Sprintf("  - %s withdrawn", ts))
}

// ResolveAnswer maps an option number to the option text.
func ResolveAnswer(q *job.QState, answer string) string {
	if n, err := strconv.Atoi(strings.TrimSpace(answer)); err == nil && n >= 1 && n <= len(q.Options) {
		return q.Options[n-1]
	}
	return answer
}

// Answer records a human answer. When it answers the last open question the issue goes back to
// running. A second answer to the same question is refused.
func Answer(ctx context.Context, l *ledger.Ledger, id, qid, answer string) (resolved string, err error) {
	ref := ledger.JobRef(id)
	if sha, _ := l.Repo.Resolve(ctx, ref); sha == "" {
		return "", noRunningJob(ctx, l, id)
	}
	_, err = l.Commit(ctx, ref, ledger.CommitOptions{}, func(tx *ledger.Tx) error {
		v, err := loadTx(tx, id)
		if err != nil {
			return err
		}
		is := v.Issue
		// The question is looked at before the state, because a withdrawn question usually
		// belongs to a job that has moved on to running, and that is what the human needs to hear.
		q := v.Question(qid)
		switch {
		case q == nil:
			return fmt.Errorf("issue %s has no question %s", id, qid)
		case q.Answered:
			return fmt.Errorf("%s is already answered: %s", qid, q.Answer)
		case q.Replaced:
			return fmt.Errorf("%s was replaced after an ask-back", qid)
		case q.Withdrawn:
			return fmt.Errorf("%s was withdrawn because the job no longer waits for it", qid)
		}
		if is.State != ledger.StateWaiting {
			return fmt.Errorf("issue %s is %s, not waiting", id, is.State)
		}
		resolved = ResolveAnswer(q, answer)
		is.Body = ledger.AppendToSection(is.Body, ledger.SectionAnswers, fmt.Sprintf("- %s %s: %s", ledger.Timestamp(tx.Time), qid, oneLine(resolved)))
		remaining := 0
		for _, o := range v.OpenQuestions() {
			switch {
			case o.QID == qid:
			case v.WithdrawnBy(q, o):
				// Noted here rather than when the step finishes, which a stop may never let happen.
				is.Body = NoteWithdrawn(is.Body, o.QID, ledger.Timestamp(tx.Time))
			default:
				remaining++
			}
		}
		if remaining == 0 {
			is.State = ledger.StateRunning
		}
		if err := tx.PutIssue(is); err != nil {
			return err
		}
		ev, err := ledger.NewEvent(ledger.EvIssueAnswered, id, is.Subject, job.AnsweredData{QID: qid, Answer: resolved})
		if err != nil {
			return err
		}
		tx.SetEvent(ev)
		return nil
	})
	return resolved, err
}

// AskBack records a question back to the agent about an open question.
func AskBack(ctx context.Context, l *ledger.Ledger, id, qid, text string) error {
	ref := ledger.JobRef(id)
	if sha, _ := l.Repo.Resolve(ctx, ref); sha == "" {
		return noRunningJob(ctx, l, id)
	}
	_, err := l.Commit(ctx, ref, ledger.CommitOptions{}, func(tx *ledger.Tx) error {
		v, err := loadTx(tx, id)
		if err != nil {
			return err
		}
		is := v.Issue
		q := v.Question(qid)
		// The question is looked at before the state, for the same reason as in Answer.
		switch {
		case q == nil:
			return fmt.Errorf("issue %s has no question %s", id, qid)
		case q.Withdrawn:
			return fmt.Errorf("%s was withdrawn because the job no longer waits for it", qid)
		case !q.Open():
			return fmt.Errorf("%s is already answered or replaced", qid)
		case q.Source == "ask" || q.Source == "blocked":
			return fmt.Errorf("%s did not come from the agent's work; answer it instead", qid)
		}
		if is.State != ledger.StateWaiting {
			return fmt.Errorf("issue %s is %s, not waiting", id, is.State)
		}
		is.Body = appendUnderQuestion(is.Body, qid, fmt.Sprintf("  - %s asked back. %s", ledger.Timestamp(tx.Time), oneLine(text)))
		if err := tx.PutIssue(is); err != nil {
			return err
		}
		ev, err := ledger.NewEvent(ledger.EvIssueAskedBack, id, is.Subject, job.AskedBackData{QID: qid, Text: text})
		if err != nil {
			return err
		}
		tx.SetEvent(ev)
		return nil
	})
	return err
}

// Tell records a message for a running job. The workflow receives it with w.messages(), or from a
// poll that wakes on messages; it returns the message's ID.
func Tell(ctx context.Context, l *ledger.Ledger, id, text string) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", errors.New("the message is empty")
	}
	ref := ledger.JobRef(id)
	// A message committed on main before the job branch exists could miss the branch, so a
	// queued job is refused rather than told.
	if sha, _ := l.Repo.Resolve(ctx, ref); sha == "" {
		return "", noRunningJob(ctx, l, id)
	}
	var mid string
	_, err := l.Commit(ctx, ref, ledger.CommitOptions{}, func(tx *ledger.Tx) error {
		is, err := tx.Issue(id)
		if err != nil {
			return err
		}
		if !ledger.Active(is.State) {
			return fmt.Errorf("issue %s is %s", id, is.State)
		}
		ev, err := ledger.NewEvent(ledger.EvIssueTold, id, is.Subject, job.ToldData{Text: text})
		if err != nil {
			return err
		}
		mid = ev.ID
		tx.SetEvent(ev)
		return nil
	})
	return mid, err
}

// Stop cancels an issue. A running job is canceled on its branch; the server then interrupts the
// agent or command and merges the branch. Other states are canceled on main.
func Stop(ctx context.Context, l *ledger.Ledger, id, reason string) error {
	if node, err := runningElsewhere(ctx, l, id, true); err != nil {
		return err
	} else if node != "" {
		return fmt.Errorf("issue %s is held by node %s; stop it there", id, node)
	}
	ref, _, err := l.Head(ctx, id)
	if err != nil {
		return err
	}
	// A job that runs stays on its branch until the server ends it, so its stop needs no lock, and
	// the server's own stop of a job answered "stop" never waits on a command in another process.
	// It can be stopped even while main conflicts with the mirror's.
	if ref != ledger.MainRef {
		return cancel(ctx, l, ref, id, reason)
	}
	unlock, err := l.LockIssues(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return underClaim(ctx, l, id, func() error {
		// The server starts no job while the issue lock is held, so the job branch read again
		// here is still the one the cancel goes to when it is committed.
		ref, _, err := l.Head(ctx, id)
		if err != nil {
			return err
		}
		if err := cancel(ctx, l, ref, id, reason); err != nil {
			return err
		}
		if ref == ledger.MainRef {
			releaseSubject(ctx, l, id)
		}
		return nil
	})
}

// releaseSubject releases the subject claim of issue id, canceled on main with no job, such as a
// retried issue stopped while queued. No job will end to release it, and the next issue for the
// subject would never start. A shared ledger leaves it to ReleaseFinishedClaims, which waits until
// the mirror has the cancel.
func releaseSubject(ctx context.Context, l *ledger.Ledger, id string) {
	// The cancel is on main already, so a Ctrl-C now must not leave the claim behind; a second
	// stop is refused as already canceled and would never release it. Shared reads the mirror's
	// URL through git too, and on a canceled context it would read a shared ledger as unshared.
	ctx = context.WithoutCancel(ctx)
	if l.Shared(ctx) {
		return
	}
	is, err := l.IssueAt(ctx, mustResolve(ctx, l, ledger.MainRef), id)
	if err != nil {
		return
	}
	if ref, ok := ledger.SubjectClaimRef(is.Workflow, is.Subject); ok {
		// Best effort: the stop itself succeeded, and the server's next pass releases what this
		// could not.
		_ = l.ReleaseOwned(ctx, ref, id)
	}
}

func cancel(ctx context.Context, l *ledger.Ledger, ref, id, reason string) error {
	_, err := Emit(ctx, l, ref, ledger.CommitOptions{}, ledger.EvIssueCanceled, id, "", map[string]any{"reason": reason}, func(tx *ledger.Tx, is *ledger.Issue) error {
		switch is.State {
		case ledger.StateDone, ledger.StateCanceled:
			return fmt.Errorf("issue %s is already %s", id, is.State)
		}
		if ref == ledger.MainRef && (is.State != ledger.StateProposed && is.State != ledger.StateQueued && is.State != ledger.StateFailed) {
			return fmt.Errorf("issue %s is %s without a job branch", id, is.State)
		}
		is.State = ledger.StateCanceled
		is.Body = ledger.AppendToSection(is.Body, ledger.SectionDecisions, fmt.Sprintf("- %s stopped. %s", ledger.Timestamp(tx.Time), oneLine(reason)))
		return tx.PutIssue(is)
	})
	return err
}

// Retry puts a failed or canceled issue back in the queue after taking its subject claim again.
func Retry(ctx context.Context, l *ledger.Ledger, id string) error {
	if sha, _ := l.Repo.Resolve(ctx, ledger.JobRef(id)); sha != "" {
		return fmt.Errorf("issue %s still has a job branch; wait for it to finish", id)
	}
	if node, err := runningElsewhere(ctx, l, id, true); err != nil {
		return err
	} else if node != "" {
		return fmt.Errorf("node %s still holds issue %s; retry it there, or once that node has released it", node, id)
	}
	unlock, err := l.LockIssues(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return underClaim(ctx, l, id, func() error { return retry(ctx, l, id) })
}

func retry(ctx context.Context, l *ledger.Ledger, id string) error {
	is, err := l.IssueAt(ctx, mustResolve(ctx, l, ledger.MainRef), id)
	if err != nil {
		return err
	}
	if is.State != ledger.StateFailed && is.State != ledger.StateCanceled {
		return fmt.Errorf("issue %s is %s; only failed or canceled issues can be retried", id, is.State)
	}
	if cleaned, err := wasCleaned(ctx, l, mustResolve(ctx, l, ledger.MainRef), id); err != nil {
		return err
	} else if cleaned {
		return errCleaned(id)
	}
	// On a shared ledger the node that starts the job takes the subject claim together with the job
	// claim. Taken here, it would name this node, which the issue's affinity may exclude, and no
	// node could start the job.
	if is.Subject != "" && !l.Shared(ctx) {
		ref, _ := ledger.SubjectClaimRef(is.Workflow, is.Subject)
		ok, err := ClaimFor(ctx, l, ref, id)
		if err != nil {
			return err
		}
		if !ok {
			owner, _, _ := l.ClaimOwner(ctx, ref)
			return fmt.Errorf("another %s job for %s is running: %s", is.Workflow, is.Subject, owner)
		}
	}
	_, err = Emit(ctx, l, ledger.MainRef, ledger.CommitOptions{}, ledger.EvIssueRetried, id, is.Subject, nil, func(tx *ledger.Tx, is *ledger.Issue) error {
		if is.State != ledger.StateFailed && is.State != ledger.StateCanceled {
			return fmt.Errorf("issue %s is %s", id, is.State)
		}
		// Clean leaves the state as it is, so only the event shows a clean that landed after the
		// check above.
		if cleaned, err := wasCleaned(tx.Context(), l, tx.Base, id); err != nil {
			return err
		} else if cleaned {
			return errCleaned(id)
		}
		is.State = ledger.StateQueued
		// A retry resumes in the job directory, panes and worktrees of the node that ran the job,
		// so it runs there again.
		if l.Shared(tx.Context()) {
			if node, err := ranOn(tx.Context(), l, tx.Base, id); err != nil {
				return err
			} else if node != "" {
				is.Node = node
			}
		}
		is.Body = ledger.AppendToSection(is.Body, ledger.SectionDecisions, fmt.Sprintf("- %s retrying", ledger.Timestamp(tx.Time)))
		return tx.PutIssue(is)
	})
	if errors.Is(err, ErrCleaned) && is.Subject != "" {
		// The claim was taken above for a job that will never run again. On other errors it is
		// kept, since a retry that won concurrently holds it under the same job ID.
		ref, _ := ledger.SubjectClaimRef(is.Workflow, is.Subject)
		_ = l.ReleaseOwned(ctx, ref, id)
	}
	return err
}

// ClaimFor takes a claim for job id; a claim the job already holds counts as taken.
func ClaimFor(ctx context.Context, l *ledger.Ledger, ref, id string) (bool, error) {
	ok, err := l.Claim(ctx, ref, id)
	// A shared ledger's Claim already counts a claim the job holds, and the local ref alone does
	// not say who holds it on the mirror.
	if err != nil || ok || l.Shared(ctx) {
		return ok, err
	}
	owner, _, err := l.ClaimOwner(ctx, ref)
	if err != nil {
		return false, err
	}
	return owner == id, nil
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "\n", " ")), " ")
}
