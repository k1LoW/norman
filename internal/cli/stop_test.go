package cli

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/config"
	"github.com/k1LoW/norman/internal/herdr"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
	"github.com/k1LoW/norman/internal/server"
)

const oneAgent = `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ prompt: "work", timeout: "1h" }); }`

func TestStopCleanErrorTellsWhereTheJobWasLeft(t *testing.T) {
	cause := errors.New("cause")
	tests := []struct {
		name  string
		setup func(ctx context.Context, l *ledger.Ledger, id string) error
		want  func(id string) string
	}{
		{
			name:  "canceled and not cleaned",
			setup: func(context.Context, *ledger.Ledger, string) error { return nil },
			want: func(id string) string {
				return "issue " + id + " is stopped but not cleaned; run `norman clean " + ledger.ShortID(id) + "` later: cause"
			},
		},
		{
			name: "ran on another node",
			setup: func(ctx context.Context, l *ledger.Ledger, id string) error {
				if err := l.SetMirror(ctx, "/nonexistent/mirror.git"); err != nil {
					return err
				}
				l.Node = "a"
				_, err := ops.Emit(ctx, l, ledger.MainRef, ledger.CommitOptions{}, ledger.EvIssueStarted, id, "", map[string]any{"node": "b", "workflow_rev": "abc"}, func(tx *ledger.Tx, is *ledger.Issue) error {
					return tx.PutIssue(is)
				})
				return err
			},
			want: func(id string) string {
				return "issue " + id + " is stopped but not cleaned; clean it on node b: cause"
			},
		},
		{
			name: "already retired by a clean",
			setup: func(ctx context.Context, l *ledger.Ledger, id string) error {
				return ops.Clean(ctx, l, id, time.Time{}, func(*ledger.Issue) (ops.Remains, error) { return ops.Remains{}, nil }, nil)
			},
			want: func(string) string { return "cause" },
		},
		{
			name:  "queued again by a retry",
			setup: ops.Retry,
			want: func(id string) string {
				return "issue " + id + " was stopped but is queued again, so it was not cleaned: cause"
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, l := newLedger(t)
			is, err := ops.New(ctx, l, ops.NewOptions{Workflow: "one", Body: "please"})
			if err != nil {
				t.Fatal(err)
			}
			if err := ops.Stop(ctx, l, is.ID, "test"); err != nil {
				t.Fatal(err)
			}
			if err := tt.setup(ctx, l, is.ID); err != nil {
				t.Fatal(err)
			}
			got := stopCleanError(ctx, l, is.ID, cause)
			if want := tt.want(is.ID); got.Error() != want {
				t.Errorf("want %q, got %q", want, got)
			}
			if !errors.Is(got, cause) {
				t.Errorf("the cause must be kept: %v", got)
			}
		})
	}
}

// newLedger returns a ledger with the oneAgent workflow in a temporary directory, apart from the developer's own settings.
func newLedger(t *testing.T) (context.Context, *ledger.Ledger) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("NORMAN_LEDGER", "")
	ctx := context.Background()
	l, err := ledger.Init(ctx, filepath.Join(t.TempDir(), "ledger.git"), "/bin/true", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Commit(ctx, ledger.MainRef, ledger.CommitOptions{}, func(tx *ledger.Tx) error {
		tx.Put("workflows/one/main.ts", []byte(oneAgent))
		tx.SetMessage("add workflow\n")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return ctx, l
}

func TestStopCleanRetiresARunningJob(t *testing.T) {
	ctx, l := newLedger(t)
	// t.TempDir is too long for a unix socket on macOS.
	state, err := os.MkdirTemp("", "norman")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })

	is, err := ops.New(ctx, l, ops.NewOptions{Workflow: "one", Body: "please"})
	if err != nil {
		t.Fatal(err)
	}

	fake := herdr.NewFake()
	prompted := make(chan struct{}, 1)
	fake.OnPrompt = func(*herdr.FakePane, string) {
		select {
		case prompted <- struct{}{}:
		default:
		}
	}
	fake.OnKeys = func(p *herdr.FakePane, keys []string) {
		if strings.Join(keys, " ") == "ctrl+c ctrl+c" {
			p.Kind, p.Name, p.Status = "", "", herdr.StatusUnknown
		}
	}
	srv := server.New(l, config.Default(), state, "/bin/true", fake, slog.New(slog.DiscardHandler))
	srv.Grace = 0
	srv.NoResult = 0
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- srv.Run(sctx) }()
	stopServer := func() {
		cancel()
		if done == nil {
			return
		}
		if err := <-done; err != nil {
			t.Error(err)
		}
		done = nil
	}
	t.Cleanup(stopServer)
	select {
	case <-prompted:
	case err := <-done:
		done = nil
		t.Fatalf("server ended: %v", err)
	case <-time.After(time.Minute):
		t.Fatal("the agent did not start")
	}

	before := g
	t.Cleanup(func() { g = before })
	var out bytes.Buffer
	root := NewRoot()
	root.SetOut(&out)
	root.SetArgs([]string{"--ledger", l.Path, "--state-dir", state, "stop", "--clean", ledger.ShortID(is.ID)})
	if err := root.ExecuteContext(ctx); err != nil {
		t.Fatal(err)
	}
	if want := ledger.ShortID(is.ID) + " cleaned\n"; out.String() != want {
		t.Fatalf("want %q, got %q", want, out.String())
	}
	stopServer()

	cur, _, err := l.Current(ctx, is.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur.State != ledger.StateCanceled || len(cur.Panes) != 0 || cur.Tab != "" {
		t.Fatalf("want a canceled job with nothing left: %s %v %q", cur.State, cur.Panes, cur.Tab)
	}
	if err := ops.Retry(ctx, l, is.ID); !errors.Is(err, ops.ErrCleaned) {
		t.Fatalf("a cleaned job must not be retried: %v", err)
	}
}
