// Package herdr is norman's boundary to Herdr. Everything norman asks of Herdr goes through the
// Herdr interface, implemented over the socket API (Client) and by a fake for tests.
package herdr

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Protocol is the socket API protocol version this code was written against.
const Protocol = 22

type Status string

const (
	StatusIdle    Status = "idle"
	StatusWorking Status = "working"
	StatusBlocked Status = "blocked"
	StatusDone    Status = "done"
	StatusUnknown Status = "unknown"
)

type Agent struct {
	PaneID      string
	TabID       string
	WorkspaceID string
	Name        string
	// Kind is the detected agent ("claude"), empty when no agent occupies the pane.
	Kind   string
	Status Status
	// LaunchPending is true while Herdr is still starting the agent it was asked to start.
	LaunchPending bool
	// InteractiveReady is true once the agent takes input at its prompt.
	InteractiveReady bool
}

type Pane struct {
	PaneID      string
	TabID       string
	WorkspaceID string
	Agent       string
	Status      Status
}

// SplitDirection is where pane.split puts the new pane next to its target.
type SplitDirection string

const (
	SplitRight SplitDirection = "right"
	SplitDown  SplitDirection = "down"
)

// PaneRect is where a pane sits in its tab, in terminal cells.
type PaneRect struct {
	PaneID        string
	X, Y          int
	Width, Height int
}

type Tab struct {
	TabID       string
	WorkspaceID string
	Label       string
}

// Event is a Herdr event, used only as a reason to look again.
type Event struct {
	Kind     string // e.g. pane_closed, pane_agent_detected, pane.agent_status_changed
	PaneID   string
	Released bool
	Status   Status
}

// Subscription mirrors one entry of events.subscribe.
type Subscription struct {
	Type   string `json:"type"`
	PaneID string `json:"pane_id,omitempty"`
}

type Herdr interface {
	Ping(ctx context.Context) (protocol int, version string, err error)

	CreateWorkspace(ctx context.Context, label, cwd string, env map[string]string) (workspaceID, tabID, rootPane string, err error)
	CreateTab(ctx context.Context, workspaceID, label, cwd string, env map[string]string) (tabID, rootPane string, err error)
	SplitPane(ctx context.Context, targetPane string, dir SplitDirection, cwd string, env map[string]string) (paneID string, err error)
	// PaneLayout returns the rect of every pane in the tab that holds the pane.
	PaneLayout(ctx context.Context, paneID string) ([]PaneRect, error)
	GetTab(ctx context.Context, tabID string) (Tab, bool, error) //nostyle:getters
	ListPanes(ctx context.Context, workspaceID string) ([]Pane, error)
	ClosePane(ctx context.Context, paneID string) error
	CloseTab(ctx context.Context, tabID string) error
	CloseWorkspace(ctx context.Context, workspaceID string) error
	RenamePane(ctx context.Context, paneID, label string) error

	StartAgent(ctx context.Context, paneID, name string, args []string) error
	Prompt(ctx context.Context, target, text string) error
	GetAgent(ctx context.Context, target string) (Agent, bool, error) //nostyle:getters
	ListAgents(ctx context.Context) ([]Agent, error)
	ReadAgent(ctx context.Context, target string, lines int) (string, error)
	SendKeys(ctx context.Context, target string, keys []string) error
	SendText(ctx context.Context, paneID, text string) error

	RunInPane(ctx context.Context, paneID, text string) error
	PaneSendKeys(ctx context.Context, paneID string, keys []string) error
	WaitOutput(ctx context.Context, paneID, regex string, timeout time.Duration) (string, error)

	ReportMetadata(ctx context.Context, paneID, title string, labels map[string]string) error
	Notify(ctx context.Context, title, body, sound string) error

	// Subscribe streams events until ctx ends or the connection drops.
	Subscribe(ctx context.Context, subs []Subscription, fn func(Event)) error
}

// SocketPath returns the socket of a Herdr session, the default session lives directly in the
// Herdr config dir and named sessions under sessions/<name>/. (Provisional. the layout is what
// `herdr session list --json` reports on 0.9.5.)
func SocketPath(session string) string {
	dir := os.Getenv("HERDR_CONFIG_DIR")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config", "herdr")
	}
	if session == "" || session == "default" {
		return filepath.Join(dir, "herdr.sock")
	}
	return filepath.Join(dir, "sessions", session, "herdr.sock")
}

var nameBad = regexp.MustCompile(`[^a-z0-9_-]+`)

// AgentName builds a name that satisfies Herdr's [a-z][a-z0-9_-]{0,31}: "n<short id>-<label>".
func AgentName(shortID, label string) string {
	label = nameBad.ReplaceAllString(strings.ToLower(label), "-")
	label = strings.Trim(label, "-")
	n := "n" + shortID
	if label != "" {
		n += "-" + label
	}
	if len(n) > 32 {
		n = strings.TrimRight(n[:32], "-")
	}
	return n
}

// NotShownError means Herdr accepted a notification but did not show it, for example because
// pop-up delivery is off in its config.
type NotShownError struct{ Reason string }

func (e *NotShownError) Error() string { return "notification not shown: " + e.Reason }
