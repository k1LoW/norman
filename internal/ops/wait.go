package ops

import (
	"context"
	"encoding/json"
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

// HumanItems lists what needs a human and is not in known, which is open questions, failed and
// external jobs, and jobs done at or after since. Each id names one occurrence, so an id the
// desk already knows never hides what the same job does next, such as failing again after a
// retry. cache may be nil.
func HumanItems(ctx context.Context, l *ledger.Ledger, since time.Time, known []string, cache *ItemCache) ([]WaitItem, error) {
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
		if _, head, err := l.Head(ctx, is.ID); err == nil {
			if c, ok := cache.issues[is.ID]; ok && c.head == head {
				items = append(items, c.items...)
				continue
			}
		}
		v, err := job.Load(ctx, l, is.ID)
		if err != nil {
			// The item still has to reach the human, so a failed or external job falls back to
			// its issue ID. Nothing is cached, so the next poll reads it again.
			if is.State != ledger.StateWaiting {
				items = append(items, WaitItem{ID: is.ID, Kind: is.State, Issue: is.ID, Short: ledger.ShortID(is.ID), Workflow: is.Workflow, Subject: is.Subject})
			}
			continue
		}
		its := viewItems(v)
		cache.issues[is.ID] = cachedItems{head: v.Head, items: its}
		items = append(items, its...)
	}
	dones, err := l.EventsSince(ctx, ledger.EvIssueDone, since)
	if err != nil {
		return nil, err
	}
	for _, e := range dones {
		it := WaitItem{ID: e.Job + "@" + e.ID, Kind: "done", Issue: e.Job, Short: ledger.ShortID(e.Job), Subject: e.Subject}
		// Known done jobs are left before their issue is read, since --since keeps every job done
		// since the desk opened in this list.
		if Known(known, it) {
			continue
		}
		if c, ok := cache.done[e.ID]; ok {
			items = append(items, c)
			continue
		}
		if is, err := l.DoneIssueAt(ctx, e.SHA, e.Job); err == nil {
			it.Workflow, it.Subject = is.Workflow, is.Subject
			cache.done[e.ID] = it
		}
		items = append(items, it)
	}
	return slices.DeleteFunc(items, func(it WaitItem) bool { return Known(known, it) }), nil
}

// viewItems reads the state, the questions and the events from one view of the job, since the
// issue may have moved on since it was listed.
func viewItems(v *job.View) []WaitItem {
	is := v.Issue
	base := WaitItem{Issue: is.ID, Short: ledger.ShortID(is.ID), Workflow: is.Workflow, Subject: is.Subject}
	switch is.State {
	case ledger.StateWaiting:
		var out []WaitItem
		for _, q := range v.OpenQuestions() {
			it := base
			it.ID, it.Kind, it.QID, it.Question, it.Options = is.ID+"/"+q.QID, "question", q.QID, q.Question.Question, q.Options
			out = append(out, it)
		}
		return out
	case ledger.StateFailed, ledger.StateExternal:
		if v.Cleaned {
			return nil
		}
		it := base
		it.ID, it.Kind = is.ID, is.State
		if ev := EnteringEvent(v); ev != "" {
			it.ID = is.ID + "@" + ev
		}
		return []WaitItem{it}
	}
	return nil
}

// EnteringEvent returns the id of the event that put the job in its current failed or external
// state, the last issue.failed or the step.started of the poll step in flight. A poll that
// started after an external poll was woken by a message belongs to the same wait, since telling
// the job something needs no human, so it keeps the id of the poll that began the wait.
func EnteringEvent(v *job.View) string {
	switch v.Issue.State {
	case ledger.StateFailed:
		for _, e := range slices.Backward(v.Events) {
			if e.Type == ledger.EvIssueFailed {
				return e.ID
			}
		}
	case ledger.StateExternal:
		st := v.InFlight()
		if st == nil || st.StartedIdx >= len(v.Events) {
			return ""
		}
		id := v.Events[st.StartedIdx].ID
		// A retry runs the workflow from its history again, so a wait begun before it is over.
		retried := -1
		for i, e := range v.Events {
			if e.Type == ledger.EvIssueRetried {
				retried = i
			}
		}
		for i := len(v.Steps) - 2; i >= 0; i-- {
			p := v.Steps[i]
			if p.Kind != job.KindPoll {
				continue
			}
			var a job.CommandArgs
			_ = json.Unmarshal(p.Args, &a)
			// A question asked after the poll started needed the human, so the wait it began is over.
			if a.State != ledger.StateExternal || !p.WokenByMessage() || p.StartedIdx >= len(v.Events) || v.LastWaitingIdx > p.StartedIdx || retried > p.StartedIdx {
				break
			}
			id = v.Events[p.StartedIdx].ID
		}
		return id
	}
	return ""
}

// Known reports whether the desk has seen it, by its id or by the id with the issue written
// as the short id.
func Known(known []string, it WaitItem) bool {
	short := ledger.ShortID(it.Issue) + strings.TrimPrefix(it.ID, it.Issue)
	return slices.Contains(known, it.ID) || slices.Contains(known, short)
}
