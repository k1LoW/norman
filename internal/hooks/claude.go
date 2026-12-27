package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

type ClaudeInput struct {
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	StopHookActive bool   `json:"stop_hook_active"`
	// BackgroundTasks and SessionCrons list what the session leaves running or scheduled as it
	// ends a turn, given to the Stop hook since Claude Code 2.1.145.
	BackgroundTasks []struct {
		ID          string `json:"id"`
		Type        string `json:"type"`
		Description string `json:"description"`
	} `json:"background_tasks"`
	SessionCrons []struct {
		ID       string `json:"id"`
		Schedule string `json:"schedule"`
		Prompt   string `json:"prompt"`
	} `json:"session_crons"`
	ToolName  string `json:"tool_name"`
	ToolInput struct {
		Questions []struct {
			Question string `json:"question"`
			Header   string `json:"header"`
			Options  []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"options"`
			MultiSelect bool `json:"multiSelect"`
		} `json:"questions"`
	} `json:"tool_input"`
}

// findStep finds the unfinished job of a claude session and its in-flight agent step. The step is
// nil while the job is between the session's steps, as during a poll, and on a failed or canceled
// job, whose claude may stay in its pane until a retry.
func findStep(ctx context.Context, l *ledger.Ledger, sessionID string) (*job.View, *job.Step, error) {
	issues, err := l.ListIssues(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, is := range issues {
		if is.State == ledger.StateDone || !slices.Contains(is.Sessions, sessionID) {
			continue
		}
		v, err := job.Load(ctx, l, is.ID)
		if err != nil {
			return nil, nil, err
		}
		if !ledger.Active(is.State) {
			return v, nil, nil
		}
		return v, v.StepBySession(sessionID), nil
	}
	return nil, nil, nil
}

// Trace appends one JSON line to the hooks trace log.
func Trace(stateDir string, rec map[string]any) {
	dir := filepath.Join(stateDir, "log")
	if os.MkdirAll(dir, 0o755) != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, "hooks.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	rec["time"] = time.Now().Format(time.RFC3339)
	b, _ := json.Marshal(rec)
	_, _ = f.Write(append(b, '\n')) // tracing is best effort
}

// Stop implements `norman hook stop`. It records what the session leaves running, also between
// its steps, and blocks the stop of a step while the step has no valid result.json, except while background work is still to report
// back, right after an AskUserQuestion was taken over (blocking then makes claude ask the same
// question again) and on the second stop (stop_hook_active). It also blocks a stop that leaves
// background work running after result.json is written.
func Stop(ctx context.Context, l *ledger.Ledger, stateDir string, in io.Reader, out io.Writer) error {
	var ci ClaudeInput
	if err := json.NewDecoder(in).Decode(&ci); err != nil {
		return err
	}
	decision := "pass"
	defer func() { Trace(stateDir, map[string]any{"hook": "stop", "session": ci.SessionID, "decision": decision}) }()
	v, st, err := findStep(ctx, l, ci.SessionID)
	if err != nil || v == nil {
		return err
	}
	paths := job.Paths{State: stateDir}
	bg := ci.background()
	// Without a step there is no attempt, so no later step reads the record as its own.
	var attempt string
	if st != nil {
		attempt = st.Attempt
	}
	// Recorded on every stop, the second one included, because the server reads it to tell a
	// session waiting for its background work from one that stopped, and not to park a job whose
	// work would die with its claude.
	if err := job.WriteBackground(paths, ci.SessionID, attempt, bg); err != nil {
		return err
	}
	if st == nil {
		return nil
	}
	if v.Issue.State == ledger.StateWaiting && !st.PromptDeliveredSince(v.LastWaitingIdx) {
		return nil
	}
	var a job.AgentArgs
	_ = json.Unmarshal(st.Args, &a)
	dir := paths.StepDir(v.Issue.ID, st.Seq)
	_, rerr := job.ReadResult(dir, v.LastPromptTrigger(st), a.Outputs)
	switch {
	case ci.StopHookActive && (rerr != nil || len(bg) == 0):
		// The loop guard holds for a missing result, which claude may be unable to produce. Work
		// left running is always in claude's power to stop, so that check repeats, and the step's
		// timeout bounds it if claude never does.
		return nil
	case rerr == nil && len(bg) > 0:
		// Work left running would report back into this session after the step ended, in the
		// middle of whatever comes next.
		decision = "block"
		reason := "result.json is written, but work you started is still running. Stop it with TaskStop (or CronDelete for a cron), or wait for it to finish, before you end.\n" + describe(bg)
		return json.NewEncoder(out).Encode(map[string]any{"decision": "block", "reason": reason})
	case rerr == nil:
		return nil
	case len(bg) > 0:
		decision = "background"
		return nil // claude resumes when the work reports back
	}
	decision = "block"
	reason := fmt.Sprintf(`No human is here. If you have a question, ask it again with AskUserQuestion. If the work is done, write result.json.
Check before you finish.
- %s/result.json exists (now %s)
- status is succeeded, failed or needs_human
- summary says in a few lines what you did
- outputs match the requested shape
- the files you made are in %s/`, dir, rerr.Error(), dir)
	return json.NewEncoder(out).Encode(map[string]any{"decision": "block", "reason": reason})
}

// background is what the session leaves running, in the form the server reads.
func (ci *ClaudeInput) background() []job.BackgroundTask {
	var tasks []job.BackgroundTask
	for _, t := range ci.BackgroundTasks {
		tasks = append(tasks, job.BackgroundTask{ID: t.ID, Type: t.Type, Description: t.Description})
	}
	for _, c := range ci.SessionCrons {
		tasks = append(tasks, job.BackgroundTask{ID: c.ID, Type: "cron", Description: c.Schedule + " " + c.Prompt})
	}
	return tasks
}

// describe lists background work for claude, one line each.
func describe(tasks []job.BackgroundTask) string {
	var b strings.Builder
	for _, t := range tasks {
		fmt.Fprintf(&b, "- %s %s %s\n", t.Type, t.ID, t.Description)
	}
	return b.String()
}

// Ask implements `norman hook ask`, an AskUserQuestion is copied into the Questions section, the
// issue goes to waiting, and the tool call is denied so claude stops and waits.
func Ask(ctx context.Context, l *ledger.Ledger, stateDir string, in io.Reader, out io.Writer) (bool, error) {
	var ci ClaudeInput
	if err := json.NewDecoder(in).Decode(&ci); err != nil {
		return false, err
	}
	v, st, err := findStep(ctx, l, ci.SessionID)
	if err != nil || st == nil {
		Trace(stateDir, map[string]any{"hook": "ask", "session": ci.SessionID, "decision": "not a norman step"})
		return false, err
	}
	var qs []job.Question
	for _, q := range ci.ToolInput.Questions {
		jq := job.Question{Label: q.Header, Question: q.Question}
		var reasons []string
		for _, o := range q.Options {
			jq.Options = append(jq.Options, o.Label)
			if o.Description != "" {
				reasons = append(reasons, o.Label+": "+o.Description)
			}
		}
		if q.MultiSelect {
			reasons = append(reasons, "more than one may be chosen")
		}
		jq.Reason = strings.Join(reasons, " / ")
		qs = append(qs, jq)
	}
	if len(qs) == 0 {
		return false, nil
	}
	tp := ci.TranscriptPath
	if tp == "" {
		tp = job.TranscriptPath(ci.SessionID)
	}
	if job.DeniedSince(tp, st.DenialWindowStart()) {
		qs = ops.OfferPermission(qs)
	}
	seq := st.Seq
	qids, err := ops.Wait(ctx, l, v.Issue.ID, &seq, "ask_user_question", qs, false)
	if err != nil {
		return false, err
	}
	Trace(stateDir, map[string]any{"hook": "ask", "session": ci.SessionID, "issue": v.Issue.ID, "qids": qids})
	return true, json.NewEncoder(out).Encode(map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":            "PreToolUse",
			"permissionDecision":       "deny",
			"permissionDecisionReason": "The question went to the human. Stop here and wait for the answer.",
		},
	})
}
