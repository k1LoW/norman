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
