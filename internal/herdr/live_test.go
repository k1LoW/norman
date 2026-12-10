package herdr

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"
)

// TestLiveProbe exercises the socket client against a real Herdr session. It only runs when
// NORMAN_LIVE_HERDR_SESSION names a session dedicated to testing, never the default one.
func TestLiveProbe(t *testing.T) {
	session := os.Getenv("NORMAN_LIVE_HERDR_SESSION")
	if session == "" || session == "default" {
		t.Skip("set NORMAN_LIVE_HERDR_SESSION to a dedicated test session")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c := NewClient(SocketPath(session), slog.New(slog.NewTextHandler(os.Stderr, nil)))

	proto, ver, err := c.Ping(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("protocol=%d version=%s", proto, ver)

	evs := make(chan Event, 64)
	sctx, scancel := context.WithCancel(ctx)
	defer scancel()
	go func() {
		err := c.Subscribe(sctx, []Subscription{{Type: "pane.closed"}, {Type: "pane.agent_detected"}}, func(e Event) { evs <- e })
		t.Logf("subscribe ended: %v", err)
	}()

	ws, tab, root, err := c.CreateWorkspace(ctx, "norman-probe", os.TempDir(), map[string]string{"NORMAN_PROBE": "1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("workspace=%s tab=%s root=%s", ws, tab, root)
	defer func() {
		if err := c.CloseWorkspace(context.Background(), ws); err != nil {
			t.Logf("close workspace: %v", err)
		}
	}()

	if _, ok, err := c.GetTab(ctx, tab); err != nil || !ok {
		t.Fatalf("get tab ok=%v err=%v", ok, err)
	}
	if _, ok, err := c.GetTab(ctx, "w999:t999"); err != nil || ok {
		t.Logf("missing tab ok=%v err=%v", ok, err)
	}

	p2, err := c.SplitPane(ctx, root, SplitRight, os.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	layout, err := c.PaneLayout(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("layout=%+v", layout)
	panes, err := c.ListPanes(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("panes=%+v", panes)

	if err := c.RunInPane(ctx, root, "echo probe-$NORMAN_PROBE-ok"); err != nil {
		t.Fatal(err)
	}
	out, err := c.WaitOutput(ctx, root, `probe-1-ok`, 10*time.Second)
	if err != nil {
		t.Fatalf("wait output: %v", err)
	}
	t.Logf("wait output=%q", strings.TrimSpace(out))

	if err := c.RunInPane(ctx, p2, "sleep 30"); err != nil {
		t.Fatal(err)
	}
	if err := c.PaneSendKeys(ctx, p2, []string{"ctrl+c"}); err != nil {
		t.Logf("send ctrl+c: %v", err)
	}
	if err := c.ReportMetadata(ctx, root, "probe", map[string]string{"norman": "probe"}); err != nil {
		t.Logf("metadata: %v", err)
	}
	if err := c.ClosePane(ctx, p2); err != nil {
		t.Fatal(err)
	}
	if err := c.ClosePane(ctx, "w999:p999"); err != nil {
		t.Logf("close missing pane err=%v notfound=%v", err, isNotFound(err))
	}
	agents, err := c.ListAgents(ctx)
	t.Logf("agents=%+v err=%v", agents, err)

	deadline := time.After(3 * time.Second)
	for {
		select {
		case e := <-evs:
			t.Logf("event=%+v", e)
		case <-deadline:
			return
		}
	}
}
