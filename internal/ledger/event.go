package ledger

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/k1LoW/norman/internal/schema"
)

const (
	EvIssueCreated   = "issue.created"
	EvIssueApproved  = "issue.approved"
	EvIssueStarted   = "issue.started"
	EvStepStarted    = "step.started"
	EvStepDelivered  = "step.delivered"
	EvStepFinished   = "step.finished"
	EvStepPolled     = "step.polled"
	EvIssueWaiting   = "issue.waiting"
	EvIssueAnswered  = "issue.answered"
	EvIssueAskedBack = "issue.asked_back"
	EvIssueTold      = "issue.told"
	EvIssueDone      = "issue.done"
	EvIssueFailed    = "issue.failed"
	EvIssueCanceled  = "issue.canceled"
	EvIssueRetried   = "issue.retried"
	EvIssueCleaned   = "issue.cleaned"
	EvIssueParked    = "issue.parked"
)

type Event struct {
	Type    string          `json:"type"`
	Version int             `json:"version"`
	ID      string          `json:"id"`
	Job     string          `json:"job"`
	Subject string          `json:"subject,omitempty"`
	Data    json.RawMessage `json:"data"`
}

// NewEvent builds an event of the latest known version for typ.
func NewEvent(typ, job, subject string, data any) (*Event, error) {
	v, ok := schema.EventTypes()[typ]
	if !ok {
		return nil, fmt.Errorf("unknown event type %q", typ)
	}
	if data == nil {
		data = map[string]any{}
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return nil, err
	}
	return &Event{Type: typ, Version: v, ID: id.String(), Job: job, Subject: subject, Data: raw}, nil
}

func (e *Event) Validate() error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return schema.ValidateEvent(b)
}

func (e *Event) Decode(v any) error { return json.Unmarshal(e.Data, v) }

// Message renders the commit message, a one-line subject for humans, then the event JSON.
func (e *Event) Message() (string, error) {
	b, err := json.Marshal(e)
	if err != nil {
		return "", err
	}
	label := e.Subject
	if label == "" {
		label = ShortID(e.Job)
	}
	return fmt.Sprintf("%s %s\n\n%s\n", e.Type, label, b), nil
}

// EventShaped reports whether a commit body looks like an event (a JSON object with type and
// version). Commits that are not event-shaped are not events at all.
func EventShaped(msg string) (json.RawMessage, bool) {
	_, body, ok := strings.Cut(msg, "\n\n")
	if !ok {
		return nil, false
	}
	body = strings.TrimSpace(body)
	if !strings.HasPrefix(body, "{") {
		return nil, false
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &probe); err != nil {
		return nil, false
	}
	if _, ok := probe["type"]; !ok {
		return nil, false
	}
	if _, ok := probe["version"]; !ok {
		return nil, false
	}
	return json.RawMessage(body), true
}

// ParseEventMessage returns the event in a commit message. ok is false for commits that are not
// event-shaped; err is set for event-shaped commits that fail validation.
func ParseEventMessage(msg string) (ev *Event, ok bool, err error) {
	raw, shaped := EventShaped(msg)
	if !shaped {
		return nil, false, nil
	}
	if err := schema.ValidateEvent(raw); err != nil {
		return nil, true, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	ev = &Event{}
	if err := dec.Decode(ev); err != nil {
		return nil, true, err
	}
	return ev, true, nil
}

// EventCommit is an event together with the commit that carries it.
type EventCommit struct {
	*Event
	SHA  string
	Time time.Time
}
