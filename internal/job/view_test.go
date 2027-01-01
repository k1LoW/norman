package job

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
)

func TestWaitingDurationLeavesOutLaterEvents(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	ev := func(typ string, d any, when time.Time) ledger.EventCommit {
		b, _ := json.Marshal(d)
		return ledger.EventCommit{Event: &ledger.Event{Type: typ, Data: b}, Time: when}
	}
	v := &View{Events: []ledger.EventCommit{
		ev(ledger.EvIssueWaiting, WaitingData{Questions: []Question{{QID: "q1"}}}, at.Add(10*time.Minute)),
		ev(ledger.EvIssueAnswered, AnsweredData{QID: "q1"}, at.Add(20*time.Minute)),
		ev(ledger.EvIssueWaiting, WaitingData{Questions: []Question{{QID: "q2"}}}, at.Add(2*time.Hour)),
	}}
	if got := v.WaitingDuration(at, at.Add(time.Hour)); got != 10*time.Minute {
		t.Fatalf("waiting up to a past moment counts only what happened before it: %s", got)
	}
	if got := v.WaitingDuration(at, at.Add(15*time.Minute)); got != 5*time.Minute {
		t.Fatalf("an open wait counts up to the moment asked about: %s", got)
	}
}

func TestRetryRewindsToTheLastThrownFailure(t *testing.T) {
	type step struct {
		kind         string
		status       string // "" leaves the step in flight
		allowFailure bool
	}
	ok := func(kind string) step { return step{kind: kind, status: "succeeded"} }
	failed := func(kind string) step { return step{kind: kind, status: "failed"} }
	caught := step{kind: KindCommand, status: "failed", allowFailure: true}
	inFlight := step{kind: KindAgent}
	threw := FailedData{Reason: "fail(): handed off", Thrown: true}
	limit := FailedData{Reason: "too many steps for one job"}
	type end struct {
		typ  string
		data any
	}
	failedBy := func(d FailedData) end { return end{ledger.EvIssueFailed, d} }
	retried := end{ledger.EvIssueRetried, struct{}{}}
	canceled := end{ledger.EvIssueCanceled, struct{}{}}
	tests := []struct {
		name  string
		steps []step
		ends  []end
		want  int // steps kept for replay
	}{
		{"a caught failure followed by more steps runs again from the failure", []step{ok(KindCommand), failed(KindCommand), caught}, []end{failedBy(threw), retried}, 1},
		{"the last thrown failure is the one rewound to", []step{failed(KindCommand), ok(KindCommand), failed(KindAgent), caught}, []end{failedBy(threw), retried}, 2},
		{"a failed poll threw", []step{ok(KindCommand), failed(KindPoll), ok(KindCommand)}, []end{failedBy(threw), retried}, 1},
		{"a failed worktree did not throw, so only a failed last step runs again", []step{failed(KindWorktree), ok(KindCommand), caught}, []end{failedBy(threw), retried}, 2},
		{"a failure with allowFailure before the last step stays", []step{caught, ok(KindCommand)}, []end{failedBy(threw), retried}, 2},
		{"a failed last step runs again", []step{ok(KindCommand), failed(KindCommand)}, []end{failedBy(threw), retried}, 1},
		{"a failed last step with allowFailure runs again", []step{ok(KindCommand), caught}, []end{failedBy(threw), retried}, 1},
		{"finished steps stay when none failed", []step{ok(KindCommand), ok(KindCommand)}, []end{failedBy(threw), retried}, 2},
		{"a job the server failed resumes after a recovered failure", []step{failed(KindCommand), ok(KindCommand)}, []end{failedBy(limit), retried}, 2},
		{"a canceled job resumes at the step in flight after a recovered failure", []step{failed(KindCommand), ok(KindAgent), inFlight}, []end{canceled, retried}, 2},
		{"a failure from an older server without thrown resumes after a recovered failure", []step{failed(KindCommand), ok(KindCommand)}, []end{failedBy(FailedData{Reason: "x"}), retried}, 2},
		{"a second retry with no step in between keeps the steps of the first", []step{failed(KindCommand), ok(KindCommand), failed(KindCommand)}, []end{failedBy(threw), retried, failedBy(FailedData{Reason: "bundle"}), retried}, 2},
		{"a second retry after being canceled while queued keeps the steps of the first", []step{failed(KindCommand), ok(KindCommand), failed(KindCommand)}, []end{failedBy(threw), retried, canceled, retried}, 2},
		{"a second retry with no step in between keeps a failed last step of the first", []step{failed(KindCommand), failed(KindCommand)}, []end{failedBy(threw), retried, canceled, retried}, 1},
		{"a second retry with no step in between keeps a failed allowFailure step of the first", []step{caught, caught}, []end{failedBy(limit), retried, failedBy(FailedData{Reason: "bundle"}), retried}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
			var evs []ledger.EventCommit
			ev := func(typ string, d any) {
				b, _ := json.Marshal(d)
				at = at.Add(time.Second)
				evs = append(evs, ledger.EventCommit{Event: &ledger.Event{Type: typ, Data: b}, Time: at})
			}
			for seq, s := range tt.steps {
				var args any = WorktreeArgs{Branch: "b"}
				switch s.kind {
				case KindCommand, KindPoll:
					args = CommandArgs{Argv: []string{"true"}, AllowFailure: s.allowFailure}
				case KindAgent:
					args = AgentArgs{Prompt: "p", AllowFailure: s.allowFailure}
				}
				b, _ := json.Marshal(args)
				ev(ledger.EvStepStarted, StartedData{Seq: seq, Kind: s.kind, Args: b})
				if s.status != "" {
					ev(ledger.EvStepFinished, FinishedData{Seq: seq, Status: s.status})
				}
			}
			for _, e := range tt.ends {
				ev(e.typ, e.data)
			}
			v := Build(&ledger.Issue{}, "", "", evs)
			if len(v.Steps) != tt.want {
				t.Fatalf("want %d steps kept, got %d", tt.want, len(v.Steps))
			}
		})
	}
}

func TestParked(t *testing.T) {
	started := func(seq int, kind string) *ledger.Event {
		b, _ := json.Marshal(StartedData{Seq: seq, Kind: kind})
		return &ledger.Event{Type: ledger.EvStepStarted, Data: b}
	}
	delivered := func(seq int) *ledger.Event {
		b, _ := json.Marshal(DeliveredData{Seq: seq, Pane: "p1"})
		return &ledger.Event{Type: ledger.EvStepDelivered, Data: b}
	}
	event := func(typ string) *ledger.Event { return &ledger.Event{Type: typ, Data: []byte("{}")} }
	external := ledger.Issue{State: ledger.StateExternal}
	tests := []struct {
		name  string
		issue ledger.Issue
		evs   []*ledger.Event
		want  bool
	}{
		{"parked", external, []*ledger.Event{started(0, KindAgent), delivered(0), started(1, KindPoll), event(ledger.EvIssueParked)}, true},
		{"what follows without a pane keeps it parked", external, []*ledger.Event{started(0, KindPoll), event(ledger.EvIssueParked), event(ledger.EvStepPolled), event(ledger.EvIssueTold)}, true},
		{"never parked, as when its panes were lost", external, []*ledger.Event{started(0, KindAgent), delivered(0), started(1, KindPoll)}, false},
		{"a pane could not be closed", ledger.Issue{State: ledger.StateExternal, Panes: []string{"p1"}}, []*ledger.Event{started(0, KindPoll), event(ledger.EvIssueParked)}, false},
		{"the tab could not be closed", ledger.Issue{State: ledger.StateExternal, Tab: "t1"}, []*ledger.Event{started(0, KindPoll), event(ledger.EvIssueParked)}, false},
		{"running with no new pane yet", ledger.Issue{State: ledger.StateRunning}, []*ledger.Event{started(0, KindPoll), event(ledger.EvIssueParked)}, true},
		{"the wait ended in a question", ledger.Issue{State: ledger.StateWaiting}, []*ledger.Event{started(0, KindPoll), event(ledger.EvIssueParked), event(ledger.EvIssueWaiting)}, true},
		{"the wait ended in a failure", ledger.Issue{State: ledger.StateFailed}, []*ledger.Event{started(0, KindPoll), event(ledger.EvIssueParked), event(ledger.EvIssueFailed)}, true},
		{"done", ledger.Issue{State: ledger.StateDone}, []*ledger.Event{started(0, KindPoll), event(ledger.EvIssueParked)}, false},
		{"canceled", ledger.Issue{State: ledger.StateCanceled}, []*ledger.Event{started(0, KindPoll), event(ledger.EvIssueParked)}, false},
		{"a later step opened a pane", external, []*ledger.Event{started(0, KindPoll), event(ledger.EvIssueParked), started(1, KindAgent), delivered(1), started(2, KindPoll)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var evs []ledger.EventCommit
			for _, e := range tt.evs {
				evs = append(evs, ledger.EventCommit{Event: e})
			}
			if got := Build(&tt.issue, "", "", evs).Parked; got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuildTakesLedgerLinkFromTheFirstStart(t *testing.T) {
	started := func(link bool) ledger.EventCommit {
		b, err := json.Marshal(IssueStartedData{WorkflowRev: "abc", LedgerLink: link})
		if err != nil {
			t.Fatal(err)
		}
		return ledger.EventCommit{Event: &ledger.Event{Type: ledger.EvIssueStarted, Data: b}, Time: time.Unix(1, 0)}
	}
	for _, first := range []bool{false, true} {
		v := Build(&ledger.Issue{}, "", "", []ledger.EventCommit{started(first), started(!first)})
		if v.LedgerLink != first {
			t.Fatalf("first start has ledger_link %v, got %v", first, v.LedgerLink)
		}
	}
}
