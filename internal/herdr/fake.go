package herdr

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
)

// Fake is an in-memory Herdr for tests. OnPrompt and OnRun let a test play the part of claude
// or the shell, they run synchronously inside Prompt and RunInPane.
type Fake struct {
	mu         sync.Mutex
	n          int
	Workspaces map[string]string // id -> label
	Tabs       map[string]Tab
	Panes      map[string]*FakePane
	Calls      []string
	Notices    []string
	NotifyOff  bool // Notify reports the notice as not shown

	// StartErr makes StartAgent fail (claude does not come up).
	StartErr error
	// LookupErr makes GetAgent and ListPanes fail, as when the Herdr socket does not answer.
	LookupErr error
	// AgentErr makes only GetAgent fail.
	AgentErr error
	// CloseErr makes ClosePane fail and leave the pane.
	CloseErr error
	// LayoutErr makes PaneLayout fail.
	LayoutErr error
	// CloseWorkspaceErr makes CloseWorkspace fail and leave the workspace.
	CloseWorkspaceErr error
	// StartBusy makes the next StartBusy calls of StartAgent fail as a pane whose shell is not
	// ready yet.
	StartBusy int
	// Undetected makes StartAgent leave the agent undetected (empty Kind), as Herdr reports a pane
	// right after agent.start.
	Undetected bool
	// NameTaken makes the next NameTaken calls of StartAgent fail as the name of an agent that just
	// exited, still registered.
	NameTaken int
	// PromptNotReady makes the next PromptNotReady calls of Prompt fail as claude still starting.
	PromptNotReady int
	OnStart        func(p *FakePane, args []string)
	OnPrompt       func(p *FakePane, text string)
	OnRun          func(p *FakePane, text string)
	OnKeys         func(p *FakePane, keys []string)

	subs []func(Event)
}

// FakeTabWidth and FakeTabHeight are the size of every fake tab, that of a real job tab seen with too narrow panes.
const (
	FakeTabWidth  = 161
	FakeTabHeight = 52
)

type FakePane struct {
	ID, TabID, WorkspaceID, Cwd, Name string
	Env                               map[string]string
	Kind                              string
	Status                            Status
	Args                              []string
	Prompts                           []string
	Screen                            string
	// Typed is text sent with SendText and not yet submitted, as it sits in claude's input.
	Typed string
	// NotInteractive makes GetAgent report the agent as not taking input yet.
	NotInteractive bool
	// Rect is where the pane sits in its tab; splits halve it as Herdr does, closes give nothing back.
	Rect PaneRect
}

func NewFake() *Fake {
	return &Fake{Workspaces: map[string]string{}, Tabs: map[string]Tab{}, Panes: map[string]*FakePane{}}
}

func (f *Fake) Ping(context.Context) (int, string, error) { return Protocol, "fake", nil }

func (f *Fake) CreateWorkspace(_ context.Context, label, cwd string, env map[string]string) (string, string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ws, tab, pane := f.id("w"), f.id("t"), f.id("p")
	f.Workspaces[ws] = label
	f.Tabs[tab] = Tab{TabID: tab, WorkspaceID: ws}
	f.Panes[pane] = &FakePane{ID: pane, TabID: tab, WorkspaceID: ws, Cwd: cwd, Env: env, Status: StatusUnknown, Rect: fullTab()}
	f.record("workspace.create " + label)
	return ws, tab, pane, nil
}

func (f *Fake) CreateTab(_ context.Context, ws, label, cwd string, env map[string]string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.Workspaces[ws]; !ok {
		return "", "", &APIError{Method: "tab.create", Code: "workspace_not_found", Message: ws}
	}
	tab, pane := f.id("t"), f.id("p")
	f.Tabs[tab] = Tab{TabID: tab, WorkspaceID: ws, Label: label}
	f.Panes[pane] = &FakePane{ID: pane, TabID: tab, WorkspaceID: ws, Cwd: cwd, Env: env, Status: StatusUnknown, Rect: fullTab()}
	f.record("tab.create " + label)
	return tab, pane, nil
}

func (f *Fake) SplitPane(_ context.Context, target string, dir SplitDirection, cwd string, env map[string]string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.Panes[target]
	if !ok {
		return "", &APIError{Method: "pane.split", Code: "pane_not_found", Message: target}
	}
	p := f.id("p")
	r := t.Rect
	switch dir {
	case SplitRight:
		t.Rect.Width = r.Width - r.Width/2
		r.X += t.Rect.Width
		r.Width /= 2
	case SplitDown:
		t.Rect.Height = r.Height - r.Height/2
		r.Y += t.Rect.Height
		r.Height /= 2
	default:
		return "", &APIError{Method: "pane.split", Code: "invalid_params", Message: string(dir)}
	}
	r.PaneID = p
	f.Panes[p] = &FakePane{ID: p, TabID: t.TabID, WorkspaceID: t.WorkspaceID, Cwd: cwd, Env: env, Status: StatusUnknown, Rect: r}
	f.record(fmt.Sprintf("pane.split %s %s", target, dir))
	return p, nil
}

func (f *Fake) PaneLayout(_ context.Context, paneID string) ([]PaneRect, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.LayoutErr != nil {
		return nil, f.LayoutErr
	}
	t, ok := f.Panes[paneID]
	if !ok {
		return nil, &APIError{Method: "pane.layout", Code: "pane_not_found", Message: paneID}
	}
	var out []PaneRect
	for _, p := range f.Panes {
		if p.TabID == t.TabID {
			r := p.Rect
			r.PaneID = p.ID
			out = append(out, r)
		}
	}
	return out, nil
}

func fullTab() PaneRect { return PaneRect{Width: FakeTabWidth, Height: FakeTabHeight} }

func (f *Fake) GetTab(_ context.Context, id string) (Tab, bool, error) { //nostyle:getters
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.Tabs[id]
	return t, ok, nil
}

func (f *Fake) ListPanes(_ context.Context, ws string) ([]Pane, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.LookupErr != nil {
		return nil, f.LookupErr
	}
	var out []Pane
	for _, p := range f.Panes {
		if ws == "" || p.WorkspaceID == ws {
			out = append(out, Pane{PaneID: p.ID, TabID: p.TabID, WorkspaceID: p.WorkspaceID, Agent: p.Kind, Status: p.Status})
		}
	}
	return out, nil
}

func (f *Fake) ClosePane(_ context.Context, id string) error {
	f.mu.Lock()
	if f.CloseErr != nil {
		f.mu.Unlock()
		return f.CloseErr
	}
	p, ok := f.Panes[id]
	delete(f.Panes, id)
	if ok {
		tabEmpty := true
		for _, o := range f.Panes {
			if o.TabID == p.TabID {
				tabEmpty = false
			}
		}
		if tabEmpty {
			delete(f.Tabs, p.TabID)
		}
	}
	f.record("pane.close " + id)
	f.mu.Unlock()
	if ok {
		f.emit(Event{Kind: "pane_closed", PaneID: id})
	}
	return nil
}

func (f *Fake) CloseTab(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.Tabs, id)
	for pid, p := range f.Panes {
		if p.TabID == id {
			delete(f.Panes, pid)
		}
	}
	f.record("tab.close " + id)
	return nil
}

func (f *Fake) CloseWorkspace(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.CloseWorkspaceErr != nil {
		return f.CloseWorkspaceErr
	}
	delete(f.Workspaces, id)
	for tid, t := range f.Tabs {
		if t.WorkspaceID == id {
			delete(f.Tabs, tid)
		}
	}
	for pid, p := range f.Panes {
		if p.WorkspaceID == id {
			delete(f.Panes, pid)
		}
	}
	f.record("workspace.close " + id)
	return nil
}

func (f *Fake) RenamePane(_ context.Context, id, label string) error { return nil }

func (f *Fake) StartAgent(_ context.Context, paneID, name string, args []string) error {
	f.mu.Lock()
	p, ok := f.Panes[paneID]
	if !ok {
		f.mu.Unlock()
		return &APIError{Method: "agent.start", Code: "pane_not_found", Message: paneID}
	}
	f.record("agent.start " + name)
	if f.StartErr != nil {
		f.mu.Unlock()
		return f.StartErr
	}
	if f.NameTaken > 0 {
		f.NameTaken--
		f.mu.Unlock()
		return &APIError{Method: "agent.start", Code: "agent_name_taken", Message: name + " is already used"}
	}
	for _, o := range f.Panes {
		if o.ID != paneID && o.Kind != "" && o.Name == name {
			f.mu.Unlock()
			return &APIError{Method: "agent.start", Code: "agent_name_taken", Message: name + " is already used"}
		}
	}
	if f.StartBusy > 0 {
		f.StartBusy--
		f.mu.Unlock()
		return &APIError{Method: "agent.start", Code: "agent_pane_busy", Message: paneID + " is not an available shell"}
	}
	p.Name, p.Kind, p.Status, p.Args = name, "claude", StatusIdle, args
	if f.Undetected {
		p.Kind = ""
	}
	cb := f.OnStart
	f.mu.Unlock()
	if cb != nil {
		cb(p, args)
	}
	return nil
}

func (f *Fake) Prompt(_ context.Context, target, text string) error {
	f.mu.Lock()
	p := f.pane(target)
	if p == nil || p.Kind == "" {
		f.mu.Unlock()
		return &APIError{Method: "agent.prompt", Code: "agent_not_found", Message: target}
	}
	if f.PromptNotReady > 0 {
		f.PromptNotReady--
		f.mu.Unlock()
		return &APIError{Method: "agent.prompt", Code: "agent_not_ready", Message: target}
	}
	text = p.Typed + text
	p.Typed = ""
	p.Prompts = append(p.Prompts, text)
	p.Status = StatusWorking
	f.record("agent.prompt " + target)
	cb := f.OnPrompt
	f.mu.Unlock()
	if cb != nil {
		cb(p, text)
	}
	return nil
}

func (f *Fake) GetAgent(_ context.Context, target string) (Agent, bool, error) { //nostyle:getters
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.LookupErr != nil {
		return Agent{}, false, f.LookupErr
	}
	if f.AgentErr != nil {
		return Agent{}, false, f.AgentErr
	}
	p := f.pane(target)
	if p == nil {
		return Agent{}, false, nil
	}
	return Agent{PaneID: p.ID, TabID: p.TabID, WorkspaceID: p.WorkspaceID, Name: p.Name, Kind: p.Kind, Status: p.Status, InteractiveReady: p.Kind != "" && !p.NotInteractive}, true, nil
}

func (f *Fake) ListAgents(context.Context) ([]Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Agent
	for _, p := range f.Panes {
		if p.Kind != "" {
			out = append(out, Agent{PaneID: p.ID, TabID: p.TabID, WorkspaceID: p.WorkspaceID, Name: p.Name, Kind: p.Kind, Status: p.Status})
		}
	}
	return out, nil
}

func (f *Fake) ReadAgent(_ context.Context, target string, _ int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.pane(target); p != nil {
		return p.Screen, nil
	}
	return "", nil
}

func (f *Fake) SendKeys(_ context.Context, target string, keys []string) error {
	f.mu.Lock()
	p := f.pane(target)
	f.record(fmt.Sprintf("agent.send_keys %s %v", target, keys))
	if p != nil && slices.Equal(keys, []string{"ctrl+u"}) {
		p.Typed = ""
	}
	cb := f.OnKeys
	f.mu.Unlock()
	if cb != nil && p != nil {
		cb(p, keys)
	}
	return nil
}

func (f *Fake) SendText(_ context.Context, paneID, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.Panes[paneID]
	if !ok {
		return &APIError{Method: "pane.send_text", Code: "pane_not_found", Message: paneID}
	}
	p.Typed += text
	f.record(fmt.Sprintf("pane.send_text %s %q", paneID, text))
	return nil
}

func (f *Fake) RunInPane(_ context.Context, paneID, text string) error {
	f.mu.Lock()
	p, ok := f.Panes[paneID]
	f.record("pane.run " + paneID)
	cb := f.OnRun
	f.mu.Unlock()
	if !ok {
		return &APIError{Method: "pane.send_input", Code: "pane_not_found", Message: paneID}
	}
	if cb != nil {
		cb(p, text)
	}
	return nil
}

func (f *Fake) PaneSendKeys(_ context.Context, paneID string, keys []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record(fmt.Sprintf("pane.send_keys %s %v", paneID, keys))
	return nil
}

func (f *Fake) WaitOutput(ctx context.Context, _ string, _ string, _ time.Duration) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

func (f *Fake) ReportMetadata(context.Context, string, string, map[string]string) error { return nil }

func (f *Fake) Notify(_ context.Context, title, body, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Notices = append(f.Notices, title+": "+body)
	if f.NotifyOff {
		return &NotShownError{Reason: "disabled"}
	}
	return nil
}

func (f *Fake) Subscribe(ctx context.Context, _ []Subscription, fn func(Event)) error {
	f.mu.Lock()
	f.subs = append(f.subs, fn)
	f.mu.Unlock()
	<-ctx.Done()
	return ctx.Err()
}

// SetStatus changes a pane's agent status (as claude finishing a turn would).
func (f *Fake) SetStatus(paneID string, s Status) {
	f.mu.Lock()
	if p, ok := f.Panes[paneID]; ok {
		p.Status = s
	}
	f.mu.Unlock()
	f.emit(Event{Kind: "pane.agent_status_changed", PaneID: paneID, Status: s})
}

// ExitAgent simulates claude exiting while the shell stays.
func (f *Fake) ExitAgent(paneID string) {
	f.mu.Lock()
	if p, ok := f.Panes[paneID]; ok {
		p.Kind, p.Name, p.Status = "", "", StatusUnknown
	}
	f.mu.Unlock()
	f.emit(Event{Kind: "pane_agent_detected", PaneID: paneID, Released: true})
}

func (f *Fake) Snapshot() (calls []string, notices []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.Calls...), append([]string{}, f.Notices...)
}

func (f *Fake) id(prefix string) string {
	f.n++
	return fmt.Sprintf("%s%d", prefix, f.n)
}

func (f *Fake) record(s string) { f.Calls = append(f.Calls, s) }

func (f *Fake) pane(target string) *FakePane {
	if p, ok := f.Panes[target]; ok {
		return p
	}
	for _, p := range f.Panes {
		if p.Name == target && p.Kind != "" {
			return p
		}
	}
	return nil
}

func (f *Fake) emit(e Event) {
	f.mu.Lock()
	subs := append([]func(Event){}, f.subs...)
	f.mu.Unlock()
	for _, s := range subs {
		s(e)
	}
}

var _ Herdr = (*Fake)(nil)
