package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// Request is one line of JSON sent to the server socket.
type Request struct {
	Op    string   `json:"op"`
	Known []string `json:"known,omitempty"`
	ID    string   `json:"id,omitempty"`
	// Before is the --older-than cutoff of a clean request.
	Before *time.Time `json:"before,omitempty"`
}

// IssueFormat counts changes to the issue frontmatter that a server built before them would reject.
// A ping reports the server's, and Ensure refuses a server whose IssueFormat is older than its own,
// since that server would skip the issues this binary files.
const IssueFormat = 1

// Response is the server's one-line JSON reply.
type Response struct {
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
	Ledger string `json:"ledger,omitempty"`
	PID    int    `json:"pid,omitempty"`
	// IssueFormat is set by ping; servers from before it existed leave it 0.
	IssueFormat int             `json:"issue_format,omitempty"`
	Data        json.RawMessage `json:"data,omitempty"`
}

func SocketPath(stateDir string) string { return filepath.Join(stateDir, "norman.sock") }

// Ask sends one request and waits for the reply.
func Ask(ctx context.Context, sock string, req Request) (*Response, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	go func() {
		<-ctx.Done()
		conn.Close()
	}()
	b, _ := json.Marshal(req)
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return nil, err
		}
		return nil, errors.New("server closed the connection")
	}
	var resp Response
	if err := json.Unmarshal(sc.Bytes(), &resp); err != nil {
		return nil, err
	}
	if !resp.OK && resp.Error != "" {
		return &resp, errors.New(resp.Error)
	}
	return &resp, nil
}

// Ping returns the ledger the running server serves, or an error when none answers.
func Ping(ctx context.Context, sock string) (*Response, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return Ask(ctx, sock, Request{Op: "ping"})
}

// Kick tells a running server to look again. It never starts a server.
func Kick(ctx context.Context, sock string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err := Ask(ctx, sock, Request{Op: "kick"})
	return err == nil
}

// Ensure makes sure a server for ledger is running, starting `norman --foreground` in its own
// session when none answers.
func Ensure(ctx context.Context, exe, ledger, stateDir string) error {
	sock := SocketPath(stateDir)
	if resp, err := Ping(ctx, sock); err == nil {
		return checkServer(resp, sock, ledger)
	}
	if err := os.MkdirAll(filepath.Join(stateDir, "log"), 0o755); err != nil {
		return err
	}
	logf, err := os.OpenFile(filepath.Join(stateDir, "log", "server.out"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd := exec.Command(exe, "--foreground", "--ledger", ledger)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := Ping(ctx, sock); err == nil {
			// The server answering may not be the one just started, if another was already
			// starting or the first ping failed only for the moment.
			return checkServer(resp, sock, ledger)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("server did not answer on %s; see %s", sock, filepath.Join(stateDir, "log", "server.out"))
}

// checkServer accepts a server that answered a ping only when it serves ledger and reads the issues
// this binary files.
func checkServer(resp *Response, sock, ledger string) error {
	if resp.Ledger != ledger {
		return fmt.Errorf("the server on %s serves %s, not %s", sock, resp.Ledger, ledger)
	}
	if resp.IssueFormat < IssueFormat {
		return fmt.Errorf("the server on %s (pid %d) runs an older norman that cannot read the issues this one files; run `norman server restart`", sock, resp.PID)
	}
	return nil
}
