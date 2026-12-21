package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Record is one SDK call already in the job history.
type Record struct {
	Seq      int
	Kind     string
	ArgsHash string
	Site     string
	// Result is nil while the call is in flight (step.started without step.finished).
	Result json.RawMessage
	// Time is the commit time of the latest record of this call; the clock advances to it once
	// the call has returned during replay.
	Time time.Time
}

// Next is the first call without a recorded result, the next action to take.
type Next struct {
	Seq      int
	Kind     string
	Args     json.RawMessage
	ArgsHash string
	Site     string
	// InFlight is true when a step.started for this call is already recorded.
	InFlight bool
	// Until is set for a poll or an any when a probe output was given, the value of the until
	// callback.
	Until *bool
}

type Outcome struct {
	// Done is true when the workflow returned.
	Done bool
	Next *Next
	// Err is set when the job must fail, fail(), an uncaught exception or a replay mismatch.
	Err error
	// Calls is the number of SDK calls made (for the step limit).
	Calls int
}

type MismatchError struct {
	Seq      int
	Want     Record
	Kind     string
	ArgsHash string
	Site     string
}

func (e *MismatchError) Error() string {
	return fmt.Sprintf("replay mismatch at call %d: recorded %s@%s (args %s), got %s@%s (args %s)",
		e.Seq, e.Want.Kind, e.Want.Site, short(e.Want.ArgsHash), e.Kind, e.Site, short(e.ArgsHash))
}

func short(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

type FailError struct{ Reason string }

func (e *FailError) Error() string { return "fail(): " + e.Reason }

func HashArgs(args json.RawMessage) string {
	sum := sha256.Sum256(args)
	return hex.EncodeToString(sum[:])
}

// Replay runs the workflow from the top. Calls with a recorded result return it at once; the
// first call without one becomes Next and the run is abandoned. probe, when non-nil, is the
// latest output of an in-flight poll, or {"branch", "outputs"} for a poll branch of an in-flight
// any; until is evaluated with it and reported in Next.Until.
func Replay(ctx context.Context, eng Engine, b *Bundle, env Env, start time.Time, recs []Record, probe json.RawMessage) Outcome {
	now := start
	env.Clock = func() time.Time { return now }
	h := &replayHost{recs: recs, probe: probe, advance: func(t time.Time) {
		if t.After(now) {
			now = t
		}
	}}
	completed, err := eng.Run(ctx, b, env, h)
	out := Outcome{Calls: h.calls}
	switch {
	case h.err != nil:
		out.Err = h.err
	case h.next != nil:
		out.Next = h.next
	case err != nil:
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			out.Err = err
		} else {
			out.Err = fmt.Errorf("uncaught exception: %w", err)
		}
	case completed:
		out.Done = true
	default:
		out.Err = errors.New("workflow stopped without a next call")
	}
	return out
}

type replayHost struct {
	recs    []Record
	probe   json.RawMessage
	advance func(time.Time)
	calls   int
	next    *Next
	err     error
}

func (h *replayHost) Call(c Call) (json.RawMessage, bool) {
	seq := h.calls
	h.calls++
	hash := HashArgs(c.Args)
	if seq < len(h.recs) {
		r := h.recs[seq]
		if r.Kind != c.Kind || r.ArgsHash != hash || r.Site != c.Site {
			h.err = &MismatchError{Seq: seq, Want: r, Kind: c.Kind, ArgsHash: hash, Site: c.Site}
			return nil, true
		}
		if r.Result != nil {
			h.advance(r.Time)
			return r.Result, false
		}
	}
	n := &Next{Seq: seq, Kind: c.Kind, Args: c.Args, ArgsHash: hash, Site: c.Site, InFlight: seq < len(h.recs)}
	if h.probe != nil && c.Until != nil {
		ok, err := c.Until(h.probe)
		if err != nil {
			h.err = fmt.Errorf("poll until threw: %w", err)
			return nil, true
		}
		n.Until = &ok
	}
	h.next = n
	return nil, true
}

func (h *replayHost) Fail(reason string) {
	if h.err == nil {
		h.err = &FailError{Reason: reason}
	}
}
