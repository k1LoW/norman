package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/k1LoW/norman/internal/config"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
	"github.com/spf13/cobra"
)

func newInitCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "init <path>",
		Short: "Create a new ledger (bare git repo)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			l, err := ledger.Init(ctx, args[0], exe, time.Now())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "created ledger %s\n", l.Path)
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			cp, _ := config.Path()
			switch {
			case cfg.Ledger == "":
				if err := config.SetLedger(l.Path); err != nil {
					return err
				}
				fmt.Fprintf(out, "recorded the ledger path in %s\n", cp)
			case filepath.Clean(config.ExpandHome(cfg.Ledger)) != l.Path:
				fmt.Fprintf(out, "%s already points to %s; left unchanged.\n", cp, cfg.Ledger)
				fmt.Fprintf(out, "to use the new ledger, pass --ledger %s, set NORMAN_LEDGER=%s, or edit ledger: in %s\n", l.Path, l.Path, cp)
			}
			fmt.Fprintf(out, "\nedit workflows, playbooks and settings in a clone:\n  git clone %s\n", l.Path)
			return nil
		},
	}
}

func newNewCmd() *cobra.Command {
	var params []string
	cmd := &cobra.Command{
		Use:   "new <workflow> [subject] [body]",
		Short: "File an issue",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			app, err := loadApp(ctx)
			if err != nil {
				return err
			}
			if err := app.EnsureServer(ctx); err != nil {
				return err
			}
			o := ops.NewOptions{Workflow: args[0], Params: map[string]any{}, MaxDepth: app.Config.Limits.IssueDepth}
			rest := args[1:]
			if len(rest) > 0 {
				if rest[0] == "" {
					rest = rest[1:] // an explicit empty subject
				} else if s, err := ledger.NormalizeSubject(rest[0]); err == nil && s != "" {
					o.Subject = s
					rest = rest[1:]
				}
			}
			o.Body = strings.Join(rest, " ")
			if o.Body == "-" {
				b, err := readAllStdin()
				if err != nil {
					return err
				}
				o.Body = b
			}
			for _, kv := range params {
				k, v, ok := strings.Cut(kv, "=")
				if !ok {
					return fmt.Errorf("--param %q is not k=v", kv)
				}
				o.Params[k] = v
			}
			is, err := ops.New(ctx, app.Ledger, o)
			if err != nil {
				return err
			}
			app.Kick(ctx)
			fmt.Fprintf(cmd.OutOrStdout(), "%s %s\n", ledger.ShortID(is.ID), is.ID)
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&params, "param", nil, "job parameter k=v (repeatable)")
	return cmd
}

func readAllStdin() (string, error) {
	b, err := os.ReadFile("/dev/stdin")
	return string(b), err
}

func newEmitCmd() *cobra.Command {
	var data, job string
	cmd := &cobra.Command{
		Use:   "emit <type> --job <id> [--data <json>]",
		Short: "Validate an event and commit it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			app, err := loadApp(ctx)
			if err != nil {
				return err
			}
			if job == "" {
				return fmt.Errorf("--job is required")
			}
			id, err := app.Ledger.ResolveID(ctx, job)
			if err != nil {
				return err
			}
			sha, err := ops.EmitRaw(ctx, app.Ledger, args[0], id, json.RawMessage(data))
			if err != nil {
				return err
			}
			app.Kick(ctx)
			fmt.Fprintln(cmd.OutOrStdout(), sha)
			return nil
		},
	}
	cmd.Flags().StringVar(&data, "data", "", "event data as JSON")
	cmd.Flags().StringVar(&job, "job", "", "issue id (full or short)")
	return cmd
}

func newLsCmd() *cobra.Command {
	var asJSON, all bool
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List issues",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			app, err := loadApp(ctx)
			if err != nil {
				return err
			}
			issues, err := app.Ledger.ListIssues(ctx)
			if err != nil {
				return err
			}
			var shown []*ledger.Issue
			for _, is := range issues {
				if all || ledger.Active(is.State) || is.State == ledger.StateFailed {
					shown = append(shown, is)
				}
			}
			sort.Slice(shown, func(i, j int) bool { return shown[i].ID < shown[j].ID })
			if asJSON {
				type row struct {
					ID       string `json:"id"`
					Short    string `json:"short"`
					State    string `json:"state"`
					Workflow string `json:"workflow"`
					Subject  string `json:"subject,omitempty"`
					Request  string `json:"request"`
				}
				rows := []row{}
				for _, is := range shown {
					rows = append(rows, row{is.ID, ledger.ShortID(is.ID), is.State, is.Workflow, is.Subject, ledger.Request(is.Body)})
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(rows)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tSTATE\tWORKFLOW\tSUBJECT\tREQUEST")
			for _, is := range shown {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", ledger.ShortID(is.ID), is.State, is.Workflow, is.Subject, firstLine(ledger.Request(is.Body), 60))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	cmd.Flags().BoolVar(&all, "all", false, "include done and canceled issues")
	return cmd
}

func firstLine(s string, n int) string {
	s, _, _ = strings.Cut(s, "\n")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

func newShowCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "show <id>",
		Short: "Show an issue and its history",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			app, err := loadApp(ctx)
			if err != nil {
				return err
			}
			id, err := app.Ledger.ResolveID(ctx, args[0])
			if err != nil {
				return err
			}
			is, ref, err := app.Ledger.Current(ctx, id)
			if err != nil {
				return err
			}
			evs, err := app.Ledger.JobEvents(ctx, id)
			if err != nil {
				return err
			}
			if asJSON {
				type ev struct {
					Type   string          `json:"type"`
					Time   string          `json:"time"`
					Commit string          `json:"commit"`
					Data   json.RawMessage `json:"data"`
				}
				out := struct {
					*ledger.Issue
					Ref    string `json:"ref"`
					Events []ev   `json:"events"`
				}{Issue: is, Ref: ref, Events: []ev{}}
				for _, e := range evs {
					out.Events = append(out.Events, ev{e.Type, ledger.Timestamp(e.Time), e.SHA, e.Data})
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
			}
			b, err := is.Marshal()
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			fmt.Fprintf(w, "# %s (%s)\n", is.Path, ref)
			_, _ = w.Write(b)
			fmt.Fprintln(w, "\n# events")
			for _, e := range evs {
				fmt.Fprintf(w, "%s %-16s %s\n", ledger.Timestamp(e.Time), e.Type, string(e.Data))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	return cmd
}

func newTypesCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "types",
		Short: "Write the current norman.d.ts and tsconfig.json into the ledger",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			app, err := loadApp(ctx)
			if err != nil {
				return err
			}
			changed, err := ops.Types(ctx, app.Ledger)
			if err != nil {
				return err
			}
			if changed {
				fmt.Fprintln(cmd.OutOrStdout(), "updated workflows/norman.d.ts and workflows/tsconfig.json; pull them in your clone")
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "already up to date")
			}
			return nil
		},
	}
}

func newApproveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "approve <id>",
		Short: "Move a proposed issue to queued",
		Args:  cobra.ExactArgs(1),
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
			if err := ops.Approve(ctx, app.Ledger, id); err != nil {
				return err
			}
			app.Kick(ctx)
			return nil
		},
	}
}
