package ops

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
)

// WaitItem is one thing that needs a human.
type WaitItem struct {
	ID       string   `json:"id"`
	Kind     string   `json:"kind"` // question, failed, external, done
	Issue    string   `json:"issue"`
	Short    string   `json:"short"`
	Workflow string   `json:"workflow"`
	Subject  string   `json:"subject,omitempty"`
	QID      string   `json:"qid,omitempty"`
	Question string   `json:"question,omitempty"`
	Options  []string `json:"options,omitempty"`
}

// HumanItems lists what needs a human, which is open questions, failed and external jobs, and jobs
// done at or after since. Each id names one occurrence, so an id the desk already knows never
// hides what the same job does next, such as failing again after a retry.
func HumanItems(ctx context.Context, l *ledger.Ledger, since time.Time) ([]WaitItem, error) {
	issues, err := l.ListIssues(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[string]*ledger.Issue{}
	var items []WaitItem
	for _, is := range issues {
		byID[is.ID] = is
		base := WaitItem{Issue: is.ID, Short: ledger.ShortID(is.ID), Workflow: is.Workflow, Subject: is.Subject}
		switch is.State {
		case ledger.StateWaiting:
			v, err := job.Load(ctx, l, is.ID)
			if err != nil {
				continue
			}
			for _, q := range v.OpenQuestions() {
				it := base
				it.ID, it.Kind, it.QID, it.Question, it.Options = is.ID+"/"+q.QID, "question", q.QID, q.Question.Question, q.Options
				items = append(items, it)
			}
		case ledger.StateFailed, ledger.StateExternal:
			v, err := job.Load(ctx, l, is.ID)
			if err != nil {
				continue
			}
			it := base
			it.ID, it.Kind = is.ID, is.State
			// Without the event the item still has to reach the human, so it falls back to the
			// issue ID rather than being dropped.
			if ev := enteringEvent(v); ev != "" {
				it.ID = is.ID + "@" + ev
			}
			items = append(items, it)
		}
	}
	dones, err := l.EventsSince(ctx, ledger.EvIssueDone, since)
	if err != nil {
		return nil, err
	}
	for _, e := range dones {
		it := WaitItem{ID: e.Job + "@" + e.ID, Kind: "done", Issue: e.Job, Short: ledger.ShortID(e.Job)}
		if is := byID[e.Job]; is != nil {
			it.Workflow, it.Subject = is.Workflow, is.Subject
		}
		items = append(items, it)
	}
	return items, nil
}

// enteringEvent returns the id of the event that put the job in its current failed or external
// state, the last issue.failed or the step.started of the poll step in flight.
func enteringEvent(v *job.View) string {
	switch v.Issue.State {
	case ledger.StateFailed:
		for _, e := range slices.Backward(v.Events) {
			if e.Type == ledger.EvIssueFailed {
				return e.ID
			}
		}
	case ledger.StateExternal:
		if st := v.InFlight(); st != nil && st.StartedIdx < len(v.Events) {
			return v.Events[st.StartedIdx].ID
		}
	}
	return ""
}

// Known reports whether the desk has seen it, by its id or by the id with the issue written
// as the short id.
func Known(known []string, it WaitItem) bool {
	short := ledger.ShortID(it.Issue) + strings.TrimPrefix(it.ID, it.Issue)
	return slices.Contains(known, it.ID) || slices.Contains(known, short)
}
