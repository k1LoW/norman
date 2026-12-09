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

// ItemCache keeps what a wait has read, so a wait that polls every two seconds reads an
// issue's history again only when the issue has moved, and a done job's issue file once.
type ItemCache struct {
	issues map[string]cachedItems // issue ID -> items read at head
	done   map[string]WaitItem    // issue.done event ID -> item
}

func NewItemCache() *ItemCache {
	return &ItemCache{issues: map[string]cachedItems{}, done: map[string]WaitItem{}}
}

type cachedItems struct {
	head  string
	items []WaitItem
}

// HumanItems lists what needs a human, which is open questions, failed and external jobs, and jobs
// done at or after since. Each id names one occurrence, so an id the desk already knows never
// hides what the same job does next, such as failing again after a retry. cache may be nil.
func HumanItems(ctx context.Context, l *ledger.Ledger, since time.Time, cache *ItemCache) ([]WaitItem, error) {
	if cache == nil {
		cache = NewItemCache()
	}
	issues, err := l.ListUnarchivedIssues(ctx)
	if err != nil {
		return nil, err
	}
	var items []WaitItem
	for _, is := range issues {
		if is.State != ledger.StateWaiting && is.State != ledger.StateFailed && is.State != ledger.StateExternal {
			continue
		}
		_, head, err := l.Head(ctx, is.ID)
		if err == nil {
			if c, ok := cache.issues[is.ID]; ok && c.head == head {
				items = append(items, c.items...)
				continue
			}
		}
		its := issueItems(ctx, l, is)
		if err == nil {
			cache.issues[is.ID] = cachedItems{head: head, items: its}
		}
		items = append(items, its...)
	}
	dones, err := l.EventsSince(ctx, ledger.EvIssueDone, since)
	if err != nil {
		return nil, err
	}
	for _, e := range dones {
		if it, ok := cache.done[e.ID]; ok {
			items = append(items, it)
			continue
		}
		it := WaitItem{ID: e.Job + "@" + e.ID, Kind: "done", Issue: e.Job, Short: ledger.ShortID(e.Job), Subject: e.Subject}
		if is, err := l.IssueAt(ctx, e.SHA, e.Job); err == nil {
			it.Workflow, it.Subject = is.Workflow, is.Subject
			cache.done[e.ID] = it
		}
		items = append(items, it)
	}
	return items, nil
}

func issueItems(ctx context.Context, l *ledger.Ledger, is *ledger.Issue) []WaitItem {
	base := WaitItem{Issue: is.ID, Short: ledger.ShortID(is.ID), Workflow: is.Workflow, Subject: is.Subject}
	v, err := job.Load(ctx, l, is.ID)
	if is.State == ledger.StateWaiting {
		if err != nil {
			return nil
		}
		var out []WaitItem
		for _, q := range v.OpenQuestions() {
			it := base
			it.ID, it.Kind, it.QID, it.Question, it.Options = is.ID+"/"+q.QID, "question", q.QID, q.Question.Question, q.Options
			out = append(out, it)
		}
		return out
	}
	it := base
	it.ID, it.Kind = is.ID, is.State
	// Without the event the item still has to reach the human, so it falls back to the issue ID
	// rather than being dropped.
	if err == nil {
		if ev := enteringEvent(v); ev != "" {
			it.ID = is.ID + "@" + ev
		}
	}
	return []WaitItem{it}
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
