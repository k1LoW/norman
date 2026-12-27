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

func newTellCmd() *cobra.Command {
	return writeCmd("tell <id> <message>", "Tell a running job something new; its workflow receives it with w.messages()", 2, func(ctx context.Context, app *App, id string, args []string, cmd *cobra.Command) error {
		mid, err := ops.Tell(ctx, app.Ledger, id, strings.Join(args, " "))
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s %s\n", ledger.ShortID(id), mid)
		return nil
	})
}

// stopCleanWait is how long norman stop --clean waits for the server to end the canceled job. It
// must stay above the 10 seconds the server gives claude to exit before closing its pane.
const stopCleanWait = 30 * time.Second

func newStopCmd() *cobra.Command {
	var clean bool
	cmd := writeCmd("stop <id>", "Cancel an issue (panes and worktrees are kept unless --clean is given)", 1, func(ctx context.Context, app *App, id string, args []string, cmd *cobra.Command) error {
		if err := ops.Stop(ctx, app.Ledger, id, "norman stop"); err != nil {
			return err
		}
		if !clean {
			return nil
		}
		// writeCmd kicks only after this returns, and the wait below needs the server to act now.
		app.Kick(ctx)
		if err := ops.WaitEnded(ctx, app.Ledger, id, stopCleanWait); err != nil {
			return stopCleanError(ctx, app.Ledger, id, err)
		}
		if err := cleanJob(ctx, app, id, nil); err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("interrupted before the server reported on cleaning issue %s; a request it already received goes on, and `norman show %s` tells where the issue stands: %w", id, ledger.ShortID(id), ctx.Err())
			}
			return stopCleanError(ctx, app.Ledger, id, err)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s cleaned\n", ledger.ShortID(id))
		return nil
	})
	cmd.Flags().BoolVar(&clean, "clean", false, "also clean the job as norman clean does; it can no longer be retried")
	return cmd
}

// stopCleanError reports err, which kept norman stop --clean from cleaning job id, with where the
// ledger says the job was left, which err alone may not tell. It points at norman clean only where
// that can still work.
func stopCleanError(ctx context.Context, l *ledger.Ledger, id string, err error) error {
	// The ledger is read also after Ctrl-C.
	ctx = context.WithoutCancel(ctx)
	is, _, lerr := l.Current(ctx, id)
	if lerr != nil {
		return errors.Join(err, lerr)
	}
	if is.State != ledger.StateCanceled {
		return fmt.Errorf("issue %s was stopped but is %s again, so it was not cleaned: %w", id, is.State, err)
	}
	evs, lerr := l.EventsAt(ctx, ledger.MainRef, id)
	if lerr != nil {
		return errors.Join(err, lerr)
	}
	if slices.ContainsFunc(evs, func(e ledger.EventCommit) bool { return e.Type == ledger.EvIssueCleaned }) {
		return err
	}
	node, lerr := ops.RanElsewhere(ctx, l, id)
	if lerr != nil {
		return errors.Join(err, lerr)
	}
	if node != "" {
		return fmt.Errorf("issue %s is stopped but not cleaned; clean it on node %s: %w", id, node, err)
	}
	return fmt.Errorf("issue %s is stopped but not cleaned; run `norman clean %s` later: %w", id, ledger.ShortID(id), err)
}

func newRetryCmd() *cobra.Command {
	return writeCmd("retry <id>", "Queue a failed or canceled issue again", 1, func(ctx context.Context, app *App, id string, args []string, cmd *cobra.Command) error {
		return ops.Retry(ctx, app.Ledger, id)
	})
}

func newCleanCmd() *cobra.Command {
	var olderThan string
	cmd := &cobra.Command{
		Use:   "clean [<id>]",
		Short: "Close a failed or canceled job's panes and tab and remove its worktrees and scratch files",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if (len(args) == 1) == (olderThan != "") {
				return errors.New("give either <id> or --older-than")
			}
			var cutoff time.Time
			var before *time.Time
			if olderThan != "" {
				var err error
				if cutoff, err = ops.CleanCutoff(time.Now(), olderThan); err != nil {
					return fmt.Errorf("--older-than: %w", err)
				}
				before = &cutoff
			}
			ctx := cmd.Context()
			app, err := loadApp(ctx)
			if err != nil {
				return err
			}
			if err := app.EnsureServer(ctx); err != nil {
				return err
			}
			var ids []string
			if len(args) == 1 {
				id, err := app.Ledger.ResolveID(ctx, args[0])
				if err != nil {
					return err
				}
				ids = []string{id}
			} else {
				if ids, err = ops.CleanableBefore(ctx, app.Ledger, cutoff); err != nil {
					return err
				}
			}
			var errs []error
			for _, id := range ids {
				if err := cleanJob(ctx, app, id, before); err != nil {
					errs = append(errs, err)
					continue
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s cleaned\n", ledger.ShortID(id))
			}
			return errors.Join(errs...)
		},
	}
	cmd.Flags().StringVar(&olderThan, "older-than", "", "clean every failed or canceled job that ended longer ago than this (e.g. 72h, 7d)")
	return cmd
}

// cleanJob asks the server to clean job id. A non-nil before is the --older-than cutoff.
func cleanJob(ctx context.Context, app *App, id string, before *time.Time) error {
	_, err := server.Ask(ctx, app.Sock(), server.Request{Op: "clean", ID: id, Before: before})
	return err
}

func newWaitCmd() *cobra.Command {
	var asJSON bool
	var known []string
	var sinceFlag string
	cmd := &cobra.Command{
		Use:   "wait",
		Short: "Wait until something needs a human (does not start the server)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			since := time.Now()
			if sinceFlag != "" {
				t, err := time.Parse(time.RFC3339, sinceFlag)
				if err != nil {
					return fmt.Errorf("--since: %w", err)
				}
				since = t
			}
			app, err := loadApp(ctx)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(ctx, time.Duration(app.Config.Wait.IdleReturn))
			defer cancel()
			print := func(items []ops.WaitItem) error {
				if asJSON {
					if items == nil {
						items = []ops.WaitItem{}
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
			cache := ops.NewItemCache()
			for {
				fresh, err := ops.HumanItems(ctx, app.Ledger, since, known, cache)
				if err != nil && ctx.Err() == nil {
					return err
				}
				if len(fresh) > 0 {
					return print(fresh)
				}
				select {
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
	cmd.Flags().StringVar(&sinceFlag, "since", "", "report jobs done at or after this time (RFC 3339, now by default)")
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
