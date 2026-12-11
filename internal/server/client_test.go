package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakePing answers every request on a socket in stateDir as a server reporting issueFormat would.
func fakePing(t *testing.T, ledger string, issueFormat int) string {
	t.Helper()
	stateDir := tempStateDir(t)
	if err := listenPing(t, stateDir, ledger, issueFormat); err != nil {
		t.Fatal(err)
	}
	return stateDir
}

func tempStateDir(t *testing.T) string {
	t.Helper()
	// t.TempDir is too long for a unix socket path on macOS.
	stateDir, err := os.MkdirTemp("", "norman")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(stateDir) })
	return stateDir
}

// listenPing returns its error rather than failing t, since a test may call it off the test
// goroutine.
func listenPing(t *testing.T, stateDir, ledger string, issueFormat int) error {
	t.Helper()
	ln, err := net.Listen("unix", SocketPath(stateDir))
	if err != nil {
		return err
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			bufio.NewReader(conn).ReadBytes('\n') //nolint:errcheck // the request does not matter
			b, _ := json.Marshal(Response{OK: true, Ledger: ledger, PID: 42, IssueFormat: issueFormat})
			conn.Write(append(b, '\n')) //nolint:errcheck // the client reports a broken reply
			conn.Close()
		}
	}()
	return nil
}

func TestEnsureRefusesAnOlderServer(t *testing.T) {
	ctx := context.Background()
	stateDir := fakePing(t, "/ledger", 0)
	err := Ensure(ctx, "/nonexistent/norman", "/ledger", stateDir)
	if err == nil || !strings.Contains(err.Error(), "norman server restart") {
		t.Fatalf("want the older server refused with a hint, got %v", err)
	}
}

func TestEnsureAcceptsACurrentServer(t *testing.T) {
	ctx := context.Background()
	for _, f := range []int{IssueFormat, IssueFormat + 1} {
		stateDir := fakePing(t, "/ledger", f)
		if err := Ensure(ctx, "/nonexistent/norman", "/ledger", stateDir); err != nil {
			t.Fatalf("issue format %d: %v", f, err)
		}
	}
}

func TestEnsureRefusesAnOlderServerThatAnswersOnlyAfterTheStart(t *testing.T) {
	ctx := context.Background()
	stateDir := tempStateDir(t)
	exe, err := exec.LookPath("true")
	if err != nil {
		t.Skip(err)
	}
	listened := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		listened <- listenPing(t, stateDir, "/ledger", 0)
	}()
	err = Ensure(ctx, exe, "/ledger", stateDir)
	if lerr := <-listened; lerr != nil {
		t.Fatal(lerr)
	}
	if err == nil || !strings.Contains(err.Error(), "norman server restart") {
		t.Fatalf("want the older server refused with a hint, got %v", err)
	}
}

func TestRunRefusedAsASecondServerLeavesTheHooksAlone(t *testing.T) {
	e := newEnv(t)
	hook := filepath.Join(e.l.Path, "hooks", "pre-receive")
	before, err := os.ReadFile(hook)
	if err != nil {
		t.Fatal(err)
	}
	e.srv.Paths.State = fakePing(t, e.l.Path, IssueFormat)
	e.srv.Exe = "/elsewhere/norman"
	e.srv.OwnHooks = true
	if err := e.srv.Run(e.ctx); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("want the second server refused, got %v", err)
	}
	if after, _ := os.ReadFile(hook); string(after) != string(before) {
		t.Fatalf("hook rewritten by a refused server: %q", after)
	}
}
