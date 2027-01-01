package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/k1LoW/norman/internal/herdr"
	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

type agentCtx struct {
	v    *job.View
	st   *job.Step
	args job.AgentArgs
	dir  string
	cwd  string
}

func (s *Server) stepAgent(ctx context.Context, v *job.View, st *job.Step) (bool, error) {
	a := &agentCtx{v: v, st: st, dir: s.Paths.StepDir(v.Issue.ID, st.Seq)}
	_ = json.Unmarshal(st.Args, &a.args)
	a.cwd = s.cwd(v, a.args.Cwd)
	if err := os.MkdirAll(a.dir, 0o755); err != nil {
		return false, err
	}
	// A session keeps the cwd, add-dirs and model it was started with. A later step reuses the
	// running claude without restarting it, so a model of its own would silently not apply.
	if first := v.SessionLaunchStep(st.Session); first != nil && first.Seq != st.Seq {
		var fa job.AgentArgs
		_ = json.Unmarshal(first.Args, &fa)
		if s.cwd(v, fa.Cwd) != a.cwd || strings.Join(fa.AddDirs, "\x00") != strings.Join(a.args.AddDirs, "\x00") {
			return true, s.finishAgent(ctx, a, "failed", nil, "a shared session cannot change cwd or addDirs")
		}
		if a.args.Model != "" && a.args.Model != fa.Model {
			return true, s.finishAgent(ctx, a, "failed", nil, "a shared session cannot change model")
		}
		// A claude resumed for this step, after the first one exited, keeps the session's model.
		a.args.Model = fa.Model
	}

	// A stop answered to a screen is judged before anything else. It must not wait for a question
	// still open beside it, nor come after the retry of an earlier answer in sendAnswers.
	for _, q := range v.Questions {
		if q.Source == "blocked" && q.Answered && q.Answer == ops.AnswerStop && q.AskedIdx > st.StartedIdx {
			return false, ops.Stop(ctx, s.L, v.Issue.ID, "answered stop to "+q.QID)
		}
	}

	pane := s.agentPane(ctx, a)
	if pane == "" {
		return false, s.launch(ctx, a, false)
	}
	ag, alive := s.paneAlive(ctx, pane)
	over, _ := s.overTime(a)
	ending := endingStarted(a)
	leftToHuman := v.Issue.State == ledger.StateWaiting || v.PendingAnswerDelivery(st)
	if over && !ending && !leftToHuman && alive && ag.Kind != "" && (ag.Status == herdr.StatusIdle || ag.Status == herdr.StatusDone) {
		// The step may have finished in time and only been judged late, after a server stop. A
		// waiting issue or an answer not yet delivered is left to the branches below: the result
		// was already taken, and the answer (also "stop") must reach claude first.
		if res, ok := s.resultInTime(a); ok {
			return s.handleResult(ctx, a, res)
		}
	}
	// A wait for a human made from a result taken that way is left to the human, and the answer
	// is delivered.
	if over && (ending || !leftToHuman) {
		// A step past its timeout is ended before anything else is judged: a claude gone on
		// purpose is not resumed, and its exit question is not turned into a human's question,
		// also after a server restart lost the progress of the ending.
		return s.checkAgentTimeout(ctx, a, pane)
	}
	if alive && ag.Kind == "" && s.starting(st, ag) {
		return false, nil
	}
	if !alive || ag.Kind == "" {
		s.mu.Lock()
		restarting := s.restarting[pane]
		s.mu.Unlock()
		if restarting {
			return false, nil
		}
		if v.ParkedSinceDelivery && v.Issue.State == ledger.StateWaiting && !v.AskedBackPending(st) {
			// Resumed once there is an answer or an ask-back to deliver. A pane the park could not
			// close is tried again.
			return false, s.park(ctx, v, st)
		}
		// Resuming again would only open one more pane each time, and a fresh claude would not
		// know what the text refers to.
		if last := lastLaunch(st); last != nil && last.Kind == job.DeliverResume && !st.PromptDeliveredSince(last.Idx) &&
			!v.ParkedSinceDelivery && promptReached(st) && (v.AskedBackPending(st) || v.PendingAnswerDelivery(st) || answerHeld(v, st, last)) {
			// The lookup that found claude gone may have failed, which paneAlive does not tell.
			ag, alive, err := s.lookupPane(ctx, pane)
			if err != nil || (alive && (ag.Kind != "" || ag.LaunchPending)) {
				return false, err
			}
			return true, s.finishAgent(ctx, a, "failed", nil, "claude did not come back from --resume, so what the human wrote was not delivered")
		}
		s.logf(slog.LevelInfo, "claude is gone; resuming", "job", ledger.ShortID(v.Issue.ID), "pane", pane)
		return false, s.launch(ctx, a, true)
	}

	trigger := v.LastPromptTrigger(st)
	askingBack := v.Issue.State == ledger.StateWaiting && v.AskedBackPending(st)
	if ag.Status == herdr.StatusBlocked && (v.Issue.State != ledger.StateWaiting || askingBack) {
		// Judged before any prompt, a blocked agent rejects prompts, so the prompt branches below
		// would retry forever without a question or a timeout.
		if slices.ContainsFunc(v.OpenQuestions(), func(q *job.QState) bool { return q.Source == "blocked" }) {
			return false, nil
		}
		screen, _ := s.H.ReadAgent(ctx, pane, 40)
		screen = lastLines(screen, 15)
		question := "claude stopped at an unexpected screen. Its last lines are below.\n" + strings.TrimSpace(screen)
		if q, ok := s.trustQuestion(screen, a.cwd, pane); ok {
			question = q
		}
		seq := st.Seq
		_, err := ops.Wait(ctx, s.L, v.Issue.ID, &seq, "blocked", []job.Question{{
			Label:    "blocked",
			Question: question,
			Options:  []string{ops.AnswerRetry, ops.AnswerStop},
		}}, false)
		return false, err
	}
	if v.Issue.State == ledger.StateWaiting {
		if v.AskedBackPending(st) {
			return false, s.sendAskBack(ctx, a, pane)
		}
		if !v.AwaitingAskedBackAnswer() {
			return false, s.park(ctx, v, st) // waiting for answers; the timeout does not run
		}
		// An ask-back was delivered, its reply (a needs_human result.json) is judged below.
	}
	if v.PendingAnswerDelivery(st) {
		return s.sendAnswers(ctx, a, pane)
	}
	// A claude resumed for a later step of its session has not seen that step's prompt, which is
	// sent below instead.
	if last := lastLaunch(st); last != nil && last.Kind == job.DeliverResume && !st.PromptDeliveredSince(last.Idx) && ag.Status != herdr.StatusWorking && promptReached(st) {
		if _, err := job.ReadResult(a.dir, trigger, a.args.Outputs); err != nil {
			text := fmt.Sprintf("Resume the interrupted work where you left off. When the work is done, write %s/result.json.\nattempt: %s\n", a.dir, st.Attempt)
			return false, s.sendPrompt(ctx, a, pane, text, job.DeliverResume)
		}
	}
	if !st.PromptDeliveredSince(st.StartedIdx) {
		// Delivered before a crash without being recorded? The transcript has the attempt id.
		if job.TranscriptContains(st.Session, st.Attempt) {
			return false, s.deliver(ctx, v, st, pane, job.DeliverPrompt, false, nil)
		}
		if ag.Status == herdr.StatusWorking {
			return false, nil
		}
		return false, s.sendPrompt(ctx, a, pane, s.buildPrompt(a), job.DeliverPrompt)
	}

	switch ag.Status {
	case herdr.StatusWorking:
		s.mu.Lock()
		s.seenWorking[st.Attempt] = true
		delete(s.idleSince, st.Attempt)
		s.mu.Unlock()
	case herdr.StatusIdle, herdr.StatusDone:
		res, rerr := job.ReadResult(a.dir, trigger, a.args.Outputs)
		// Background work reports back into the session and claude resumes by itself, so until
		// it has, the agent is waiting rather than stopped, and its result may not be final.
		// The step's timeout still bounds the wait.
		if bg := job.PendingBackground(s.Paths, st.Session, st.Attempt); len(bg) > 0 {
			s.noteBackground(a, bg)
			break
		}
		if rerr == nil {
			return s.handleResult(ctx, a, res)
		}
		s.mu.Lock()
		seen := s.seenWorking[st.Attempt]
		idle, ok := s.idleSince[st.Attempt]
		if !ok || idle.Before(lastDelivery(st)) {
			idle = s.Now()
			s.idleSince[st.Attempt] = idle
		}
		s.mu.Unlock()
		if !seen && s.Now().Sub(lastDelivery(st)) < s.Grace {
			break
		}
		// Without background work on record (as from a Claude Code that does not report it), an
		// idle agent is still given time before it is asked about.
		if s.Now().Sub(idle) < s.NoResult {
			break
		}
		msg := job.LastAssistantText(st.Session)
		if msg == "" {
			msg = "stopped without writing result.json (" + rerr.Error() + ")"
		}
		seq := st.Seq
		_, err := ops.Wait(ctx, s.L, v.Issue.ID, &seq, "no_result", []job.Question{{
			Label:    "no result",
			Question: msg,
			Options:  []string{ops.AnswerRetry, ops.AnswerStop},
		}}, false)
		return false, err
	}
	return s.checkAgentTimeout(ctx, a, pane)
}

// noteBackground logs the background work an idle agent waits for, once for each change.
func (s *Server) noteBackground(a *agentCtx, bg []job.BackgroundTask) {
	var ids []string
	for _, t := range bg {
		ids = append(ids, t.Type+" "+t.Description)
	}
	key := strings.Join(ids, "; ")
	s.mu.Lock()
	changed := s.background[a.st.Attempt] != key
	s.background[a.st.Attempt] = key
	s.mu.Unlock()
	if changed {
		s.logf(slog.LevelInfo, "waiting for background work", "job", ledger.ShortID(a.v.Issue.ID), "work", key)
	}
}

// starting reports whether an undetected agent is still coming up. Herdr answers agent.start
// before it has detected claude in the pane, so right after a launch an empty Kind does not mean
// claude is gone, and resuming then collides with the name Herdr already holds.
func (s *Server) starting(st *job.Step, ag herdr.Agent) bool {
	if ag.LaunchPending {
		return true
	}
	last := lastLaunch(st)
	return last != nil && s.Now().Sub(last.Time) < s.Grace
}

// answerHeld reports whether claude was resumed to deliver an answer it has not been sent. A
// screen met at that resume asks its own question, after which PendingAnswerDelivery no longer
// sees the answer.
func answerHeld(v *job.View, st *job.Step, resumed *job.Delivery) bool {
	return slices.ContainsFunc(v.Questions, func(q *job.QState) bool {
		return q.Answered && q.Source != "blocked" && q.AskedIdx > st.LastPromptIdx() && q.AnsweredIdx < resumed.Idx
	})
}

// lastLines keeps the bottom of a screen. The top of a freshly started pane is the echoed claude
// command line, which is long and says nothing about why claude stopped.
func lastLines(screen string, n int) string {
	var keep []string
	for l := range strings.SplitSeq(screen, "\n") {
		if strings.TrimSpace(l) != "" {
			keep = append(keep, strings.TrimRight(l, " "))
		}
	}
	if len(keep) > n {
		keep = keep[len(keep)-n:]
	}
	// claude frames its dialogs with a horizontal rule; what sits above the first one is usually
	// the tail of the wrapped command line, which counting lines alone cannot cut off.
	for i, l := range keep {
		if isRule(l) && i+1 < len(keep) {
			keep = keep[i+1:]
			break
		}
	}
	return strings.Join(keep, "\n")
}

// trustQuestion turns Claude Code's trust prompts, matched by their wording, into a question that
// says what to do; anything else gets the generic blocked question with the screen. Only the flows
// verified live are suggested, and norman never answers the prompts itself.
func (s *Server) trustQuestion(screen, cwd, pane string) (string, bool) {
	switch {
	case strings.Contains(screen, "Yes, I trust this folder") && strings.Contains(screen, "Accessing workspace"):
		return fmt.Sprintf("claude stopped at the prompt asking whether to trust the working folder %s. For this job, choose \"Yes, I trust this folder\" in pane %s, then answer \"%s\". "+
			"In a worktree, trusting here covers the whole repo. The job folder is new for every job, so start claude once in %s and choose \"Yes, I trust this folder\" to keep the prompt from coming back.",
			cwd, pane, ops.AnswerRetry, s.Paths.State), true
	case strings.Contains(screen, "Adding a new directory") && strings.Contains(screen, "Yes, add it"):
		// The answer holds only for the running claude, so this comes back on every launch.
		return fmt.Sprintf("claude stopped at the prompt asking whether it may use the folder passed with --add-dir (the job folder). For this job, choose \"Yes, add it\" in pane %s, then answer \"%s\". "+
			"The prompt comes back every time claude starts. Start claude once in %s and choose \"Yes, I trust this folder\" to keep it from coming back.",
			pane, ops.AnswerRetry, s.Paths.State), true
	}
	return "", false
}

func isRule(l string) bool {
	t := strings.TrimSpace(l)
	return utf8.RuneCountInString(t) >= 10 && strings.Trim(t, "─") == ""
}

// promptReached reports whether the prompt of the step's attempt reached claude. The transcript
// tells of one sent before a crash kept it off the record.
func promptReached(st *job.Step) bool {
	return st.PromptDeliveredSince(st.StartedIdx) || job.TranscriptContains(st.Session, st.Attempt)
}

func lastLaunch(st *job.Step) *job.Delivery {
	for i := len(st.Deliveries) - 1; i >= 0; i-- {
		if st.Deliveries[i].Launched {
			return &st.Deliveries[i]
		}
	}
	return nil
}

func lastDelivery(st *job.Step) time.Time {
	if n := len(st.Deliveries); n > 0 {
		return st.Deliveries[n-1].Time
	}
	return st.Started
}

// agentPane is the pane the step's claude runs in, this attempt's pane, or for a shared session
// the pane the session last ran in. "" means claude has to be launched.
func (s *Server) agentPane(ctx context.Context, a *agentCtx) string {
	for _, d := range slices.Backward(a.st.Deliveries) {

		if d.Attempt == a.st.Attempt && d.Pane != "" {
			return d.Pane
		}
	}
	if a.args.Session != nil {
		return a.v.SessionPane(a.st.Session)
	}
	return ""
}

// sessionUsedBefore reports whether claude already ran with this session id, so it must be
// resumed rather than started fresh.
func (a *agentCtx) sessionUsedBefore() bool {
	for _, s := range a.v.Steps {
		if s.Session != a.st.Session {
			continue
		}
		for _, d := range s.Deliveries {
			if d.Launched {
				return true
			}
		}
	}
	return false
}

func (s *Server) paneName(a *agentCtx) string {
	short := ledger.ShortID(a.v.Issue.ID)
	if first := a.v.SessionFirstStep(a.st.Session); first != nil && first.Seq != a.st.Seq {
		a = &agentCtx{v: a.v, st: first}
		_ = json.Unmarshal(first.Args, &a.args)
	}
	label := a.args.Label
	if label == "" {
		return herdr.AgentName(short, strconv.Itoa(a.st.Seq))
	}
	name := herdr.AgentName(short, label)
	for _, other := range a.v.Steps {
		if other.Seq < a.st.Seq && other.Kind == job.KindAgent && other.Session != a.st.Session && other.Label != "" &&
			herdr.AgentName(short, other.Label) == name {
			return herdr.AgentName(short, label+"-"+strconv.Itoa(a.st.Seq))
		}
	}
	return name
}

// launch starts claude with norman's settings, in a pane an earlier attempt of the step was
// launched in that no claude holds, or else in a new one. The pane is recorded in the step.delivered that follows.
func (s *Server) launch(ctx context.Context, a *agentCtx, resume bool) error {
	v, st := a.v, a.st
	rev, err := s.settingsRev(ctx, a)
	if err != nil {
		return err
	}
	settings, err := s.writeSettings(ctx, a, rev)
	if err != nil {
		return err
	}
	// Asked before a pane is opened, so that an error is retried on the next pass, as one from
	// newPane is, without leaving a pane behind or failing the step.
	agents, err := s.H.ListAgents(ctx)
	if err != nil {
		return err
	}
	// A claude listed in this attempt's own pane, or in the session's pane it resumes in, was
	// judged gone from a failed lookup. It is judged again on the next pass instead of being
	// taken for an earlier claude and closed.
	own := attemptPanes(st)
	if p := s.agentPane(ctx, a); p != "" && !slices.Contains(own, p) {
		own = append(own, p)
	}
	if slices.ContainsFunc(agents, func(ag herdr.Agent) bool {
		return slices.Contains(own, ag.PaneID) && (ag.Kind != "" || ag.LaunchPending)
	}) {
		return nil
	}
	base := s.paneName(a)
	earlier := s.earlierClaudes(a, base, agents, own, s.ownsShortID(ctx, v))
	// A failed job keeps its panes, so the claude of an earlier attempt may still hold the step's
	// name. The new claude takes another name instead of ending that one first, so that a start
	// that fails leaves the earlier claude for a human to look at.
	name := freeName(base, agents)
	pane, tab, opened := s.idleAgentPane(ctx, a), "", false
	if pane != "" {
		_ = s.H.RenamePane(ctx, pane, name)
		s.subscribePane(ctx, pane)
	} else {
		pane, tab, err = s.newPane(ctx, v, a.cwd, name)
		if err != nil {
			return err
		}
		opened = true
	}
	resume = resume || a.sessionUsedBefore()
	// Herdr reports a start even when claude finds no transcript to resume, as after Claude Code
	// removed an old one, and exits at once, so resuming again would only repeat that. A transcript
	// not found here is not enough to tell, because the panes may run with another
	// CLAUDE_CONFIG_DIR than norman, so the resume is always tried first.
	if last := lastLaunch(st); resume && last != nil && last.Kind == job.DeliverResume && !promptReached(st) && job.TranscriptPath(st.Session) == "" {
		s.logf(slog.LevelWarn, "claude did not come back from --resume and its transcript is not found; starting it afresh", "job", ledger.ShortID(v.Issue.ID), "session", st.Session)
		resume = false
	}
	// Background work dies with the claude process that ran it.
	job.ClearBackground(s.Paths, st.Session)
	args := s.claudeArgs(a, settings, resume)
	// Herdr keeps the name of a claude that just exited registered for a moment, as one that
	// exited in a reused pane.
	startErr := s.startAgent(ctx, pane, name, args, "agent_name_taken")
	var ae *herdr.APIError
	if errors.As(startErr, &ae) && ae.Code == "agent_not_ready" {
		startErr = nil // blocked at startup; judged from the agent state next
	}
	kind := job.DeliverLaunch
	if resume {
		kind = job.DeliverResume
	}
	// The pane is recorded even when claude failed to start, so the next pass does not open
	// another one. The earlier claudes' panes are recorded too, as one started before a crash
	// lost its step.delivered, so that the job's end closes them if closing them below fails.
	if err := s.deliver(ctx, v, st, pane, kind, true, func(is *ledger.Issue) {
		addPane(is, pane)
		setTab(is, tab)
		for _, p := range earlier {
			addPane(is, p)
		}
	}); err != nil {
		return err
	}
	if startErr != nil {
		if opened && len(earlier) > 0 {
			// The earlier claude stays for a human, so the new empty shell would only pile up
			// with every failed retry.
			s.closePane(ctx, v, pane)
		}
		what := "claude failed to start"
		if resume {
			what = "claude --resume failed"
		}
		reloaded, err := job.Load(ctx, s.L, v.Issue.ID)
		if err != nil {
			return err
		}
		a.v = reloaded
		return s.finishAgent(ctx, a, "failed", nil, what+": "+startErr.Error())
	}
	for _, p := range earlier {
		// An earlier claude that exited after the listing may have left its pane to this launch.
		if p != pane {
			s.closePane(ctx, v, p)
		}
	}
	return nil
}

// closePane closes a pane the job no longer needs. A failure is only logged: the pane is on the
// issue, so the job's end closes it.
func (s *Server) closePane(ctx context.Context, v *job.View, pane string) {
	s.logf(slog.LevelInfo, "closing a pane", "job", ledger.ShortID(v.Issue.ID), "pane", pane)
	if err := s.H.ClosePane(ctx, pane); err != nil {
		s.logf(slog.LevelWarn, "close pane", "job", ledger.ShortID(v.Issue.ID), "pane", pane, "err", err)
	}
}

// earlierClaudes returns the panes of the step's earlier claudes, except those in own: the panes
// its earlier attempts were launched in, and, when byName, those of agents holding the step's name
// or a name freeName makes from it. Names carry the job's short id, so they find the claude of a launch
// whose pane a crash kept off the record. A pane another step was delivered to is left alone,
// because another step's own name can equal one made by freeName. Only one step of a job runs at
// a time, so an unrecorded claude under such a name is never another step's launch in progress.
func (s *Server) earlierClaudes(a *agentCtx, base string, agents []herdr.Agent, own []string, byName bool) []string {
	launched := stepPanes(a.v, a.st.Seq, a.st.Attempt)
	others := otherStepsPanes(a.v, a.st.Seq)
	var out []string
	for _, ag := range agents {
		if slices.Contains(own, ag.PaneID) || slices.Contains(out, ag.PaneID) {
			continue
		}
		if slices.Contains(launched, ag.PaneID) || (byName && isStepName(ag.Name, base) && !slices.Contains(others, ag.PaneID)) {
			out = append(out, ag.PaneID)
		}
	}
	return out
}

// ownsShortID reports whether no other issue shares the job's short id, which agent names carry,
// so that a name tells this job's claudes from those of other jobs. An issue list that cannot be
// read counts as shared.
func (s *Server) ownsShortID(ctx context.Context, v *job.View) bool {
	issues, err := s.L.ListUnarchivedIssues(ctx)
	if err != nil {
		return false
	}
	short := ledger.ShortID(v.Issue.ID)
	return !slices.ContainsFunc(issues, func(is *ledger.Issue) bool {
		return is.ID != v.Issue.ID && ledger.ShortID(is.ID) == short
	})
}

// attemptPanes returns the panes the step's current attempt was launched in.
func attemptPanes(st *job.Step) []string {
	var out []string
	for _, d := range st.Deliveries {
		if d.Launched && d.Pane != "" && !slices.Contains(out, d.Pane) {
			out = append(out, d.Pane)
		}
	}
	return out
}

// otherStepsPanes returns the panes anything of a step other than seq was delivered to.
func otherStepsPanes(v *job.View, seq int) []string {
	var out []string
	for _, e := range v.Events {
		if e.Type != ledger.EvStepDelivered {
			continue
		}
		var d job.DeliveredData
		if e.Decode(&d) != nil || d.Seq == seq || d.Pane == "" {
			continue
		}
		if !slices.Contains(out, d.Pane) {
			out = append(out, d.Pane)
		}
	}
	return out
}

// isStepName reports whether name is base or a name freeName makes from it.
func isStepName(name, base string) bool {
	if name == base {
		return true
	}
	_, suffix, ok := strings.CutLast(name, "-")
	if !ok {
		return false
	}
	n, err := strconv.Atoi(suffix)
	return err == nil && n >= 2 && strconv.Itoa(n) == suffix && altName(base, n) == name
}

// idleAgentPane returns a live pane an earlier attempt of the step was launched in that no claude
// holds, as one whose claude failed to start, so that each failed retry does not leave one more
// shell in the tab. Another step's pane is not taken because it may be its session's, which a
// later step resumes in, nor this attempt's, whose screen tells how its claude went away.
func (s *Server) idleAgentPane(ctx context.Context, a *agentCtx) string {
	// A pane reused by this attempt also appears in an earlier attempt's deliveries.
	own := attemptPanes(a.st)
	cwds := s.attemptCwds(a.v, a.st.Seq)
	for _, d := range stepDeliveries(a.v, a.st.Seq, a.st.Attempt) {
		p := d.Pane
		// The shell stays where its pane was opened, and claude is started there.
		if slices.Contains(own, p) || cwds[d.Attempt] != a.cwd {
			continue
		}
		s.mu.Lock()
		restarting := s.restarting[p]
		s.mu.Unlock()
		if restarting {
			continue
		}
		ag, alive, err := s.lookupPane(ctx, p)
		if err == nil && alive && ag.Kind == "" && !ag.LaunchPending && (a.v.Issue.Tab == "" || ag.TabID == a.v.Issue.Tab) {
			return p
		}
	}
	return ""
}

// stepPanes returns the panes step seq was launched in over all its attempts, but those of attempt
// except.
func stepPanes(v *job.View, seq int, except string) []string {
	var out []string
	for _, d := range stepDeliveries(v, seq, except) {
		if !slices.Contains(out, d.Pane) {
			out = append(out, d.Pane)
		}
	}
	return out
}

// stepDeliveries returns the launches of step seq into a pane over all its attempts, but those of
// attempt except. They are read from the events because the step's record keeps only its current
// attempt's deliveries.
func stepDeliveries(v *job.View, seq int, except string) []job.DeliveredData {
	var out []job.DeliveredData
	for _, e := range v.Events {
		if e.Type != ledger.EvStepDelivered {
			continue
		}
		var d job.DeliveredData
		if e.Decode(&d) != nil || d.Seq != seq || !d.Launched || d.Pane == "" || (except != "" && d.Attempt == except) {
			continue
		}
		out = append(out, d)
	}
	return out
}

// attemptCwds returns the cwd of each attempt of step seq, which a retry may change.
func (s *Server) attemptCwds(v *job.View, seq int) map[string]string {
	out := map[string]string{}
	for _, e := range v.Events {
		if e.Type != ledger.EvStepStarted {
			continue
		}
		var d job.StartedData
		if e.Decode(&d) != nil || d.Seq != seq {
			continue
		}
		var args job.AgentArgs
		_ = json.Unmarshal(d.Args, &args)
		out[d.Attempt] = s.cwd(v, args.Cwd)
	}
	return out
}

// freeName is base, or base with a number when another agent holds base.
func freeName(base string, agents []herdr.Agent) string {
	taken := func(n string) bool {
		return slices.ContainsFunc(agents, func(ag herdr.Agent) bool { return ag.Name == n })
	}
	if !taken(base) {
		return base
	}
	for i := 2; ; i++ {
		if n := altName(base, i); !taken(n) {
			return n
		}
	}
}

// altName is base with the number i, cut to stay within Herdr's 32 characters.
func altName(base string, i int) string {
	suffix := "-" + strconv.Itoa(i)
	if len(base)+len(suffix) > 32 {
		base = strings.TrimRight(base[:32-len(suffix)], "-")
	}
	return base + suffix
}

// startAgent retries while a fresh pane's shell is still starting. Herdr refuses agent.start with
// agent_pane_busy until the shell is ready, and failing the step then would fail the whole job.
func (s *Server) startAgent(ctx context.Context, pane, name string, args []string, alsoRetry ...string) error {
	for attempt := 1; ; attempt++ {
		err := s.H.StartAgent(ctx, pane, name, args)
		var ae *herdr.APIError
		if !errors.As(err, &ae) || (ae.Code != "agent_pane_busy" && !slices.Contains(alsoRetry, ae.Code)) || attempt >= 30 {
			return err
		}
		s.Log.Debug("agent start retry", "pane", pane, "code", ae.Code, "attempt", attempt)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func setTab(is *ledger.Issue, tab string) {
	if tab != "" {
		is.Tab = tab
	}
}

func (s *Server) claudeArgs(a *agentCtx, settings string, resume bool) []string {
	var args []string
	if resume {
		args = append(args, "--resume", a.st.Session)
	} else {
		args = append(args, "--session-id", a.st.Session)
	}
	args = append(args,
		"--settings", settings,
		"--add-dir", s.Paths.JobDir(a.v.Issue.ID),
	)
	for _, d := range a.args.AddDirs {
		args = append(args, "--add-dir", d)
	}
	if a.args.Model != "" {
		args = append(args, "--model", a.args.Model)
	}
	args = append(args,
		"--permission-mode", s.Cfg.Claude.PermissionMode,
		"--append-system-prompt-file", filepath.Join(s.Paths.RevDir(a.v.Issue.WorkflowRev), "settings", "system-prompt.md"),
	)
	return args
}

// buildPrompt adds what norman needs to the workflow's prompt, the attempt id, the subject, where
// to write result.json and its schema, and where artifacts go.
func (s *Server) buildPrompt(a *agentCtx) string {
	var b strings.Builder
	b.WriteString(a.args.Prompt)
	b.WriteString("\n\n---\n")
	fmt.Fprintf(&b, "attempt: %s\n", a.st.Attempt)
	if a.v.Issue.Subject != "" {
		fmt.Fprintf(&b, "subject: %s\n", a.v.Issue.Subject)
	}
	fmt.Fprintf(&b, "Put the files you make (artifacts) in %s/.\n", a.dir)
	fmt.Fprintf(&b, "Put scratch files that are not artifacts in %s/.\n", s.Paths.JobDir(a.v.Issue.ID))
	fmt.Fprintf(&b, "When the work is done, write %s/result.json last, matching the JSON Schema below. To ask a human for a decision, set status to needs_human, write questions, and stop.\n", a.dir)
	b.Write(job.ResultSchema(a.args.Outputs))
	b.WriteString("\n")
	return b.String()
}

func (s *Server) sendPrompt(ctx context.Context, a *agentCtx, pane, text, kind string) error {
	if len(a.v.Issue.Worktrees) > 0 {
		s.mu.Lock()
		if _, ok := s.wtBefore[a.st.Attempt]; !ok {
			s.wtBefore[a.st.Attempt] = worktreeList(ctx, a.v.Issue.Worktrees[0].Path)
		}
		s.mu.Unlock()
	}
	cmd, rest, typed := splitCommand(text)
	if typed {
		// Claude Code takes a long prompt as a paste, and a slash command inside a paste is not
		// run. Typed first, the command line takes the paste that follows as its arguments.
		// Typing into a startup screen would answer it, so only an agent ready for input is typed to.
		ag, ok, err := s.H.GetAgent(ctx, pane)
		if err != nil {
			return err
		}
		if !ok || !ag.InteractiveReady {
			return nil // judged on the next pass from the agent state
		}
		// A command line typed by an earlier pass whose prompt was rejected, or before norman
		// stopped, is still in the input, and typing again would double it.
		if err := s.H.SendKeys(ctx, pane, []string{"ctrl+u"}); err != nil {
			return err
		}
		if err := s.H.SendText(ctx, pane, cmd+" "); err != nil {
			return err
		}
		text = rest
	}
	if err := s.H.Prompt(ctx, pane, text); err != nil {
		var ae *herdr.APIError
		if errors.As(err, &ae) && (ae.Code == "agent_blocked" || ae.Code == "agent_not_ready") {
			return nil // judged on the next pass from the agent state
		}
		return err
	}
	s.mu.Lock()
	delete(s.seenWorking, a.st.Attempt)
	s.mu.Unlock()
	_ = s.H.ReportMetadata(ctx, pane, fmt.Sprintf("%s#%d", labelOr(a.args.Label, "agent"), len(a.st.Deliveries)+1), nil)
	return s.deliver(ctx, a.v, a.st, pane, kind, false, nil)
}

var commandRe = regexp.MustCompile(`^/[A-Za-z0-9_][A-Za-z0-9_:.-]*(\s|$)`)

// splitCommand splits a prompt whose first line starts with a slash command into that line and
// the rest. A path such as /tmp/x is not a command.
func splitCommand(text string) (cmd, rest string, ok bool) {
	line, rest, found := strings.Cut(text, "\n")
	// A carriage return typed with the line would submit it before its arguments.
	line = strings.TrimSuffix(line, "\r")
	if !found || !commandRe.MatchString(line) {
		return "", text, false
	}
	return line, rest, true
}

func labelOr(l, d string) string {
	if l == "" {
		return d
	}
	return l
}

// handleResult acts on a valid result.json.
func (s *Server) handleResult(ctx context.Context, a *agentCtx, r *job.AgentResult) (bool, error) {
	v, st := a.v, a.st
	if r.Status == "needs_human" {
		seq := st.Seq
		qs := r.QuestionsFrom()
		if job.DeniedSince(job.TranscriptPath(st.Session), st.DenialWindowStart()) {
			qs = ops.OfferPermission(qs)
		}
		_, err := ops.Wait(ctx, s.L, v.Issue.ID, &seq, "needs_human", qs, v.AwaitingAskedBackAnswer())
		return false, err
	}
	if v.AwaitingAskedBackAnswer() {
		return true, s.finishAgent(ctx, a, "failed", r, "an ask-back was answered with status "+r.Status+" instead of needs_human")
	}
	return true, s.finishAgent(ctx, a, r.Status, r, "")
}

func (s *Server) finishAgent(ctx context.Context, a *agentCtx, status string, r *job.AgentResult, reason string) error {
	out := map[string]any{"ok": status == "succeeded", "status": status, "summary": "", "dir": a.dir, "outputs": map[string]any{}}
	if r != nil {
		out["summary"] = r.Summary
		if len(r.Outputs) > 0 {
			out["outputs"] = r.Outputs
		}
	}
	if reason != "" && out["summary"] == "" {
		out["summary"] = reason
	}
	if status != "succeeded" {
		status = "failed"
	}
	adopted, err := s.adoptWorktrees(ctx, a)
	if err != nil {
		return err
	}
	return s.finishStep(ctx, a.v, a.st, status, out, reason, func(_ *ledger.Tx, is *ledger.Issue) error {
		// A step can fail while its question waits, and the workflow only goes on in running.
		if is.State == ledger.StateWaiting {
			is.State = ledger.StateRunning
		}
		// Later steps default to the first worktree, so adopted ones go first.
		is.Worktrees = append(adopted, is.Worktrees...)
		return nil
	})
}

// adoptWorktrees returns worktrees a skill created during the step, claimed for this job. Only
// the difference from the list taken when the prompt was sent counts, so worktrees that existed
// before (a human's) are never adopted. Without that list (after a server restart) nothing is
// adopted.
//
// A claim that fails, which on a shared ledger means the mirror did not answer, fails the call
// with the list put back, so the step stays in flight and the next pass adopts again. The claims
// taken meanwhile are the job's own and count as taken then.
func (s *Server) adoptWorktrees(ctx context.Context, a *agentCtx) ([]ledger.Worktree, error) {
	if len(a.v.Issue.Worktrees) == 0 {
		return nil, nil
	}
	s.mu.Lock()
	before, ok := s.wtBefore[a.st.Attempt]
	delete(s.wtBefore, a.st.Attempt)
	s.mu.Unlock()
	if !ok {
		return nil, nil
	}
	main := a.v.Issue.Worktrees[0]
	var adopted []ledger.Worktree
	for path, branch := range worktreeList(ctx, main.Path) {
		if _, existed := before[path]; existed || branch == "" {
			continue
		}
		ok, err := ops.ClaimFor(ctx, s.L, ledger.WorktreeClaimRef(main.Repo, branch), a.v.Issue.ID)
		if err != nil {
			s.mu.Lock()
			s.wtBefore[a.st.Attempt] = before
			s.mu.Unlock()
			return nil, fmt.Errorf("claim the worktree %s: %w", path, err)
		}
		if !ok {
			continue
		}
		adopted = append(adopted, ledger.Worktree{Repo: main.Repo, Branch: branch, Path: path})
		s.logf(slog.LevelInfo, "adopted worktree", "job", ledger.ShortID(a.v.Issue.ID), "path", path)
	}
	return adopted, nil
}

// sendAnswers delivers the answers once every question is answered.
func (s *Server) sendAnswers(ctx context.Context, a *agentCtx, pane string) (bool, error) {
	v, st := a.v, a.st
	since := st.LastPromptIdx()
	var answered []*job.QState
	for _, q := range v.Questions {
		if q.Answered && q.AskedIdx > since {
			answered = append(answered, q)
		}
	}
	// A screen can stop claude before an answer reaches it, as at a resume. The retry of that
	// screen then only means to go on, and sending the step's prompt again would drop the answer.
	undelivered := slices.ContainsFunc(answered, func(q *job.QState) bool { return q.Source != "blocked" })
	passed := func(q *job.QState) bool {
		return undelivered && q.Source == "blocked" && q.Answer == ops.AnswerRetry
	}
	for _, q := range answered {
		if passed(q) {
			continue
		}
		switch q.Answer {
		case ops.AnswerStop:
			return false, ops.Stop(ctx, s.L, v.Issue.ID, "answered stop to "+q.QID)
		case ops.AnswerRetry:
			_ = s.H.SendKeys(ctx, pane, []string{"ctrl+c"})
			if err := job.ArchiveResult(a.dir); err != nil {
				return false, err
			}
			return false, s.sendPrompt(ctx, a, pane, s.buildPrompt(a), job.DeliverRetry)
		case ops.AnswerPermission:
			// A launch after the answer already read main's settings (settingsRev). Restarting
			// again on every pass until the answer prompt lands would loop, since a launch is not
			// a prompt delivery.
			if !st.LaunchedSince(q.AnsweredIdx) {
				if err := s.restartWithMainSettings(ctx, a, pane); err != nil {
					return false, err
				}
			}
		}
	}
	if err := job.ArchiveResult(a.dir); err != nil {
		return false, err
	}
	var b strings.Builder
	b.WriteString("The human answered.\n")
	for _, q := range answered {
		if !passed(q) {
			fmt.Fprintf(&b, "- %s (%s): %s\n", q.QID, oneLine(q.Question.Question), q.Answer)
		}
	}
	fmt.Fprintf(&b, "\nResume where you left off. When the work is done, write %s/result.json.\n", a.dir)
	return false, s.sendPrompt(ctx, a, pane, b.String(), job.DeliverAnswer)
}

func (s *Server) sendAskBack(ctx context.Context, a *agentCtx, pane string) error {
	v := a.v
	if err := job.ArchiveResult(a.dir); err != nil {
		return err
	}
	var b strings.Builder
	for _, q := range v.Questions {
		if len(q.AskedBack) > 0 && q.Open() {
			fmt.Fprintf(&b, "The human asks back about %s. %s\n", q.QID, q.AskedBack[len(q.AskedBack)-1])
		}
	}
	var others []string
	for _, q := range v.Questions {
		if q.Answered && q.AskedIdx >= v.LastWaitingIdx && q.Source != "blocked" {
			others = append(others, fmt.Sprintf("- %s: %s", q.QID, q.Answer))
		}
	}
	if len(others) > 0 {
		b.WriteString("Answers to the other questions.\n" + strings.Join(others, "\n") + "\n")
	}
	fmt.Fprintf(&b, "Answer it, then write %s/result.json with status needs_human and the questions still open revised, and stop. Do not go on with the work.\n", a.dir)
	return s.sendPrompt(ctx, a, pane, b.String(), job.DeliverAskback)
}

// settingsRev is the commit the session's settings come from. Once a question of this step was
// answered with AnswerPermission, every later launch reads main too; otherwise a plain resume
// after a crash would drop the permission the human just added.
func (s *Server) settingsRev(ctx context.Context, a *agentCtx) (string, error) {
	for _, q := range a.v.Questions {
		if q.Answered && q.Answer == ops.AnswerPermission && q.AskedIdx > a.st.StartedIdx {
			return s.L.Repo.Resolve(ctx, ledger.MainRef)
		}
	}
	return a.v.Issue.WorkflowRev, nil
}

// restartWithMainSettings rebuilds the session's settings from main's settings/factory.json and
// restarts claude in the same pane (settings are fixed at startup). Provisional. this is the one
// place that reads settings from main instead of workflow_rev.
func (s *Server) restartWithMainSettings(ctx context.Context, a *agentCtx, pane string) error {
	mainHead, err := s.L.Repo.Resolve(ctx, ledger.MainRef)
	if err != nil {
		return err
	}
	if _, err := s.exportRev(ctx, mainHead); err != nil {
		return err
	}
	settings, err := s.writeSettings(ctx, a, mainHead)
	if err != nil {
		return err
	}
	// The claude may run under another name than the step's (see launch), which may still be
	// held by an earlier claude.
	name := s.paneName(a)
	ag, ok, err := s.H.GetAgent(ctx, pane)
	if err != nil {
		return err
	}
	if ok && ag.Name != "" {
		name = ag.Name
	}
	s.mu.Lock()
	s.restarting[pane] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.restarting, pane)
		s.mu.Unlock()
	}()
	_ = s.H.SendKeys(ctx, pane, []string{"ctrl+c"})
	_ = s.H.SendKeys(ctx, pane, []string{"ctrl+c"})
	exited := false
	for range 50 {
		ag, ok, err := s.lookupPane(ctx, pane)
		if err == nil && (!ok || (ag.Kind == "" && !ag.LaunchPending)) {
			exited = true
			break
		}
		// With background work running, claude asks before it exits (see endClaude).
		if err == nil && ag.Status == herdr.StatusBlocked {
			if screen, _ := s.H.ReadAgent(ctx, pane, 40); strings.Contains(screen, exitAndStopTasks) {
				_ = s.H.SendKeys(ctx, pane, []string{"enter"})
			}
		}
		sleep(ctx, 200*time.Millisecond)
	}
	if !exited {
		// Starting another claude in the pane would type into the one still there.
		return errors.New("claude did not exit for the restart with main's settings")
	}
	// Herdr keeps the name of the claude that just exited registered for a moment, so the restart
	// in the same pane waits it out instead of failing over to a new pane.
	if err := s.startAgent(ctx, pane, name, s.claudeArgs(a, settings, true), "agent_name_taken"); err != nil {
		var ae *herdr.APIError
		if !errors.As(err, &ae) || ae.Code != "agent_not_ready" {
			return err
		}
	}
	return s.deliver(ctx, a.v, a.st, pane, job.DeliverResume, true, nil)
}

// checkAgentTimeout ends a step past its timeout (time spent waiting for humans does not count):
// Esc first, then claude is ended with endClaude, and the step fails.
func (s *Server) checkAgentTimeout(ctx context.Context, a *agentCtx, pane string) (bool, error) {
	over, limit := s.overTime(a)
	if !over {
		return false, nil
	}
	now := s.Now()
	s.mu.Lock()
	at, sent := s.interrupted[a.st.Attempt]
	s.mu.Unlock()
	if !sent {
		// The marker comes first: without it, an idle claude's result could still be taken
		// while the ending runs.
		if err := startEnding(a); err != nil {
			return false, err
		}
		s.mu.Lock()
		s.interrupted[a.st.Attempt] = now
		s.mu.Unlock()
		_ = s.H.SendKeys(ctx, pane, []string{"esc"})
		// Nothing else wakes the loop before the next tick (10s); a little over the 3s grace so
		// the wake does not land just short of it.
		time.AfterFunc(3*time.Second+500*time.Millisecond, s.Wake)
		return false, nil
	}
	if now.Sub(at) < 3*time.Second {
		return false, nil
	}
	// claude is ended, not just interrupted. Work it left running (a background command, a
	// Monitor, a subagent or a cron) lives in its process and would report into whatever next
	// uses the session. The background record cannot be trusted to be empty here, because the
	// Stop hook does not run on an interrupt. A later step resumes the session afresh.
	gone, err := s.endClaude(ctx, a.st.Attempt, pane)
	if err != nil || !gone {
		return false, err // finishing now could hand a live claude to the next step
	}
	return true, s.finishAgent(ctx, a, "failed", nil, "timed out after "+limit.String())
}

// overTime reports whether the agent step has run past its timeout, time spent waiting for a
// human not counted. It is worked out from the ledger, so it holds across a server restart.
func (s *Server) overTime(a *agentCtx) (bool, time.Duration) {
	now := s.Now()
	limit := s.timeout(a.args.Timeout, s.Cfg.Timeouts.Agent)
	return now.Sub(a.st.Started)-a.v.WaitingDuration(a.st.Started, now) > limit, limit
}

// endingPath marks that the step's attempt is being ended on timeout. It is a file rather than
// server memory so that a restart does not take a result written in time, but left with work
// running past the deadline, for a finished step: an interrupt does not run the Stop hook, so the
// background record may not show that work.
func endingPath(a *agentCtx) string { return filepath.Join(a.dir, "timeout-ending") }

func startEnding(a *agentCtx) error {
	return os.WriteFile(endingPath(a), []byte(a.st.Attempt), 0o600)
}

func endingStarted(a *agentCtx) bool {
	b, err := os.ReadFile(endingPath(a))
	return err == nil && string(b) == a.st.Attempt
}

// resultInTime returns the step's result when claude wrote it before the step's timeout and left
// nothing running in the background.
func (s *Server) resultInTime(a *agentCtx) (*job.AgentResult, bool) {
	fi, err := os.Stat(filepath.Join(a.dir, "result.json"))
	if err != nil {
		return nil, false
	}
	at := fi.ModTime()
	// The Stop hook records the background work on every stop, so that record's time is when
	// claude last stopped. A stop blocked for leftover work ends the step later than its result.
	if bi, err := os.Stat(s.Paths.Background(a.st.Session)); err == nil && bi.ModTime().After(at) {
		at = bi.ModTime()
	}
	limit := s.timeout(a.args.Timeout, s.Cfg.Timeouts.Agent)
	if at.Sub(a.st.Started)-a.v.WaitingDuration(a.st.Started, at) > limit {
		return nil, false
	}
	if len(job.PendingBackground(s.Paths, a.st.Session, a.st.Attempt)) > 0 {
		return nil, false
	}
	res, err := job.ReadResult(a.dir, a.v.LastPromptTrigger(a.st), a.args.Outputs)
	return res, err == nil
}

// endClaude ends the claude of attempt in pane and everything it started, over several passes:
// two Ctrl+C, the answer to its exit question, and, if it is still there after claudeExitWait,
// closing the pane. It reports true once claude is known to be gone, and an error when Herdr
// could not tell or the pane could not be closed.
func (s *Server) endClaude(ctx context.Context, attempt, pane string) (bool, error) {
	now := s.Now()
	s.mu.Lock()
	at, sent := s.exiting[attempt]
	if !sent {
		s.exiting[attempt] = now
	}
	s.mu.Unlock()
	if !sent {
		_ = s.H.SendKeys(ctx, pane, []string{"ctrl+c", "ctrl+c"})
		time.AfterFunc(time.Second, s.Wake)
		return false, nil
	}
	ag, alive, err := s.lookupPane(ctx, pane)
	if err != nil {
		return false, err
	}
	// A claude still launching has no Kind yet but would come up after this.
	if !alive || (ag.Kind == "" && !ag.LaunchPending) {
		return true, nil
	}
	if now.Sub(at) < claudeExitWait {
		// With background work running, claude asks before it exits. Its first choice, already
		// selected, stops the work too; the second would leave it running.
		if ag.Status == herdr.StatusBlocked {
			if screen, _ := s.H.ReadAgent(ctx, pane, 40); strings.Contains(screen, exitAndStopTasks) {
				_ = s.H.SendKeys(ctx, pane, []string{"enter"})
			}
		}
		time.AfterFunc(time.Second, s.Wake)
		return false, nil
	}
	// Closing the pane ends claude and everything it started, at the cost of its screen.
	if err := s.H.ClosePane(ctx, pane); err != nil {
		return false, err
	}
	return true, nil
}

// claudeExitWait is how long claude has to exit before its pane is closed.
const claudeExitWait = 10 * time.Second

// exitAndStopTasks is the choice Claude Code (2.1.334) offers first when it is told to exit with
// background work running.
const exitAndStopTasks = "Exit and stop tasks"

// writeSettings generates the session's settings, factory.json at rev plus the hooks and the
// Edit/Read permissions for this job's directories.
func (s *Server) writeSettings(ctx context.Context, a *agentCtx, rev string) (string, error) {
	base := map[string]any{}
	if b, ok, err := s.L.Repo.ReadFile(ctx, rev, "settings/factory.json"); err != nil {
		return "", err
	} else if ok {
		if err := json.Unmarshal(b, &base); err != nil {
			return "", fmt.Errorf("settings/factory.json: %w", err)
		}
	}
	perms, _ := base["permissions"].(map[string]any)
	if perms == nil {
		perms = map[string]any{}
	}
	allow := toStrings(perms["allow"])
	deny := toStrings(perms["deny"])
	edit := func(p string) string { return "Edit(/" + filepath.Clean(p) + "/**)" }
	allow = append(allow, edit(s.Paths.JobDir(a.v.Issue.ID)))
	for _, w := range a.v.Issue.Worktrees {
		if w.Path == a.cwd {
			allow = append(allow, edit(w.Path))
		}
	}
	for _, d := range a.args.AddDirs {
		allow = append(allow, edit(d))
	}
	// The whole root, because a claude left open across a retry keeps these settings while the
	// job's ledger link moves to another export.
	allow = append(allow, "Read(/"+filepath.Clean(s.Paths.RevRoot())+"/**)")
	deny = append(deny, edit(s.Paths.RevRoot()))
	perms["allow"], perms["deny"] = allow, deny
	// auto turns into manual mode when it is unavailable, and falls back to prompting after
	// repeated classifier denials. A prompt in the pane stalls the job, so refuse instead and
	// let the worker turn the refusal into a question.
	perms["denyInsteadOfPrompting"] = true
	base["permissions"] = perms

	hookCmd := func(name string) string {
		return fmt.Sprintf("%s hook %s --ledger %s --state-dir %s", shellQuote(s.Exe), name, shellQuote(s.L.Path), shellQuote(s.Paths.State))
	}
	hooks, _ := base["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	hooks["Stop"] = append(toAny(hooks["Stop"]), map[string]any{
		"hooks": []any{map[string]any{"type": "command", "command": hookCmd("stop")}},
	})
	hooks["PreToolUse"] = append(toAny(hooks["PreToolUse"]), map[string]any{
		"matcher": "AskUserQuestion",
		"hooks":   []any{map[string]any{"type": "command", "command": hookCmd("ask")}},
	})
	base["hooks"] = hooks

	p := s.Paths.Settings(a.st.Session)
	if err := writeJSON(p, base); err != nil {
		return "", err
	}
	return p, nil
}

func toStrings(v any) []string {
	var out []string
	for _, x := range toAny(v) {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func toAny(v any) []any {
	if a, ok := v.([]any); ok {
		return a
	}
	return nil
}
