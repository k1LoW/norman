package herdr

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"time"
)

// Client talks to a Herdr session over its socket, one JSON request per line, one JSON response
// per line. It never runs the herdr CLI; each operation logs the equivalent CLI line instead.
type Client struct {
	Socket string
	Log    *slog.Logger
	seq    atomic.Uint64
}

func NewClient(socket string, log *slog.Logger) *Client {
	return &Client{Socket: socket, Log: log}
}

type APIError struct {
	Method  string
	Code    string
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("herdr %s: %s: %s", e.Method, e.Code, e.Message)
}

func (c *Client) Ping(ctx context.Context) (int, string, error) {
	var r struct {
		Protocol int    `json:"protocol"`
		Version  string `json:"version"`
	}
	err := c.call(ctx, "ping", nil, &r)
	return r.Protocol, r.Version, err
}

type paneInfo struct {
	PaneID      string `json:"pane_id"`
	TabID       string `json:"tab_id"`
	WorkspaceID string `json:"workspace_id"`
	Agent       string `json:"agent"`
	AgentStatus Status `json:"agent_status"`
	Name        string `json:"name"`
	// LaunchPending is reported by agent.get and agent.list only.
	LaunchPending    bool `json:"launch_pending"`
	InteractiveReady bool `json:"interactive_ready"`
}

func (c *Client) CreateWorkspace(ctx context.Context, label, cwd string, env map[string]string) (string, string, string, error) {
	c.logCLI(fmt.Sprintf("herdr workspace create --label %q --cwd %q --no-focus", label, cwd))
	var r struct {
		Workspace struct {
			WorkspaceID string `json:"workspace_id"`
		} `json:"workspace"`
		Tab struct {
			TabID string `json:"tab_id"`
		} `json:"tab"`
		RootPane paneInfo `json:"root_pane"`
	}
	p := map[string]any{"label": label, "cwd": cwd, "focus": false}
	if len(env) > 0 {
		p["env"] = env
	}
	err := c.call(ctx, "workspace.create", p, &r)
	return r.Workspace.WorkspaceID, r.Tab.TabID, r.RootPane.PaneID, err
}

func (c *Client) CreateTab(ctx context.Context, workspaceID, label, cwd string, env map[string]string) (string, string, error) {
	c.logCLI(fmt.Sprintf("herdr tab create --workspace %s --label %q --cwd %q --no-focus", workspaceID, label, cwd))
	var r struct {
		Tab struct {
			TabID string `json:"tab_id"`
		} `json:"tab"`
		RootPane paneInfo `json:"root_pane"`
	}
	p := map[string]any{"workspace_id": workspaceID, "label": label, "cwd": cwd, "focus": false}
	if len(env) > 0 {
		p["env"] = env
	}
	err := c.call(ctx, "tab.create", p, &r)
	return r.Tab.TabID, r.RootPane.PaneID, err
}

func (c *Client) SplitPane(ctx context.Context, target string, dir SplitDirection, cwd string, env map[string]string) (string, error) {
	c.logCLI(fmt.Sprintf("herdr pane split %s --direction %s --ratio 0.5 --cwd %q --no-focus", target, dir, cwd))
	var r struct {
		Pane paneInfo `json:"pane"`
	}
	p := map[string]any{"target_pane_id": target, "direction": string(dir), "ratio": 0.5, "cwd": cwd, "focus": false}
	if len(env) > 0 {
		p["env"] = env
	}
	err := c.call(ctx, "pane.split", p, &r)
	return r.Pane.PaneID, err
}

func (c *Client) PaneLayout(ctx context.Context, paneID string) ([]PaneRect, error) {
	var r struct {
		Layout struct {
			Panes []struct {
				PaneID string `json:"pane_id"`
				Rect   struct {
					X      int `json:"x"`
					Y      int `json:"y"`
					Width  int `json:"width"`
					Height int `json:"height"`
				} `json:"rect"`
			} `json:"panes"`
		} `json:"layout"`
	}
	if err := c.call(ctx, "pane.layout", map[string]any{"pane_id": paneID}, &r); err != nil {
		return nil, err
	}
	out := make([]PaneRect, 0, len(r.Layout.Panes))
	for _, x := range r.Layout.Panes {
		out = append(out, PaneRect{PaneID: x.PaneID, X: x.Rect.X, Y: x.Rect.Y, Width: x.Rect.Width, Height: x.Rect.Height})
	}
	return out, nil
}

func isNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && strings.Contains(ae.Code, "not_found")
}

func (c *Client) GetTab(ctx context.Context, tabID string) (Tab, bool, error) { //nostyle:getters
	var r struct {
		Tab struct {
			TabID       string `json:"tab_id"`
			WorkspaceID string `json:"workspace_id"`
			Label       string `json:"label"`
		} `json:"tab"`
	}
	err := c.call(ctx, "tab.get", map[string]any{"tab_id": tabID}, &r)
	if isNotFound(err) {
		return Tab{}, false, nil
	}
	if err != nil {
		return Tab{}, false, err
	}
	return Tab{TabID: r.Tab.TabID, WorkspaceID: r.Tab.WorkspaceID, Label: r.Tab.Label}, true, nil
}

func (c *Client) ListPanes(ctx context.Context, workspaceID string) ([]Pane, error) {
	var r struct {
		Panes []paneInfo `json:"panes"`
	}
	p := map[string]any{}
	if workspaceID != "" {
		p["workspace_id"] = workspaceID
	}
	if err := c.call(ctx, "pane.list", p, &r); err != nil {
		return nil, err
	}
	out := make([]Pane, 0, len(r.Panes))
	for _, x := range r.Panes {
		out = append(out, Pane{PaneID: x.PaneID, TabID: x.TabID, WorkspaceID: x.WorkspaceID, Agent: x.Agent, Status: x.AgentStatus})
	}
	return out, nil
}

func (c *Client) ClosePane(ctx context.Context, paneID string) error {
	c.logCLI("herdr pane close " + paneID)
	err := c.call(ctx, "pane.close", map[string]any{"pane_id": paneID}, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}

func (c *Client) CloseTab(ctx context.Context, tabID string) error {
	c.logCLI("herdr tab close " + tabID)
	err := c.call(ctx, "tab.close", map[string]any{"tab_id": tabID}, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}

func (c *Client) CloseWorkspace(ctx context.Context, workspaceID string) error {
	c.logCLI("herdr workspace close " + workspaceID)
	err := c.call(ctx, "workspace.close", map[string]any{"workspace_id": workspaceID}, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}

func (c *Client) RenamePane(ctx context.Context, paneID, label string) error {
	c.logCLI(fmt.Sprintf("herdr pane rename %s %q", paneID, label))
	return c.call(ctx, "pane.rename", map[string]any{"pane_id": paneID, "label": label}, nil)
}

func (c *Client) StartAgent(ctx context.Context, paneID, name string, args []string) error {
	c.logCLI(fmt.Sprintf("herdr agent start %s --kind claude --pane %s -- %s", name, paneID, strings.Join(args, " ")))
	return c.call(ctx, "agent.start", map[string]any{
		"name": name, "kind": "claude", "pane_id": paneID, "args": args, "timeout_ms": 60000,
	}, nil)
}

func (c *Client) Prompt(ctx context.Context, target, text string) error {
	c.logCLI(fmt.Sprintf("herdr agent prompt %s <%d bytes>", target, len(text)))
	return c.call(ctx, "agent.prompt", map[string]any{"target": target, "text": text}, nil)
}

func (c *Client) SendText(ctx context.Context, paneID, text string) error {
	c.logCLI(fmt.Sprintf("herdr pane send-text %s %q", paneID, text))
	return c.call(ctx, "pane.send_text", map[string]any{"pane_id": paneID, "text": text}, nil)
}

func agentFrom(x paneInfo) Agent {
	return Agent{PaneID: x.PaneID, TabID: x.TabID, WorkspaceID: x.WorkspaceID, Name: x.Name, Kind: x.Agent, Status: x.AgentStatus, LaunchPending: x.LaunchPending, InteractiveReady: x.InteractiveReady}
}

func (c *Client) GetAgent(ctx context.Context, target string) (Agent, bool, error) { //nostyle:getters
	var r struct {
		Agent paneInfo `json:"agent"`
	}
	err := c.call(ctx, "agent.get", map[string]any{"target": target}, &r)
	if isNotFound(err) {
		return Agent{}, false, nil
	}
	if err != nil {
		return Agent{}, false, err
	}
	return agentFrom(r.Agent), true, nil
}

func (c *Client) ListAgents(ctx context.Context) ([]Agent, error) {
	var r struct {
		Agents []paneInfo `json:"agents"`
	}
	if err := c.call(ctx, "agent.list", nil, &r); err != nil {
		return nil, err
	}
	out := make([]Agent, 0, len(r.Agents))
	for _, a := range r.Agents {
		out = append(out, agentFrom(a))
	}
	return out, nil
}

func (c *Client) ReadAgent(ctx context.Context, target string, lines int) (string, error) {
	c.logCLI(fmt.Sprintf("herdr agent read %s --source visible", target))
	var r struct {
		Read struct {
			Text string `json:"text"`
		} `json:"read"`
	}
	p := map[string]any{"target": target, "source": "visible", "strip_ansi": true}
	if lines > 0 {
		p["lines"] = lines
	}
	err := c.call(ctx, "agent.read", p, &r)
	return r.Read.Text, err
}

func (c *Client) SendKeys(ctx context.Context, target string, keys []string) error {
	c.logCLI(fmt.Sprintf("herdr agent send-keys %s %s", target, strings.Join(keys, " ")))
	return c.call(ctx, "agent.send_keys", map[string]any{"target": target, "keys": keys}, nil)
}

func (c *Client) RunInPane(ctx context.Context, paneID, text string) error {
	c.logCLI(fmt.Sprintf("herdr pane run %s %q", paneID, text))
	return c.call(ctx, "pane.send_input", map[string]any{"pane_id": paneID, "text": text, "keys": []string{"enter"}}, nil)
}

func (c *Client) PaneSendKeys(ctx context.Context, paneID string, keys []string) error {
	c.logCLI(fmt.Sprintf("herdr pane send-keys %s %s", paneID, strings.Join(keys, " ")))
	return c.call(ctx, "pane.send_keys", map[string]any{"pane_id": paneID, "keys": keys}, nil)
}

func (c *Client) WaitOutput(ctx context.Context, paneID, regex string, timeout time.Duration) (string, error) {
	c.logCLI(fmt.Sprintf("herdr pane wait-output %s --regex %q --timeout %d", paneID, regex, timeout.Milliseconds()))
	var r struct {
		MatchedLine string `json:"matched_line"`
	}
	err := c.call(ctx, "pane.wait_for_output", map[string]any{
		"pane_id": paneID, "source": "recent", "match": map[string]any{"type": "regex", "value": regex},
		"timeout_ms": timeout.Milliseconds(),
	}, &r)
	return r.MatchedLine, err
}

func (c *Client) ReportMetadata(ctx context.Context, paneID, title string, labels map[string]string) error {
	p := map[string]any{"pane_id": paneID, "source": "norman", "title": title}
	if len(labels) > 0 {
		p["state_labels"] = labels
	}
	return c.call(ctx, "pane.report_metadata", p, nil)
}

func (c *Client) Notify(ctx context.Context, title, body, sound string) error {
	c.logCLI(fmt.Sprintf("herdr notification show %q --body %q --sound %s", title, body, sound))
	if sound == "" {
		sound = "none"
	}
	var r struct {
		Shown  *bool  `json:"shown"`
		Reason string `json:"reason"`
	}
	if err := c.call(ctx, "notification.show", map[string]any{"title": title, "body": body, "sound": sound}, &r); err != nil {
		return err
	}
	if r.Shown != nil && !*r.Shown {
		return &NotShownError{Reason: r.Reason}
	}
	return nil
}

func (c *Client) Subscribe(ctx context.Context, subs []Subscription, fn func(Event)) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	id := fmt.Sprintf("norman-sub-%d", c.seq.Add(1))
	req, _ := json.Marshal(map[string]any{"id": id, "method": "events.subscribe", "params": map[string]any{"subscriptions": subs}})
	if _, err := conn.Write(append(req, '\n')); err != nil {
		return err
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var msg struct {
			ID    string `json:"id"`
			Error *struct {
				Code, Message string
			} `json:"error"`
			Event string `json:"event"`
			Data  struct {
				Type        string `json:"type"`
				PaneID      string `json:"pane_id"`
				Released    bool   `json:"released"`
				AgentStatus Status `json:"agent_status"`
			} `json:"data"`
		}
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
			continue
		}
		if msg.Error != nil {
			return &APIError{Method: "events.subscribe", Code: msg.Error.Code, Message: msg.Error.Message}
		}
		if msg.Event == "" {
			continue
		}
		kind := msg.Data.Type
		if kind == "" {
			kind = msg.Event
		}
		fn(Event{Kind: kind, PaneID: msg.Data.PaneID, Released: msg.Data.Released, Status: msg.Data.AgentStatus})
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return errors.New("herdr closed the subscription")
}

func (c *Client) logCLI(line string) {
	if c.Log != nil {
		c.Log.Info("herdr", "cli", line)
	}
}

func (c *Client) call(ctx context.Context, method string, params any, result any) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if params == nil {
		params = map[string]any{}
	}
	id := fmt.Sprintf("norman-%d", c.seq.Add(1))
	req, err := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err != nil {
		return err
	}
	if _, err := conn.Write(append(req, '\n')); err != nil {
		return err
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var resp struct {
			ID     string          `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(sc.Bytes(), &resp); err != nil {
			return err
		}
		if resp.ID != id {
			continue
		}
		if resp.Error != nil {
			return &APIError{Method: method, Code: resp.Error.Code, Message: resp.Error.Message}
		}
		if result != nil {
			return json.Unmarshal(resp.Result, result)
		}
		return nil
	}
	if err := sc.Err(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return errors.New("herdr closed the connection")
}

var _ Herdr = (*Client)(nil)
