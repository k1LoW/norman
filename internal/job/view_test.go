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
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	ev := func(typ string, d any) ledger.EventCommit {
		b, _ := json.Marshal(d)
		at = at.Add(time.Second)
		return ledger.EventCommit{Event: &ledger.Event{Type: typ, Data: b}, Time: at}
	}
	type step struct {
		status       string // "" leaves the step in flight
		allowFailure bool
	}
	tests := []struct {
		name  string
		steps []step
		want  int // steps kept for replay
	}{
		{"a caught failure followed by more steps runs again from the failure", []step{{"succeeded", false}, {"failed", false}, {"succeeded", true}}, 1},
		{"the last thrown failure is the one rewound to", []step{{"failed", false}, {"succeeded", false}, {"failed", false}, {"failed", true}}, 2},
		{"a failed last step runs again", []step{{"succeeded", false}, {"failed", false}}, 1},
		{"a failed last step with allowFailure runs again", []step{{"succeeded", false}, {"failed", true}}, 1},
		{"a failure with allowFailure before the last step stays", []step{{"failed", true}, {"succeeded", false}}, 2},
		{"a step left in flight runs again", []step{{"succeeded", false}, {"", false}}, 1},
		{"finished steps stay when none failed", []step{{"succeeded", false}, {"succeeded", false}}, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var evs []ledger.EventCommit
			for seq, s := range tt.steps {
				args, _ := json.Marshal(CommandArgs{Argv: []string{"true"}, AllowFailure: s.allowFailure})
				evs = append(evs, ev(ledger.EvStepStarted, StartedData{Seq: seq, Kind: KindCommand, Args: args}))
				if s.status != "" {
					evs = append(evs, ev(ledger.EvStepFinished, FinishedData{Seq: seq, Status: s.status}))
				}
			}
			evs = append(evs, ev(ledger.EvIssueRetried, struct{}{}))
			v := Build(&ledger.Issue{}, "", "", evs)
			if len(v.Steps) != tt.want {
				t.Fatalf("want %d steps kept, got %d", tt.want, len(v.Steps))
			}
		})
	}
}
