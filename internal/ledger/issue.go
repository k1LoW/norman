package ledger

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/goccy/go-yaml"
)

const (
	StateProposed = "proposed"
	StateQueued   = "queued"
	StateRunning  = "running"
	StateWaiting  = "waiting"
	StateExternal = "external"
	StateDone     = "done"
	StateFailed   = "failed"
	StateCanceled = "canceled"
)

// Active reports whether an issue in this state has not finished.
func Active(state string) bool {
	switch state {
	case StateDone, StateFailed, StateCanceled:
		return false
	}
	return true
}

type Worktree struct {
	Repo   string `yaml:"repo" json:"repo"`
	Branch string `yaml:"branch" json:"branch"`
	Path   string `yaml:"path" json:"path"`
}

type Issue struct {
	ID          string         `yaml:"id" json:"id"`
	Workflow    string         `yaml:"workflow" json:"workflow"`
	WorkflowRev string         `yaml:"workflow_rev" json:"workflow_rev,omitempty"`
	Subject     string         `yaml:"subject" json:"subject,omitempty"`
	SubjectRaw  string         `yaml:"subject_raw" json:"subject_raw,omitempty"`
	Params      map[string]any `yaml:"params" json:"params"`
	State       string         `yaml:"state" json:"state"`
	Parent      string         `yaml:"parent" json:"parent,omitempty"`
	CreatedBy   string         `yaml:"created_by" json:"created_by,omitempty"`
	// Node is which nodes may run the issue when the ledger is shared, as "<name>", "!<name>" or
	// "any". Empty means any node.
	Node      string     `yaml:"node" json:"node,omitempty"`
	Sessions  []string   `yaml:"sessions" json:"sessions"`
	Tab       string     `yaml:"tab" json:"tab,omitempty"`
	Panes     []string   `yaml:"panes" json:"panes"`
	Worktrees []Worktree `yaml:"worktrees" json:"worktrees"`

	Body string `yaml:"-" json:"body,omitempty"`
	// Path is where the file lives in the ledger tree (issues/<id>.md or the done archive).
	Path string `yaml:"-" json:"path,omitempty"`
}

func orEmpty(s []string) []any {
	out := []any{}
	for _, v := range s {
		out = append(out, v)
	}
	return out
}

var keyOrder = []string{"id", "workflow", "workflow_rev", "subject", "subject_raw", "params", "state", "parent", "created_by", "node", "sessions", "tab", "panes", "worktrees"}

func (is *Issue) Marshal() ([]byte, error) {
	m := is.frontmatterMap()
	fm := make(yaml.MapSlice, 0, len(keyOrder))
	for _, k := range keyOrder {
		v := m[k]
		// The schema of a norman built before subject_raw or node rejects the key even as null,
		// and such a server may still be reading the ledger.
		if (k == "subject_raw" && is.SubjectRaw == "") || (k == "node" && is.Node == "") {
			continue
		}
		switch k {
		case "subject", "subject_raw":
			// A subject is free text, and go-yaml writes some text plain that it cannot read
			// back, such as "? x".
			if s, ok := v.(string); ok {
				v = doubleQuoted(s)
			}
		case "node":
			// "!a" would be read back as a YAML tag.
			if s, ok := v.(string); ok {
				v = doubleQuoted(s)
			}
		case "worktrees":
			// MapSlice keeps repo, branch, path in order; it is only for YAML output because it
			// does not marshal to a JSON object for schema validation.
			wts := []yaml.MapSlice{}
			for _, w := range is.Worktrees {
				wts = append(wts, yaml.MapSlice{{Key: "repo", Value: w.Repo}, {Key: "branch", Value: w.Branch}, {Key: "path", Value: w.Path}})
			}
			v = wts
		}
		fm = append(fm, yaml.MapItem{Key: k, Value: v})
	}
	out, err := yaml.MarshalWithOptions(fm, yaml.Indent(2), yaml.IndentSequence(true))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString("---\n")
	buf.Write(out)
	buf.WriteString("---\n")
	buf.WriteString(is.Body)
	if is.Body != "" && !strings.HasSuffix(is.Body, "\n") {
		buf.WriteString("\n")
	}
	return buf.Bytes(), nil
}

type doubleQuoted string

func (q doubleQuoted) MarshalYAML() ([]byte, error) { return []byte(strconv.Quote(string(q))), nil } //nostyle:recvtype

func (is *Issue) Validate() error {
	return ValidateFrontmatter(is.frontmatterMap())
}

// frontmatterMap renders the frontmatter with nulls where the design shows null, for both the
// file and schema validation.
func (is *Issue) frontmatterMap() map[string]any {
	nullable := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	params := is.Params
	if params == nil {
		params = map[string]any{}
	}
	wts := []any{}
	for _, w := range is.Worktrees {
		wts = append(wts, map[string]any{"repo": w.Repo, "branch": w.Branch, "path": w.Path})
	}
	return map[string]any{
		"id":           is.ID,
		"workflow":     is.Workflow,
		"workflow_rev": nullable(is.WorkflowRev),
		"subject":      nullable(is.Subject),
		"subject_raw":  nullable(is.SubjectRaw),
		"params":       params,
		"state":        is.State,
		"parent":       nullable(is.Parent),
		"created_by":   nullable(is.CreatedBy),
		"node":         nullable(is.Node),
		"sessions":     orEmpty(is.Sessions),
		"tab":          nullable(is.Tab),
		"panes":        orEmpty(is.Panes),
		"worktrees":    wts,
	}
}

var ErrNoFrontmatter = errors.New("issue file has no YAML frontmatter")

// SplitFrontmatter separates the YAML frontmatter from the body.
func SplitFrontmatter(b []byte) (fm []byte, body string, err error) {
	s := string(b)
	if !strings.HasPrefix(s, "---\n") {
		return nil, "", ErrNoFrontmatter
	}
	rest := s[4:]
	end := strings.Index(rest, "\n---\n")
	if end < 0 {
		if strings.HasSuffix(rest, "\n---") {
			return []byte(rest[:len(rest)-4]), "", nil
		}
		return nil, "", ErrNoFrontmatter
	}
	return []byte(rest[:end+1]), rest[end+5:], nil
}

// ParseIssue parses and validates an issue file.
func ParseIssue(b []byte) (*Issue, error) {
	fm, body, err := SplitFrontmatter(b)
	if err != nil {
		return nil, err
	}
	var raw map[string]any
	if err := yaml.Unmarshal(fm, &raw); err != nil {
		return nil, fmt.Errorf("frontmatter: %w", err)
	}
	if err := ValidateFrontmatter(raw); err != nil {
		return nil, err
	}
	var is Issue
	if err := yaml.Unmarshal(fm, &is); err != nil {
		return nil, fmt.Errorf("frontmatter: %w", err)
	}
	// Subject claims and the dedupe of unfinished issues compare subjects as stored, so a
	// hand-pushed spelling such as a URL would escape both.
	n, err := NormalizeSubject(is.Subject)
	if err != nil {
		return nil, err
	}
	if n != is.Subject {
		return nil, fmt.Errorf("subject %q is not normalized; write %q", is.Subject, n)
	}
	// Workflows hand subject_raw to agents, so it must name the target the claim covers.
	if is.SubjectRaw != "" {
		n, err := NormalizeSubject(is.SubjectRaw)
		if err != nil {
			return nil, fmt.Errorf("subject_raw: %w", err)
		}
		if n != is.Subject {
			return nil, fmt.Errorf("subject_raw %q normalizes to %q, not to the subject %q", is.SubjectRaw, n, is.Subject)
		}
	}
	is.Body = body
	return &is, nil
}

// ShortID is the last 8 hex digits of the UUID (its random part).
func ShortID(id string) string {
	h := strings.ReplaceAll(id, "-", "")
	if len(h) < 8 {
		return h
	}
	return h[len(h)-8:]
}

func IssuePath(id string) string { return "issues/" + id + ".md" }

func DonePath(id string, t time.Time) string {
	return fmt.Sprintf("issues/done/%04d/%02d/%s.md", t.Year(), int(t.Month()), id)
}

// commentAnchor matches the URL fragments of a review, a review comment, an issue or PR comment and
// a Discussion comment, so that each comment is a subject of its own.
const commentAnchor = `(?:pullrequestreview-|discussion_r|issuecomment-|discussioncomment-)[0-9]+`

// ownerPart starts with a letter or digit as GitHub owners do, which leaves names such as _hash
// free for refs of other subjects.
const ownerPart = `([A-Za-z0-9][A-Za-z0-9_.-]*)`

var (
	subjectRe       = regexp.MustCompile(`^` + ownerPart + `/([A-Za-z0-9_.-]+)#([0-9]+)(?:/` + commentAnchor + `)?$`)
	subjectURLRe    = regexp.MustCompile(`^https?://[^/]+/` + ownerPart + `/([A-Za-z0-9_.-]+)/(?:pull|issues|discussions)/([0-9]+)(?:/[^?#]*)?(?:\?[^#]*)?(?:#(.*))?$`)
	commentAnchorRe = regexp.MustCompile(`^` + commentAnchor + `$`)
)

// isRepoOwner rejects "orgs", which GitHub reserves for organization pages such as
// /orgs/<org>/discussions/N, where the second part is an organization and not a repository.
func isRepoOwner(owner string) bool { return !strings.EqualFold(owner, "orgs") }

// NormalizeSubject turns a PR, issue or Discussion URL into owner/repo#N, keeping a comment anchor
// as owner/repo#N/<anchor>. Any other subject is kept as given.
func NormalizeSubject(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	// The subject ends up in commit subject lines and Herdr tab labels, which a line break or
	// another control character would break.
	if !utf8.ValidString(s) || strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("subject %q contains a control character or is not UTF-8", s)
	}
	if _, _, _, ok := SubjectParts(s); ok {
		return s, nil
	}
	if m := subjectURLRe.FindStringSubmatch(s); m != nil && isRepoOwner(m[1]) {
		n := fmt.Sprintf("%s/%s#%s", m[1], m[2], m[3])
		if commentAnchorRe.MatchString(m[4]) {
			n += "/" + m[4]
		}
		return n, nil
	}
	return s, nil
}

// SubjectParts splits a GitHub subject, owner/repo#N with an optional comment anchor.
func SubjectParts(s string) (owner, repo, num string, ok bool) {
	m := subjectRe.FindStringSubmatch(s)
	if m == nil || !isRepoOwner(m[1]) {
		return "", "", "", false
	}
	return m[1], m[2], m[3], true
}

// Timestamp formats t as ISO 8601 with the local offset, as written into issue bodies.
func Timestamp(t time.Time) string { return t.Local().Format("2006-01-02T15:04:05-07:00") }

const (
	SectionDecisions = "## Decisions"
	SectionQuestions = "## Questions"
	SectionAnswers   = "## Answers"
)

var sectionOrder = []string{SectionDecisions, SectionQuestions, SectionAnswers}

func sectionStart(body, section string) int {
	if strings.HasPrefix(body, section+"\n") {
		return 0
	}
	if i := strings.Index(body, "\n"+section+"\n"); i >= 0 {
		return i + 1
	}
	return -1
}

// AppendToSection appends lines under one of the sections norman writes, creating the section
// (in the fixed order) when it is missing.
func AppendToSection(body, section string, lines ...string) string {
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	text := strings.Join(lines, "\n") + "\n"
	if st := sectionStart(body, section); st >= 0 {
		contentStart := st + len(section) + 1
		end := len(body)
		for _, s := range sectionOrder {
			if s == section {
				continue
			}
			if p := sectionStart(body[contentStart:], s); p >= 0 && contentStart+p < end {
				end = contentStart + p
			}
		}
		return body[:end] + text + body[end:]
	}
	pos := -1
	after := false
	for _, s := range sectionOrder {
		if s == section {
			after = true
			continue
		}
		if !after {
			continue
		}
		if p := sectionStart(body, s); p >= 0 && (pos < 0 || p < pos) {
			pos = p
		}
	}
	block := section + "\n" + text
	if pos < 0 {
		return body + block
	}
	return body[:pos] + block + body[pos:]
}

// Request returns the body text before the first section norman appends.
func Request(body string) string {
	cut := len(body)
	for _, s := range sectionOrder {
		if strings.HasPrefix(body, s+"\n") {
			cut = 0
		}
		if i := strings.Index(body, "\n"+s+"\n"); i >= 0 && i+1 < cut {
			cut = i + 1
		}
	}
	return strings.TrimRight(body[:cut], "\n")
}
