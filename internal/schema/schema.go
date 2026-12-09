// Package schema holds the issue and event JSON Schemas embedded in the norman binary.
package schema

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

//go:embed files
var files embed.FS

const base = "norman:///"

var (
	once     sync.Once
	initErr  error
	issueSch *jsonschema.Schema
	envSch   *jsonschema.Schema
	eventSch map[string]*jsonschema.Schema // key: "<type>@<version>"
)

func load() {
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	err := fs.WalkDir(files, "files", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := files.ReadFile(p)
		if err != nil {
			return err
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		return c.AddResource(base+strings.TrimPrefix(p, "files/"), doc)
	})
	if err != nil {
		initErr = err
		return
	}
	if issueSch, initErr = c.Compile(base + "issue.json"); initErr != nil {
		return
	}
	if envSch, initErr = c.Compile(base + "envelope.json"); initErr != nil {
		return
	}
	eventSch = map[string]*jsonschema.Schema{}
	entries, _ := fs.ReadDir(files, "files/events")
	for _, e := range entries {
		name := strings.TrimSuffix(e.Name(), ".json") // issue.created.v1
		i := strings.LastIndex(name, ".v")
		typ, ver := name[:i], name[i+2:]
		s, err := c.Compile(base + path.Join("events", e.Name()))
		if err != nil {
			initErr = err
			return
		}
		eventSch[typ+"@"+ver] = s
	}
}

func toAny(v any) (any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return jsonschema.UnmarshalJSON(bytes.NewReader(b))
}

// ValidateIssue validates issue frontmatter (any value that marshals to the frontmatter object).
func ValidateIssue(v any) error {
	once.Do(load)
	if initErr != nil {
		return initErr
	}
	doc, err := toAny(v)
	if err != nil {
		return err
	}
	if err := issueSch.Validate(doc); err != nil {
		return fmt.Errorf("issue frontmatter: %w", err)
	}
	return nil
}

// ValidateEvent validates the envelope and then the data against the schema chosen by the pair
// of type and version, so old event versions stay readable.
func ValidateEvent(raw []byte) error {
	once.Do(load)
	if initErr != nil {
		return initErr
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("event: %w", err)
	}
	if err := envSch.Validate(doc); err != nil {
		return fmt.Errorf("event: %w", err)
	}
	m, ok := doc.(map[string]any)
	if !ok {
		return errors.New("event: not a JSON object")
	}
	typ, _ := m["type"].(string)
	ver := fmt.Sprint(m["version"])
	if n, ok := m["version"].(json.Number); ok {
		ver = n.String()
	}
	s, ok := eventSch[typ+"@"+ver]
	if !ok {
		return fmt.Errorf("event: unknown type %q version %s", typ, ver)
	}
	if err := s.Validate(m["data"]); err != nil {
		return fmt.Errorf("event %s: %w", typ, err)
	}
	return nil
}

// EventTypes lists the known event types with their latest version.
func EventTypes() map[string]int {
	once.Do(load)
	out := map[string]int{}
	for k := range eventSch {
		typ, ver, _ := strings.Cut(k, "@")
		n, _ := strconv.Atoi(ver)
		if n > out[typ] {
			out[typ] = n
		}
	}
	return out
}

func SortedEventTypes() []string {
	var ts []string
	for t := range EventTypes() {
		ts = append(ts, t)
	}
	sort.Strings(ts)
	return ts
}
