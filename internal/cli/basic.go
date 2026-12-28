package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/k1LoW/norman/internal/config"
	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
	"github.com/spf13/cobra"
)

func newInitCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "init",
		Short: "Set up the current git repo as the place to edit a new ledger",
		Long: `Set up the current git repo as the place to edit a new ledger.

norman keeps the ledger in its own repo, ~/.local/share/norman/<host>/<owner>/<repo>.git after
origin (or local/<directory>.git without one, or --ledger), and points
origin of the current repo at it. Pushes to origin are checked by norman and, when accepted,
relayed to the URL origin had before, such as a GitHub repo. A repo without commits starts from
the templates; a repo with commits, such as a clone of that GitHub repo, becomes the ledger.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			wd, err := os.Getwd()
			if err != nil {
				return err
			}
			path := g.ledgerFlag
			if path == "" {
				base, err := config.DataBase()
				if err != nil {
					return err
				}
				if path, err = ops.DefaultLedgerPath(ctx, wd, base); err != nil {
					return err
				}
			}
			res, err := ops.SetUp(ctx, wd, config.ExpandHome(path), exe, time.Now())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if res.Imported {
				fmt.Fprintf(out, "created ledger %s from main of %s\n", res.Ledger, res.Work)
			} else {
				fmt.Fprintf(out, "created ledger %s\n", res.Ledger)
			}
			fmt.Fprintln(out, "origin now points to the ledger; pushes to origin are checked there")
			switch {
			case res.Mirror != "" && res.MirrorErr == nil:
				fmt.Fprintf(out, "accepted pushes and norman's records are relayed to %s\n", res.Mirror)
			case res.Mirror != "":
				fmt.Fprintf(out, "relaying to %s failed (%v); %s\n", res.Mirror, res.MirrorErr, retryNote(kick(ctx)))
			default:
				fmt.Fprintln(out, "to keep a copy on GitHub, run norman mirror set <url>")
			}
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			cp, _ := config.Path()
			switch {
			case cfg.Ledger == "":
				if err := config.SetLedger(res.Ledger); err != nil {
					return err
				}
				fmt.Fprintf(out, "recorded the ledger path in %s\n", cp)
			case filepath.Clean(config.ExpandHome(cfg.Ledger)) != res.Ledger:
				fmt.Fprintf(out, "%s already points to %s; left unchanged.\n", cp, cfg.Ledger)
				fmt.Fprintf(out, "to use the new ledger, pass --ledger %s, set NORMAN_LEDGER=%s, or edit ledger: in %s\n", res.Ledger, res.Ledger, cp)
			}
			return nil
		},
	}
}

func newNewCmd() *cobra.Command {
	var params []string
	var message, file, node string
	cmd := &cobra.Command{
		Use:   "new <workflow> [subject]",
		Short: "File an issue",
		Long: `File an issue.

The subject is what the job is about, such as a PR, issue, Discussion or comment URL,
owner/repo#123, or any other text such as ENG-123. Only one unfinished job may exist per workflow
and subject. The body comes from -m, or from a file with -F (-F - reads stdin).

On a ledger shared by several machines, --node chooses where the job runs: a node name, "any",
"!<name>" for any node but that one, or "!" for any node but this one. By default it runs here.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("message") && cmd.Flags().Changed("file") {
				return errors.New("-m and -F cannot be used together")
			}
			ctx := cmd.Context()
			o := ops.NewOptions{Workflow: args[0], Body: message, Params: map[string]any{}, Node: node}
			if len(args) > 1 {
				o.Subject = args[1]
			}
			if cmd.Flags().Changed("file") {
				b, err := readBody(file)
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
			app, err := loadApp(ctx)
			if err != nil {
				return err
			}
			if err := app.EnsureServer(ctx); err != nil {
				return err
			}
			o.MaxDepth = app.Config.Limits.IssueDepth
			is, err := ops.New(ctx, app.Ledger, o)
			if err != nil {
				return err
			}
			app.Kick(ctx)
			fmt.Fprintf(cmd.OutOrStdout(), "%s %s\n", ledger.ShortID(is.ID), is.ID)
			return nil
		},
	}
	cmd.Flags().StringVarP(&message, "message", "m", "", "body of the issue")
	cmd.Flags().StringVarP(&file, "file", "F", "", "read the body from a file (- for stdin)")
	cmd.Flags().StringArrayVar(&params, "param", nil, "job parameter k=v (repeatable)")
	cmd.Flags().StringVar(&node, "node", "", "where the job runs on a shared ledger: <name>, !<name>, ! or any")
	return cmd
}

func readBody(path string) (string, error) {
	if path == "-" {
		path = "/dev/stdin"
	}
	b, err := os.ReadFile(path)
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
					Parked   bool   `json:"parked,omitempty"`
				}
				rows := []row{}
				for _, is := range shown {
					r := row{ID: is.ID, Short: ledger.ShortID(is.ID), State: is.State, Workflow: is.Workflow, Subject: is.Subject, Request: ledger.Request(is.Body)}
					// A finished job or one with a pane or tab is never parked, so its history is not read.
					if is.State != ledger.StateDone && is.State != ledger.StateCanceled && len(is.Panes) == 0 && is.Tab == "" {
						if v, err := job.Load(ctx, app.Ledger, is.ID); err == nil {
							r.Parked = v.Parked
						}
					}
					rows = append(rows, r)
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
			paths := job.Paths{State: app.StateDir}
			scratch, steps, duErr := paths.DiskUsage(id)
			view := job.Build(is, ref, "", evs)
			pending := view.PendingMessages()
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
					// Messages told to the job that its workflow has not received.
					PendingMessages []job.Message `json:"pending_messages"`
					Parked          bool          `json:"parked,omitempty"`
					JobDir          string        `json:"job_dir,omitempty"`
					// Pointers, so that 0 bytes is shown for a directory that exists.
					ScratchBytes *int64 `json:"scratch_bytes,omitempty"`
					StepsBytes   *int64 `json:"steps_bytes,omitempty"`
				}{Issue: is, Ref: ref, Events: []ev{}, PendingMessages: pending, Parked: view.Parked}
				for _, e := range evs {
					out.Events = append(out.Events, ev{e.Type, ledger.Timestamp(e.Time), e.SHA, e.Data})
				}
				if duErr == nil {
					out.JobDir, out.ScratchBytes, out.StepsBytes = paths.JobDir(id), &scratch, &steps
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
			if len(pending) > 0 {
				fmt.Fprintln(w, "\n# messages not received yet")
				for _, m := range pending {
					// Quoted, so that a multi-line message stays on one row like in the events above.
					fmt.Fprintf(w, "%s %s\n", m.ID, strconv.Quote(m.Text))
				}
			}
			if view.Parked {
				fmt.Fprintln(w, "\n# parked\nnorman closed the job's panes and tab during a long external wait or a long wait for an answer. A later agent or command step, or an answer or ask-back to the worker that asked, opens new ones.")
			}
			if duErr == nil {
				fmt.Fprintf(w, "\n# job directory\n%s (scratch %s, steps %s)\n", paths.JobDir(id), humanBytes(scratch), humanBytes(steps))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	return cmd
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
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
