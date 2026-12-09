package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/k1LoW/norman/internal/config"
	"github.com/k1LoW/norman/internal/gitx"
	"github.com/k1LoW/norman/internal/herdr"
	"github.com/k1LoW/norman/internal/hooks"
	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
	"github.com/k1LoW/norman/internal/server"
	"github.com/spf13/cobra"
)

func runServer(ctx context.Context, app *App) error {
	if err := os.MkdirAll(app.StateDir+"/log", 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(app.StateDir+"/log/server.jsonl", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	level := slog.LevelInfo
	if os.Getenv("NORMAN_DEBUG") != "" {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewJSONHandler(io.MultiWriter(f, os.Stderr), &slog.HandlerOptions{Level: level}))
	app.Ledger.Log = log
	h := herdr.NewClient(herdr.SocketPath(app.Config.Herdr.Session), log)
	s := server.New(app.Ledger, app.Config, app.StateDir, app.Exe, h, log)
	log.Info("server started", "ledger", app.Ledger.Path, "herdr", h.Socket)
	return s.Run(ctx)
}

// writeCmd builds a command that resolves the ledger, ensures the server, runs fn and kicks the
// server.
func writeCmd(use, short string, nargs int, fn func(ctx context.Context, app *App, id string, args []string, cmd *cobra.Command) error) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.MinimumNArgs(nargs),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			app, err := loadApp(ctx)
			if err != nil {
				return err
			}
			if err := app.EnsureServer(ctx); err != nil {
				return err
			}
			id, err := app.Ledger.ResolveID(ctx, args[0])
			if err != nil {
				return err
			}
			if err := fn(ctx, app, id, args[1:], cmd); err != nil {
				return err
			}
			app.Kick(ctx)
			return nil
		},
	}
}

func newAnswerCmd() *cobra.Command {
	return writeCmd("answer <id> <qid> <answer>", "Answer a question (option number or text)", 3, func(ctx context.Context, app *App, id string, args []string, cmd *cobra.Command) error {
		resolved, err := ops.Answer(ctx, app.Ledger, id, args[0], strings.Join(args[1:], " "))
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s %s: %s\n", ledger.ShortID(id), args[0], resolved)
		return nil
	})
}

func newAskbackCmd() *cobra.Command {
	return writeCmd("askback <id> <qid> <question>", "Ask the agent back about an open question", 3, func(ctx context.Context, app *App, id string, args []string, cmd *cobra.Command) error {
		return ops.AskBack(ctx, app.Ledger, id, args[0], strings.Join(args[1:], " "))
	})
}

func newStopCmd() *cobra.Command {
	return writeCmd("stop <id>", "Cancel an issue (panes and worktrees are kept)", 1, func(ctx context.Context, app *App, id string, args []string, cmd *cobra.Command) error {
		return ops.Stop(ctx, app.Ledger, id, "norman stop")
	})
}

func newRetryCmd() *cobra.Command {
	return writeCmd("retry <id>", "Queue a failed or canceled issue again", 1, func(ctx context.Context, app *App, id string, args []string, cmd *cobra.Command) error {
		return ops.Retry(ctx, app.Ledger, id)
	})
}

// WaitItem is one thing that needs a human.
type WaitItem struct {
	ID       string   `json:"id"`
	Kind     string   `json:"kind"` // question, failed, external, done
	Issue    string   `json:"issue"`
	Short    string   `json:"short"`
	Workflow string   `json:"workflow"`
	Subject  string   `json:"subject,omitempty"`
	QID      string   `json:"qid,omitempty"`
	Question string   `json:"question,omitempty"`
	Options  []string `json:"options,omitempty"`
}

func humanItems(ctx context.Context, l *ledger.Ledger) ([]WaitItem, error) {
	issues, err := l.ListIssues(ctx)
	if err != nil {
		return nil, err
	}
	var items []WaitItem
	for _, is := range issues {
		base := WaitItem{Issue: is.ID, Short: ledger.ShortID(is.ID), Workflow: is.Workflow, Subject: is.Subject}
		switch is.State {
		case ledger.StateWaiting:
			v, err := job.Load(ctx, l, is.ID)
			if err != nil {
				continue
			}
			for _, q := range v.OpenQuestions() {
				it := base
				it.ID, it.Kind, it.QID, it.Question, it.Options = is.ID+"/"+q.QID, "question", q.QID, q.Question.Question, q.Options
				items = append(items, it)
			}
		case ledger.StateFailed, ledger.StateExternal:
			it := base
			it.ID, it.Kind = is.ID, is.State
			items = append(items, it)
		}
	}
	return items, nil
}

func newWaitCmd() *cobra.Command {
	var asJSON bool
	var known []string
	cmd := &cobra.Command{
		Use:   "wait",
		Short: "Wait until something needs a human (does not start the server)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			app, err := loadApp(ctx)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(ctx, time.Duration(app.Config.Wait.IdleReturn))
			defer cancel()
			done := make(chan string, 1)
			go func() {
				resp, err := server.Ask(ctx, app.Sock(), server.Request{Op: "wait_done"})
				if err == nil && resp != nil {
					var id string
					if json.Unmarshal(resp.Data, &id) == nil && id != "" {
						done <- id
					}
				}
			}()
			print := func(items []WaitItem) error {
				if asJSON {
					if items == nil {
						items = []WaitItem{}
					}
					return json.NewEncoder(cmd.OutOrStdout()).Encode(items)
				}
				for _, it := range items {
					switch it.Kind {
					case "question":
						fmt.Fprintf(cmd.OutOrStdout(), "%s %s %s: %s %v\n", it.Short, it.Kind, it.QID, it.Question, it.Options)
					default:
						fmt.Fprintf(cmd.OutOrStdout(), "%s %s %s %s\n", it.Short, it.Kind, it.Workflow, it.Subject)
					}
				}
				return nil
			}
			t := time.NewTicker(2 * time.Second)
			defer t.Stop()
			for {
				items, err := humanItems(ctx, app.Ledger)
				if err != nil && ctx.Err() == nil {
					return err
				}
				var fresh []WaitItem
				for _, it := range items {
					if !slices.Contains(known, it.ID) && !slices.Contains(known, ledger.ShortID(it.Issue)+"/"+it.QID) {
						fresh = append(fresh, it)
					}
				}
				if len(fresh) > 0 {
					return print(fresh)
				}
				select {
				case id := <-done:
					is, _, _ := app.Ledger.Current(context.Background(), id)
					it := WaitItem{ID: id, Kind: "done", Issue: id, Short: ledger.ShortID(id)}
					if is != nil {
						it.Workflow, it.Subject = is.Workflow, is.Subject
					}
					return print([]WaitItem{it})
				case <-ctx.Done():
					if errors.Is(ctx.Err(), context.DeadlineExceeded) {
						return print(nil)
					}
					return ctx.Err()
				case <-t.C:
				}
			}
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	cmd.Flags().StringSliceVar(&known, "known", nil, "item ids already shown (repeatable)")
	return cmd
}

func newBoardCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "board",
		Short: "Show the server's log, queue and running jobs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			app, err := loadApp(ctx)
			if err != nil {
				return err
			}
			if err := app.EnsureServer(ctx); err != nil {
				return err
			}
			resp, err := server.Ask(ctx, app.Sock(), server.Request{Op: "board"})
			if err != nil {
				return err
			}
			var d server.BoardData
			if err := json.Unmarshal(resp.Data, &d); err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			fmt.Fprintf(w, "ledger %s  herdr %v\n", d.Ledger, d.Herdr)
			switch {
			case d.Mirror != "" && d.MirrorErr != "":
				fmt.Fprintf(w, "mirror %s  failing: %s\n", d.Mirror, d.MirrorErr)
			case d.Mirror != "":
				fmt.Fprintf(w, "mirror %s\n", d.Mirror)
			}
			fmt.Fprint(w, "\nqueue:\n")
			for _, j := range d.Queue {
				fmt.Fprintf(w, "  %s %-9s %s %s\n", j.Short, j.State, j.Workflow, j.Subject)
			}
			fmt.Fprintln(w, "\nrunning:")
			for _, j := range d.Running {
				fmt.Fprintf(w, "  %s %-9s %s %s  %s\n", j.Short, j.State, j.Workflow, j.Subject, j.Step)
			}
			fmt.Fprintln(w, "\nlog:")
			for _, l := range d.Log {
				fmt.Fprintln(w, "  "+l)
			}
			return nil
		},
	}
}

func newServerCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "server", Short: "Manage the norman server"}
	status := func(ctx context.Context, app *App, w io.Writer) bool {
		resp, err := server.Ping(ctx, app.Sock())
		if err != nil {
			fmt.Fprintf(w, "not running (%s)\n", app.Sock())
			return false
		}
		fmt.Fprintf(w, "running pid %d ledger %s\n", resp.PID, resp.Ledger)
		return true
	}
	stop := func(ctx context.Context, app *App) error {
		if _, err := server.Ping(ctx, app.Sock()); err != nil {
			return nil
		}
		if _, err := server.Ask(ctx, app.Sock(), server.Request{Op: "stop"}); err != nil {
			return err
		}
		for range 100 {
			if _, err := server.Ping(ctx, app.Sock()); err != nil {
				return nil
			}
			time.Sleep(100 * time.Millisecond)
		}
		return errors.New("server did not stop")
	}
	mk := func(use string, fn func(ctx context.Context, app *App, cmd *cobra.Command) error) *cobra.Command {
		return &cobra.Command{Use: use, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
			app, err := loadApp(cmd.Context())
			if err != nil {
				return err
			}
			return fn(cmd.Context(), app, cmd)
		}}
	}
	cmd.AddCommand(
		mk("start", func(ctx context.Context, app *App, cmd *cobra.Command) error {
			if err := app.EnsureServer(ctx); err != nil {
				return err
			}
			status(ctx, app, cmd.OutOrStdout())
			return nil
		}),
		mk("stop", func(ctx context.Context, app *App, cmd *cobra.Command) error { return stop(ctx, app) }),
		mk("restart", func(ctx context.Context, app *App, cmd *cobra.Command) error {
			if err := stop(ctx, app); err != nil {
				return err
			}
			if err := app.EnsureServer(ctx); err != nil {
				return err
			}
			status(ctx, app, cmd.OutOrStdout())
			return nil
		}),
		mk("status", func(ctx context.Context, app *App, cmd *cobra.Command) error {
			status(ctx, app, cmd.OutOrStdout())
			return nil
		}),
	)
	return cmd
}

func newHookCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "hook", Short: "Hooks called by git and claude", Hidden: true}
	cmd.AddCommand(
		&cobra.Command{Use: "pre-receive", RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cfg, _ := config.Load()
			p, err := resolveLedgerPath(cfg)
			if err != nil {
				return err
			}
			ups, err := hooks.ParseRefUpdates(os.Stdin)
			if err != nil {
				return err
			}
			repo := gitx.Open(p)
			err = hooks.PreReceive(ctx, repo, ups, func(m string) { fmt.Fprintln(os.Stderr, "norman: warning:", m) })
			if err != nil {
				return fmt.Errorf("push rejected:\n%w", err)
			}
			return nil
		}},
		&cobra.Command{Use: "post-receive", RunE: func(cmd *cobra.Command, args []string) error {
			cfg, _ := config.Load()
			p, err := resolveLedgerPath(cfg)
			if err != nil {
				return nil
			}
			sd, err := config.StateDir(p)
			if err != nil {
				return nil
			}
			_, _ = io.Copy(io.Discard, os.Stdin)
			if server.Kick(cmd.Context(), server.SocketPath(sd)) {
				return nil // the running server relays main to the mirror
			}
			// With no server, relay here so a push to origin still reaches the mirror. A failure
			// does not fail the push, which the ledger has already accepted.
			l, err := ledger.Open(cmd.Context(), p)
			if err != nil || l.Mirror(cmd.Context()) == "" {
				return nil
			}
			if err := l.PushMirror(cmd.Context()); err != nil {
				fmt.Fprintf(os.Stderr, "norman: relaying main to %s failed: %v\nnorman: it is retried when the server starts (any write command such as norman new starts it)\n", l.Mirror(cmd.Context()), err)
			}
			return nil
		}},
		&cobra.Command{Use: "stop", RunE: func(cmd *cobra.Command, args []string) error {
			app, err := loadApp(cmd.Context())
			if err != nil {
				return err
			}
			return hooks.Stop(cmd.Context(), app.Ledger, app.StateDir, os.Stdin, cmd.OutOrStdout())
		}},
		&cobra.Command{Use: "ask", RunE: func(cmd *cobra.Command, args []string) error {
			app, err := loadApp(cmd.Context())
			if err != nil {
				return err
			}
			changed, err := hooks.Ask(cmd.Context(), app.Ledger, app.StateDir, os.Stdin, cmd.OutOrStdout())
			if changed {
				app.Kick(cmd.Context())
			}
			return err
		}},
	)
	return cmd
}
