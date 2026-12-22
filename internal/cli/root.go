// Package cli implements the norman command line.
package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/k1LoW/norman/version"

	"github.com/k1LoW/norman/internal/config"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/server"
	"github.com/spf13/cobra"
)

type globals struct {
	ledgerFlag string
	stateFlag  string
	foreground bool
}

var g globals

// App is what a command needs once the ledger is resolved.
type App struct {
	Config   *config.Config
	Ledger   *ledger.Ledger
	StateDir string
	Exe      string
}

func (a *App) Sock() string { return server.SocketPath(a.StateDir) }

// EnsureServer is called first by every command that writes.
func (a *App) EnsureServer(ctx context.Context) error {
	return server.Ensure(ctx, a.Exe, a.Ledger.Path, a.StateDir)
}

// Kick tells a running server to look at the ledger now, and reports whether one answered.
func (a *App) Kick(ctx context.Context) bool { return server.Kick(ctx, a.Sock()) }

const resolveHelp = `the ledger is chosen from, in order:
  1. --ledger <path>
  2. the NORMAN_LEDGER environment variable
  3. "ledger:" in ~/.config/norman/config.yaml
set one up by running norman init in a git repo`

// resolveLedgerPath applies the order --ledger, NORMAN_LEDGER, config.
func resolveLedgerPath(cfg *config.Config) (string, error) {
	p := g.ledgerFlag
	if p == "" {
		p = os.Getenv("NORMAN_LEDGER")
	}
	if p == "" {
		p = cfg.Ledger
	}
	if p == "" {
		return "", errors.New("no ledger configured\n" + resolveHelp)
	}
	return filepath.Abs(config.ExpandHome(p))
}

func loadApp(ctx context.Context) (*App, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	p, err := resolveLedgerPath(cfg)
	if err != nil {
		return nil, err
	}
	l, err := ledger.Open(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("%w\n%s", err, resolveHelp)
	}
	l.Node = cfg.Node.Name
	sd := g.stateFlag
	if sd == "" {
		if sd, err = config.StateDir(l.Path); err != nil {
			return nil, err
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// A server started by a norman that a reinstall has since removed keeps running and is reused,
	// so it never gets to rewrite the hooks that still name the removed binary. Repairing here
	// rather than where a server is ensured also covers commands that never start one, such as
	// norman types. A failure only affects pushes, so it must not stop the command itself.
	if _, err := ledger.RepairHooks(l.Path, exe); err != nil {
		fmt.Fprintf(os.Stderr, "norman: repairing the ledger's hooks failed: %v\n", err)
	}
	return &App{Config: cfg, Ledger: l, StateDir: sd, Exe: exe}, nil
}

func NewRoot() *cobra.Command {
	root := &cobra.Command{
		Use:           "norman",
		Short:         "A personal local butler for software errands, driven by a git ledger",
		Version:       version.Version,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !g.foreground {
				return cmd.Help()
			}
			app, err := loadApp(cmd.Context())
			if err != nil {
				return err
			}
			return runServer(cmd.Context(), app)
		},
	}
	root.PersistentFlags().StringVar(&g.ledgerFlag, "ledger", "", "path of the ledger (bare git repo)")
	// The claude hooks get the server's state dir on their command line, because the panes do not
	// inherit the server's XDG variables: passing those would also redirect gh and other tools.
	root.PersistentFlags().StringVar(&g.stateFlag, "state-dir", "", "state directory of the server (set by norman for its hooks)")
	_ = root.PersistentFlags().MarkHidden("state-dir")
	root.Flags().BoolVar(&g.foreground, "foreground", false, "run the server in the foreground")
	root.AddCommand(
		newInitCmd(), newNewCmd(), newEmitCmd(), newLsCmd(), newShowCmd(),
		newHookCmd(), newTypesCmd(), newApproveCmd(),
		newAnswerCmd(), newAskbackCmd(), newTellCmd(), newStopCmd(), newRetryCmd(), newCleanCmd(),
		newWaitCmd(), newBoardCmd(), newServerCmd(), newMirrorCmd(),
	)
	return root
}

func Execute(ctx context.Context) int {
	root := NewRoot()
	if err := root.ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "norman:", err)
		return 1
	}
	return 0
}
