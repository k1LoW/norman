// Package job derives the state of one job from its issue file and its event history. The server
// and the claude hooks both use it, so they read the ledger the same way.
package job

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/workflow"
)

// Kinds of SDK calls.
const (
	KindAgent    = "agent"
	KindCommand  = "command"
	KindPoll     = "poll"
	KindAsk      = "ask"
	KindSession  = "session"
	KindWorktree = "worktree"
	KindMessages = "messages"
	KindAny      = "any"
)

// KindTimer is a kind of w.any() branch only; it is never a step of its own.
const KindTimer = "timer"

// Delivery kinds recorded in step.delivered.
const (
	DeliverLaunch  = "launch"
	DeliverPrompt  = "prompt"
	DeliverAnswer  = "answer"
	DeliverAskback = "askback"
	DeliverRetry   = "retry"
	DeliverResume  = "resume"
	DeliverCommand = "command"
)

type StartedData struct {
	Seq      int             `json:"seq"`
	Kind     string          `json:"kind"`
	ArgsHash string          `json:"args_hash"`
	Site     string          `json:"site"`
	Attempt  string          `json:"attempt"`
	Session  string          `json:"session,omitempty"`
	Label    string          `json:"label,omitempty"`
	Args     json.RawMessage `json:"args,omitempty"`
	// Checked marks a step whose durations are checked before it runs. A step started by a
	// server from before the check has none, so that it keeps running as it did after an upgrade.
	Checked bool `json:"checked,omitempty"`
}

// IssueStartedData is the data of issue.started.
type IssueStartedData struct {
	WorkflowRev string `json:"workflow_rev"`
	// Node is recorded so that a later retry or clean of the job goes to the node whose disk and
	// Herdr hold what the job left.
	Node string `json:"node,omitempty"`
	// LedgerLink marks a job whose w.ledger is reached through its link under rev/jobs/. A job first
	// started by a server from before the link has none and keeps rev/<workflow_rev>/, which its
	// recorded args name, so that it still replays after an upgrade.
	LedgerLink bool `json:"ledger_link,omitempty"`
}

type DeliveredData struct {
	Seq      int    `json:"seq"`
	Attempt  string `json:"attempt"`
	Pane     string `json:"pane,omitempty"`
	Launched bool   `json:"launched,omitempty"`
	Kind     string `json:"kind,omitempty"`
}

type FinishedData struct {
	Seq    int             `json:"seq"`
	Status string          `json:"status"`
	Result json.RawMessage `json:"result,omitempty"`
	Reason string          `json:"reason,omitempty"`
}

// FailedData is the data of issue.failed. Thrown is set when the workflow threw, by fail() or
// by an uncaught exception, as opposed to the server ending the job for its own reason.
type FailedData struct {
	Reason string `json:"reason"`
	Thrown bool   `json:"thrown,omitempty"`
}

type PolledData struct {
	Seq      int             `json:"seq"`
	Outputs  json.RawMessage `json:"outputs,omitempty"`
	ExitCode int             `json:"exit_code,omitempty"`
}

type Question struct {
	QID         string   `json:"qid"`
	Label       string   `json:"label,omitempty"`
	Question    string   `json:"question"`
	Options     []string `json:"options,omitempty"`
	Recommended *int     `json:"recommended,omitempty"`
	Reason      string   `json:"reason,omitempty"`
}

type WaitingData struct {
	Seq       *int       `json:"seq,omitempty"`
	Source    string     `json:"source,omitempty"`
	Questions []Question `json:"questions"`
	Replaces  []string   `json:"replaces,omitempty"`
}

type AnsweredData struct {
	QID    string `json:"qid"`
	Answer string `json:"answer"`
}

type AskedBackData struct {
	QID  string `json:"qid"`
	Text string `json:"text"`
}

// ToldData is the data of issue.told.
type ToldData struct {
	Text string `json:"text"`
}

// Message is one message told to a job, as the workflow receives it. ID is the issue.told
// event's ID.
type Message struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// MessagesResult is the part of a poll result that carries the messages it received.
type MessagesResult struct {
	Messages []Message `json:"messages,omitempty"`
	// Woken is set on a poll that a message ended before until returned true. A poll can also
	// receive messages on the check that ended it, which is not a wake.
	Woken bool `json:"woken,omitempty"`
}

// MState tracks one message.
type MState struct {
	Message
	Received bool
}

type Delivery struct {
	DeliveredData
	Time time.Time
	// Idx is the position of the event in the history. Commit times have one-second resolution,
	// so the order of events is decided by position, not by time.
	Idx int
}

// Step is everything recorded about one SDK call (one seq).
type Step struct {
	StartedData
	Started    time.Time
	StartedIdx int
	Deliveries []Delivery
	Finished   *FinishedData
	FinishedAt time.Time
	Polled     json.RawMessage
	HasPolled  bool
}

func (s *Step) InFlight() bool { return s.Finished == nil }

// Pane returns the pane the step's agent or command was last delivered to.
func (s *Step) Pane() string {
	for _, v := range slices.Backward(s.Deliveries) {
		if v.Pane != "" {
			return v.Pane
		}
	}
	return ""
}

// QState tracks one question.
type QState struct {
	Question
	Source   string
	Seq      *int
	AskedAt  time.Time
	AskedIdx int
	Answer   string
	Answered bool
	// AnsweredIdx is the position of the issue.answered event, -1 while unanswered.
	AnsweredIdx int
	Replaced    bool
	// Withdrawn is set on a question of a w.any() step that another branch won.
	Withdrawn bool
	AskedBack []string
	// holdsAskBack is set on the question for a screen that kept an ask-back from being delivered.
	holdsAskBack bool
}

func (q *QState) Open() bool { return !q.Answered && !q.Replaced && !q.Withdrawn }

type View struct {
	Issue  *ledger.Issue
	Ref    string
	Head   string
	Events []ledger.EventCommit
	Steps  []*Step
	// Questions in the order they were asked.
	Questions []*QState
	// Messages in the order they were told.
	Messages []*MState

	StartedAt      time.Time // last issue.started
	RetriedAt      time.Time
	LastWaiting    time.Time // last issue.waiting
	LastWaitingIdx int       // its position, unless it is for a screen met after an ask-back
	Cleaned        bool
	// LedgerLink is IssueStartedData.LedgerLink of the first start.
	LedgerLink bool
	// Parked is set from when norman closes the panes and tab of a job waiting in external or for
	// a human until a step opens new ones, also when the job has stopped waiting by then. A
	// finished job is never parked.
	Parked bool
	// ParkedSinceDelivery is whether issue.parked came after the last step.delivered, also when
	// the park left a pane it could not close, so that Parked is false.
	ParkedSinceDelivery bool
	// Commit times and positions of the events after which a prompt must be (re)sent.
	lastAnswered     time.Time
	lastAskedBack    time.Time
	lastAnsweredIdx  int
	lastAskedBackIdx int
}

// Load builds the view of job id from the ledger.
func Load(ctx context.Context, l *ledger.Ledger, id string) (*View, error) {
	ref, head, err := l.Head(ctx, id)
	if err != nil {
		return nil, err
	}
	is, err := l.IssueAt(ctx, head, id)
	if err != nil {
		return nil, err
	}
	evs, err := l.EventsAt(ctx, head, id)
	if err != nil {
		return nil, err
	}
	return Build(is, ref, head, evs), nil
}

// Build derives the view from an issue and its events (oldest first).
func Build(is *ledger.Issue, ref, head string, evs []ledger.EventCommit) *View {
	v := &View{Issue: is, Ref: ref, Head: head, Events: evs, LastWaitingIdx: -1, lastAnsweredIdx: -1, lastAskedBackIdx: -1}
	steps := map[int]*Step{}
	qs := map[string]*QState{}
	thrown := false  // whether the job last ended because its workflow threw
	stepped := false // whether a step started since the last retry
	for i, e := range evs {
		switch e.Type {
		case ledger.EvIssueStarted:
			// Use the first start because replay after a retry must see the same clock as the first run.
			if v.StartedAt.IsZero() {
				v.StartedAt = e.Time
				// The first start decides, because the recorded args hold the path it gave.
				var d IssueStartedData
				v.LedgerLink = e.Decode(&d) == nil && d.LedgerLink
			}
		case ledger.EvStepStarted:
			// An ask-back belongs to the step whose question it was about, which may have ended
			// before the reply came.
			v.lastAskedBackIdx = -1
			var d StartedData
			if e.Decode(&d) == nil {
				steps[d.Seq] = &Step{StartedData: d, Started: e.Time, StartedIdx: i}
				stepped = true
			}
		case ledger.EvStepDelivered:
			v.ParkedSinceDelivery = false
			var d DeliveredData
			if e.Decode(&d) == nil {
				if s := steps[d.Seq]; s != nil {
					s.Deliveries = append(s.Deliveries, Delivery{DeliveredData: d, Time: e.Time, Idx: i})
				}
			}
		case ledger.EvStepFinished:
			var d FinishedData
			if e.Decode(&d) == nil {
				if s := steps[d.Seq]; s != nil {
					s.Finished = &d
					s.FinishedAt = e.Time
					if s.Kind == KindAny || s.Kind == KindAgent {
						for _, q := range v.Questions {
							if (s.Kind == KindAgent || q.Source == "ask") && q.Seq != nil && *q.Seq == d.Seq && q.AskedIdx > s.StartedIdx && q.Open() {
								q.Withdrawn = true
							}
						}
					}
				}
			}
		case ledger.EvStepPolled:
			var d PolledData
			if e.Decode(&d) == nil {
				if s := steps[d.Seq]; s != nil {
					s.Polled, s.HasPolled = d.Outputs, true
				}
			}
		case ledger.EvIssueWaiting:
			var d WaitingData
			if e.Decode(&d) == nil {
				v.LastWaiting = e.Time
				// A screen that holds an ask-back up does not answer it, so the ask-back stays the
				// newer of the two and is still delivered and its reply awaited.
				holdsAskBack := d.Source == "blocked" && v.lastAskedBackIdx > v.LastWaitingIdx
				if !holdsAskBack {
					v.LastWaitingIdx = i
				}
				for _, r := range d.Replaces {
					if q := qs[r]; q != nil {
						q.Replaced = true
					}
				}
				for _, q := range d.Questions {
					st := &QState{Question: q, Source: d.Source, Seq: d.Seq, AskedAt: e.Time, AskedIdx: i, AnsweredIdx: -1, holdsAskBack: holdsAskBack}
					qs[q.QID] = st
					v.Questions = append(v.Questions, st)
				}
			}
		case ledger.EvIssueAnswered:
			var d AnsweredData
			if e.Decode(&d) == nil {
				if q := qs[d.QID]; q != nil {
					q.Answer, q.Answered, q.AnsweredIdx = d.Answer, true, i
					// The first answer to a question of an any decides it, so the other questions
					// of the any are withdrawn now rather than when the step finishes, and an
					// answer to them in between is refused instead of being dropped.
					for _, o := range v.Questions {
						if withdrawnBy(steps, q, o) {
							o.Withdrawn = true
						}
					}
				}
				// The answer to a screen met after an ask-back carries nothing for claude, and may
				// come while claude writes its reply.
				if q := qs[d.QID]; q == nil || !q.holdsAskBack {
					v.lastAnswered, v.lastAnsweredIdx = e.Time, i
				}
			}
		case ledger.EvIssueAskedBack:
			var d AskedBackData
			if e.Decode(&d) == nil {
				if q := qs[d.QID]; q != nil {
					q.AskedBack = append(q.AskedBack, d.Text)
				}
				v.lastAskedBack, v.lastAskedBackIdx = e.Time, i
			}
		case ledger.EvIssueTold:
			var d ToldData
			if e.Decode(&d) == nil {
				v.Messages = append(v.Messages, &MState{ID: e.ID, Text: d.Text})
			}
		case ledger.EvIssueFailed:
			var d FailedData
			thrown = e.Decode(&d) == nil && d.Thrown
		case ledger.EvIssueCanceled:
			thrown = false
		case ledger.EvIssueRetried:
			v.RetriedAt = e.Time
			// The step that failed the job, the steps after it and any step left in flight run
			// again. The last step is not always the one that failed the job, because a workflow
			// may catch a step's error and run more steps before it fails, and keeping the failed
			// record would only throw the same error again on replay. That only holds when the
			// workflow threw: a job stopped or failed by the server resumes where it was, even
			// after a step failure the workflow recovered from. A retry that follows another
			// with no step in between keeps what the earlier one kept, because what is left
			// already ends just before the step the job stopped on.
			from := -1
			if stepped {
				from = rewindFrom(steps, thrown)
			}
			thrown, stepped = false, false
			for seq, s := range steps {
				if s.Finished == nil || (from >= 0 && seq >= from) {
					delete(steps, seq)
				}
			}
			for _, q := range qs {
				if q.Open() {
					q.Replaced = true
				}
			}
		case ledger.EvIssueCleaned:
			v.Cleaned = true
		case ledger.EvIssueParked:
			v.ParkedSinceDelivery = true
		}
	}
	v.Parked = v.ParkedSinceDelivery && is.State != ledger.StateDone && is.State != ledger.StateCanceled && len(is.Panes) == 0 && is.Tab == ""
	seqs := make([]int, 0, len(steps))
	for s := range steps {
		seqs = append(seqs, s)
	}
	sort.Ints(seqs)
	for i, s := range seqs {
		if s != i {
			break // a gap means later records cannot be replayed
		}
		v.Steps = append(v.Steps, steps[s])
	}
	// Received is decided by the step results that replay will return, not by event order, so
	// that a message told while its receiving step was being finished stays pending, and a
	// retry that runs that step again delivers it again.
	received := map[string]bool{}
	for _, s := range v.Steps {
		for _, m := range s.ReceivedMessages() {
			received[m.ID] = true
		}
	}
	for _, m := range v.Messages {
		m.Received = received[m.ID]
	}
	return v
}

// withdrawnBy reports whether an answer to q withdraws the open question o, which holds when
// both were asked by the same in-flight w.any() step.
func withdrawnBy(steps map[int]*Step, q, o *QState) bool {
	if o == q || !o.Open() || q.Source != "ask" || o.Source != "ask" || q.Seq == nil || o.Seq == nil || *q.Seq != *o.Seq {
		return false
	}
	s := steps[*q.Seq]
	return s != nil && s.Kind == KindAny && s.Finished == nil && q.AskedIdx > s.StartedIdx && o.AskedIdx > s.StartedIdx
}

// WithdrawnBy reports whether an answer to q would withdraw the open question o.
func (v *View) WithdrawnBy(q, o *QState) bool {
	steps := map[int]*Step{}
	for _, s := range v.Steps {
		steps[s.Seq] = s
	}
	return withdrawnBy(steps, q, o)
}

// ReceivedMessages returns the messages the step's result handed to the workflow.
func (s *Step) ReceivedMessages() []Message {
	if s.Finished == nil || len(s.Finished.Result) == 0 {
		return nil
	}
	switch s.Kind {
	case KindMessages:
		var ms []Message
		_ = json.Unmarshal(s.Finished.Result, &ms)
		return ms
	case KindPoll:
		var r MessagesResult
		_ = json.Unmarshal(s.Finished.Result, &r)
		return r.Messages
	case KindAny:
		var a AnyArgs
		var r AnyResult
		if json.Unmarshal(s.Args, &a) != nil || json.Unmarshal(s.Finished.Result, &r) != nil || r.Index == nil {
			return nil
		}
		if i := *r.Index; i >= 0 && i < len(a.Branches) && a.Branches[i].Kind == KindMessages {
			var ms []Message
			_ = json.Unmarshal(r.Value, &ms)
			return ms
		}
	}
	return nil
}

// WokenByMessage reports whether a message ended the poll step before until returned true.
func (s *Step) WokenByMessage() bool {
	if s.Kind != KindPoll || s.Finished == nil || len(s.Finished.Result) == 0 {
		return false
	}
	var r MessagesResult
	_ = json.Unmarshal(s.Finished.Result, &r)
	return r.Woken
}

// PendingMessages returns the messages told to the job that the workflow has not received, oldest
// first. It is never nil, so that it encodes as an empty list.
func (v *View) PendingMessages() []Message {
	out := []Message{}
	for _, m := range v.Messages {
		if !m.Received {
			out = append(out, m.Message)
		}
	}
	return out
}

// rewindFrom returns the seq a retry runs again from, or -1 when every finished step stays.
// workflowThrew tells whether the job ended because its workflow threw.
func rewindFrom(steps map[int]*Step, workflowThrew bool) int {
	maxSeq := -1
	for seq := range steps {
		maxSeq = max(maxSeq, seq)
	}
	from := -1
	if workflowThrew {
		for seq, s := range steps {
			if s.Finished != nil && s.Finished.Status == "failed" && threw(s) && seq > from {
				from = seq
			}
		}
	}
	if from >= 0 {
		return from
	}
	// A failed last step is what the job stopped on even when it did not throw, such as one
	// with allowFailure.
	if s := steps[maxSeq]; s != nil && s.Finished != nil && s.Finished.Status == "failed" {
		return maxSeq
	}
	return -1
}

// threw reports whether the step's failure was thrown into the workflow, following sdk.js: agent
// and command throw unless called with allowFailure, poll and any always throw, and worktree, ask
// and session return their result without throwing.
func threw(s *Step) bool {
	switch s.Kind {
	case KindPoll, KindAny:
		return true
	case KindAgent, KindCommand:
		var a struct {
			AllowFailure bool `json:"allowFailure"`
		}
		return len(s.Args) == 0 || json.Unmarshal(s.Args, &a) != nil || !a.AllowFailure
	default:
		return false
	}
}

// Records turns the steps into replay records.
func (v *View) Records() []workflow.Record {
	recs := make([]workflow.Record, 0, len(v.Steps))
	for _, s := range v.Steps {
		r := workflow.Record{Seq: s.Seq, Kind: s.Kind, ArgsHash: s.ArgsHash, Site: s.Site, Time: s.Started}
		if s.Finished != nil {
			r.Result = s.Finished.Result
			if len(r.Result) == 0 {
				r.Result = json.RawMessage("null")
			}
			r.Time = s.FinishedAt
		}
		recs = append(recs, r)
	}
	return recs
}

// InFlight returns the step that was started and has no result yet.
func (v *View) InFlight() *Step {
	if n := len(v.Steps); n > 0 && v.Steps[n-1].InFlight() {
		return v.Steps[n-1]
	}
	return nil
}

func (v *View) StepCount() int {
	n := 0
	for _, e := range v.Events {
		if e.Type == ledger.EvStepStarted && !e.Time.Before(v.RetriedAt) {
			n++
		}
	}
	return n
}

// OpenQuestions returns questions without an answer that were not replaced.
func (v *View) OpenQuestions() []*QState {
	var out []*QState
	for _, q := range v.Questions {
		if q.Open() {
			out = append(out, q)
		}
	}
	return out
}

func (v *View) Question(qid string) *QState {
	for _, q := range v.Questions {
		if q.QID == qid {
			return q
		}
	}
	return nil
}

// NextQID numbers questions per issue as q1, q2, ...
func (v *View) NextQID() int {
	max := 0
	for _, q := range v.Questions {
		if n, err := strconv.Atoi(strings.TrimPrefix(q.QID, "q")); err == nil && n > max {
			max = n
		}
	}
	return max + 1
}

// LastPromptTrigger is the time of the last commit after which a prompt goes to the step's
// agent, step.started, issue.answered or issue.asked_back. A result.json counts only when it was
// written after this time. step.delivered is not used, it is committed after delivery, and a
// result written in between must not be treated as stale.
func (v *View) LastPromptTrigger(s *Step) time.Time {
	t := s.Started
	if v.lastAnswered.After(t) {
		t = v.lastAnswered
	}
	if v.lastAskedBack.After(t) {
		t = v.lastAskedBack
	}
	return t
}

// PromptDeliveredSince reports whether a prompt (not just a launch) reached the step's agent
// after the event at position idx.
func (s *Step) PromptDeliveredSince(idx int) bool {
	for _, d := range s.Deliveries {
		if !d.Launched && d.Attempt == s.Attempt && d.Idx > idx {
			return true
		}
	}
	return false
}

// LastPromptIdx is the position of the last prompt delivered for the current attempt, or the
// step's start.
func (s *Step) LastPromptIdx() int {
	idx := s.StartedIdx
	for _, d := range s.Deliveries {
		if !d.Launched && d.Attempt == s.Attempt && d.Idx > idx {
			idx = d.Idx
		}
	}
	return idx
}

// DenialWindowStart is where a denial counts toward the current questions, the last prompt that
// was not an ask-back (an ask-back replaces questions, the denial behind them still stands), or
// the step's start. Commit times are truncated to the second, hence the second of slack.
func (s *Step) DenialWindowStart() time.Time {
	t := s.Started
	for _, d := range s.Deliveries {
		if !d.Launched && d.Attempt == s.Attempt && d.Kind != DeliverAskback && d.Time.After(t) {
			t = d.Time
		}
	}
	return t.Add(-time.Second)
}

// LaunchedSince reports whether claude was started for the current attempt after position idx.
func (s *Step) LaunchedSince(idx int) bool {
	for _, d := range s.Deliveries {
		if d.Launched && d.Attempt == s.Attempt && d.Idx > idx {
			return true
		}
	}
	return false
}

// PendingAnswerDelivery reports whether questions were answered (or asked back) after the last
// issue.waiting of this step and the agent has not been told yet.
func (v *View) PendingAnswerDelivery(s *Step) bool {
	if v.LastWaitingIdx < s.StartedIdx {
		return false
	}
	trig := max(v.lastAnsweredIdx, v.lastAskedBackIdx)
	if trig < v.LastWaitingIdx {
		return false
	}
	return !s.PromptDeliveredSince(trig)
}

// AskedBackPending reports an asked-back that has not been delivered yet.
func (v *View) AskedBackPending(s *Step) bool {
	if v.lastAskedBackIdx < v.LastWaitingIdx {
		return false
	}
	return !s.PromptDeliveredSince(v.lastAskedBackIdx)
}

// AwaitingAskedBackAnswer reports that an asked-back came after the last questions, the agent's
// next result must be needs_human.
func (v *View) AwaitingAskedBackAnswer() bool {
	return v.lastAskedBackIdx > v.LastWaitingIdx
}

// WaitingDuration sums the time spent waiting for humans since t, from each issue.waiting to the
// issue.answered that answered its last open question.
func (v *View) WaitingDuration(since, now time.Time) time.Duration {
	var total time.Duration
	var start time.Time
	// The seq of each open question asked by an ask, so that the step.finished of an any
	// closes the questions it withdrew.
	open := map[string]*int{}
	closeIfNone := func(at time.Time) {
		if len(open) == 0 && !start.IsZero() {
			total += at.Sub(start)
			start = time.Time{}
		}
	}
	for _, e := range v.Events {
		if e.Time.Before(since) {
			continue
		}
		if e.Time.After(now) {
			break // asked about a past moment, later events have not happened yet
		}
		switch e.Type {
		case ledger.EvIssueWaiting:
			var d WaitingData
			if e.Decode(&d) == nil {
				for _, r := range d.Replaces {
					delete(open, r)
				}
				var seq *int
				if d.Source == "ask" {
					seq = d.Seq
				}
				for _, q := range d.Questions {
					open[q.QID] = seq
				}
				if start.IsZero() {
					start = e.Time
				}
			}
		case ledger.EvIssueAnswered:
			var d AnsweredData
			if e.Decode(&d) == nil {
				// An answer to one question of an any withdraws the others, and an ask step
				// has no other question of its seq, so the seq is closed as a whole.
				if seq := open[d.QID]; seq != nil {
					for qid, s := range open {
						if s != nil && *s == *seq {
							delete(open, qid)
						}
					}
				}
				delete(open, d.QID)
				closeIfNone(e.Time)
			}
		case ledger.EvStepFinished:
			var d FinishedData
			if e.Decode(&d) == nil {
				for qid, seq := range open {
					if seq != nil && *seq == d.Seq {
						delete(open, qid)
					}
				}
				closeIfNone(e.Time)
			}
		}
	}
	if !start.IsZero() {
		total += now.Sub(start)
	}
	return total
}

// SessionUUID returns the claude session UUID recorded for a session value (the index returned
// by w.session()), or "" when no agent step used it yet.
func (v *View) SessionUUID(sessionIdx int) string {
	for _, s := range v.Steps {
		if s.Kind != KindAgent || s.Session == "" {
			continue
		}
		var a AgentArgs
		if json.Unmarshal(s.Args, &a) == nil && a.Session != nil && *a.Session == sessionIdx {
			return s.Session
		}
	}
	return ""
}

// SessionPane returns the last pane a claude session ran in.
func (v *View) SessionPane(uuid string) string {
	pane := ""
	for _, s := range v.Steps {
		if s.Session == uuid {
			if p := s.Pane(); p != "" {
				pane = p
			}
		}
	}
	return pane
}

// PaneSessions maps each pane to the claude session last delivered to it, over the whole history.
// Replay drops the steps that a retry rewinds past, but their claude may still be in its pane.
func (v *View) PaneSessions() map[string]string {
	sessions := map[int]string{}
	panes := map[string]string{}
	for _, e := range v.Events {
		switch e.Type {
		case ledger.EvStepStarted:
			var d StartedData
			if e.Decode(&d) == nil {
				sessions[d.Seq] = ""
				if d.Kind == KindAgent {
					sessions[d.Seq] = d.Session
				}
			}
		case ledger.EvStepDelivered:
			var d DeliveredData
			if e.Decode(&d) == nil && d.Pane != "" && sessions[d.Seq] != "" {
				panes[d.Pane] = sessions[d.Seq]
			}
		}
	}
	return panes
}

// SessionFirstStep returns the first agent step of a claude session (it fixed the pane name).
func (v *View) SessionFirstStep(uuid string) *Step {
	for _, s := range v.Steps {
		if s.Kind == KindAgent && s.Session == uuid {
			return s
		}
	}
	return nil
}

// SessionLaunchStep returns the first agent step of a claude session that launched claude, which
// fixed the cwd, addDirs and model. A step that ended before claude ran fixes none of them.
func (v *View) SessionLaunchStep(uuid string) *Step {
	for _, s := range v.Steps {
		if s.Kind == KindAgent && s.Session == uuid && slices.ContainsFunc(s.Deliveries, func(d Delivery) bool { return d.Launched }) {
			return s
		}
	}
	return nil
}

// CommandPane returns the job's shell pane for w.command().
func (v *View) CommandPane() string {
	pane := ""
	for _, s := range v.Steps {
		if s.Kind == KindCommand {
			if p := s.Pane(); p != "" {
				pane = p
			}
		}
	}
	return pane
}

// StepBySession finds the in-flight agent step running claude session uuid.
func (v *View) StepBySession(uuid string) *Step {
	s := v.InFlight()
	if s != nil && s.Kind == KindAgent && s.Session == uuid {
		return s
	}
	return nil
}

type AgentArgs struct {
	Prompt       string          `json:"prompt"`
	Session      *int            `json:"session,omitempty"`
	Outputs      json.RawMessage `json:"outputs,omitempty"`
	Label        string          `json:"label,omitempty"`
	Timeout      string          `json:"timeout,omitempty"`
	Cwd          string          `json:"cwd,omitempty"`
	AddDirs      []string        `json:"addDirs,omitempty"`
	Model        string          `json:"model,omitempty"`
	AllowFailure bool            `json:"allowFailure,omitempty"`
}

type CommandArgs struct {
	Argv         []string `json:"argv"`
	Label        string   `json:"label,omitempty"`
	Timeout      string   `json:"timeout,omitempty"`
	Cwd          string   `json:"cwd,omitempty"`
	AllowFailure bool     `json:"allowFailure,omitempty"`
	Every        string   `json:"every,omitempty"`
	State        string   `json:"state,omitempty"`
	// WakeOnMessage ends a poll early when a message waits to be received.
	WakeOnMessage bool `json:"wakeOnMessage,omitempty"`
}

type AskArgs struct {
	Question string   `json:"question"`
	Options  []string `json:"options"`
}

// AnyArgs are the args of w.any(), one wait per branch.
type AnyArgs struct {
	Branches []Branch `json:"branches"`
}

// Branch is one wait of w.any(). Args are AskArgs, CommandArgs, TimerArgs or empty for messages.
type Branch struct {
	Kind string          `json:"kind"`
	Args json.RawMessage `json:"args"`
}

type TimerArgs struct {
	After string `json:"after"`
}

// AnyResult is the result of w.any(). Index and Value are set when a branch won, Errors when
// every branch failed.
type AnyResult struct {
	Index  *int            `json:"index,omitempty"`
	Value  json.RawMessage `json:"value,omitempty"`
	Errors []BranchError   `json:"errors,omitempty"`
}

type BranchError struct {
	Index  int    `json:"index"`
	Reason string `json:"reason"`
}

type WorktreeArgs struct {
	Branch   string `json:"branch"`
	Repo     string `json:"repo,omitempty"`
	Existing bool   `json:"existing,omitempty"`
}

// Paths under the state directory.
type Paths struct {
	State string // ~/.local/state/norman/<hash>
}

func (p Paths) JobDir(id string) string { return filepath.Join(p.State, "jobs", id) } //nostyle:recvtype
func (p Paths) StepDir(id string, seq int) string { //nostyle:recvtype
	return filepath.Join(p.State, "jobs", id, "steps", strconv.Itoa(seq))
}
func (p Paths) RevDir(sha string) string      { return filepath.Join(p.State, "rev", sha) }       //nostyle:recvtype
func (p Paths) RevRoot() string               { return filepath.Join(p.State, "rev") }            //nostyle:recvtype
func (p Paths) SessionDir(uuid string) string { return filepath.Join(p.State, "sessions", uuid) } //nostyle:recvtype

// linkedName is the directory w.ledger names. It is a real directory reached through a link,
// because find, grep -r and cp -R do not follow a link that is their operand.
const linkedName = "ledger"

// LinkedExport is the export of sha that the ledger links of jobs lead to.
func (p Paths) LinkedExport(sha string) string { //nostyle:recvtype
	return filepath.Join(p.State, "rev", "linked", sha, linkedName)
}

// LedgerLink is the link of job id to the directory holding the LinkedExport of its revision.
func (p Paths) LedgerLink(id string) string { //nostyle:recvtype
	return filepath.Join(p.State, "rev", "jobs", id)
}

// LedgerPath is w.ledger of a job with a ledger link.
func (p Paths) LedgerPath(id string) string { //nostyle:recvtype
	return filepath.Join(p.LedgerLink(id), linkedName)
}
func (p Paths) Settings(uuid string) string { //nostyle:recvtype
	return filepath.Join(p.State, "sessions", uuid, "settings.json")
}
func (p Paths) LogDir() string { return filepath.Join(p.State, "log") } //nostyle:recvtype

func FormatQuestion(ts string, q Question) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- %s %s", ts, q.QID)
	if q.Label != "" {
		fmt.Fprintf(&b, " (%s)", q.Label)
	}
	fmt.Fprintf(&b, ": %s", oneLine(q.Question))
	if len(q.Options) > 0 {
		b.WriteString(sentenceEnd(b.String()) + "Options are")
		for i, o := range q.Options {
			fmt.Fprintf(&b, " %d) %s", i+1, oneLine(o))
			if q.Recommended != nil && *q.Recommended == i {
				b.WriteString(" (recommended)")
			}
		}
	}
	if q.Reason != "" {
		fmt.Fprintf(&b, "%sThe reason is %s", sentenceEnd(b.String()), oneLine(q.Reason))
	}
	return b.String()
}

// sentenceEnd returns the full stop to put after s, nothing when s already ends a sentence.
func sentenceEnd(s string) string {
	s = strings.TrimSpace(s)
	for _, p := range []string{"。", "？", "！", "?", "!", "."} {
		if strings.HasSuffix(s, p) {
			return " "
		}
	}
	return ". "
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "\n", " ")), " ")
}
