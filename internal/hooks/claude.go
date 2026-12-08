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
	ToolName       string `json:"tool_name"`
	ToolInput      struct {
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

// findStep finds the running job and in-flight agent step of a claude session.
func findStep(ctx context.Context, l *ledger.Ledger, sessionID string) (*job.View, *job.Step, error) {
	issues, err := l.ListIssues(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, is := range issues {
		if !ledger.Active(is.State) || !slices.Contains(is.Sessions, sessionID) {
			continue
		}
		v, err := job.Load(ctx, l, is.ID)
		if err != nil {
			return nil, nil, err
		}
		if st := v.StepBySession(sessionID); st != nil {
			return v, st, nil
		}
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
	f.Write(append(b, '\n'))
}

// Stop implements `norman hook stop`. It blocks the stop while the step has no valid
// result.json, except right after an AskUserQuestion was taken over (blocking then makes claude
// ask the same question again) and on the second stop (stop_hook_active).
func Stop(ctx context.Context, l *ledger.Ledger, stateDir string, in io.Reader, out io.Writer) error {
	var ci ClaudeInput
	if err := json.NewDecoder(in).Decode(&ci); err != nil {
		return err
	}
	decision := "pass"
	defer func() { Trace(stateDir, map[string]any{"hook": "stop", "session": ci.SessionID, "decision": decision}) }()
	if ci.StopHookActive {
		return nil
	}
	v, st, err := findStep(ctx, l, ci.SessionID)
	if err != nil || v == nil {
		return err
	}
	if v.Issue.State == ledger.StateWaiting && !st.PromptDeliveredSince(v.LastWaitingIdx) {
		return nil
	}
	var a job.AgentArgs
	_ = json.Unmarshal(st.Args, &a)
	dir := job.Paths{State: stateDir}.StepDir(v.Issue.ID, st.Seq)
	_, rerr := job.ReadResult(dir, v.LastPromptTrigger(st), a.Outputs)
	if rerr == nil {
		return nil
	}
	decision = "block"
	reason := fmt.Sprintf(`人間はここにいない。質問があるなら AskUserQuestion で聞き直せ。作業が終わったなら result.json を書け。
終わる前のチェックリスト:
- %s/result.json がある (今の状態: %s)
- status は succeeded、failed、needs_human のどれか
- summary に何をしたかを数行で書いた
- outputs が指定の形に合っている
- 作ったファイルは %s/ に置いた`, dir, rerr.Error(), dir)
	return json.NewEncoder(out).Encode(map[string]any{"decision": "block", "reason": reason})
}

// Ask implements `norman hook ask`, an AskUserQuestion is copied into the 質問 section, the
// issue goes to waiting, and the tool call is denied so claude stops and waits.
func Ask(ctx context.Context, l *ledger.Ledger, stateDir string, in io.Reader, out io.Writer) (bool, error) {
	var ci ClaudeInput
	if err := json.NewDecoder(in).Decode(&ci); err != nil {
		return false, err
	}
	v, st, err := findStep(ctx, l, ci.SessionID)
	if err != nil || v == nil {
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
			reasons = append(reasons, "複数選んでよい")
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
			"permissionDecisionReason": "質問は人間に回した。ここで止まって答えを待て",
		},
	})
}
