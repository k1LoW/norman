package cli

import (
	"context"
	"fmt"
	"os"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
	"github.com/spf13/cobra"
)

func newMirrorCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mirror",
		Short: "Show where main is relayed to, such as a GitHub repo",
		Long: `Show where main is relayed to, such as a GitHub repo.

The server pushes main there whenever it changes, after norman's own commits and after pushes it
accepted. The mirror is a copy: push to the ledger (origin of your clone), not to the mirror.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			l, err := openLedger(ctx)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			url := l.Mirror(ctx)
			if url == "" {
				fmt.Fprintln(out, "no mirror; set one with norman mirror set <url>")
				return nil
			}
			fmt.Fprintf(out, "mirror %s\n", url)
			head, _ := l.Repo.Resolve(ctx, ledger.MainRef)
			remote, err := l.MirrorHead(ctx)
			switch {
			case err != nil:
				fmt.Fprintf(out, "cannot reach the mirror: %v\n", err)
			case remote == head:
				fmt.Fprintln(out, "up to date")
			default:
				fmt.Fprintln(out, "behind the ledger; the server pushes it when it runs")
			}
			return nil
		},
	}
	cmd.AddCommand(
		&cobra.Command{
			Use:   "set <url>",
			Short: "Relay main to url, such as a GitHub repo, and push it now",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				ctx := cmd.Context()
				l, err := openLedger(ctx)
				if err != nil {
					return err
				}
				wd, err := os.Getwd()
				if err != nil {
					return err
				}
				url := ops.LocalURL(args[0], wd)
				if err := l.SetMirror(ctx, url); err != nil {
					return err
				}
				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "main is relayed to %s\n", url)
				pushErr := l.PushMirror(ctx)
				running := kick(ctx)
				if pushErr != nil {
					fmt.Fprintf(out, "the first push failed (%v); %s\n", pushErr, retryNote(running))
				}
				return nil
			},
		},
		&cobra.Command{
			Use:   "unset",
			Short: "Stop relaying main",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, args []string) error {
				ctx := cmd.Context()
				l, err := openLedger(ctx)
				if err != nil {
					return err
				}
				if err := l.SetMirror(ctx, ""); err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), "main is no longer relayed")
				kick(ctx)
				return nil
			},
		},
	)
	return cmd
}

func openLedger(ctx context.Context) (*ledger.Ledger, error) {
	app, err := loadApp(ctx)
	if err != nil {
		return nil, err
	}
	return app.Ledger, nil
}

// kick wakes a running server so it picks up the change; it does not start one.
// kick tells a running server about the change, without starting one, and reports whether one
// answered.
func kick(ctx context.Context) bool {
	app, err := loadApp(ctx)
	return err == nil && app.Kick(ctx)
}

// retryNote says who tries a failed relay again, which depends on whether a server is running.
func retryNote(running bool) string {
	if running {
		return "the server retries every minute; check with norman mirror"
	}
	return "no server is running, so it is retried when one starts (any write command such as norman new starts it); check with norman mirror"
}
