package job

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// AgentResult is the result.json claude writes for an agent step.
type AgentResult struct {
	Status    string          `json:"status"`
	Summary   string          `json:"summary"`
	Outputs   json.RawMessage `json:"outputs,omitempty"`
	Evidence  []string        `json:"evidence,omitempty"`
	Questions []struct {
		Question string `json:"question"`
		Options  []struct {
			Label       string `json:"label"`
			Recommended bool   `json:"recommended,omitempty"`
		} `json:"options,omitempty"`
		Reason string `json:"reason,omitempty"`
	} `json:"questions,omitempty"`
}

// ResultSchema returns the JSON Schema of result.json with the workflow's outputs schema.
func ResultSchema(outputs json.RawMessage) json.RawMessage {
	out := json.RawMessage(`{"type":"object"}`)
	if len(outputs) > 0 && string(outputs) != "null" {
		out = outputs
	}
	s := fmt.Sprintf(`{
  "type": "object",
  "required": ["status", "summary"],
  "properties": {
    "status": {"enum": ["succeeded", "failed", "needs_human"]},
    "summary": {"type": "string"},
    "outputs": %s,
    "evidence": {"type": "array", "items": {"type": "string"}},
    "questions": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["question"],
        "properties": {
          "question": {"type": "string"},
          "options": {"type": "array", "items": {"type": "object", "required": ["label"], "properties": {"label": {"type": "string"}, "recommended": {"type": "boolean"}}}},
          "reason": {"type": "string"}
        }
      }
    }
  }
}`, out)
	return json.RawMessage(s)
}

func compile(schema json.RawMessage) (*jsonschema.Schema, error) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schema))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("result.json", doc); err != nil {
		return nil, err
	}
	return c.Compile("result.json")
}

var ErrNoResult = errors.New("result.json not found")

// ReadResult reads dir/result.json. It counts only when written at or after notBefore (the
// commit that sent the last prompt) and when it matches the schema, outputs included.
func ReadResult(dir string, notBefore time.Time, outputs json.RawMessage) (*AgentResult, error) {
	p := filepath.Join(dir, "result.json")
	st, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoResult
	}
	if err != nil {
		return nil, err
	}
	if st.ModTime().Before(notBefore) {
		return nil, fmt.Errorf("result.json is older than the last prompt (%s < %s)", st.ModTime().Format(time.RFC3339), notBefore.Format(time.RFC3339))
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	sch, err := compile(ResultSchema(outputs))
	if err != nil {
		return nil, fmt.Errorf("outputs schema: %w", err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("result.json is not JSON: %w", err)
	}
	if err := sch.Validate(doc); err != nil {
		return nil, fmt.Errorf("result.json does not match the schema: %w", err)
	}
	var r AgentResult
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	if r.Status == "needs_human" && len(r.Questions) == 0 {
		return nil, errors.New("result.json has status needs_human but no questions")
	}
	return &r, nil
}

// ArchiveResult renames result.json to result.<n>.json so a resumed session does not see it as
// the answer to the next prompt.
func ArchiveResult(dir string) error {
	p := filepath.Join(dir, "result.json")
	if _, err := os.Stat(p); err != nil {
		return nil
	}
	for n := 1; ; n++ {
		q := filepath.Join(dir, fmt.Sprintf("result.%d.json", n))
		if _, err := os.Stat(q); errors.Is(err, os.ErrNotExist) {
			return os.Rename(p, q)
		}
	}
}

// QuestionsFrom converts the questions of a needs_human result.
func (r *AgentResult) QuestionsFrom() []Question {
	var qs []Question
	for _, q := range r.Questions {
		out := Question{Question: q.Question, Reason: q.Reason}
		for i, o := range q.Options {
			out.Options = append(out.Options, o.Label)
			if o.Recommended {
				i := i
				out.Recommended = &i
			}
		}
		qs = append(qs, out)
	}
	return qs
}

// TranscriptPath finds claude's transcript for a session id under the Claude config dir.
func TranscriptPath(sessionID string) string {
	base := os.Getenv("CLAUDE_CONFIG_DIR")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".claude")
	}
	m, _ := filepath.Glob(filepath.Join(base, "projects", "*", sessionID+".jsonl"))
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

// TranscriptContains reports whether the transcript mentions s (the attempt id of a prompt).
func TranscriptContains(sessionID, s string) bool {
	p := TranscriptPath(sessionID)
	if p == "" {
		return false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	return bytes.Contains(b, []byte(s))
}

// DeniedSince reports whether the transcript at path records a tool call refused by the
// permission settings at or after since. Only tool_result blocks are matched, so claude quoting
// the sentence does not count. The wording is Claude Code's, not a contract; an unreadable
// transcript or a changed wording reports false, and the human can still type the answer.
func DeniedSince(path string, since time.Time) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.Contains(line, []byte(" denied")) {
			continue
		}
		var rec struct {
			Type      string    `json:"type"`
			Timestamp time.Time `json:"timestamp"`
			Message   struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &rec) != nil || rec.Type != "user" || rec.Timestamp.Before(since) {
			continue
		}
		var blocks []struct {
			Type    string          `json:"type"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(rec.Message.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			if b.Type == "tool_result" && deniedText(b.Content) {
				return true
			}
		}
	}
	return false
}

func deniedText(raw json.RawMessage) bool {
	var texts []string
	var one string
	if json.Unmarshal(raw, &one) == nil {
		texts = append(texts, one)
	} else {
		var parts []struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(raw, &parts)
		for _, p := range parts {
			texts = append(texts, p.Text)
		}
	}
	for _, t := range texts {
		switch {
		case strings.HasPrefix(t, "Permission to use ") && strings.Contains(t, " has been denied"),
			strings.HasPrefix(t, autoClassifierDenial),
			strings.HasPrefix(t, noPromptDenial):
			return true
		}
	}
	return false
}

// The wordings of Claude Code 2.1.334 for a call refused by the auto mode classifier and for one
// refused under permissions.denyInsteadOfPrompting.
const (
	autoClassifierDenial = "Permission for this action was denied by the Claude Code auto mode classifier."
	noPromptDenial       = "Permission for this tool use was denied."
)

// LastAssistantText returns the last text the assistant wrote in the transcript.
func LastAssistantText(sessionID string) string {
	p := TranscriptPath(sessionID)
	if p == "" {
		return ""
	}
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	last := ""
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var rec struct {
			Type    string `json:"type"`
			Message struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) != nil || rec.Type != "assistant" {
			continue
		}
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(rec.Message.Content, &blocks) != nil {
			var s string
			if json.Unmarshal(rec.Message.Content, &s) == nil && strings.TrimSpace(s) != "" {
				last = s
			}
			continue
		}
		var texts []string
		for _, b := range blocks {
			if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
				texts = append(texts, b.Text)
			}
		}
		if len(texts) > 0 {
			last = strings.Join(texts, "\n")
		}
	}
	return last
}
