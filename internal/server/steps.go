package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/k1LoW/norman/internal/config"
	"github.com/k1LoW/norman/internal/herdr"
	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
	"github.com/k1LoW/norman/internal/workflow"
)

// checkInFlight advances the step that is in flight. again reports that the step finished at
// once and the job can take its next step in the same pass.
func (s *Server) checkInFlight(ctx context.Context, v *job.View, st *job.Step) (again bool, err error) {
	// Checked on every pass rather than once after step.started, so that a server stopped in
	// between still fails the step. The step is started first so that the workflow sees an
	// ordinary failed step that allowFailure and catch apply to.
	if st.Checked {
		if reason := invalidStepArgs(st.Kind, st.Args); reason != "" {
			return true, s.failUnstarted(ctx, v, st, reason)
		}
	}
	switch st.Kind {
	case job.KindSession:
		return true, s.finishStep(ctx, v, st, "succeeded", map[string]any{"id": st.Seq}, "", nil)
	case job.KindWorktree:
		return true, s.stepWorktree(ctx, v, st)
	case job.KindMessages:
		return true, s.finishStep(ctx, v, st, "succeeded", v.PendingMessages(), "", nil)
	case job.KindAsk:
		if again, err := s.stepAsk(ctx, v, st); again || err != nil {
			return again, err
		}
		return false, s.park(ctx, v, st)
	case job.KindPoll:
		if again, err := s.stepPoll(ctx, v, st); again || err != nil {
			return again, err
		}
		return false, s.park(ctx, v, st)
	case job.KindAny:
		if again, err := s.stepAny(ctx, v, st); again || err != nil {
			return again, err
		}
		return false, s.park(ctx, v, st)
	case job.KindCommand:
		return s.stepCommand(ctx, v, st)
	case job.KindAgent:
		return s.stepAgent(ctx, v, st)
	}
	return false, fmt.Errorf("unknown step kind %q", st.Kind)
}

// invalidDuration returns why spec, given for name, cannot be used, or "" when it can. An empty
// spec is valid only when optional, where it counts as left out and takes the default.
func invalidDuration(name, spec string, optional bool) string {
	if spec == "" && optional {
		return ""
	}
	if d, err := config.ParseDuration(spec); err != nil || d <= 0 {
		return fmt.Sprintf("invalid %s %q", name, spec)
	}
	return ""
}

// invalidStepArgs returns why a step of kind cannot run with args, or "".
func invalidStepArgs(kind string, args json.RawMessage) string {
	switch kind {
	case job.KindPoll:
		var a job.CommandArgs
		_ = json.Unmarshal(args, &a)
		// The SDK requires both, so an empty one is a value given, not one left out.
		return cmp.Or(invalidDuration("timeout", a.Timeout, false), invalidDuration("every", a.Every, false))
	case job.KindCommand:
		var a job.CommandArgs
		_ = json.Unmarshal(args, &a)
		return invalidDuration("timeout", a.Timeout, true)
	case job.KindAgent:
		var a job.AgentArgs
		_ = json.Unmarshal(args, &a)
		return invalidDuration("timeout", a.Timeout, true)
	}
	return ""
}

// timeout still falls back to def for a spec that cannot be parsed. Only a step without
// StartedData.Checked reaches it with one.
func (s *Server) timeout(spec string, def config.Duration) time.Duration {
	if spec != "" {
		if d, err := config.ParseDuration(spec); err == nil && d > 0 {
			return d
		}
	}
	return time.Duration(def)
}

// cwd is the step's cwd, else the first worktree of the job, else the job directory.
func (s *Server) cwd(v *job.View, spec string) string {
	if spec != "" {
		return spec
	}
	if len(v.Issue.Worktrees) > 0 {
		return v.Issue.Worktrees[0].Path
	}
	return s.Paths.JobDir(v.Issue.ID)
}

// --- ask ---

func (s *Server) stepAsk(ctx context.Context, v *job.View, st *job.Step) (bool, error) {
	var a job.AskArgs
	_ = json.Unmarshal(st.Args, &a)
	var q *job.QState
	for _, x := range v.Questions {
		if x.Source == "ask" && x.Seq != nil && *x.Seq == st.Seq && x.AskedIdx > st.StartedIdx && !x.Replaced {
			q = x
		}
	}
	if q == nil {
		seq := st.Seq
		_, err := ops.Wait(ctx, s.L, v.Issue.ID, &seq, "ask", []job.Question{{Question: a.Question, Options: a.Options}}, false)
		return false, err
	}
	if !q.Answered {
		return false, nil
	}
	return true, s.finishStep(ctx, v, st, "succeeded", q.Answer, "", nil)
}

// --- worktree ---

func (s *Server) stepWorktree(ctx context.Context, v *job.View, st *job.Step) error {
	var a job.WorktreeArgs
	_ = json.Unmarshal(st.Args, &a)
	repo := a.Repo
	if repo == "" {
		if o, r, _, ok := ledger.SubjectParts(v.Issue.Subject); ok {
			repo = o + "/" + r
		}
	}
	if repo == "" {
		return s.finishStep(ctx, v, st, "failed", map[string]any{"claimed": false}, "worktree: no repo (pass repo or file the issue with a GitHub subject)", nil)
	}
	ref := ledger.WorktreeClaimRef(repo, a.Branch)
	ok, err := ops.ClaimFor(ctx, s.L, ref, v.Issue.ID)
	if err != nil {
		return err
	}
	if !ok {
		return s.finishStep(ctx, v, st, "succeeded", map[string]any{"repo": repo, "branch": a.Branch, "path": "", "claimed": false}, "", nil)
	}
	recorded := slices.ContainsFunc(v.Issue.Worktrees, func(w ledger.Worktree) bool { return w.Repo == repo && w.Branch == a.Branch })
	// fail gives back a claim that no recorded worktree stands for, since nothing else would release
	// it. When that fails the step stays in flight, and the next pass finds the claim still held
	// without a record and tries again.
	fail := func(reason string) error {
		if !recorded {
			if err := s.L.ReleaseOwned(ctx, ref, v.Issue.ID); err != nil {
				return fmt.Errorf("release claim %s: %w", ref, err)
			}
		}
		return s.finishStep(ctx, v, st, "failed", map[string]any{"claimed": false}, reason, nil)
	}
	dir, err := ghqPath(ctx, repo)
	if err != nil {
		return fail(err.Error())
	}
	path := filepath.Join(dir, ".worktrees", a.Branch)
	if _, err := os.Stat(path); err != nil {
		var args []string
		if a.Existing {
			if out, err := gitIn(ctx, dir, "fetch"); err != nil {
				return fail("git fetch: " + out)
			}
			args = []string{"worktree", "add", path, a.Branch}
		} else {
			args = []string{"worktree", "add", "-b", a.Branch, path}
		}
		if out, err := gitIn(ctx, dir, args...); err != nil {
			return fail("git " + strings.Join(args, " ") + ": " + out)
		}
	}
	wt := ledger.Worktree{Repo: repo, Branch: a.Branch, Path: path}
	return s.finishStep(ctx, v, st, "succeeded", map[string]any{"repo": repo, "branch": a.Branch, "path": path, "claimed": true}, "", func(_ *ledger.Tx, is *ledger.Issue) error {
		for _, w := range is.Worktrees {
			if w.Path == path {
				return nil
			}
		}
		is.Worktrees = append(is.Worktrees, wt)
		return nil
	})
}

func ghqPath(ctx context.Context, repo string) (string, error) {
	find := func() string {
		out, err := exec.CommandContext(ctx, "ghq", "list", "--full-path", "--exact", repo).Output()
		if err != nil {
			return ""
		}
		lines := strings.Fields(string(out))
		if len(lines) == 0 {
			return ""
		}
		return lines[0]
	}
	if p := find(); p != "" {
		return p, nil
	}
	if out, err := exec.CommandContext(ctx, "ghq", "get", repo).CombinedOutput(); err != nil {
		return "", fmt.Errorf("ghq get %s: %w: %s", repo, err, out)
	}
	if p := find(); p != "" {
		return p, nil
	}
	return "", fmt.Errorf("ghq cannot find %s", repo)
}

func gitIn(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).CombinedOutput() //nolint:gosec // fixed git subcommands
	return strings.TrimSpace(string(out)), err
}

func removeWorktree(ctx context.Context, w ledger.Worktree) error {
	if _, err := os.Stat(w.Path); errors.Is(err, fs.ErrNotExist) {
		return pruneWorktree(ctx, w)
	}
	common, err := gitIn(ctx, w.Path, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return fmt.Errorf("%w: %s", err, common)
	}
	out, err := gitIn(ctx, filepath.Dir(common), "worktree", "remove", w.Path)
	if err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}

// pruneWorktree drops the registration git keeps for a worktree whose directory was deleted by
// hand, which would otherwise stop the branch from being checked out at that path again. The
// repository is looked for in the path's nearest existing ancestor first, then through ghq
// without cloning. A ghq that cannot be asked, missing ones included, is an error rather than
// "nothing to prune", so the worktree and its claim stay recorded until the lookup works.
func pruneWorktree(ctx context.Context, w ledger.Worktree) error {
	want := canonicalPath(w.Path)
	for d := filepath.Dir(w.Path); ; d = filepath.Dir(d) {
		if _, err := os.Stat(d); err == nil {
			if done, err := pruneIn(ctx, d, want, w.Path); done || err != nil {
				return err
			}
			break
		}
		if d == filepath.Dir(d) {
			break
		}
	}
	out, err := exec.CommandContext(ctx, "ghq", "list", "--full-path", "--exact", w.Repo).Output() //nolint:gosec // a fixed ghq subcommand
	if err != nil {
		var stderr []byte
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			stderr = ee.Stderr
		}
		return fmt.Errorf("find %s with ghq to prune worktree %s: %w: %s", w.Repo, w.Path, err, stderr)
	}
	lines := strings.Fields(string(out))
	if len(lines) == 0 {
		return nil
	}
	_, err = pruneIn(ctx, lines[0], want, w.Path)
	return err
}

// pruneIn prunes the registration of the worktree at the canonical path want from the repository
// containing dir, and reports whether that repository registered it.
func pruneIn(ctx context.Context, dir, want, path string) (bool, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--git-dir")
	// git translates its messages, and the one below is matched as text.
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	if out, err := cmd.CombinedOutput(); err != nil {
		if strings.Contains(string(out), "not a git repository") {
			return false, nil
		}
		return false, fmt.Errorf("git rev-parse in %s: %w: %s", dir, err, out)
	}
	registered, err := worktreeRegistered(ctx, dir, want)
	if err != nil || !registered {
		return false, err
	}
	if out, err := gitIn(ctx, dir, "worktree", "prune"); err != nil {
		return true, fmt.Errorf("git worktree prune: %w: %s", err, out)
	}
	// prune keeps a locked registration without saying so.
	if registered, err = worktreeRegistered(ctx, dir, want); err != nil {
		return true, err
	}
	if registered {
		return true, fmt.Errorf("git still registers worktree %s after prune; it may be locked (git worktree unlock)", path)
	}
	return true, nil
}

// worktreeRegistered reports whether the repository containing dir registers a worktree at the
// canonical path want.
func worktreeRegistered(ctx context.Context, dir, want string) (bool, error) {
	out, err := gitIn(ctx, dir, "worktree", "list", "--porcelain")
	if err != nil {
		return false, fmt.Errorf("git worktree list in %s: %w: %s", dir, err, out)
	}
	for l := range strings.SplitSeq(out, "\n") {
		if p, ok := strings.CutPrefix(l, "worktree "); ok && canonicalPath(p) == want {
			return true, nil
		}
	}
	return false, nil
}

// canonicalPath resolves symlinks in the longest existing prefix of p, since git reports
// worktree paths resolved (/private/var on macOS) while the recorded path may not be.
func canonicalPath(p string) string {
	p = filepath.Clean(p)
	var rest []string
	for d := p; ; d = filepath.Dir(d) {
		if r, err := filepath.EvalSymlinks(d); err == nil {
			return filepath.Join(append([]string{r}, rest...)...)
		}
		if d == filepath.Dir(d) {
			return p
		}
		rest = append([]string{filepath.Base(d)}, rest...)
	}
}

// worktreeList returns the worktree paths of the repo containing dir.
func worktreeList(ctx context.Context, dir string) map[string]string {
	out, err := gitIn(ctx, dir, "worktree", "list", "--porcelain")
	if err != nil {
		return nil
	}
	m := map[string]string{}
	var path string
	for l := range strings.SplitSeq(out, "\n") {
		if p, ok := strings.CutPrefix(l, "worktree "); ok {
			path = p
			m[path] = ""
		}
		if b, ok := strings.CutPrefix(l, "branch refs/heads/"); ok && path != "" {
			m[path] = b
		}
	}
	return m
}

// --- poll ---

// CommandResult is the result.json norman writes for command and poll steps.
type CommandResult struct {
	OK         bool            `json:"ok"`
	Status     string          `json:"status"`
	ExitCode   int             `json:"exit_code"`
	StdoutTail string          `json:"stdout_tail"`
	StderrTail string          `json:"stderr_tail"`
	Dir        string          `json:"dir"`
	Outputs    json.RawMessage `json:"outputs"`
	// Messages is set on a poll that ended because messages were told to the job.
	Messages []job.Message `json:"messages,omitempty"`
	// Woken is set when a message ended the poll before until returned true.
	Woken bool `json:"woken,omitempty"`
}

func tail(b []byte, n int) string {
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return string(b)
}

// outputsOf expands stdout when it is JSON; otherwise outputs is empty (not a failure).
func outputsOf(stdout []byte) json.RawMessage {
	t := bytes.TrimSpace(stdout)
	if len(t) > 0 && json.Valid(t) {
		return json.RawMessage(t)
	}
	return json.RawMessage("{}")
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

func (s *Server) stepPoll(ctx context.Context, v *job.View, st *job.Step) (bool, error) {
	var a job.CommandArgs
	_ = json.Unmarshal(st.Args, &a)
	// Keyed by attempt, so that a poll run again after a retry checks at once instead of waiting
	// out the interval of the run it replaces.
	key := v.Issue.ID + "/" + strconv.Itoa(st.Seq) + "/" + st.Attempt
	dir := s.Paths.StepDir(v.Issue.ID, st.Seq)
	// A message wakes the poll only once a check has produced outputs, so that a woken poll never
	// hands the workflow outputs that no check made. Until then the first check runs as usual.
	if ms := v.PendingMessages(); a.WakeOnMessage && st.HasPolled && len(ms) > 0 {
		return true, s.finishPollWithMessages(ctx, v, st, key, dir, st.Polled, ms)
	}
	now := s.Now()
	if now.Sub(st.Started) > s.timeout(a.Timeout, s.Cfg.Timeouts.Poll) {
		r := CommandResult{OK: false, Status: "failed", ExitCode: -1, Dir: dir, Outputs: json.RawMessage("{}")}
		_ = writeJSON(filepath.Join(dir, "result.json"), r)
		return true, s.finishStep(ctx, v, st, "failed", r, "poll timed out", nil)
	}
	every := s.timeout(a.Every, config.Duration(time.Minute))
	s.mu.Lock()
	last, seen := s.pollLast[key]
	s.mu.Unlock()
	if seen && now.Sub(last) < every {
		return false, nil
	}
	s.mu.Lock()
	s.pollLast[key] = now
	s.mu.Unlock()

	stdout, stderr, ok, err := s.pollCheck(ctx, v, a)
	if err != nil || !ok {
		return false, err
	}
	outputs := outputsOf(stdout.Bytes())
	until, err := s.evalUntil(ctx, v, st, outputs, nil)
	if err != nil || until == nil {
		return false, err
	}
	if *until {
		r := CommandResult{OK: true, Status: "succeeded", ExitCode: 0, StdoutTail: tail(stdout.Bytes(), 4000), StderrTail: tail(stderr.Bytes(), 4000), Dir: dir, Outputs: outputs}
		if a.WakeOnMessage {
			// A message told while the check ran would otherwise be accepted and never delivered.
			// A failed read leaves the step in flight so that the next pass retries the delivery.
			fresh, err := job.Load(ctx, s.L, v.Issue.ID)
			if err != nil {
				return false, err
			}
			if ms := fresh.PendingMessages(); len(ms) > 0 {
				r.Messages = ms
			}
		}
		if err := writeJSON(filepath.Join(dir, "result.json"), r); err != nil {
			return false, err
		}
		s.mu.Lock()
		delete(s.pollLast, key)
		s.mu.Unlock()
		return true, s.finishStep(ctx, v, st, "succeeded", r, "", nil)
	}
	if !st.HasPolled || !jsonEqual(st.Polled, outputs) {
		_, err := ops.Emit(ctx, s.L, v.Ref, ledger.CommitOptions{}, ledger.EvStepPolled, v.Issue.ID, v.Issue.Subject,
			job.PolledData{Seq: st.Seq, Outputs: outputs}, nil)
		return false, err
	}
	return false, nil
}

// pollCheck runs one check of a poll. ok is false when the command failed, and the check is
// tried again at the next interval.
func (s *Server) pollCheck(ctx context.Context, v *job.View, a job.CommandArgs) (stdout, stderr *bytes.Buffer, ok bool, err error) {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(cctx, a.Argv[0], a.Argv[1:]...) //nolint:gosec // running the workflow's poll command is the point
	cmd.Dir = s.cwd(v, a.Cwd)
	if err := os.MkdirAll(cmd.Dir, 0o755); err != nil {
		return nil, nil, false, err
	}
	stdout, stderr = &bytes.Buffer{}, &bytes.Buffer{}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		s.logf(slog.LevelWarn, "poll check failed; will retry", "job", ledger.ShortID(v.Issue.ID), "err", err, "stderr", tail(stderr.Bytes(), 300))
		return stdout, stderr, false, nil
	}
	return stdout, stderr, true, nil
}

// evalUntil replays the workflow up to the step in flight and evaluates its until with probe.
// A nil result with a nil error means the job was failed.
func (s *Server) evalUntil(ctx context.Context, v *job.View, st *job.Step, probe json.RawMessage, guard func(*ledger.Tx) error) (*bool, error) {
	b, err := s.Loader.Load(ctx, v.Issue.WorkflowRev, v.Issue.Workflow)
	if err != nil {
		return nil, s.failJobGuarded(ctx, v, job.FailedData{Reason: err.Error()}, guard)
	}
	env, err := s.env(ctx, v)
	if err != nil {
		return nil, err
	}
	out := workflow.Replay(ctx, s.Engine, b, env, v.StartedAt, v.Records(), probe)
	if out.Err != nil {
		_, mismatch := errors.AsType[*workflow.MismatchError](out.Err)
		return nil, s.failJobGuarded(ctx, v, job.FailedData{Reason: out.Err.Error(), Thrown: !mismatch}, guard)
	}
	if out.Next == nil || out.Next.Seq != st.Seq || out.Next.Until == nil {
		return nil, s.failJobGuarded(ctx, v, job.FailedData{Reason: "replay did not reach the " + st.Kind + " in flight"}, guard)
	}
	return out.Next.Until, nil
}

// finishPollWithMessages ends a poll that was woken by messages. outputs is the last check's.
func (s *Server) finishPollWithMessages(ctx context.Context, v *job.View, st *job.Step, key, dir string, outputs json.RawMessage, ms []job.Message) error {
	r := CommandResult{OK: true, Status: "succeeded", Dir: dir, Outputs: outputs, Messages: ms, Woken: true}
	if err := writeJSON(filepath.Join(dir, "result.json"), r); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.pollLast, key)
	s.mu.Unlock()
	return s.finishStep(ctx, v, st, "succeeded", r, "", nil)
}

func jsonEqual(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	xa, _ := json.Marshal(x)
	ya, _ := json.Marshal(y)
	return bytes.Equal(xa, ya)
}

// --- command ---

// shellQuote quotes one argument for POSIX shells.
func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("-_./=:@%+,", r)
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// runScript is executed by bash regardless of the pane's shell. Output is tee'd with process
// substitution so $? stays the command's status. Process substitutions finish asynchronously, so
// each tee chain touches a marker when done and the script waits for both before writing
// exit_code, a reader that sees exit_code also sees complete log files. (Waiting on $! for a
// process substitution needs bash 4.4, and macOS ships bash 3.2.)
func runScript(dir, cwd, attempt string, argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = shellQuote(a)
	}
	d := shellQuote(dir)
	return fmt.Sprintf(`#!/bin/bash
# attempt: %s
d=%s
rm -f "$d/exit_code" "$d/.out.done" "$d/.err.done"
cd %s || { echo 127 > "$d/exit_code.tmp"; mv "$d/exit_code.tmp" "$d/exit_code"; echo "__exit=127"; exit 0; }
%s > >(tee "$d/stdout.log" | tee -a "$d/output.log"; : > "$d/.out.done") 2> >(tee "$d/stderr.log" | tee -a "$d/output.log" >&2; : > "$d/.err.done")
code=$?
while [ ! -e "$d/.out.done" ] || [ ! -e "$d/.err.done" ]; do sleep 0.05; done
echo "$code" > "$d/exit_code.tmp" && mv "$d/exit_code.tmp" "$d/exit_code"
echo "__exit=$code"
`, attempt, d, shellQuote(cwd), strings.Join(q, " "))
}

func (s *Server) stepCommand(ctx context.Context, v *job.View, st *job.Step) (bool, error) {
	var a job.CommandArgs
	_ = json.Unmarshal(st.Args, &a)
	dir := s.Paths.StepDir(v.Issue.ID, st.Seq)
	if len(st.Deliveries) == 0 {
		// A crash between sending and recording, output next to this attempt's run.sh shows that
		// it ran. Files from an earlier attempt (before a retry) are removed. Not compared by
		// modification time, because the step's start comes from a commit time in whole seconds
		// and a retry within the same second would take the old exit code for its own.
		if ranAttempt(dir, st.Attempt) {
			return false, s.deliver(ctx, v, st, v.CommandPane(), job.DeliverCommand, false, nil)
		}
		for _, f := range []string{"exit_code", "stdout.log", "stderr.log", "output.log", "result.json"} {
			_ = os.Remove(filepath.Join(dir, f))
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return false, err
		}
		cwd := s.cwd(v, a.Cwd)
		_ = os.MkdirAll(cwd, 0o755)
		script := filepath.Join(dir, "run.sh")
		if err := os.WriteFile(script, []byte(runScript(dir, cwd, st.Attempt, a.Argv)), 0o600); err != nil {
			return false, err
		}
		pane := v.CommandPane()
		created := false
		if pane != "" {
			if _, ok := s.paneAlive(ctx, pane); !ok {
				pane = ""
			}
		}
		var tab string
		if pane == "" {
			var err error
			pane, tab, err = s.newPane(ctx, v, s.Paths.JobDir(v.Issue.ID), herdr.AgentName(ledger.ShortID(v.Issue.ID), "cmd"))
			if err != nil {
				return false, err
			}
			created = true
		}
		if err := s.H.RunInPane(ctx, pane, "bash "+shellQuote(script)); err != nil {
			return false, err
		}
		go s.waitExit(ctx, pane)
		return false, s.deliver(ctx, v, st, pane, job.DeliverCommand, false, func(is *ledger.Issue) {
			if created {
				addPane(is, pane)
			}
			if tab != "" {
				is.Tab = tab
			}
		})
	}
	if b, err := os.ReadFile(filepath.Join(dir, "exit_code")); err == nil {
		code, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		stdout, _ := os.ReadFile(filepath.Join(dir, "stdout.log"))
		stderr, _ := os.ReadFile(filepath.Join(dir, "stderr.log"))
		r := CommandResult{OK: code == 0, Status: "succeeded", ExitCode: code, StdoutTail: tail(stdout, 4000), StderrTail: tail(stderr, 4000), Dir: dir, Outputs: outputsOf(stdout)}
		reason := ""
		if code != 0 {
			r.Status = "failed"
			reason = fmt.Sprintf("exit code %d", code)
		}
		if err := writeJSON(filepath.Join(dir, "result.json"), r); err != nil {
			return false, err
		}
		return true, s.finishStep(ctx, v, st, r.Status, r, reason, nil)
	}
	if s.Now().Sub(st.Started) > s.timeout(a.Timeout, s.Cfg.Timeouts.Command) {
		if p := st.Pane(); p != "" {
			_ = s.H.PaneSendKeys(ctx, p, []string{"ctrl+c"})
		}
		r := CommandResult{OK: false, Status: "failed", ExitCode: -1, Dir: dir, Outputs: json.RawMessage("{}")}
		_ = writeJSON(filepath.Join(dir, "result.json"), r)
		return true, s.finishStep(ctx, v, st, "failed", r, "command timed out", nil)
	}
	return false, nil
}

// waitExit only wakes the loop when the command prints its marker; the result is read from
// files.
func (s *Server) waitExit(ctx context.Context, pane string) {
	if _, err := s.H.WaitOutput(ctx, pane, `__exit=\d+`, 24*time.Hour); err == nil {
		s.Wake()
	}
}

// ranAttempt reports whether the command of this attempt was started, its run.sh names the
// attempt and it left output.
func ranAttempt(dir, attempt string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "run.sh"))
	if err != nil || !strings.Contains(string(b), "\n# attempt: "+attempt+"\n") {
		return false
	}
	for _, f := range []string{"exit_code", "output.log"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			return true
		}
	}
	return false
}

func addPane(is *ledger.Issue, pane string) {
	if slices.Contains(is.Panes, pane) {
		return
	}
	is.Panes = append(is.Panes, pane)
}

// deliver commits step.delivered after something reached a pane.
func (s *Server) deliver(ctx context.Context, v *job.View, st *job.Step, pane, kind string, launched bool, mutate func(*ledger.Issue)) error {
	d := job.DeliveredData{Seq: st.Seq, Attempt: st.Attempt, Pane: pane, Launched: launched, Kind: kind}
	_, err := ops.Emit(ctx, s.L, v.Ref, ledger.CommitOptions{}, ledger.EvStepDelivered, v.Issue.ID, v.Issue.Subject, d, func(tx *ledger.Tx, is *ledger.Issue) error {
		if mutate != nil {
			mutate(is)
		}
		return tx.PutIssue(is)
	})
	return err
}

// paneAlive returns the agent in a pane; ok is false when the pane is gone.
func (s *Server) paneAlive(ctx context.Context, pane string) (herdr.Agent, bool) {
	a, alive, _ := s.lookupPane(ctx, pane)
	return a, alive
}

// lookupPane is paneAlive that also says when Herdr could not be asked, so that a caller for
// whom "gone" has consequences does not mistake a failed lookup for it.
func (s *Server) lookupPane(ctx context.Context, pane string) (herdr.Agent, bool, error) {
	a, ok, gerr := s.H.GetAgent(ctx, pane)
	if gerr == nil && ok {
		return a, true, nil
	}
	panes, err := s.H.ListPanes(ctx, "")
	if err != nil {
		return herdr.Agent{}, false, err
	}
	for _, p := range panes {
		if p.PaneID == pane {
			// A pane listing cannot tell a pending launch, so the failed agent lookup is kept:
			// the pane is there, but whether claude is coming up in it is unknown.
			return herdr.Agent{PaneID: p.PaneID, TabID: p.TabID, WorkspaceID: p.WorkspaceID, Kind: p.Agent, Status: p.Status}, true, gerr
		}
	}
	return herdr.Agent{}, false, nil
}

// newPane opens a pane for the job, the root pane of a new tab when the job has no live tab,
// otherwise a split in its tab. The factory workspace is found through the tabs of running jobs
// (never by its label) and created when there is none.
func (s *Server) newPane(ctx context.Context, v *job.View, cwd, name string) (pane, newTab string, err error) {
	is := v.Issue
	_ = os.MkdirAll(cwd, 0o755)
	if is.Tab != "" {
		if _, ok, _ := s.H.GetTab(ctx, is.Tab); ok {
			var live []string
			for _, p := range is.Panes {
				if a, ok := s.paneAlive(ctx, p); ok && a.TabID == is.Tab {
					live = append(live, p)
				}
			}
			if len(live) > 0 {
				target, dir := s.splitTarget(ctx, live)
				pane, err = s.H.SplitPane(ctx, target, dir, cwd, nil)
				if err == nil {
					_ = s.H.RenamePane(ctx, pane, name)
					s.subscribePane(ctx, pane)
				}
				return pane, "", err
			}
		}
	}
	label := ledger.ShortID(is.ID)
	if is.Subject != "" {
		label += " " + is.Subject
	} else if len(is.Worktrees) > 0 {
		label += " " + is.Worktrees[0].Branch
	}
	ws := s.factoryWorkspace(ctx, is.ID)
	var tab string
	if ws == "" {
		_, tab, pane, err = s.H.CreateWorkspace(ctx, "norman", cwd, nil)
	} else {
		tab, pane, err = s.H.CreateTab(ctx, ws, label, cwd, nil)
	}
	if err != nil {
		return "", "", err
	}
	_ = s.H.RenamePane(ctx, pane, name)
	s.subscribePane(ctx, pane)
	return pane, tab, nil
}

// splitTarget picks which of the job's live panes to split, and how, so that the panes of a tab
// stay about the same size. Without a layout it splits the first one to the right, which is
// still a working pane, only an unbalanced one.
func (s *Server) splitTarget(ctx context.Context, live []string) (string, herdr.SplitDirection) {
	layout, err := s.H.PaneLayout(ctx, live[0])
	if err != nil {
		s.Log.Warn("pane layout", "pane", live[0], "err", err)
		return live[0], herdr.SplitRight
	}
	return largestPane(layout, live)
}

// largestPane returns the live pane with the largest area, the earliest of live on a tie, and
// the direction to split it. A terminal cell is about twice as tall as it is wide, so a pane more
// than twice as wide as tall is split right and any other down, which keeps the halves closest to
// square. The other direction is taken when only it keeps every pane at least half the size of
// the largest: an odd width or height leaves one half a cell short, and on a pane at the 2x
// threshold that can tip the preferred split below half.
func largestPane(layout []herdr.PaneRect, live []string) (string, herdr.SplitDirection) {
	var rects []herdr.PaneRect
	for _, p := range live {
		for _, r := range layout {
			if r.PaneID == p {
				rects = append(rects, r)
			}
		}
	}
	if len(rects) == 0 {
		return live[0], herdr.SplitRight
	}
	t := 0
	for i, r := range rects {
		if area(r) > area(rects[t]) {
			t = i
		}
	}
	target := rects[t]
	pref, alt := herdr.SplitDown, herdr.SplitRight
	if target.Width > 2*target.Height {
		pref, alt = alt, pref
	}
	minRest, maxRest := -1, 0
	for i, r := range rects {
		if i == t {
			continue
		}
		if minRest < 0 || area(r) < minRest {
			minRest = area(r)
		}
		maxRest = max(maxRest, area(r))
	}
	// balance is the smallest pane over the largest after the split, compared as a fraction
	// small/large without dividing.
	balance := func(dir herdr.SplitDirection) (small, large int) {
		w, h := target.Width, target.Height
		lo, hi := (w/2)*h, (w-w/2)*h
		if dir == herdr.SplitDown {
			lo, hi = w*(h/2), w*(h-h/2)
		}
		small, large = lo, max(hi, maxRest)
		if minRest >= 0 {
			small = min(small, minRest)
		}
		return small, large
	}
	ps, pl := balance(pref)
	as, al := balance(alt)
	if 2*ps < pl && 2*as >= al {
		return target.PaneID, alt
	}
	return target.PaneID, pref
}

func area(r herdr.PaneRect) int { return r.Width * r.Height }

func (s *Server) factoryWorkspace(ctx context.Context, except string) string {
	issues, err := s.L.ListIssues(ctx)
	if err != nil {
		return ""
	}
	for _, is := range issues {
		if is.Tab == "" || is.ID == except {
			continue
		}
		if t, ok, _ := s.H.GetTab(ctx, is.Tab); ok {
			return t.WorkspaceID
		}
	}
	return ""
}
