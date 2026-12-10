package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"strings"
	"testing"
)

// fakePing answers every request on a socket in stateDir as a server reporting issueFormat would.
func fakePing(t *testing.T, ledger string, issueFormat int) string {
	t.Helper()
	// t.TempDir is too long for a unix socket path on macOS.
	stateDir, err := os.MkdirTemp("", "norman")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(stateDir) })
	ln, err := net.Listen("unix", SocketPath(stateDir))
	if err != nil {
		t.Fatal(err)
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
	return stateDir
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
