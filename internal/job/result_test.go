package job

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const denial = "Permission to use Bash has been denied because Claude Code is running in don't ask mode."

func TestDeniedSince(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	line := func(ts time.Time, content string) string {
		return `{"type":"user","timestamp":"` + ts.Format(time.RFC3339Nano) + `","message":{"role":"user","content":` + content + `}}`
	}
	toolResult := `[{"type":"tool_result","content":"` + denial + `","is_error":true}]`
	tests := []struct {
		name  string
		lines []string
		want  bool
	}{
		{"denied after since", []string{line(at.Add(time.Second), toolResult)}, true},
		{"denied before since", []string{line(at.Add(-time.Second), toolResult)}, false},
		{"tool_result as text parts", []string{line(at.Add(time.Second), `[{"type":"tool_result","content":[{"type":"text","text":"`+denial+`"}]}]`)}, true},
		{"quoted by claude", []string{`{"type":"assistant","timestamp":"` + at.Add(time.Second).Format(time.RFC3339Nano) + `","message":{"content":[{"type":"text","text":"` + denial + `"}]}}`}, false},
		{"quoted in a prompt", []string{line(at.Add(time.Second), `"`+denial+`"`)}, false},
		{"auto mode classifier", []string{line(at.Add(time.Second), `[{"type":"tool_result","content":"Permission for this action was denied by the Claude Code auto mode classifier. Reason: x","is_error":true}]`)}, true},
		{"denied instead of prompting", []string{line(at.Add(time.Second), `[{"type":"tool_result","content":"Permission for this tool use was denied. It requires approval, and this session has no approval surface","is_error":true}]`)}, true},
		{"other tool error", []string{line(at.Add(time.Second), `[{"type":"tool_result","content":"command not found","is_error":true}]`)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "s.jsonl")
			if err := os.WriteFile(p, []byte(strings.Join(tt.lines, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := DeniedSince(p, at); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
	if DeniedSince(filepath.Join(t.TempDir(), "missing.jsonl"), at) {
		t.Fatal("a missing transcript must report no denial")
	}
}
