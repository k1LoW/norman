package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/k1LoW/norman/internal/config"
	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// stepAny advances a w.any() step. An answered question wins over every other branch, since an
// answer that norman answer accepted is the only win that would be lost by losing: messages
// stay pending, a poll can be checked again and a timer records nothing. Otherwise branches are
// checked in order and the first one found done wins, so the lowest index wins among those done
// in one pass. A poll is not checked once a branch before it has won.
func (s *Server) stepAny(ctx context.Context, v *job.View, st *job.Step) (bool, error) {
	var a job.AnyArgs
	_ = json.Unmarshal(st.Args, &a)
	if e := invalidBranch(a.Branches); e != nil {
		s.clearAnyResult(v, st)
		return true, s.finishStep(ctx, v, st, "failed", job.AnyResult{Errors: []job.BranchError{*e}}, fmt.Sprintf("branch %d: %s", e.Index, e.Reason), dropAnyResult(st))
	}
	qs := anyQuestions(v, st)
	if i, q := answeredAsk(a, qs); q != nil {
		return true, s.finishAny(ctx, v, st, a, i, q.Answer)
	}
	now := s.Now()
	// An answer may land while a poll check runs. Failing the job on that check's until would
	// lose the answer, which the next pass lets win instead.
	guard := func(tx *ledger.Tx) error {
		fresh, err := ops.LoadTx(tx, v.Issue.ID)
		if err != nil {
			return err
		}
		if _, q := answeredAsk(a, anyQuestions(fresh, st)); q != nil {
			return errAnswered
		}
		return nil
	}
	var asks []job.Question
	var failures []job.BranchError
	for i, b := range a.Branches {
		switch b.Kind {
		case job.KindAsk:
			var q job.AskArgs
			_ = json.Unmarshal(b.Args, &q)
			asks = append(asks, job.Question{Question: q.Question, Options: q.Options})
		case job.KindMessages:
			if ms := v.PendingMessages(); len(ms) > 0 {
				return true, s.finishAny(ctx, v, st, a, i, ms)
			}
		case job.KindTimer:
			var t job.TimerArgs
			_ = json.Unmarshal(b.Args, &t)
			d, _ := config.ParseDuration(t.After)
			if now.Sub(st.Started) >= time.Duration(d) {
				return true, s.finishAny(ctx, v, st, a, i, nil)
			}
		case job.KindPoll:
			r, failed, stop, err := s.anyPoll(ctx, v, st, i, b.Args, now, guard)
			switch {
			case errors.Is(err, errAnswered):
				return false, nil
			case stop:
				return false, err
			case err != nil:
				// Returning here would keep the later branches from being checked and the questions
				// from being asked on every pass while the check keeps failing.
				s.logf(slog.LevelWarn, "poll branch check", "job", ledger.ShortID(v.Issue.ID), "seq", st.Seq, "branch", i, "err", err)
			case failed != "":
				failures = append(failures, job.BranchError{Index: i, Reason: failed})
			case r != nil:
				return true, s.finishAny(ctx, v, st, a, i, r)
			}
		}
	}
	if len(failures) == len(a.Branches) {
		s.forgetPolls(v, st, a)
		s.clearAnyResult(v, st)
		reasons := make([]string, len(failures))
		for i, f := range failures {
			reasons[i] = strconv.Itoa(f.Index) + ": " + f.Reason
		}
		return true, s.finishStep(ctx, v, st, "failed", job.AnyResult{Errors: failures}, "every branch failed ("+strings.Join(reasons, "; ")+")", dropAnyResult(st))
	}
	if len(asks) > 0 && len(qs) == 0 {
		seq := st.Seq
		_, err := ops.Wait(ctx, s.L, v.Issue.ID, &seq, "ask", asks, false)
		return false, err
	}
	return false, nil
}

var errAnswered = errors.New("a question of the any was answered")

// invalidBranch reports a duration that cannot be parsed. It fails the step at once, since
// leaving such a branch out would let a typo turn a deadline into no deadline.
func invalidBranch(bs []job.Branch) *job.BranchError {
	check := func(i int, name, spec string) *job.BranchError {
		r := invalidDuration(name, spec)
		// An empty spec is invalid here too, because a branch has no default to fall back to.
		if spec == "" {
			r = fmt.Sprintf("invalid %s %q", name, spec)
		}
		if r != "" {
			return &job.BranchError{Index: i, Reason: r}
		}
		return nil
	}
	for i, b := range bs {
		switch b.Kind {
		case job.KindTimer:
			var t job.TimerArgs
			_ = json.Unmarshal(b.Args, &t)
			if r := check(i, "after", t.After); r != nil {
				return r
			}
		case job.KindPoll:
			var c job.CommandArgs
			_ = json.Unmarshal(b.Args, &c)
			if r := check(i, "every", c.Every); r != nil {
				return r
			}
			if spec, ok := pollTimeout(b.Args); ok {
				if r := check(i, "timeout", spec); r != nil {
					return r
				}
			}
		case job.KindAsk, job.KindMessages:
		default:
			return &job.BranchError{Index: i, Reason: fmt.Sprintf("unknown kind %q", b.Kind)}
		}
	}
	return nil
}

// anyQuestions returns the questions the step's ask branches asked in this attempt, in branch
// order.
func anyQuestions(v *job.View, st *job.Step) []*job.QState {
	var out []*job.QState
	for _, q := range v.Questions {
		if q.Source == "ask" && q.Seq != nil && *q.Seq == st.Seq && q.AskedIdx > st.StartedIdx && !q.Replaced {
			out = append(out, q)
		}
	}
	return out
}

// answeredAsk returns the ask branch whose question was answered first, and its question, or
// nil when none is answered. The first answer wins, not the lowest index, so that an answer
// given later never takes the place of one the job already had.
func answeredAsk(a job.AnyArgs, qs []*job.QState) (int, *job.QState) {
	branch, n := -1, 0
	var won *job.QState
	for i, b := range a.Branches {
		if b.Kind != job.KindAsk {
			continue
		}
		if n < len(qs) && qs[n].Answered && (won == nil || qs[n].AnsweredIdx < won.AnsweredIdx) {
			branch, won = i, qs[n]
		}
		n++
	}
	return branch, won
}

// anyPoll runs a check of poll branch i when it is due. It returns the result when until
// returned true, and failed when the branch timed out. stop is set when the job was failed.
func (s *Server) anyPoll(ctx context.Context, v *job.View, st *job.Step, i int, raw json.RawMessage, now time.Time, guard func(*ledger.Tx) error) (r *CommandResult, failed string, stop bool, err error) {
	var a job.CommandArgs
	_ = json.Unmarshal(raw, &a)
	if spec, ok := pollTimeout(raw); ok {
		if d, _ := config.ParseDuration(spec); now.Sub(st.Started) > d {
			return nil, "poll timed out", false, nil
		}
	}
	key := pollKey(v, st, i)
	s.mu.Lock()
	last, seen := s.pollLast[key]
	if seen && now.Sub(last) < s.timeout(a.Every, config.Duration(time.Minute)) {
		s.mu.Unlock()
		return nil, "", false, nil
	}
	s.pollLast[key] = now
	s.mu.Unlock()
	stdout, stderr, ok, err := s.pollCheck(ctx, v, a)
	if err != nil || !ok {
		return nil, "", false, err
	}
	outputs := outputsOf(stdout.Bytes())
	probe, err := json.Marshal(struct {
		Branch  int             `json:"branch"`
		Outputs json.RawMessage `json:"outputs"`
	}{i, outputs})
	if err != nil {
		return nil, "", false, err
	}
	until, err := s.evalUntil(ctx, v, st, probe, guard)
	if err != nil || until == nil {
		return nil, "", true, err
	}
	if !*until {
		return nil, "", false, nil
	}
	dir := s.Paths.StepDir(v.Issue.ID, st.Seq)
	return &CommandResult{OK: true, Status: "succeeded", StdoutTail: tail(stdout.Bytes(), 4000), StderrTail: tail(stderr.Bytes(), 4000), Dir: dir, Outputs: outputs}, "", false, nil
}

// pollTimeout returns the timeout of a poll branch and whether it was given. It reads the raw
// args, because CommandArgs cannot tell a timeout left out, which means no deadline, from an
// empty one, which is invalid.
func pollTimeout(raw json.RawMessage) (string, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return "", false
	}
	v, ok := m["timeout"]
	if !ok {
		return "", false
	}
	var spec string
	_ = json.Unmarshal(v, &spec)
	return spec, true
}

// pollKey is keyed by attempt like a poll step's, and by branch so that the polls of one step
// keep their own intervals.
func pollKey(v *job.View, st *job.Step, branch int) string {
	return v.Issue.ID + "/" + strconv.Itoa(st.Seq) + "/" + st.Attempt + "/" + strconv.Itoa(branch)
}

func (s *Server) forgetPolls(v *job.View, st *job.Step, a job.AnyArgs) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, b := range a.Branches {
		if b.Kind == job.KindPoll {
			delete(s.pollLast, pollKey(v, st, i))
		}
	}
}

// finishAny ends the step with branch index as the winner. The questions of the other ask
// branches are withdrawn in the same commit, and the job leaves waiting, since nothing it asked
// is open any more. The questions are read again in the commit, because an answer may land
// after v was loaded. When answeredAsk then names another branch, the commit is dropped and the
// next pass finds that branch won, as stepAny would have with the answer. The result is not
// swapped inside the commit, since finishStep has already built the event.
func (s *Server) finishAny(ctx context.Context, v *job.View, st *job.Step, a job.AnyArgs, index int, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	// result.json is written only here, right before the commit that takes it, and removed for
	// any other winner, also from the ledger, so that the step's files never hold a poll result
	// that did not win, from a crash before the commit or from the run before a retry.
	r, isPoll := value.(*CommandResult)
	if isPoll {
		if err := writeJSON(filepath.Join(s.Paths.StepDir(v.Issue.ID, st.Seq), "result.json"), r); err != nil {
			return err
		}
	} else {
		s.clearAnyResult(v, st)
	}
	err = s.finishStep(ctx, v, st, "succeeded", job.AnyResult{Index: &index, Value: raw}, "", func(tx *ledger.Tx, is *ledger.Issue) error {
		fresh, err := ops.LoadTx(tx, is.ID)
		if err != nil {
			return err
		}
		qs := anyQuestions(fresh, st)
		if i, q := answeredAsk(a, qs); q != nil && i != index {
			return ledger.ErrAbort
		}
		if !isPoll {
			if err := dropAnyResult(st)(tx, is); err != nil {
				return err
			}
		}
		ts := ledger.Timestamp(tx.Time)
		for _, q := range qs {
			// A question withdrawn by the answer to another one was noted by that answer.
			if !q.Answered && !q.Replaced && !q.Withdrawn {
				is.Body = ops.NoteWithdrawn(is.Body, q.QID, ts)
			}
		}
		if is.State == ledger.StateWaiting {
			is.State = ledger.StateRunning
		}
		return nil
	})
	if errors.Is(err, ledger.ErrAbort) {
		s.clearAnyResult(v, st)
		return nil
	}
	if err == nil {
		s.forgetPolls(v, st, a)
	}
	return err
}

func (s *Server) clearAnyResult(v *job.View, st *job.Step) {
	_ = os.Remove(filepath.Join(s.Paths.StepDir(v.Issue.ID, st.Seq), "result.json"))
}

// dropAnyResult removes from the ledger a result.json that a poll of the run before a retry won
// with, since the step's files are kept in the ledger across attempts.
func dropAnyResult(st *job.Step) func(*ledger.Tx, *ledger.Issue) error {
	return func(tx *ledger.Tx, is *ledger.Issue) error {
		tx.Delete(fmt.Sprintf("jobs/%s/steps/%d/result.json", is.ID, st.Seq))
		return nil
	}
}
