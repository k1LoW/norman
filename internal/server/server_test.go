package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/k1LoW/norman/internal/config"
	"github.com/k1LoW/norman/internal/gitx"
	"github.com/k1LoW/norman/internal/herdr"
	"github.com/k1LoW/norman/internal/hooks"
	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

type env struct {
	t     *testing.T
	ctx   context.Context //nostyle:contexts
	l     *ledger.Ledger
	fake  *herdr.Fake
	srv   *Server
	state string
	// reply decides what the fake claude writes for a prompt.
	reply func(dir, prompt string) any
}

// emptyLedger is a ledger just after ledger.Init, which runs about 20 git commands. Every test
// starts from a copy of it.
var emptyLedger string

func TestMain(m *testing.M) {
	os.Exit(func() int {
		dir, err := os.MkdirTemp("", "norman-server-test-*")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer os.RemoveAll(dir)
		// newEnv sets these for each test, too late for the ledger made here.
		os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
		emptyLedger = filepath.Join(dir, "ledger.git")
		l, err := ledger.Init(context.Background(), emptyLedger, "/bin/true", time.Now())
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		l.Repo.Close()
		return m.Run()
	}())
}

func newLedger(ctx context.Context, path string) (*ledger.Ledger, error) {
	if err := os.CopyFS(path, os.DirFS(emptyLedger)); err != nil {
		return nil, err
	}
	// The hooks name the path of their ledger.
	if err := ledger.WriteHooks(path, "/bin/true"); err != nil {
		return nil, err
	}
	return ledger.Open(ctx, path)
}

var resultPathRe = regexp.MustCompile(`(/\S+)/result\.json`)

func newEnv(t *testing.T) *env {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	// A ghq that knows no repository, so tests neither depend on ghq being installed nor see the
	// developer's own repositories. Tests that need another answer put their own first.
	ghqBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(ghqBin, "ghq"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil { //nolint:gosec // a test script
		t.Fatal(err)
	}
	t.Setenv("PATH", ghqBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx := context.Background()
	l, err := newLedger(ctx, filepath.Join(t.TempDir(), "ledger.git"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Repo.Close)
	e := &env{t: t, ctx: ctx, l: l, fake: herdr.NewFake(), state: t.TempDir()}
	e.fake.OnPrompt = func(p *herdr.FakePane, text string) {
		m := resultPathRe.FindStringSubmatch(text)
		if m == nil || e.reply == nil {
			return
		}
		r := e.reply(m[1], text)
		if r == nil {
			return
		}
		b, _ := json.Marshal(r)
		_ = os.WriteFile(filepath.Join(m[1], "result.json"), b, 0o600)
		p.Status = herdr.StatusIdle
	}
	e.fake.OnRun = func(p *herdr.FakePane, text string) {
		out, err := exec.Command("bash", "-c", text).CombinedOutput()
		if err != nil {
			t.Logf("run %q: %v %s", text, err, out)
		}
	}
	cfg := config.Default()
	log := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	e.srv = New(l, cfg, e.state, "/bin/true", e.fake, log)
	e.srv.Grace = 0
	e.srv.NoResult = 0
	e.srv.started = time.Now()
	return e
}

// push writes files to main as a human push would.
func (e *env) push(files map[string]string) {
	e.t.Helper()
	_, err := e.l.Commit(e.ctx, ledger.MainRef, ledger.CommitOptions{}, func(tx *ledger.Tx) error {
		for p, c := range files {
			tx.Put(p, []byte(c))
		}
		tx.SetMessage("add workflow\n")
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) file(workflow, subject string) string {
	e.t.Helper()
	is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: workflow, Subject: subject, Body: "please"})
	if err != nil {
		e.t.Fatal(err)
	}
	return is.ID
}

// passes runs reconcile passes; each pass takes at most one outward action per job, so tests
// run several.
func (e *env) passes(n int) {
	for range n * 3 {
		e.srv.Pass(e.ctx)
	}
}

func (e *env) state_(id string) string {
	is, _, err := e.l.Current(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return is.State
}

const flow = `
import { s, type Workflow } from "norman";
export default function (w: Workflow) {
  const r = w.agent({ label: "count", prompt: "count things", outputs: s.object({ n: s.int() }) });
  const c = w.command(["echo", "{\"n\":" + r.outputs.n + "}"]);
  const ans = w.ask("ship it?", ["yes", "no"]);
  if (ans !== "yes") return;
  w.poll(["echo", "{\"state\":\"MERGED\"}"], { every: "1m", timeout: "1h", state: "external", until: (o: { state: string }) => o.state === "MERGED" });
  w.command(["echo", String((c.outputs as { n: number }).n)]);
}
`

func TestEndToEnd(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/flow/main.ts": flow})
	var gotPrompt, gotDir string
	e.reply = func(dir, prompt string) any {
		gotPrompt, gotDir = prompt, dir
		return map[string]any{"status": "succeeded", "summary": "counted", "outputs": map[string]any{"n": 3}}
	}
	id := e.file("flow", "o/r#7")
	e.passes(3)
	if got := e.state_(id); got != ledger.StateWaiting {
		e.dump(id)
		t.Fatalf("want waiting on ask, got %s", got)
	}
	v, _ := job.Load(e.ctx, e.l, id)
	if len(v.Issue.Panes) != 2 || v.Issue.Tab == "" || len(v.Issue.Sessions) != 1 {
		t.Fatalf("panes/tab/sessions not recorded: %+v", v.Issue)
	}
	// The agent's result and the command's result are in the ledger, logs are not.
	head, _ := e.l.Repo.Resolve(e.ctx, ledger.JobRef(id))
	if ok, _ := e.l.Repo.Exists(e.ctx, head, "jobs/"+id+"/steps/0/result.json"); !ok {
		t.Fatal("agent result.json not committed")
	}
	if ok, _ := e.l.Repo.Exists(e.ctx, head, "jobs/"+id+"/steps/1/stdout.log"); ok {
		t.Fatal("logs must not be committed")
	}
	// The files run.sh uses to hand back the exit code are not committed either.
	for _, f := range []string{"run.sh", "exit_code", ".out.done", ".err.done"} {
		if ok, _ := e.l.Repo.Exists(e.ctx, head, "jobs/"+id+"/steps/1/"+f); ok {
			t.Fatalf("%s must not be committed", f)
		}
	}
	// The prompt sends scratch files to the job directory, which is not committed.
	if jobDir := filepath.Dir(filepath.Dir(gotDir)); !strings.Contains(gotPrompt, "Put scratch files that are not artifacts in "+jobDir+"/") {
		t.Fatalf("prompt does not name the job directory %s for scratch files:\n%s", jobDir, gotPrompt)
	}
	var cmdRes CommandResult
	b, _, _ := e.l.Repo.ReadFile(e.ctx, head, "jobs/"+id+"/steps/1/result.json")
	_ = json.Unmarshal(b, &cmdRes)
	var outs struct{ N int }
	_ = json.Unmarshal(cmdRes.Outputs, &outs)
	if cmdRes.ExitCode != 0 || outs.N != 3 {
		t.Fatalf("command result: %s", b)
	}
	qs := v.OpenQuestions()
	if len(qs) != 1 {
		t.Fatalf("questions: %+v", qs)
	}
	if _, err := ops.Answer(e.ctx, e.l, id, qs[0].QID, "yes"); err == nil {
		// fine
	} else {
		t.Fatal(err)
	}
	if _, err := ops.Answer(e.ctx, e.l, id, qs[0].QID, "no"); err == nil {
		t.Fatal("second answer must be refused")
	}
	e.passes(4)
	if got := e.state_(id); got != ledger.StateDone {
		v, _ := job.Load(e.ctx, e.l, id)
		var kinds []string
		for _, s := range v.Steps {
			kinds = append(kinds, s.Kind)
		}
		t.Fatalf("want done, got %s steps=%v", got, kinds)
	}
	if sha, _ := e.l.Repo.Resolve(e.ctx, ledger.JobRef(id)); sha != "" {
		t.Fatal("job branch should be merged and deleted")
	}
	main, _ := e.l.Repo.Resolve(e.ctx, ledger.MainRef)
	is, err := e.l.IssueAt(e.ctx, main, id)
	if err != nil || !strings.HasPrefix(is.Path, "issues/done/") || len(is.Panes) != 0 {
		t.Fatalf("archived issue: %+v %v", is, err)
	}
	ref, _ := ledger.SubjectClaimRef("flow", "o/r#7")
	if sha, _ := e.l.Repo.Resolve(e.ctx, ref); sha != "" {
		t.Fatal("subject claim must be released")
	}
	if len(e.fake.Panes) != 0 {
		calls, _ := e.fake.Snapshot()
		t.Fatalf("panes not closed: %v", calls)
	}
}

// subjectEcho records what the workflow sees of the subject as the outputs of step 0, then waits
// on a question so the job stays active.
const subjectEcho = `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.command(["echo", JSON.stringify({ subject: w.subject, raw: w.subjectRaw, repo: w.repo === undefined ? "(undefined)" : w.repo })]);
  w.ask("done?", ["yes"]);
}
`

// seenSubject returns w.subject, w.subjectRaw and w.repo as the subjectEcho workflow of job id saw
// them.
func (e *env) seenSubject(id string) (subject, raw, repo string) {
	e.t.Helper()
	head, _ := e.l.Repo.Resolve(e.ctx, ledger.JobRef(id))
	b, _, err := e.l.Repo.ReadFile(e.ctx, head, "jobs/"+id+"/steps/0/result.json")
	if err != nil {
		e.t.Fatal(err)
	}
	var res CommandResult
	var o struct{ Subject, Raw, Repo string }
	if err := json.Unmarshal(b, &res); err != nil {
		e.t.Fatal(err)
	}
	if err := json.Unmarshal(res.Outputs, &o); err != nil {
		e.t.Fatalf("%v: %s", err, b)
	}
	return o.Subject, o.Raw, o.Repo
}

// finish answers the open question of a subjectEcho job and runs it to its end.
func (e *env) finish(id string) {
	e.t.Helper()
	v, _ := job.Load(e.ctx, e.l, id)
	qs := v.OpenQuestions()
	if len(qs) != 1 {
		e.t.Fatalf("questions: %+v", qs)
	}
	if _, err := ops.Answer(e.ctx, e.l, id, qs[0].QID, "yes"); err != nil {
		e.t.Fatal(err)
	}
	e.passes(3)
	if got := e.state_(id); got != ledger.StateDone {
		e.dump(id)
		e.t.Fatalf("want done, got %s", got)
	}
}

func TestFreeFormSubjectHoldsItsClaim(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/subj/main.ts": subjectEcho})
	id := e.file("subj", " ENG-123 ")
	e.passes(3)
	if got := e.state_(id); got != ledger.StateWaiting {
		e.dump(id)
		t.Fatalf("want waiting on ask, got %s", got)
	}
	if s, raw, repo := e.seenSubject(id); s != "ENG-123" || raw != "ENG-123" || repo != "(undefined)" {
		t.Fatalf("w.subject %q, w.subjectRaw %q, w.repo %q", s, raw, repo)
	}
	ref, _ := ledger.SubjectClaimRef("subj", "ENG-123")
	if owner, _, _ := e.l.ClaimOwner(e.ctx, ref); owner != id {
		t.Fatalf("the running job must hold the subject claim: %q", owner)
	}
	if _, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "subj", Subject: "ENG-123", Body: "again"}); err == nil {
		t.Fatal("a second issue for the same workflow and subject must be refused while the first is active")
	}
	e.finish(id)
	if owner, _, _ := e.l.ClaimOwner(e.ctx, ref); owner != "" {
		t.Fatalf("the subject claim must be released when the job is done: %q", owner)
	}
	if _, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "subj", Subject: "ENG-123", Body: "again"}); err != nil {
		t.Fatalf("the subject is free again: %v", err)
	}
}

func TestCommentSubjectIsItsOwnSubject(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/subj/main.ts": subjectEcho})
	url := "https://github.com/o/r/pull/12/files?w=1#issuecomment-45"
	comment := e.file("subj", url)
	pr := e.file("subj", "https://github.com/o/r/pull/12")
	e.passes(3)
	for _, id := range []string{comment, pr} {
		if got := e.state_(id); got != ledger.StateWaiting {
			e.dump(id)
			t.Fatalf("both jobs run at once; %s is %s", id, got)
		}
	}
	if s, raw, repo := e.seenSubject(comment); s != "o/r#12/issuecomment-45" || raw != url || repo != "o/r" {
		t.Fatalf("comment: w.subject %q, w.subjectRaw %q, w.repo %q", s, raw, repo)
	}
	if s, raw, repo := e.seenSubject(pr); s != "o/r#12" || raw != "https://github.com/o/r/pull/12" || repo != "o/r" {
		t.Fatalf("pr: w.subject %q, w.subjectRaw %q, w.repo %q", s, raw, repo)
	}
	refs := map[string]string{}
	for id, subject := range map[string]string{comment: "o/r#12/issuecomment-45", pr: "o/r#12"} {
		ref, _ := ledger.SubjectClaimRef("subj", subject)
		if owner, _, _ := e.l.ClaimOwner(e.ctx, ref); owner != id {
			t.Fatalf("%s must hold %s: %q", subject, ref, owner)
		}
		refs[id] = ref
	}
	if _, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "subj", Subject: "o/r#12/issuecomment-45"}); err == nil {
		t.Fatal("the comment is taken however it is spelled")
	}
	e.finish(comment)
	e.finish(pr)
	for id, ref := range refs {
		if owner, _, _ := e.l.ClaimOwner(e.ctx, ref); owner != "" {
			t.Fatalf("%s: the subject claim must be released: %q", id, owner)
		}
	}
}

func TestOrgDiscussionIsNotARepository(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/subj/main.ts": subjectEcho})
	url := "https://github.com/orgs/community/discussions/5#discussioncomment-9"
	id := e.file("subj", url)
	e.passes(3)
	if got := e.state_(id); got != ledger.StateWaiting {
		e.dump(id)
		t.Fatalf("want waiting on ask, got %s", got)
	}
	if s, raw, repo := e.seenSubject(id); s != url || raw != url || repo != "(undefined)" {
		t.Fatalf("w.subject %q, w.subjectRaw %q, w.repo %q", s, raw, repo)
	}
}

func TestPlainSubjectLeavesSubjectRawOut(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/subj/main.ts": subjectEcho})
	id := e.file("subj", "o/r#12")
	is, _, err := e.l.Current(e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if is.SubjectRaw != "" {
		t.Fatalf("subject_raw %q must be left out for a subject given normalized", is.SubjectRaw)
	}
	e.passes(3)
	if s, raw, repo := e.seenSubject(id); s != "o/r#12" || raw != "o/r#12" || repo != "o/r" {
		t.Fatalf("w.subject %q, w.subjectRaw %q, w.repo %q", s, raw, repo)
	}
}

func TestPreReceiveRejectsSubjectRawThatIsNotTheSubject(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/subj/main.ts": subjectEcho})
	for _, tt := range []struct{ subject, raw string }{
		{"", "https://github.com/o/r/pull/12"},
		{"o/r#12", "https://github.com/evil/other/pull/9"},
	} {
		is := &ledger.Issue{ID: uuid.NewString(), Workflow: "subj", Subject: tt.subject, SubjectRaw: tt.raw, State: ledger.StateQueued, Body: "x\n"}
		b, err := is.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		old, _ := e.l.Repo.Resolve(e.ctx, ledger.MainRef)
		head, err := e.l.Commit(e.ctx, ledger.MainRef, ledger.CommitOptions{}, func(tx *ledger.Tx) error {
			tx.Put(ledger.IssuePath(is.ID), b)
			ev, err := ledger.NewEvent(ledger.EvIssueCreated, is.ID, tt.subject, map[string]any{
				"request": "x", "workflow": "subj", "subject": tt.subject, "created_by": "human",
			})
			if err != nil {
				return err
			}
			tx.SetEvent(ev)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		err = hooks.PreReceive(e.ctx, e.l.Repo, []hooks.RefUpdate{{Old: old, New: head, Ref: ledger.MainRef}}, func(string) {})
		if err == nil || !strings.Contains(err.Error(), "subject_raw") {
			t.Errorf("subject %q, subject_raw %q: want the push rejected, got %v", tt.subject, tt.raw, err)
		}
		if err := e.l.Repo.UpdateRef(e.ctx, ledger.MainRef, old, head); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNeedsHumanAndAskBack(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ prompt: "work" }); }`})
	turn := 0
	e.reply = func(dir, prompt string) any {
		turn++
		switch turn {
		case 1:
			return map[string]any{"status": "needs_human", "summary": "?", "questions": []any{
				map[string]any{"question": "which way?", "options": []any{map[string]any{"label": "A", "recommended": true}, map[string]any{"label": "B"}}},
			}}
		case 2:
			if !strings.Contains(prompt, "asks back about") {
				t.Errorf("turn 2 should be the ask-back: %s", prompt)
			}
			return map[string]any{"status": "needs_human", "summary": "?", "questions": []any{map[string]any{"question": "A or B, now with facts?"}}}
		default:
			if !strings.Contains(prompt, "B") {
				t.Errorf("answer prompt lacks the answer: %s", prompt)
			}
			return map[string]any{"status": "succeeded", "summary": "done"}
		}
	}
	id := e.file("one", "")
	e.passes(3)
	if e.state_(id) != ledger.StateWaiting {
		t.Fatalf("want waiting, got %s", e.state_(id))
	}
	if err := ops.AskBack(e.ctx, e.l, id, "q1", "why A?"); err != nil {
		t.Fatal(err)
	}
	e.passes(3)
	v, _ := job.Load(e.ctx, e.l, id)
	open := v.OpenQuestions()
	if len(open) != 1 || open[0].QID != "q2" || !v.Question("q1").Replaced {
		e.dump(id)
		t.Fatalf("ask-back should replace q1 with q2: %+v", open)
	}
	if !strings.Contains(v.Issue.Body, "replaced after asking back") || !strings.Contains(v.Issue.Body, "asked back. why A?") {
		t.Fatalf("body:\n%s", v.Issue.Body)
	}
	if _, err := ops.Answer(e.ctx, e.l, id, "q2", "B"); err != nil {
		t.Fatal(err)
	}
	e.passes(4)
	if e.state_(id) != ledger.StateDone {
		t.Fatalf("want done, got %s", e.state_(id))
	}
	if turn != 3 {
		t.Fatalf("claude turns: %d", turn)
	}
	// The needs_human results were moved aside before each delivery.
	if _, err := os.Stat(filepath.Join(e.state, "jobs", id, "steps", "0", "result.1.json")); err != nil {
		t.Fatal("result.json was not archived")
	}
}

func TestStepFailureFailsJobAndRetry(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/f/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.command(["true"]);
  w.command(["sh", "-c", "test -e " + String(w.params.flag)]);
}`})
	flag := filepath.Join(t.TempDir(), "flag")
	is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "f", Params: map[string]any{"flag": flag}, Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	e.passes(4)
	if e.state_(is.ID) != ledger.StateFailed {
		t.Fatalf("want failed, got %s", e.state_(is.ID))
	}
	_ = os.WriteFile(flag, nil, 0o600)
	if err := ops.Retry(e.ctx, e.l, is.ID); err != nil {
		t.Fatal(err)
	}
	e.passes(4)
	if e.state_(is.ID) != ledger.StateDone {
		e.dump(is.ID)
		t.Fatalf("want done after retry, got %s", e.state_(is.ID))
	}
	evs, _ := e.l.JobEvents(e.ctx, is.ID)
	started := 0
	for _, ev := range evs {
		if ev.Type == ledger.EvStepStarted {
			started++
		}
	}
	if started != 3 {
		t.Fatalf("the succeeded step must come from the record, not run again: %d step.started", started)
	}
}

func TestRetryRunsAgainTheStepsAfterACaughtFailure(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/f/main.ts": `
import { fail, type Workflow } from "norman";
export default function (w: Workflow) {
  w.command(["true"]);
  try {
    w.command(["sh", "-c", "test -e " + String(w.params.flag)]);
  } catch (e) {
    w.command(["true"], { label: "hand off", allowFailure: true });
    fail("handed off");
  }
}`})
	flag := filepath.Join(t.TempDir(), "flag")
	is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "f", Params: map[string]any{"flag": flag}, Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	e.passes(4)
	if e.state_(is.ID) != ledger.StateFailed {
		t.Fatalf("want failed, got %s", e.state_(is.ID))
	}
	_ = os.WriteFile(flag, nil, 0o600)
	if err := ops.Retry(e.ctx, e.l, is.ID); err != nil {
		t.Fatal(err)
	}
	e.passes(4)
	if e.state_(is.ID) != ledger.StateDone {
		e.dump(is.ID)
		t.Fatalf("want done after retry, got %s", e.state_(is.ID))
	}
	evs, _ := e.l.JobEvents(e.ctx, is.ID)
	started := 0
	for _, ev := range evs {
		if ev.Type == ledger.EvStepStarted {
			started++
		}
	}
	if started != 4 {
		t.Fatalf("only the failed step must run again, after the first run's 3 steps: %d step.started", started)
	}
}

func TestWorkflowLoopsUntilATime(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/until/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  const end = new Date(String(w.params.until));
  while (new Date() < end) {
    w.command(["sleep", "1"]);
  }
}`})
	until := time.Now().Add(6 * time.Second).Format(time.RFC3339)
	is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "until", Params: map[string]any{"until": until}})
	if err != nil {
		t.Fatal(err)
	}
	// The clock moves to each recorded step's commit time, so the loop ends once a step finishes
	// past the deadline.
	for range 40 {
		e.passes(1)
		if e.state_(is.ID) == ledger.StateDone {
			break
		}
	}
	if got := e.state_(is.ID); got != ledger.StateDone {
		e.dump(is.ID)
		t.Fatalf("want done after the deadline, got %s", got)
	}
	evs, _ := e.l.JobEvents(e.ctx, is.ID)
	started := 0
	for _, ev := range evs {
		if ev.Type == ledger.EvStepStarted {
			started++
		}
	}
	if started < 2 || started > 8 {
		t.Fatalf("want the loop to run a few times before the deadline, got %d steps", started)
	}
}

func TestServerRelaysMainToTheMirror(t *testing.T) {
	e := newEnv(t)
	gh := filepath.Join(t.TempDir(), "gh.git")
	if out, err := exec.Command("git", "init", "--quiet", "--bare", gh).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if err := e.l.SetMirror(e.ctx, gh); err != nil {
		t.Fatal(err)
	}
	relayed := func() bool {
		head, _ := e.l.Repo.Resolve(e.ctx, ledger.MainRef)
		got, _ := e.l.MirrorHead(e.ctx)
		return got == head
	}
	waitRelay := func(what string) {
		t.Helper()
		for range 100 {
			e.srv.syncMirror(e.ctx)
			if relayed() {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("main was not relayed after %s", what)
	}
	waitRelay("setting the mirror")
	// norman's own commit (filing an issue) reaches the mirror too.
	if _, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "adhoc", Body: "x"}); err != nil {
		t.Fatal(err)
	}
	waitRelay("filing an issue")
	if d := e.srv.Board(e.ctx); d.Mirror != gh || d.MirrorErr != "" {
		t.Fatalf("board mirror %q err %q", d.Mirror, d.MirrorErr)
	}

	// A new mirror gets main even though main has not moved since the last relay, and even
	// after it was first unreachable.
	gh2 := filepath.Join(t.TempDir(), "gh2.git")
	if err := e.l.SetMirror(e.ctx, gh2); err != nil {
		t.Fatal(err)
	}
	for range 100 {
		e.srv.syncMirror(e.ctx)
		e.srv.mu.Lock()
		failed := e.srv.mirror.err != "" && !e.srv.mirror.running
		e.srv.mu.Unlock()
		if failed {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if out, err := exec.Command("git", "init", "--quiet", "--bare", gh2).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	e.srv.mu.Lock()
	e.srv.mirror.tried = time.Time{} // skip the retry wait
	e.srv.mu.Unlock()
	waitRelay("switching to a mirror that came up late")
}

func TestAskHookAndStopHook(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ prompt: "work" }); }`})
	e.reply = func(dir, prompt string) any { return nil } // claude keeps working
	id := e.file("one", "")
	e.passes(2)
	v, _ := job.Load(e.ctx, e.l, id)
	sid := v.Issue.Sessions[0]

	var out bytes.Buffer
	in := `{"session_id":"` + sid + `","stop_hook_active":false}`
	if err := hooks.Stop(e.ctx, e.l, e.state, strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"decision":"block"`) {
		t.Fatalf("stop without result must block: %s", out.String())
	}

	out.Reset()
	ask := `{"session_id":"` + sid + `","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"merge?","header":"merge","options":[{"label":"yes","description":"go"},{"label":"no"}],"multiSelect":false}]}}`
	changed, err := hooks.Ask(e.ctx, e.l, e.state, strings.NewReader(ask), &out)
	if err != nil || !changed || !strings.Contains(out.String(), `"permissionDecision":"deny"`) {
		t.Fatalf("ask hook: %v %v %s", changed, err, out.String())
	}
	if e.state_(id) != ledger.StateWaiting {
		t.Fatal("ask hook should put the issue in waiting")
	}
	// Right after the takeover the stop must pass, or claude asks the same question again.
	out.Reset()
	if err := hooks.Stop(e.ctx, e.l, e.state, strings.NewReader(in), &out); err != nil || out.Len() != 0 {
		t.Fatalf("stop after takeover must pass: %v %s", err, out.String())
	}
	// The server leaves a waiting agent alone.
	for _, p := range e.fake.Panes {
		p.Status = herdr.StatusIdle
	}
	e.passes(2)
	v, _ = job.Load(e.ctx, e.l, id)
	if len(v.Questions) != 1 {
		t.Fatalf("the idle agent must not be turned into another question: %d", len(v.Questions))
	}
}

func TestResumeWhenClaudeIsGone(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ prompt: "work" }); }`})
	e.reply = func(dir, prompt string) any { return nil }
	id := e.file("one", "")
	e.passes(2)
	v, _ := job.Load(e.ctx, e.l, id)
	pane := v.Issue.Panes[0]
	sid := v.Issue.Sessions[0]
	e.fake.ExitAgent(pane)
	// A new server (as after a restart) picks the job up.
	e.srv = New(e.l, config.Default(), e.state, "/bin/true", e.fake, e.srv.Log)
	e.srv.Grace = 0
	e.srv.NoResult = 0
	e.passes(1)
	v, _ = job.Load(e.ctx, e.l, id)
	if len(v.Issue.Panes) != 2 {
		t.Fatalf("resume should open a new pane: %v", v.Issue.Panes)
	}
	np := e.fake.Panes[v.Issue.Panes[1]]
	if np == nil || len(np.Args) < 2 || np.Args[0] != "--resume" || np.Args[1] != sid {
		t.Fatalf("expected claude --resume %s, got %+v", sid, np)
	}
}

var _ = gitx.ZeroSHA

func (e *env) dump(id string) {
	evs, _ := e.l.JobEvents(e.ctx, id)
	for _, ev := range evs {
		e.t.Logf("%s %s", ev.Type, string(ev.Data))
	}
	is, _, _ := e.l.Current(e.ctx, id)
	b, _ := is.Marshal()
	e.t.Logf("%s", b)
}

const oneAgent = `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ prompt: "work", timeout: "1h" }); }`

func TestBlockedBecomesQuestion(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.fake.OnStart = func(p *herdr.FakePane, _ []string) {
		p.Status, p.Screen = herdr.StatusBlocked, "Do you trust the files in this folder?"
	}
	id := e.file("one", "")
	e.passes(2)
	v, _ := job.Load(e.ctx, e.l, id)
	qs := v.OpenQuestions()
	if v.Issue.State != ledger.StateWaiting || len(qs) != 1 || qs[0].Source != "blocked" || !strings.Contains(qs[0].Question.Question, "trust") {
		e.dump(id)
		t.Fatalf("blocked must become a question")
	}
	if len(v.Issue.Panes) != 1 {
		t.Fatalf("one pane expected: %v", v.Issue.Panes)
	}
}

func TestStartFailureDoesNotLeakPanes(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.fake.StartErr = &herdr.APIError{Method: "agent.start", Code: "spawn_failed", Message: "boom"}
	id := e.file("one", "")
	e.passes(3)
	if e.state_(id) != ledger.StateFailed {
		e.dump(id)
		t.Fatalf("want failed, got %s", e.state_(id))
	}
	calls, _ := e.fake.Snapshot()
	starts := 0
	for _, c := range calls {
		if strings.HasPrefix(c, "agent.start") {
			starts++
		}
	}
	if starts != 1 {
		t.Fatalf("claude was started %d times", starts)
	}
}

func TestAgentTimeout(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return nil } // working forever
	e.fake.OnKeys = func(p *herdr.FakePane, keys []string) {
		if strings.Join(keys, " ") == "ctrl+c ctrl+c" {
			p.Kind, p.Name, p.Status = "", "", herdr.StatusUnknown // claude exits
		}
	}
	id := e.file("one", "")
	e.passes(2)
	now := time.Now()
	e.srv.Now = func() time.Time { return now.Add(2 * time.Hour) }
	e.passes(1)
	e.srv.Now = func() time.Time { return now.Add(2*time.Hour + 5*time.Second) }
	e.passes(2)
	if e.state_(id) != ledger.StateFailed {
		e.dump(id)
		t.Fatalf("want failed, got %s", e.state_(id))
	}
	calls, _ := e.fake.Snapshot()
	joined := strings.Join(calls, "\n")
	if !strings.Contains(joined, "[esc]") || !strings.Contains(joined, "[ctrl+c ctrl+c]") {
		t.Fatalf("timeout must interrupt, then end claude: %v", calls)
	}
	if strings.Contains(joined, "pane.close") || strings.Count(joined, "agent.start") != 1 {
		t.Fatalf("a claude that exited is neither closed nor resumed: %v", calls)
	}
}

func TestResultWrittenInTimeIsKeptWhenJudgedLate(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return map[string]any{"status": "succeeded", "summary": "ok"} }
	id := e.file("one", "")
	for range 30 {
		calls, _ := e.fake.Snapshot()
		if strings.Contains(strings.Join(calls, "\n"), "agent.prompt") {
			break
		}
		e.srv.Pass(e.ctx)
	}
	// The server was stopped after claude wrote its result and is judging it past the timeout.
	now := time.Now()
	e.srv.Now = func() time.Time { return now.Add(2 * time.Hour) }
	e.passes(2)
	calls, _ := e.fake.Snapshot()
	if e.state_(id) != ledger.StateDone || strings.Contains(strings.Join(calls, "\n"), "[esc]") {
		e.dump(id)
		t.Fatalf("a result written in time is not a timeout: %s %v", e.state_(id), calls)
	}
}

func TestResultInTimeDoesNotStopAnEndingAlreadyStarted(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	// claude writes its result in time but keeps working.
	e.reply = func(dir, prompt string) any {
		_ = os.WriteFile(filepath.Join(dir, "result.json"), []byte(`{"status":"succeeded","summary":"ok"}`), 0o600)
		return nil
	}
	e.fake.OnKeys = func(p *herdr.FakePane, keys []string) {
		switch strings.Join(keys, " ") {
		case "esc":
			p.Status = herdr.StatusIdle
		case "ctrl+c ctrl+c":
			p.Kind, p.Name, p.Status = "", "", herdr.StatusUnknown
		}
	}
	id := e.file("one", "")
	e.passes(2)
	now := time.Now()
	e.srv.Now = func() time.Time { return now.Add(2 * time.Hour) }
	e.passes(1)
	// The server restarts after the Esc, with claude now idle.
	e.srv.mu.Lock()
	clear(e.srv.interrupted)
	clear(e.srv.exiting)
	e.srv.mu.Unlock()
	for _, d := range []time.Duration{2*time.Hour + 10*time.Second, 2*time.Hour + 15*time.Second, 2*time.Hour + 16*time.Second} {
		e.srv.Now = func() time.Time { return now.Add(d) }
		e.passes(1)
	}
	calls, _ := e.fake.Snapshot()
	if e.state_(id) != ledger.StateFailed || !strings.Contains(strings.Join(calls, "\n"), "[ctrl+c ctrl+c]") {
		e.dump(id)
		t.Fatalf("an ending once started runs to its end: %s %v", e.state_(id), calls)
	}
}

func TestNeedsHumanInTimeJudgedLateWaitsForTheHuman(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any {
		return map[string]any{"status": "needs_human", "summary": "?", "questions": []any{map[string]any{"question": "A or B?"}}}
	}
	id := e.file("one", "")
	for range 30 {
		calls, _ := e.fake.Snapshot()
		if strings.Contains(strings.Join(calls, "\n"), "agent.prompt") {
			break
		}
		e.srv.Pass(e.ctx)
	}
	// The ledger's clock moves with the server's, so the wait starts past the deadline.
	now := time.Now()
	late := func() time.Time { return now.Add(2 * time.Hour) }
	e.srv.Now, e.l.Now = late, late
	e.passes(3)
	calls, _ := e.fake.Snapshot()
	v, _ := job.Load(e.ctx, e.l, id)
	if e.state_(id) != ledger.StateWaiting || strings.Contains(strings.Join(calls, "\n"), "[esc]") || len(v.OpenQuestions()) != 1 {
		e.dump(id)
		t.Fatalf("a question asked in time is asked once and left to the human: %s %d %v", e.state_(id), len(v.OpenQuestions()), calls)
	}
	if _, err := ops.Answer(e.ctx, e.l, id, v.OpenQuestions()[0].QID, "A"); err != nil {
		t.Fatal(err)
	}
	e.passes(1)
	calls, _ = e.fake.Snapshot()
	joined := strings.Join(calls, "\n")
	esc := strings.Index(joined, "[esc]")
	if strings.Count(joined, "agent.prompt") != 2 || (esc >= 0 && esc < strings.LastIndex(joined, "agent.prompt")) {
		e.dump(id)
		t.Fatalf("the answer is delivered before any timeout: %v", calls)
	}
}

func TestResultInTimeCountsTheLastStop(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return map[string]any{"status": "succeeded", "summary": "ok"} }
	id := e.file("one", "")
	for range 30 {
		calls, _ := e.fake.Snapshot()
		if strings.Contains(strings.Join(calls, "\n"), "agent.prompt") {
			break
		}
		e.srv.Pass(e.ctx)
	}
	// The result was written in time, but claude only stopped for good, its background work
	// cleared, after the deadline.
	v, _ := job.Load(e.ctx, e.l, id)
	st := v.Steps[0]
	if err := job.WriteBackground(e.srv.Paths, st.Session, st.Attempt, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	_ = os.Chtimes(e.srv.Paths.Background(st.Session), now.Add(90*time.Minute), now.Add(90*time.Minute))
	e.srv.Now = func() time.Time { return now.Add(2 * time.Hour) }
	e.passes(1)
	calls, _ := e.fake.Snapshot()
	if e.state_(id) == ledger.StateDone || !strings.Contains(strings.Join(calls, "\n"), "[esc]") {
		e.dump(id)
		t.Fatalf("a step that stopped after its deadline timed out: %s %v", e.state_(id), calls)
	}
}

func TestTimeoutEndingStartsOnlyOnceItsMarkerIsWritten(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return nil }
	id := e.file("one", "")
	e.passes(2)
	v, _ := job.Load(e.ctx, e.l, id)
	dir := e.srv.Paths.StepDir(id, v.Steps[0].Seq)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	now := time.Now()
	e.srv.Now = func() time.Time { return now.Add(2 * time.Hour) }
	e.passes(1)
	calls, _ := e.fake.Snapshot()
	if strings.Contains(strings.Join(calls, "\n"), "[esc]") {
		t.Fatalf("no ending starts without its marker: %v", calls)
	}
	_ = os.Chmod(dir, 0o755)
	e.passes(1)
	calls, _ = e.fake.Snapshot()
	if _, err := os.Stat(filepath.Join(dir, "timeout-ending")); err != nil || !strings.Contains(strings.Join(calls, "\n"), "[esc]") {
		t.Fatalf("the ending starts once its marker is written: %v %v", err, calls)
	}
}

func TestAgentTimeoutStopsBackgroundWorkWhenClaudeAsks(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return nil }
	e.fake.OnKeys = func(p *herdr.FakePane, keys []string) {
		switch strings.Join(keys, " ") {
		case "ctrl+c ctrl+c":
			p.Status = herdr.StatusBlocked
			p.Screen = "shell · sleep\n❯ 1. Exit and stop tasks\n  2. Move to background and exit\n  3. Stay"
		case "enter":
			p.Kind, p.Name, p.Status = "", "", herdr.StatusUnknown
		}
	}
	id := e.file("one", "")
	e.passes(2)
	now := time.Now()
	for _, d := range []time.Duration{2 * time.Hour, 2*time.Hour + 5*time.Second, 2*time.Hour + 6*time.Second, 2*time.Hour + 7*time.Second} {
		e.srv.Now = func() time.Time { return now.Add(d) }
		e.passes(1)
	}
	calls, _ := e.fake.Snapshot()
	joined := strings.Join(calls, "\n")
	if e.state_(id) != ledger.StateFailed || !strings.Contains(joined, "[enter]") || strings.Contains(joined, "pane.close") {
		e.dump(id)
		t.Fatalf("claude's exit question must be answered with its first choice: %s %v", e.state_(id), calls)
	}
}

func TestAgentTimeoutSurvivesARestartAtTheExitQuestion(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return nil }
	e.fake.OnKeys = func(p *herdr.FakePane, keys []string) {
		switch strings.Join(keys, " ") {
		case "ctrl+c ctrl+c":
			p.Status = herdr.StatusBlocked
			p.Screen = "❯ 1. Exit and stop tasks\n  2. Move to background and exit\n  3. Stay"
		case "enter":
			p.Kind, p.Name, p.Status = "", "", herdr.StatusUnknown
		}
	}
	id := e.file("one", "")
	e.passes(2)
	now := time.Now()
	for _, d := range []time.Duration{2 * time.Hour, 2*time.Hour + 5*time.Second} {
		e.srv.Now = func() time.Time { return now.Add(d) }
		e.passes(1)
	}
	// The server restarts while claude shows its exit question.
	e.srv.mu.Lock()
	clear(e.srv.interrupted)
	clear(e.srv.exiting)
	e.srv.mu.Unlock()
	for _, d := range []time.Duration{2*time.Hour + 10*time.Second, 2*time.Hour + 15*time.Second, 2*time.Hour + 16*time.Second, 2*time.Hour + 17*time.Second} {
		e.srv.Now = func() time.Time { return now.Add(d) }
		e.passes(1)
	}
	v, _ := job.Load(e.ctx, e.l, id)
	if e.state_(id) != ledger.StateFailed || len(v.OpenQuestions()) != 0 {
		e.dump(id)
		t.Fatalf("the exit question is answered, not handed to a human: %s", e.state_(id))
	}
}

func TestAgentTimeoutClosesThePaneWhenClaudeDoesNotExit(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return nil }
	id := e.file("one", "")
	e.passes(2)
	now := time.Now()
	for _, d := range []time.Duration{2 * time.Hour, 2*time.Hour + 5*time.Second, 2*time.Hour + 6*time.Second} {
		e.srv.Now = func() time.Time { return now.Add(d) }
		e.passes(1)
	}
	if e.state_(id) != ledger.StateRunning {
		e.dump(id)
		t.Fatalf("claude gets time to exit, got %s", e.state_(id))
	}
	e.srv.Now = func() time.Time { return now.Add(2*time.Hour + 20*time.Second) }
	// Neither an unanswered lookup, a failed agent lookup with the pane still listed, nor a
	// failed close counts as claude being gone.
	e.fake.LookupErr = errors.New("socket down")
	e.passes(1)
	e.fake.LookupErr, e.fake.AgentErr = nil, errors.New("agent lookup failed")
	e.passes(1)
	e.fake.AgentErr = nil
	e.fake.LookupErr, e.fake.CloseErr = nil, errors.New("close failed")
	e.passes(1)
	if e.state_(id) != ledger.StateRunning {
		e.dump(id)
		t.Fatalf("the step must not finish while claude may still run, got %s", e.state_(id))
	}
	e.fake.CloseErr = nil
	e.passes(1)
	calls, _ := e.fake.Snapshot()
	if e.state_(id) != ledger.StateFailed || !strings.Contains(strings.Join(calls, "\n"), "pane.close") {
		e.dump(id)
		t.Fatalf("a claude that does not exit has its pane closed: %s %v", e.state_(id), calls)
	}
}

func TestIdleWithoutResultWaitsBeforeAsking(t *testing.T) {
	e := newEnv(t)
	e.srv.NoResult = 10 * time.Minute
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return nil }
	id := e.file("one", "")
	e.passes(2)
	v, err := job.Load(e.ctx, e.l, id)
	if err != nil {
		t.Fatal(err)
	}
	pane := v.Issue.Panes[0]
	e.fake.SetStatus(pane, herdr.StatusWorking)
	e.passes(1)
	// claude ended its turn, and no Stop hook said what it left running.
	e.fake.SetStatus(pane, herdr.StatusIdle)
	now := time.Now()
	e.srv.Now = func() time.Time { return now }
	e.passes(1)
	e.srv.Now = func() time.Time { return now.Add(5 * time.Minute) }
	e.passes(1)
	if e.state_(id) != ledger.StateRunning {
		e.dump(id)
		t.Fatalf("an idle agent must be given time before the human is asked, got %s", e.state_(id))
	}
	e.srv.Now = func() time.Time { return now.Add(11 * time.Minute) }
	e.passes(1)
	if e.state_(id) != ledger.StateWaiting {
		e.dump(id)
		t.Fatalf("want waiting after the no-result timeout, got %s", e.state_(id))
	}
}

func TestIdleWithBackgroundWorkWaitsForIt(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return nil }
	id := e.file("one", "")
	e.passes(2)
	v, _ := job.Load(e.ctx, e.l, id)
	pane, sid := v.Issue.Panes[0], v.Issue.Sessions[0]
	stop := func(bg string) string {
		t.Helper()
		var out bytes.Buffer
		in := `{"session_id":"` + sid + `","stop_hook_active":false,"background_tasks":` + bg + `,"session_crons":[]}`
		if err := hooks.Stop(e.ctx, e.l, e.state, strings.NewReader(in), &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}

	// claude starts a background command and ends its turn without a result.
	if out := stop(`[{"id":"b1","type":"shell","status":"running","description":"sleep 25"}]`); out != "" {
		t.Fatalf("a stop with background work must pass: %s", out)
	}
	e.fake.SetStatus(pane, herdr.StatusIdle)
	e.passes(2)
	if e.state_(id) != ledger.StateRunning {
		e.dump(id)
		t.Fatalf("an agent waiting for background work must not be asked about, got %s", e.state_(id))
	}

	// The work reports back, claude writes the result while another task still runs.
	dir := job.Paths{State: e.state}.StepDir(id, v.Steps[len(v.Steps)-1].Seq)
	if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(`{"status":"succeeded","summary":"done"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out := stop(`[{"id":"m1","type":"monitor","status":"running","description":"watch"}]`)
	if !strings.Contains(out, `"decision":"block"`) || !strings.Contains(out, "TaskStop") {
		t.Fatalf("a finished step must not leave background work running: %s", out)
	}
	// The continuation after that block (stop_hook_active) is held to the same check.
	var again bytes.Buffer
	in := `{"session_id":"` + sid + `","stop_hook_active":true,"background_tasks":[{"id":"m1","type":"monitor"}],"session_crons":[]}`
	if err := hooks.Stop(e.ctx, e.l, e.state, strings.NewReader(in), &again); err != nil || !strings.Contains(again.String(), `"decision":"block"`) {
		t.Fatalf("a continued stop must still not leave background work running: %v %s", err, again.String())
	}
	e.passes(2)
	if e.state_(id) != ledger.StateRunning {
		e.dump(id)
		t.Fatalf("the step must not finish while background work runs, got %s", e.state_(id))
	}

	// claude stops it and ends its turn.
	if out := stop(`[]`); out != "" {
		t.Fatalf("a stop with a result and nothing running must pass: %s", out)
	}
	e.passes(2)
	if e.state_(id) != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done once nothing runs, got %s", e.state_(id))
	}
}

func TestBackgroundRecordIsPerAttemptAndClearedOnLaunch(t *testing.T) {
	p := job.Paths{State: t.TempDir()}
	if err := job.WriteBackground(p, "s1", "a1", []job.BackgroundTask{{Type: "shell"}}); err != nil {
		t.Fatal(err)
	}
	if len(job.PendingBackground(p, "s1", "a1")) != 1 || job.PendingBackground(p, "s1", "a2") != nil {
		t.Fatal("the record belongs to its attempt")
	}
	job.ClearBackground(p, "s1")
	if job.PendingBackground(p, "s1", "a1") != nil {
		t.Fatal("cleared")
	}
}

func TestStartRetriesWhileShellStarts(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return map[string]any{"status": "succeeded", "summary": "ok"} }
	e.fake.StartBusy = 2
	id := e.file("one", "")
	e.passes(3)
	if e.state_(id) != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", e.state_(id))
	}
}

func TestUndetectedAgentRightAfterStartIsNotResumed(t *testing.T) {
	e := newEnv(t)
	e.srv.Grace = 20 * time.Second
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.fake.Undetected = true
	e.file("one", "")
	e.passes(2)
	calls, _ := e.fake.Snapshot()
	if n := strings.Count(strings.Join(calls, "\n"), "agent.start"); n != 1 {
		t.Fatalf("an agent still being detected must not be resumed, agent.start called %d times: %v", n, calls)
	}
}

func TestStopRunningJob(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return nil }
	exit := false
	e.fake.OnKeys = func(p *herdr.FakePane, keys []string) {
		if exit && strings.Join(keys, " ") == "ctrl+c ctrl+c" {
			p.Kind, p.Name, p.Status = "", "", herdr.StatusUnknown
		}
	}
	id := e.file("one", "")
	e.passes(2)
	if err := ops.Stop(e.ctx, e.l, id, "test"); err != nil {
		t.Fatal(err)
	}
	e.passes(2)
	if sha, _ := e.l.Repo.Resolve(e.ctx, ledger.JobRef(id)); sha == "" {
		t.Fatal("a canceled job is not merged while its claude still runs")
	}
	// A claude that does exit lets the job be merged.
	exit = true
	e.srv.mu.Lock()
	clear(e.srv.exiting)
	e.srv.mu.Unlock()
	e.passes(2)
	if sha, _ := e.l.Repo.Resolve(e.ctx, ledger.JobRef(id)); sha != "" {
		t.Fatal("canceled job branch must be merged")
	}
	if e.state_(id) != ledger.StateCanceled {
		t.Fatalf("want canceled, got %s", e.state_(id))
	}
	calls, _ := e.fake.Snapshot()
	if !strings.Contains(strings.Join(calls, "\n"), "[ctrl+c ctrl+c]") || strings.Contains(strings.Join(calls, "\n"), "pane.close") {
		t.Fatalf("stop must end the agent without closing its pane: %v", calls)
	}
	is, _, _ := e.l.Current(e.ctx, id)
	if len(is.Panes) != 1 {
		t.Fatal("panes are kept after stop")
	}
}

func TestStopClosesThePaneWhenClaudeDoesNotExit(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return nil }
	id := e.file("one", "")
	e.passes(2)
	if err := ops.Stop(e.ctx, e.l, id, "test"); err != nil {
		t.Fatal(err)
	}
	e.passes(1)
	now := time.Now()
	e.srv.Now = func() time.Time { return now.Add(claudeExitWait + time.Second) }
	e.passes(1)
	calls, _ := e.fake.Snapshot()
	if sha, _ := e.l.Repo.Resolve(e.ctx, ledger.JobRef(id)); sha != "" || !strings.Contains(strings.Join(calls, "\n"), "pane.close") {
		t.Fatalf("a claude that does not exit has its pane closed, then the job is merged: %v", calls)
	}
}

func TestStopWaitsWhenOnlyThePaneListingAnswers(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return nil }
	e.fake.OnKeys = func(p *herdr.FakePane, keys []string) {
		if strings.Join(keys, " ") == "ctrl+c ctrl+c" {
			p.Kind = "" // as a listing shows a pane whose claude may still be launching
		}
	}
	id := e.file("one", "")
	e.passes(2)
	if err := ops.Stop(e.ctx, e.l, id, "test"); err != nil {
		t.Fatal(err)
	}
	e.fake.AgentErr = errors.New("agent lookup failed")
	e.passes(2)
	if sha, _ := e.l.Repo.Resolve(e.ctx, ledger.JobRef(id)); sha == "" {
		t.Fatal("a pane listing alone cannot say claude is gone")
	}
	e.fake.AgentErr = nil
	e.passes(1)
	if sha, _ := e.l.Repo.Resolve(e.ctx, ledger.JobRef(id)); sha != "" {
		t.Fatal("canceled job branch must be merged once the agent lookup answers")
	}
}

func TestPollRecordsChangesAndReview(t *testing.T) {
	e := newEnv(t)
	marker := filepath.Join(t.TempDir(), "state")
	_ = os.WriteFile(marker, []byte(`{"state":"OPEN"}`), 0o600)
	e.push(map[string]string{"workflows/p/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.poll(["cat", String(w.params.f)], { every: "1m", timeout: "1h", state: "external", until: (o: { state: string }) => o.state === "MERGED" });
}`})
	is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "p", Params: map[string]any{"f": marker}, Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	e.passes(2)
	if e.state_(is.ID) != ledger.StateExternal {
		e.dump(is.ID)
		t.Fatalf("want review, got %s", e.state_(is.ID))
	}
	countPolled := func() int {
		evs, _ := e.l.JobEvents(e.ctx, is.ID)
		n := 0
		for _, ev := range evs {
			if ev.Type == ledger.EvStepPolled {
				n++
			}
		}
		return n
	}
	if countPolled() != 1 {
		t.Fatalf("first result must be recorded once: %d", countPolled())
	}
	// Not due yet, no new check.
	e.passes(1)
	now := time.Now()
	e.srv.Now = func() time.Time { return now.Add(2 * time.Minute) }
	e.passes(1)
	if countPolled() != 1 {
		t.Fatalf("an unchanged result must not be committed: %d", countPolled())
	}
	_ = os.WriteFile(marker, []byte(`{"state":"MERGED"}`), 0o600)
	e.srv.Now = func() time.Time { return now.Add(4 * time.Minute) }
	e.passes(2)
	if e.state_(is.ID) != ledger.StateDone {
		e.dump(is.ID)
		t.Fatalf("want done, got %s", e.state_(is.ID))
	}
}

func TestBlockedScreenDropsTextAboveTheDialogRule(t *testing.T) {
	screen := "--settings /x/settings.json --add-dir /x/jobs\n" +
		"-mode dontAsk\n" +
		strings.Repeat("─", 40) + "\n" +
		" Accessing workspace:\n" +
		" ❯ No, exit\n" +
		"   Yes, I trust this folder\n"
	got := lastLines(screen, 15)
	want := " Accessing workspace:\n ❯ No, exit\n   Yes, I trust this folder"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := lastLines("a\nb\n"+strings.Repeat("─", 40)+"\n", 15); got != "a\nb\n"+strings.Repeat("─", 40) {
		t.Fatalf("a trailing rule must not empty the screen, got %q", got)
	}
}

func TestPermissionRestartAnswersClaudesExitQuestion(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ prompt: "work" }); }`})
	ctrlc := 0
	e.fake.OnKeys = func(p *herdr.FakePane, keys []string) {
		switch strings.Join(keys, " ") {
		case "ctrl+c":
			if ctrlc++; ctrlc == 2 { // claude has background work and asks before it exits
				p.Status = herdr.StatusBlocked
				p.Screen = "❯ 1. Exit and stop tasks\n  2. Move to background and exit\n  3. Stay"
			}
		case "enter":
			p.Kind, p.Status = "", herdr.StatusUnknown
		}
	}
	turn := 0
	e.reply = func(dir, prompt string) any {
		turn++
		if turn == 1 {
			return map[string]any{"status": "needs_human", "summary": "denied", "questions": []any{map[string]any{"question": "allow Bash(python3:*)?"}}}
		}
		return map[string]any{"status": "succeeded", "summary": "done"}
	}
	id := e.file("one", "")
	e.passes(3)
	e.push(map[string]string{"settings/factory.json": `{"permissions":{"allow":["Bash(python3:*)"]}}`})
	if _, err := ops.Answer(e.ctx, e.l, id, "q1", ops.AnswerPermission); err != nil {
		t.Fatal(err)
	}
	e.passes(4)
	calls, _ := e.fake.Snapshot()
	joined := strings.Join(calls, "\n")
	if e.state_(id) != ledger.StateDone || strings.Index(joined, "[enter]") > strings.LastIndex(joined, "agent.start") {
		e.dump(id)
		t.Fatalf("claude's exit question is answered before it is started again: %s %v", e.state_(id), calls)
	}
}

func TestPermissionRestartWaitsForAClaudeThatDoesNotExit(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ prompt: "work" }); }`})
	e.reply = func(dir, prompt string) any {
		return map[string]any{"status": "needs_human", "summary": "denied", "questions": []any{map[string]any{"question": "allow Bash(python3:*)?"}}}
	}
	id := e.file("one", "")
	e.passes(3)
	e.push(map[string]string{"settings/factory.json": `{"permissions":{"allow":["Bash(python3:*)"]}}`})
	if _, err := ops.Answer(e.ctx, e.l, id, "q1", ops.AnswerPermission); err != nil {
		t.Fatal(err)
	}
	e.srv.Pass(e.ctx)
	calls, _ := e.fake.Snapshot()
	if strings.Count(strings.Join(calls, "\n"), "agent.start") != 1 {
		t.Fatalf("no claude is started over one that did not exit: %v", calls)
	}
}

func TestPermissionAnswerRestartsOnceAndKeepsMainSettings(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ prompt: "work" }); }`})
	e.fake.OnKeys = func(p *herdr.FakePane, keys []string) {
		if len(keys) == 1 && keys[0] == "ctrl+c" {
			p.Kind, p.Status = "", herdr.StatusUnknown // claude exits back to the shell
		}
	}
	turn := 0
	e.reply = func(dir, prompt string) any {
		turn++
		if turn == 1 {
			return map[string]any{"status": "needs_human", "summary": "denied", "questions": []any{map[string]any{"question": "allow Bash(python3:*)?"}}}
		}
		return map[string]any{"status": "succeeded", "summary": "done"}
	}
	id := e.file("one", "")
	e.passes(3)
	if e.state_(id) != ledger.StateWaiting {
		t.Fatalf("want waiting, got %s", e.state_(id))
	}
	e.push(map[string]string{"settings/factory.json": `{"permissions":{"allow":["Bash(python3:*)"]}}`})
	// The exited claude's name is still registered, and the restarted claude is not ready for
	// the answer on the first try.
	e.fake.NameTaken = 1
	e.fake.PromptNotReady = 1
	if _, err := ops.Answer(e.ctx, e.l, id, "q1", ops.AnswerPermission); err != nil {
		t.Fatal(err)
	}
	e.passes(6)
	if e.state_(id) != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", e.state_(id))
	}
	starts, opened := 0, 0
	for _, c := range e.fake.Calls {
		if strings.HasPrefix(c, "agent.start ") {
			starts++
		}
		if strings.HasPrefix(c, "pane.split ") || strings.HasPrefix(c, "tab.create ") || strings.HasPrefix(c, "workspace.create ") {
			opened++
		}
	}
	if opened != 1 {
		t.Fatalf("the restart must stay in the same pane: %v", e.fake.Calls)
	}
	if starts != 3 {
		t.Fatalf("want the launch and one restart (retried once), got %d agent.start calls: %v", starts, e.fake.Calls)
	}
	v, _ := job.Load(e.ctx, e.l, id)
	b, err := os.ReadFile(filepath.Join(e.state, "sessions", v.Steps[0].Session, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "Bash(python3:*)") {
		t.Fatalf("settings lack the permission from main: %s", b)
	}
}

func TestResumeAfterPermissionAnswerKeepsMainSettings(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ prompt: "work" }); }`})
	e.fake.OnKeys = func(p *herdr.FakePane, keys []string) {
		if len(keys) == 1 && keys[0] == "ctrl+c" {
			p.Kind, p.Status = "", herdr.StatusUnknown // claude exits for the restart
		}
	}
	turn := 0
	e.reply = func(dir, prompt string) any {
		turn++
		if turn == 1 {
			return map[string]any{"status": "needs_human", "summary": "denied", "questions": []any{map[string]any{"question": "allow?"}}}
		}
		return nil // keeps working
	}
	id := e.file("one", "")
	e.passes(3)
	e.push(map[string]string{"settings/factory.json": `{"permissions":{"allow":["Bash(python3:*)"]}}`})
	if _, err := ops.Answer(e.ctx, e.l, id, "q1", ops.AnswerPermission); err != nil {
		t.Fatal(err)
	}
	e.passes(3)
	v, _ := job.Load(e.ctx, e.l, id)
	settings := filepath.Join(e.state, "sessions", v.Steps[0].Session, "settings.json")
	// claude dies; the plain resume must not fall back to workflow_rev's settings.
	if err := os.WriteFile(settings, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range e.fake.Panes {
		p.Kind = ""
	}
	e.passes(3)
	b, _ := os.ReadFile(settings)
	if !strings.Contains(string(b), "Bash(python3:*)") {
		t.Fatalf("resume dropped the permission from main: %s", b)
	}
}

// writeDenial records a refused tool call in the session's transcript, as claude does under
// dontAsk.
func writeDenial(t *testing.T, sid string) string {
	t.Helper()
	dir := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "x")
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // CLAUDE_CONFIG_DIR is a t.TempDir set by the test
		t.Fatal(err)
	}
	p := filepath.Join(dir, sid+".jsonl")
	line := `{"type":"user","timestamp":"` + time.Now().UTC().Format(time.RFC3339Nano) + `","message":{"role":"user","content":[{"type":"tool_result","content":"Permission to use Bash has been denied because Claude Code is running in don't ask mode.","is_error":true}]}}` + "\n"
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // a test transcript under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(line); err != nil {
		t.Fatal(err)
	}
	return p
}

func sessionArg(args []string) string {
	for i, a := range args {
		if (a == "--session-id" || a == "--resume") && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func TestDenialOffersPermissionAnswerAndKeepsItOverAskBack(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	turn := 0
	var pane *herdr.FakePane
	e.fake.OnStart = func(p *herdr.FakePane, _ []string) { pane = p }
	e.reply = func(dir, prompt string) any {
		turn++
		if turn == 1 {
			writeDenial(t, sessionArg(pane.Args))
		}
		return map[string]any{"status": "needs_human", "summary": "denied", "questions": []any{
			map[string]any{"question": "allow Bash(perl:*)?", "options": []any{map[string]any{"label": "allow"}}},
		}}
	}
	id := e.file("one", "")
	e.passes(3)
	v, _ := job.Load(e.ctx, e.l, id)
	open := v.OpenQuestions()
	if len(open) != 1 || !slices.Contains(open[0].Options, ops.AnswerPermission) || !slices.Contains(open[0].Options, "allow") {
		e.dump(id)
		t.Fatalf("a question after a denial must offer %s: %+v", ops.AnswerPermission, open)
	}
	if err := ops.AskBack(e.ctx, e.l, id, open[0].QID, "which rule exactly?"); err != nil {
		t.Fatal(err)
	}
	e.passes(3)
	v, _ = job.Load(e.ctx, e.l, id)
	open = v.OpenQuestions()
	if len(open) != 1 || open[0].QID != "q2" || !slices.Contains(open[0].Options, ops.AnswerPermission) {
		e.dump(id)
		t.Fatalf("the question replacing it after an ask-back must still offer it: %+v", open)
	}
}

func TestQuestionWithoutDenialHasNoPermissionAnswer(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any {
		return map[string]any{"status": "needs_human", "summary": "?", "questions": []any{map[string]any{"question": "A or B?"}}}
	}
	id := e.file("one", "")
	e.passes(3)
	v, _ := job.Load(e.ctx, e.l, id)
	open := v.OpenQuestions()
	if len(open) != 1 || slices.Contains(open[0].Options, ops.AnswerPermission) {
		t.Fatalf("no denial, no permission answer: %+v", open)
	}
}

func TestAskHookAfterDenialOffersPermissionAnswer(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return nil }
	id := e.file("one", "")
	e.passes(2)
	v, _ := job.Load(e.ctx, e.l, id)
	sid := v.Issue.Sessions[0]
	tp := writeDenial(t, sid)
	var out bytes.Buffer
	ask := `{"session_id":"` + sid + `","transcript_path":"` + tp + `","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"allow?","header":"perm","options":[{"label":"yes"}],"multiSelect":false}]}}`
	if _, err := hooks.Ask(e.ctx, e.l, e.state, strings.NewReader(ask), &out); err != nil {
		t.Fatal(err)
	}
	v, _ = job.Load(e.ctx, e.l, id)
	open := v.OpenQuestions()
	if len(open) != 1 || !slices.Contains(open[0].Options, ops.AnswerPermission) {
		t.Fatalf("the hook must offer %s after a denial: %+v", ops.AnswerPermission, open)
	}
}

func TestTrustDialogQuestionSaysWhatToDo(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.fake.OnStart = func(p *herdr.FakePane, _ []string) {
		p.Status = herdr.StatusBlocked
		p.Screen = strings.Repeat("─", 40) + "\n Accessing workspace:\n /x/jobs/1\n ❯ No, exit\n   Yes, I trust this folder\n Enter to confirm"
	}
	id := e.file("one", "")
	e.passes(2)
	v, _ := job.Load(e.ctx, e.l, id)
	qs := v.OpenQuestions()
	if len(qs) != 1 || !strings.Contains(qs[0].Question.Question, "Yes, I trust this folder") || !strings.Contains(qs[0].Question.Question, e.state) {
		e.dump(id)
		t.Fatalf("the trust dialog must say what to do: %+v", qs)
	}
}

func TestAddDirDialogQuestionSaysWhatToDo(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.fake.OnStart = func(p *herdr.FakePane, _ []string) {
		p.Status = herdr.StatusBlocked
		p.Screen = strings.Repeat("─", 40) + "\n Adding a new directory:\n /x/jobs/1\n ❯ No, exit\n   Yes, add it\n Enter to confirm"
	}
	id := e.file("one", "")
	e.passes(2)
	v, _ := job.Load(e.ctx, e.l, id)
	qs := v.OpenQuestions()
	if len(qs) != 1 || !strings.Contains(qs[0].Question.Question, "Yes, add it") || !strings.Contains(qs[0].Question.Question, e.state) {
		e.dump(id)
		t.Fatalf("the add-dir dialog must say what to do: %+v", qs)
	}
}

func TestNotificationNotShownIsLoggedOnce(t *testing.T) {
	e := newEnv(t)
	e.fake.NotifyOff = true
	e.srv.notifyOnce(e.ctx, "a", "norman x waiting", "q1")
	e.srv.notifyOnce(e.ctx, "b", "norman y failed", "w")
	n := 0
	for _, l := range e.srv.Board(e.ctx).Log {
		if strings.Contains(l, "did not show the notification") {
			n++
		}
	}
	if n != 1 || len(e.fake.Notices) != 2 {
		t.Fatalf("want one warning for two notices not shown, got %d warnings, notices %v", n, e.fake.Notices)
	}
}

func TestPanesGetNoEnvAndHooksGetTheStateDir(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	id := e.file("one", "")
	e.passes(2)
	for _, p := range e.fake.Panes {
		if len(p.Env) != 0 {
			t.Fatalf("pane %s got env %v; XDG variables there would redirect gh and other tools", p.ID, p.Env)
		}
	}
	v, _ := job.Load(e.ctx, e.l, id)
	b, err := os.ReadFile(filepath.Join(e.state, "sessions", v.Steps[0].Session, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "--state-dir "+shellQuote(e.state)) {
		t.Fatalf("hook commands must carry the state dir: %s", b)
	}
}

func TestWorkerLaunchesInTheConfiguredModeAndNeverPrompts(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ prompt: "work" }); }`})
	var args []string
	e.reply = func(dir, prompt string) any {
		for _, p := range e.fake.Panes {
			if p.Kind == "claude" {
				args = p.Args
			}
		}
		return map[string]any{"status": "succeeded", "summary": "done"}
	}
	id := e.file("one", "")
	e.passes(3)
	if e.state_(id) != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", e.state_(id))
	}
	if !strings.Contains(strings.Join(args, " "), "--permission-mode auto") {
		t.Fatalf("want --permission-mode auto: %v", args)
	}
	v, _ := job.Load(e.ctx, e.l, id)
	b, err := os.ReadFile(filepath.Join(e.state, "sessions", v.Steps[0].Session, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Permissions struct {
			DenyInsteadOfPrompting bool `json:"denyInsteadOfPrompting"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(b, &got); err != nil || !got.Permissions.DenyInsteadOfPrompting {
		t.Fatalf("settings must refuse instead of prompting: %s", b)
	}
}

const slashAgent = `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ prompt: "/probe:run go\nmore", timeout: "1h" }); }`

// recordPrompts keeps every prompt claude receives, since a done job's panes are closed.
func (e *env) recordPrompts() *[]string {
	var out []string
	next := e.fake.OnPrompt
	e.fake.OnPrompt = func(p *herdr.FakePane, text string) {
		out = append(out, text)
		next(p, text)
	}
	return &out
}

func TestSlashCommandIsTypedBeforeThePrompt(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": slashAgent})
	e.reply = func(dir, prompt string) any { return map[string]any{"status": "succeeded", "summary": "ok"} }
	ps := e.recordPrompts()
	id := e.file("one", "")
	e.passes(3)
	if e.state_(id) != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", e.state_(id))
	}
	calls, _ := e.fake.Snapshot()
	joined := strings.Join(calls, "\n")
	typed := strings.Index(joined, `pane.send_text`)
	if typed < 0 || typed > strings.Index(joined, "agent.prompt") || !strings.Contains(joined, `"/probe:run go "`) {
		t.Fatalf("the command line is typed, then the rest prompted: %v", calls)
	}
	if len(*ps) != 1 || !strings.HasPrefix((*ps)[0], "/probe:run go more\n") {
		t.Fatalf("claude gets the command with the rest as its arguments: %q", *ps)
	}
}

func TestSlashCommandIsTypedOnceWhenThePromptIsRejected(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": slashAgent})
	e.reply = func(dir, prompt string) any { return map[string]any{"status": "succeeded", "summary": "ok"} }
	e.fake.OnStart = func(p *herdr.FakePane, _ []string) { p.NotInteractive = true }
	e.fake.PromptNotReady = 1
	ps := e.recordPrompts()
	id := e.file("one", "")
	e.passes(3)
	if calls, _ := e.fake.Snapshot(); strings.Contains(strings.Join(calls, "\n"), "pane.send_text") {
		t.Fatalf("nothing is typed to a claude not taking input: %v", calls)
	}
	for _, p := range e.fake.Panes {
		p.NotInteractive = false
	}
	e.passes(3)
	if e.state_(id) != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", e.state_(id))
	}
	calls, _ := e.fake.Snapshot()
	if n := strings.Count(strings.Join(calls, "\n"), "pane.send_text"); n != 2 {
		t.Fatalf("typed once for the rejected prompt and once for the delivered one: %v", calls)
	}
	if len(*ps) != 1 || strings.Count((*ps)[0], "/probe:run") != 1 {
		t.Fatalf("the command reaches claude once: %q", *ps)
	}
}

func TestSlashCommandLeftInTheInputIsNotDoubled(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": slashAgent})
	e.reply = func(dir, prompt string) any { return map[string]any{"status": "succeeded", "summary": "ok"} }
	// norman stopped after typing the command line and before submitting the rest.
	e.fake.OnStart = func(p *herdr.FakePane, _ []string) { p.Typed = "/probe:run go " }
	ps := e.recordPrompts()
	id := e.file("one", "")
	e.passes(3)
	if e.state_(id) != ledger.StateDone || len(*ps) != 1 || strings.Count((*ps)[0], "/probe:run") != 1 {
		e.dump(id)
		t.Fatalf("the command reaches claude once: %s %q", e.state_(id), *ps)
	}
}

func TestSplitCommand(t *testing.T) {
	tests := []struct {
		text, cmd, rest string
		ok              bool
	}{
		{"/pstack:interrogate\nscope", "/pstack:interrogate", "scope", true},
		{"/poteto-mode fix it\nmore", "/poteto-mode fix it", "more", true},
		{"/probe\r\nscope", "/probe", "scope", true},
		{"/tmp/x is the file\nmore", "", "/tmp/x is the file\nmore", false},
		{"/probe", "", "/probe", false},
		{"review this\n/probe", "", "review this\n/probe", false},
	}
	for _, tt := range tests {
		cmd, rest, ok := splitCommand(tt.text)
		if cmd != tt.cmd || rest != tt.rest || ok != tt.ok {
			t.Errorf("splitCommand(%q) = %q, %q, %v, want %q, %q, %v", tt.text, cmd, rest, ok, tt.cmd, tt.rest, tt.ok)
		}
	}
}

func TestRetryFailedAgentStepClosesTheEarlierPane(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ label: "work", prompt: "work" }); }`})
	turn := 0
	e.reply = func(dir, prompt string) any {
		turn++
		if turn == 1 {
			return map[string]any{"status": "failed", "summary": "broken"}
		}
		return map[string]any{"status": "succeeded", "summary": "done"}
	}
	id := e.file("one", "")
	e.passes(4)
	if e.state_(id) != ledger.StateFailed {
		e.dump(id)
		t.Fatalf("want failed, got %s", e.state_(id))
	}
	v, _ := job.Load(e.ctx, e.l, id)
	old := v.Steps[0].Pane()
	if ag, ok, _ := e.fake.GetAgent(e.ctx, old); !ok || ag.Kind == "" {
		t.Fatalf("the failed step's claude must still be in its pane: %v", e.fake.Calls)
	}
	if err := ops.Retry(e.ctx, e.l, id); err != nil {
		t.Fatal(err)
	}
	e.passes(4)
	if e.state_(id) != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done after retry, got %s", e.state_(id))
	}
	if !slices.Contains(e.fake.Calls, "pane.close "+old) {
		t.Fatalf("the earlier attempt's pane must be closed: %v", e.fake.Calls)
	}
	opened := 0
	for _, c := range e.fake.Calls {
		if strings.HasPrefix(c, "tab.create ") || strings.HasPrefix(c, "workspace.create ") {
			opened++
		}
	}
	if opened != 1 {
		t.Fatalf("the retried step must open its pane in the job's tab: %v", e.fake.Calls)
	}
}

const oneLabeledAgent = `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ label: "work", prompt: "work" }); }`

// tabPanes lists the live panes of the job's tab as "id:agent name".
func (e *env) tabPanes(id string) []string {
	v, _ := job.Load(e.ctx, e.l, id)
	var out []string
	for pid, p := range e.fake.Panes {
		if p.TabID == v.Issue.Tab {
			out = append(out, pid+":"+p.Name)
		}
	}
	slices.Sort(out)
	return out
}

func (e *env) retry(id string) {
	e.t.Helper()
	if err := ops.Retry(e.ctx, e.l, id); err != nil {
		e.t.Fatal(err)
	}
	e.passes(4)
}

type flakyListAgents struct {
	*herdr.Fake
	fails int
}

func (f *flakyListAgents) ListAgents(ctx context.Context) ([]herdr.Agent, error) {
	if f.fails > 0 {
		f.fails--
		return nil, errors.New("connection reset")
	}
	return f.Fake.ListAgents(ctx)
}

func TestLaunchSurvivesAFailedAgentList(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneLabeledAgent})
	e.reply = func(dir, prompt string) any { return map[string]any{"status": "succeeded", "summary": "done"} }
	e.srv.H = &flakyListAgents{Fake: e.fake, fails: 1}
	id := e.file("one", "")
	e.passes(4)
	if e.state_(id) != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", e.state_(id))
	}
}

func TestRetryWhoseStartFailsKeepsTheEarlierClaudeAlone(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneLabeledAgent})
	e.reply = func(dir, prompt string) any { return map[string]any{"status": "failed", "summary": "broken"} }
	id := e.file("one", "")
	e.passes(4)
	before := e.tabPanes(id)
	if len(before) != 1 {
		t.Fatalf("want the failed step's claude in one pane, got %v", before)
	}
	e.fake.StartErr = &herdr.APIError{Method: "agent.start", Code: "spawn_failed", Message: "boom"}
	for range 3 {
		e.retry(id)
		if e.state_(id) != ledger.StateFailed {
			t.Fatalf("want failed, got %s", e.state_(id))
		}
	}
	if after := e.tabPanes(id); !slices.Equal(after, before) {
		t.Fatalf("failed retries must leave only the earlier claude: before %v, after %v", before, after)
	}
}

func TestFailedStartsReuseTheStepsPane(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneLabeledAgent})
	e.fake.StartErr = &herdr.APIError{Method: "agent.start", Code: "spawn_failed", Message: "boom"}
	id := e.file("one", "")
	e.passes(4)
	for range 3 {
		e.retry(id)
	}
	if got := e.tabPanes(id); len(got) != 1 {
		t.Fatalf("failed starts must reuse the step's pane, got %v", got)
	}
}

type stopAfterStart struct {
	*herdr.Fake
	stop context.CancelFunc
}

func (s *stopAfterStart) StartAgent(ctx context.Context, pane, name string, args []string) error {
	err := s.Fake.StartAgent(ctx, pane, name, args)
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
	return err
}

func TestLaunchClosesAnEarlierClaudeWhosePaneWasNotRecorded(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneLabeledAgent})
	e.reply = func(dir, prompt string) any { return map[string]any{"status": "succeeded", "summary": "done"} }
	ctx, cancel := context.WithCancel(e.ctx)
	// The server stops between agent.start and the commit that records the pane.
	e.srv.H = &stopAfterStart{Fake: e.fake, stop: cancel}
	id := e.file("one", "")
	for range 3 {
		e.srv.Pass(ctx)
	}
	cancel()
	v, _ := job.Load(e.ctx, e.l, id)
	if len(v.Issue.Panes) != 0 || len(e.fake.Panes) != 1 {
		t.Fatalf("want one claude whose pane is not on the issue: issue %v, panes %d", v.Issue.Panes, len(e.fake.Panes))
	}
	e.srv.H = e.fake
	e.passes(4)
	if e.state_(id) != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", e.state_(id))
	}
	if len(e.fake.Panes) != 0 {
		t.Fatalf("the earlier claude's pane must be closed: %d left", len(e.fake.Panes))
	}
}

// claudes counts the panes a claude runs in.
func (e *env) claudes() int {
	n := 0
	for _, p := range e.fake.Panes {
		if p.Kind != "" {
			n++
		}
	}
	return n
}

func TestAgentModelIsPassedToClaude(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/m/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  const s = w.session();
  w.agent({ label: "plan", prompt: "plan", session: s, model: "opus" });
  w.agent({ label: "impl", prompt: "impl", session: s });
  w.agent({ label: "other", prompt: "other", model: "sonnet" });
}`})
	var launched []string
	e.reply = func(dir, prompt string) any {
		for _, p := range e.fake.Panes {
			if p.Kind == "claude" {
				launched = append(launched, strings.Join(p.Args, " "))
			}
		}
		return map[string]any{"status": "succeeded", "summary": "done"}
	}
	id := e.file("m", "")
	e.passes(8)
	if e.state_(id) != ledger.StateDone {
		e.dump(id)
		t.Fatalf("a later step of a session may leave the model out: got %s", e.state_(id))
	}
	all := strings.Join(launched, "\n")
	if !strings.Contains(all, "--model opus") || !strings.Contains(all, "--model sonnet") {
		t.Fatalf("want --model opus and --model sonnet among the launches: %s", all)
	}
}

func TestSharedSessionCannotChangeModel(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/m/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  const s = w.session();
  w.agent({ label: "plan", prompt: "plan", session: s, model: "opus" });
  w.agent({ label: "impl", prompt: "impl", session: s, model: "sonnet" });
}`})
	e.reply = func(dir, prompt string) any {
		return map[string]any{"status": "succeeded", "summary": "done"}
	}
	id := e.file("m", "")
	e.passes(6)
	if e.state_(id) != ledger.StateFailed {
		e.dump(id)
		t.Fatalf("want failed, got %s", e.state_(id))
	}
}

func TestFailedLookupDoesNotCloseASharedSessionsClaude(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/sh/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  const s = w.session();
  w.agent({ label: "plan", prompt: "plan", session: s });
  w.agent({ label: "impl", prompt: "impl", session: s, timeout: "1h" });
}`})
	e.reply = func(dir, prompt string) any {
		if strings.HasPrefix(prompt, "impl") {
			return nil // claude keeps working
		}
		return map[string]any{"status": "succeeded", "summary": "done"}
	}
	id := e.file("sh", "")
	e.passes(4)
	v, _ := job.Load(e.ctx, e.l, id)
	if st := v.InFlight(); st == nil || st.Label != "impl" {
		e.dump(id)
		t.Fatal("impl must be in flight")
	}
	pane := v.Issue.Panes[0]
	e.fake.LookupErr = errors.New("socket down")
	e.srv.Pass(e.ctx)
	e.fake.LookupErr = nil
	e.passes(1)
	if slices.Contains(e.fake.Calls, "pane.close "+pane) {
		t.Fatalf("the session's working claude was closed after a failed lookup: %v", e.fake.Calls)
	}
}

// exitAfterList makes the claude in pane exit right after agent.list has listed it.
type exitAfterList struct {
	*herdr.Fake
	pane string
}

func (x *exitAfterList) ListAgents(ctx context.Context) ([]herdr.Agent, error) {
	agents, err := x.Fake.ListAgents(ctx)
	if x.pane != "" {
		x.ExitAgent(x.pane)
		x.pane = ""
	}
	return agents, err
}

func TestLaunchKeepsAPaneAnEarlierClaudeLeftAfterTheListing(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneLabeledAgent})
	turn := 0
	e.reply = func(dir, prompt string) any {
		turn++
		if turn == 1 {
			return map[string]any{"status": "failed", "summary": "broken"}
		}
		return nil // the retried claude keeps working
	}
	id := e.file("one", "")
	e.passes(4)
	v, _ := job.Load(e.ctx, e.l, id)
	old := v.Steps[0].Pane()
	e.srv.H = &exitAfterList{Fake: e.fake, pane: old}
	if err := ops.Retry(e.ctx, e.l, id); err != nil {
		t.Fatal(err)
	}
	e.passes(2)
	v, _ = job.Load(e.ctx, e.l, id)
	if v.Steps[0].Pane() != old || e.fake.Panes[old] == nil || e.fake.Panes[old].Kind == "" {
		t.Fatalf("the retried claude must run in the pane the earlier one left: step pane %s, calls %v", v.Steps[0].Pane(), e.fake.Calls)
	}
}

func TestRetriedClaudesNameDoesNotMakeItAnotherStepsEarlierClaude(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/tw/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  const s = w.session();
  w.agent({ label: "work", prompt: "work", session: s });
  w.agent({ label: "work-2", prompt: "other" });
}`})
	turn := 0
	alive := -1
	e.reply = func(dir, prompt string) any {
		turn++
		if turn == 1 {
			return map[string]any{"status": "failed", "summary": "broken"}
		}
		if strings.HasPrefix(prompt, "other") {
			alive = e.claudes()
		}
		return map[string]any{"status": "succeeded", "summary": "done"}
	}
	id := e.file("tw", "")
	e.passes(4)
	e.retry(id)
	e.passes(2)
	if e.state_(id) != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", e.state_(id))
	}
	if alive != 2 {
		t.Fatalf("the work step's claude must stay while work-2 runs: %d claudes, calls %v", alive, e.fake.Calls)
	}
}

func TestResumeDoesNotReuseThePaneThisAttemptReused(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ label: "work", prompt: "work", timeout: "1h" }); }`})
	e.reply = func(dir, prompt string) any { return nil }
	e.fake.StartErr = &herdr.APIError{Method: "agent.start", Code: "spawn_failed", Message: "boom"}
	id := e.file("one", "")
	e.passes(4)
	v, _ := job.Load(e.ctx, e.l, id)
	first := v.Steps[0].Pane()
	e.fake.StartErr = nil
	e.retry(id)
	v, _ = job.Load(e.ctx, e.l, id)
	if v.Steps[0].Pane() != first {
		t.Fatalf("the retry must reuse the empty pane %s, got %s", first, v.Steps[0].Pane())
	}
	e.fake.ExitAgent(first)
	e.passes(2)
	v, _ = job.Load(e.ctx, e.l, id)
	if v.Steps[0].Pane() == first {
		t.Fatalf("claude was resumed over the screen of the pane it went away in: %v", e.fake.Calls)
	}
}

func TestRetryRecoversAClaudeStartedUnderAnotherNameBeforeACrash(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneLabeledAgent})
	turn := 0
	alive := -1
	e.reply = func(dir, prompt string) any {
		turn++
		if turn == 1 {
			return map[string]any{"status": "failed", "summary": "broken"}
		}
		alive = e.claudes()
		return map[string]any{"status": "succeeded", "summary": "done"}
	}
	id := e.file("one", "")
	e.passes(4)
	if err := ops.Retry(e.ctx, e.l, id); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	// The server stops between starting the retried claude under another name and recording it.
	e.srv.H = &stopAfterStart{Fake: e.fake, stop: cancel}
	for range 3 {
		e.srv.Pass(ctx)
	}
	cancel()
	if e.claudes() != 2 {
		t.Fatalf("want the earlier claude and the unrecorded one, got %d: %v", e.claudes(), e.fake.Calls)
	}
	e.srv.H = e.fake
	e.passes(4)
	if e.state_(id) != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", e.state_(id))
	}
	if alive != 1 {
		t.Fatalf("the earlier and the unrecorded claude must be closed once the new one starts: %d claudes, calls %v", alive, e.fake.Calls)
	}
}

func TestLaunchLeavesAClaudeOfAJobSharingTheShortID(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneLabeledAgent})
	e.reply = func(dir, prompt string) any { return map[string]any{"status": "succeeded", "summary": "done"} }
	id := e.file("one", "")
	// Another issue whose id ends the same way, with a claude under the name this job's step takes.
	head, err := e.l.Repo.Resolve(e.ctx, ledger.MainRef)
	if err != nil {
		t.Fatal(err)
	}
	orig, err := e.l.IssueAt(e.ctx, head, id)
	if err != nil {
		t.Fatal(err)
	}
	twin := *orig
	twin.ID = "00000000-0000-0000-0000-" + id[len(id)-12:]
	twin.State = ledger.StateFailed
	twin.Path = ""
	if _, err := e.l.Commit(e.ctx, ledger.MainRef, ledger.CommitOptions{}, func(tx *ledger.Tx) error {
		if err := tx.PutIssue(&twin); err != nil {
			return err
		}
		ev, err := ledger.NewEvent(ledger.EvIssueCreated, twin.ID, "", map[string]any{"request": ledger.Request(twin.Body), "workflow": "one", "subject": "", "created_by": "human"})
		if err != nil {
			return err
		}
		tx.SetEvent(ev)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, _, foreign, _ := e.fake.CreateWorkspace(e.ctx, "other", t.TempDir(), nil)
	if err := e.fake.StartAgent(e.ctx, foreign, herdr.AgentName(ledger.ShortID(id), "work"), nil); err != nil {
		t.Fatal(err)
	}
	e.passes(4)
	if e.state_(id) != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", e.state_(id))
	}
	if p := e.fake.Panes[foreign]; p == nil || p.Kind == "" {
		t.Fatalf("the other job's claude must be left alone: %v", e.fake.Calls)
	}
}

func TestRetryDoesNotReuseAPaneOpenedInAnotherCwd(t *testing.T) {
	e := newEnv(t)
	first, second := t.TempDir(), t.TempDir()
	wf := func(cwd string) string {
		return `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ label: "work", prompt: "work", cwd: "` + cwd + `" }); }`
	}
	e.push(map[string]string{"workflows/one/main.ts": wf(first)})
	e.reply = func(dir, prompt string) any { return map[string]any{"status": "succeeded", "summary": "done"} }
	e.fake.StartErr = &herdr.APIError{Method: "agent.start", Code: "spawn_failed", Message: "boom"}
	id := e.file("one", "")
	e.passes(4)
	if e.state_(id) != ledger.StateFailed {
		t.Fatalf("want failed, got %s", e.state_(id))
	}
	e.fake.StartErr = nil
	e.push(map[string]string{"workflows/one/main.ts": wf(second)})
	var cwd string
	e.fake.OnStart = func(p *herdr.FakePane, _ []string) { cwd = p.Cwd }
	e.retry(id)
	if e.state_(id) != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", e.state_(id))
	}
	if cwd != second {
		t.Fatalf("claude must start in %s, got %s", second, cwd)
	}
}

func TestPermissionRestartWaitsOutAFailedLookup(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ prompt: "work" }); }`})
	e.fake.OnKeys = func(p *herdr.FakePane, keys []string) {
		if len(keys) == 1 && keys[0] == "ctrl+c" {
			p.Kind, p.Status = "", herdr.StatusUnknown
		}
	}
	turn := 0
	e.reply = func(dir, prompt string) any {
		turn++
		if turn == 1 {
			return map[string]any{"status": "needs_human", "summary": "denied", "questions": []any{map[string]any{"question": "allow Bash(python3:*)?"}}}
		}
		return map[string]any{"status": "succeeded", "summary": "done"}
	}
	id := e.file("one", "")
	e.passes(3)
	if e.state_(id) != ledger.StateWaiting {
		t.Fatalf("want waiting, got %s", e.state_(id))
	}
	e.push(map[string]string{"settings/factory.json": `{"permissions":{"allow":["Bash(python3:*)"]}}`})
	if _, err := ops.Answer(e.ctx, e.l, id, "q1", ops.AnswerPermission); err != nil {
		t.Fatal(err)
	}
	before := len(e.fake.Calls)
	e.fake.AgentErr = errors.New("socket down")
	e.srv.Pass(e.ctx)
	e.fake.AgentErr = nil
	for _, c := range e.fake.Calls[before:] {
		if strings.HasPrefix(c, "agent.send_keys") {
			t.Fatalf("claude must not be interrupted while its name cannot be read: %v", e.fake.Calls[before:])
		}
	}
	e.passes(6)
	if e.state_(id) != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", e.state_(id))
	}
}

func TestCleanCanceledJob(t *testing.T) {
	e := newEnv(t)
	id := stoppedJob(e)
	// A worktree the job held; its path is gone, so only the claim is left to release.
	wt := ledger.Worktree{Repo: "o/r", Branch: "b", Path: filepath.Join(t.TempDir(), "gone")}
	claim := ledger.WorktreeClaimRef(wt.Repo, wt.Branch)
	if ok, err := e.l.Claim(e.ctx, claim, id); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if _, err := ops.Emit(e.ctx, e.l, ledger.MainRef, ledger.CommitOptions{}, ledger.EvIssueCanceled, id, "", nil, func(tx *ledger.Tx, is *ledger.Issue) error {
		is.Worktrees = []ledger.Worktree{wt}
		return tx.PutIssue(is)
	}); err != nil {
		t.Fatal(err)
	}
	before, _, _ := e.l.Current(e.ctx, id)
	if len(before.Panes) != 1 || before.Tab == "" {
		t.Fatalf("a canceled job keeps its pane and tab: %+v", before)
	}

	if err := e.srv.Clean(e.ctx, id, time.Time{}); err != nil {
		t.Fatal(err)
	}
	calls, _ := e.fake.Snapshot()
	joined := strings.Join(calls, "\n")
	if _, ok, _ := e.fake.GetTab(e.ctx, before.Tab); ok || len(e.fake.Panes) != 0 || !strings.Contains(joined, "workspace.close") {
		t.Fatalf("clean must close the pane, the tab and the workspace they were all of: %v", calls)
	}
	is, _, _ := e.l.Current(e.ctx, id)
	if is.State != ledger.StateCanceled || len(is.Panes) != 0 || is.Tab != "" || len(is.Worktrees) != 0 {
		t.Fatalf("cleaned issue: %+v", is)
	}
	if sha, _ := e.l.Repo.Resolve(e.ctx, claim); sha != "" {
		t.Fatal("worktree claim must be released")
	}
	evs, _ := e.l.JobEvents(e.ctx, id)
	if last := evs[len(evs)-1]; last.Type != ledger.EvIssueCleaned {
		t.Fatalf("last event: %s", last.Type)
	}
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err == nil {
		t.Fatal("a cleaned job must not be cleaned again")
	}
	if err := ops.Retry(e.ctx, e.l, id); err == nil {
		t.Fatal("a cleaned job must not be retried")
	}
}

func TestCleanableBefore(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/f/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.command(["false"]);
}`})
	failed := e.file("f", "")
	e.passes(4)
	if e.state_(failed) != ledger.StateFailed {
		t.Fatalf("want failed, got %s", e.state_(failed))
	}
	queued, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "f", Body: "x", State: ledger.StateProposed})
	if err != nil {
		t.Fatal(err)
	}
	if ids, _ := ops.CleanableBefore(e.ctx, e.l, time.Now().Add(-time.Hour)); len(ids) != 0 {
		t.Fatalf("a job that just failed is not older than an hour: %v", ids)
	}
	ids, _ := ops.CleanableBefore(e.ctx, e.l, time.Now().Add(time.Hour))
	if !slices.Equal(ids, []string{failed}) {
		t.Fatalf("want only the failed job %s, got %v (proposed %s)", failed, ids, queued.ID)
	}
	if items, _ := ops.HumanItems(e.ctx, e.l, time.Now(), nil, nil); len(items) != 1 {
		t.Fatalf("a failed job needs a human: %v", items)
	}
	if err := e.srv.Clean(e.ctx, failed, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if ids, _ := ops.CleanableBefore(e.ctx, e.l, time.Now().Add(time.Hour)); len(ids) != 0 {
		t.Fatalf("a cleaned job is not listed again: %v", ids)
	}
	if items, _ := ops.HumanItems(e.ctx, e.l, time.Now(), nil, nil); len(items) != 0 {
		t.Fatalf("a cleaned failed job no longer needs a human: %v", items)
	}
}

// writeScratch leaves scratch at the top of job id's directory as an agent would, including a
// tree without write permission like a Go module cache, and returns its path.
func (e *env) writeScratch(id string) string {
	e.t.Helper()
	target := filepath.Join(e.srv.Paths.JobDir(id), "target")
	ro := filepath.Join(target, "ro")
	if err := os.MkdirAll(ro, 0o755); err != nil {
		e.t.Fatal(err)
	}
	for _, f := range []string{filepath.Join(target, "x"), filepath.Join(ro, "y")} {
		if err := os.WriteFile(f, []byte("scratch"), 0o600); err != nil {
			e.t.Fatal(err)
		}
	}
	if err := os.Chmod(ro, 0o555); err != nil {
		e.t.Fatal(err)
	}
	// Scratch that is meant to survive would otherwise make t.TempDir's cleanup fail.
	e.t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })
	return target
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestDoneJobLosesScratchAndKeepsSteps(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/subj/main.ts": subjectEcho})
	id := e.file("subj", "")
	e.passes(3)
	if got := e.state_(id); got != ledger.StateWaiting {
		e.dump(id)
		t.Fatalf("want waiting, got %s", got)
	}
	scratch := e.writeScratch(id)
	result := filepath.Join(e.srv.Paths.StepDir(id, 0), "result.json")
	if !exists(result) {
		t.Fatalf("%s must exist while the job runs", result)
	}
	e.passes(1)
	if !exists(filepath.Join(scratch, "x")) {
		t.Fatal("a running job keeps its scratch")
	}
	e.finish(id)
	if exists(scratch) {
		t.Fatal("a done job's scratch must be removed")
	}
	if !exists(result) {
		t.Fatalf("a done job's step files must be kept: %s", result)
	}
}

func TestCleanRemovesScratchOfAFailedJob(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/f/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.command(["false"]);
}`})
	id := e.file("f", "")
	e.passes(4)
	if e.state_(id) != ledger.StateFailed {
		t.Fatalf("want failed, got %s", e.state_(id))
	}
	scratch := e.writeScratch(id)
	result := filepath.Join(e.srv.Paths.StepDir(id, 0), "result.json")
	e.passes(2)
	if !exists(filepath.Join(scratch, "ro", "y")) || !exists(result) {
		t.Fatal("a failed job that can still be retried keeps everything")
	}
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if exists(scratch) {
		t.Fatal("a cleaned job's scratch must be removed")
	}
	if !exists(result) {
		t.Fatalf("a cleaned job's step files must be kept: %s", result)
	}
}

func TestStartupSweepRemovesOnlyTheScratchOfJobsThatAreOver(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{
		"workflows/subj/main.ts": subjectEcho,
		"workflows/f/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.command(["false"]);
}`,
		"workflows/ext/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.poll(["echo", "{\"state\":\"OPEN\"}"], { every: "1h", timeout: "24h", state: "external", until: (o: { state: string }) => o.state === "MERGED" });
}`,
	})
	done := e.file("subj", "")
	failed := e.file("f", "")
	cleaned := e.file("f", "")
	external := e.file("ext", "")
	e.passes(4)
	e.finish(done)
	for id, want := range map[string]string{failed: ledger.StateFailed, cleaned: ledger.StateFailed, external: ledger.StateExternal} {
		if got := e.state_(id); got != want {
			e.dump(id)
			t.Fatalf("want %s, got %s", want, got)
		}
	}
	if err := e.srv.Clean(e.ctx, cleaned, time.Time{}); err != nil {
		t.Fatal(err)
	}
	// Scratch written now stands for what jobs left before norman removed it on done and on clean.
	unknown := uuid.NewString()
	scratch := map[string]string{}
	for _, id := range []string{done, failed, cleaned, external, unknown} {
		scratch[id] = e.writeScratch(id)
	}
	doneResult := filepath.Join(e.srv.Paths.StepDir(done, 0), "result.json")

	e.srv.sweepScratch(e.ctx)

	for _, id := range []string{done, cleaned} {
		if exists(scratch[id]) {
			t.Fatalf("the scratch of %s, which is over, must be removed", e.state_(id))
		}
	}
	if !exists(doneResult) {
		t.Fatal("the sweep must keep step files")
	}
	for id, what := range map[string]string{failed: "a failed job that can be retried", external: "an external job", unknown: "a directory of no known job"} {
		if !exists(filepath.Join(scratch[id], "ro", "y")) {
			t.Fatalf("the scratch of %s must be kept", what)
		}
	}
}

// stoppedJob files a one-agent job, stops it and waits until its branch is merged.
func stoppedJob(e *env) string {
	e.t.Helper()
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return nil }
	e.fake.OnKeys = func(p *herdr.FakePane, keys []string) {
		if strings.Join(keys, " ") == "ctrl+c ctrl+c" {
			p.Kind, p.Name, p.Status = "", "", herdr.StatusUnknown
		}
	}
	id := e.file("one", "")
	e.passes(2)
	if err := ops.Stop(e.ctx, e.l, id, "test"); err != nil {
		e.t.Fatal(err)
	}
	e.passes(2)
	if sha, _ := e.l.Repo.Resolve(e.ctx, ledger.JobRef(id)); sha != "" {
		e.t.Fatal("canceled job branch must be merged")
	}
	return id
}

func TestCleanRefusesARunningJob(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return nil }
	id := e.file("one", "")
	e.passes(2)
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err == nil {
		t.Fatal("a running job must not be cleaned")
	}
}

func TestCleanKeepsTheRecordWhenHerdrFails(t *testing.T) {
	e := newEnv(t)
	id := stoppedJob(e)
	// Another job in the same workspace makes clean close the pane and tab one by one.
	e.file("one", "")
	e.passes(2)
	e.fake.CloseErr = errors.New("herdr is down")
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err == nil {
		t.Fatal("clean must fail when the pane cannot be closed")
	}
	is, _, _ := e.l.Current(e.ctx, id)
	if len(is.Panes) != 1 || is.Tab == "" {
		t.Fatalf("the pane that could not be closed and its tab stay recorded: %+v", is)
	}
	if _, ok, _ := e.fake.GetTab(e.ctx, is.Tab); !ok {
		t.Fatal("the tab must stay open while one of its panes could not be closed")
	}
	e.fake.CloseErr = nil
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err != nil {
		t.Fatalf("clean again: %v", err)
	}
	if is, _, _ := e.l.Current(e.ctx, id); len(is.Panes) != 0 || is.Tab != "" {
		t.Fatalf("cleaned issue: %+v", is)
	}
}

// cleanJobWorktree gives job id a worktree of a scratch repo on branch b, records it on the issue
// and claims it for owner when owner is not empty. A dirty worktree has an uncommitted file.
func cleanJobWorktree(t *testing.T, e *env, id, owner string, dirty bool) (ledger.Worktree, string) {
	t.Helper()
	repo := t.TempDir()
	wtPath := filepath.Join(t.TempDir(), "wt")
	for _, args := range [][]string{
		{"init", "-q", repo},
		{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init"},
		{"-C", repo, "worktree", "add", "-q", "-b", "b", wtPath},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if dirty {
		if err := os.WriteFile(filepath.Join(wtPath, "work"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	wt := ledger.Worktree{Repo: "o/r", Branch: "b", Path: wtPath}
	claim := ledger.WorktreeClaimRef(wt.Repo, wt.Branch)
	if owner != "" {
		if ok, err := e.l.Claim(e.ctx, claim, owner); !ok || err != nil {
			t.Fatalf("claim: %v %v", ok, err)
		}
	}
	if _, err := ops.Emit(e.ctx, e.l, ledger.MainRef, ledger.CommitOptions{}, ledger.EvIssueCanceled, id, "", nil, func(tx *ledger.Tx, is *ledger.Issue) error {
		is.Worktrees = []ledger.Worktree{wt}
		return tx.PutIssue(is)
	}); err != nil {
		t.Fatal(err)
	}
	return wt, claim
}

func TestCleanKeepsADirtyWorktree(t *testing.T) {
	e := newEnv(t)
	id := stoppedJob(e)
	wt, claim := cleanJobWorktree(t, e, id, id, true)
	// The clean runs two hours after the job ended, so its own events fall after the cutoff below.
	e.l.Now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	err := e.srv.Clean(e.ctx, id, time.Time{})
	e.l.Now = time.Now
	if err == nil {
		t.Fatal("clean must fail when the worktree has uncommitted work")
	}
	if ids, _ := ops.CleanableBefore(e.ctx, e.l, time.Now().Add(time.Hour)); !slices.Equal(ids, []string{id}) {
		t.Fatalf("a job its clean left open is still selected by when it ended: %v", ids)
	}
	if _, err := os.Stat(filepath.Join(wt.Path, "work")); err != nil {
		t.Fatalf("uncommitted work must be kept: %v", err)
	}
	if is, _, _ := e.l.Current(e.ctx, id); len(is.Worktrees) != 1 || len(is.Panes) != 0 || is.Tab != "" {
		t.Fatalf("only the worktree stays recorded: %+v", is)
	}
	if owner, _, _ := e.l.ClaimOwner(e.ctx, claim); owner != id {
		t.Fatalf("the claim stays with the job while its worktree is kept: %q", owner)
	}
	if ok, _ := ops.ClaimFor(e.ctx, e.l, claim, "01aaaaaa-0000-7000-8000-000000000000"); ok {
		t.Fatal("another job must not take the kept worktree")
	}
	if err := ops.Retry(e.ctx, e.l, id); err == nil {
		t.Fatal("a job whose clean has begun must not be retried")
	}
	_ = os.Remove(filepath.Join(wt.Path, "work"))
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err != nil {
		t.Fatalf("clean again: %v", err)
	}
	if _, err := os.Stat(wt.Path); !os.IsNotExist(err) {
		t.Fatalf("worktree must be removed: %v", err)
	}
	if owner, _, _ := e.l.ClaimOwner(e.ctx, claim); owner != "" {
		t.Fatalf("the claim must be released: %q", owner)
	}
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err == nil {
		t.Fatal("a fully cleaned job must not be cleaned again")
	}
}

func TestCleanLeavesAWorktreeAnotherJobClaimed(t *testing.T) {
	e := newEnv(t)
	id := stoppedJob(e)
	other := "01aaaaaa-0000-7000-8000-000000000000"
	wt, claim := cleanJobWorktree(t, e, id, other, false)
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt.Path); err != nil {
		t.Fatalf("the other job's worktree must stay: %v", err)
	}
	if owner, _, _ := e.l.ClaimOwner(e.ctx, claim); owner != other {
		t.Fatalf("the other job's claim must stay: %q", owner)
	}
	if is, _, _ := e.l.Current(e.ctx, id); len(is.Worktrees) != 0 {
		t.Fatalf("the cleaned job no longer records the worktree: %+v", is)
	}
}

func TestCleanLeavesTheWorktreeWhenHerdrFails(t *testing.T) {
	e := newEnv(t)
	id := stoppedJob(e)
	wt, claim := cleanJobWorktree(t, e, id, id, false)
	e.fake.CloseWorkspaceErr = errors.New("herdr is down")
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err == nil {
		t.Fatal("clean must fail when the pane cannot be closed")
	}
	e.fake.CloseWorkspaceErr = nil
	if _, err := os.Stat(wt.Path); err != nil {
		t.Fatalf("the worktree must stay while a pane may still use it: %v", err)
	}
	if owner, _, _ := e.l.ClaimOwner(e.ctx, claim); owner != id {
		t.Fatalf("the claim must stay: %q", owner)
	}
	if err := ops.Retry(e.ctx, e.l, id); err == nil {
		t.Fatal("a job whose clean has begun must not be retried")
	}
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err != nil {
		t.Fatalf("clean again: %v", err)
	}
	if _, err := os.Stat(wt.Path); !os.IsNotExist(err) {
		t.Fatalf("worktree must be removed: %v", err)
	}
}

// retryDuringClose runs fn, a `norman retry` from another process, while the server is closing
// the job's workspace.
type retryDuringClose struct {
	herdr.Herdr
	once sync.Once
	fn   func()
}

func (r *retryDuringClose) CloseWorkspace(ctx context.Context, id string) error {
	r.once.Do(r.fn)
	return r.Herdr.CloseWorkspace(ctx, id)
}

// A retry from another process during a clean's teardown waits for the clean, and is then refused.
func TestRetryDuringCleanIsRefused(t *testing.T) {
	e := newEnv(t)
	id := stoppedJob(e)
	wt, _ := cleanJobWorktree(t, e, id, id, false)
	cli, err := ledger.Open(e.ctx, e.l.Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cli.Repo.Close)
	retried := make(chan error, 1)
	e.srv.H = &retryDuringClose{Herdr: e.fake, fn: func() { go func() { retried <- ops.Retry(e.ctx, cli, id) }() }}
	err = e.srv.Clean(e.ctx, id, time.Time{})
	e.srv.H = e.fake
	if err != nil {
		t.Fatalf("clean: %v", err)
	}
	if err := <-retried; err == nil {
		t.Fatal("a retry during the teardown must be refused")
	}
	if _, err := os.Stat(wt.Path); !os.IsNotExist(err) {
		t.Fatalf("worktree must be removed: %v", err)
	}
	if is, _, _ := e.l.Current(e.ctx, id); is.State != ledger.StateCanceled {
		t.Fatalf("want canceled, got %s", is.State)
	}
}

// A clean asked for while a retry is between its checks and its commit waits for the retry, and is
// then refused, since the issue is queued again.
func TestCleanBetweenRetrysCheckAndCommit(t *testing.T) {
	e := newEnv(t)
	id := stoppedJob(e)
	// Commit reads the clock after Retry's own checks.
	fired := false
	cleaned := make(chan error, 1)
	e.l.Now = func() time.Time {
		if !fired {
			fired = true
			go func() { cleaned <- e.srv.Clean(e.ctx, id, time.Time{}) }()
		}
		return time.Now()
	}
	retryErr := ops.Retry(e.ctx, e.l, id)
	cleanErr := <-cleaned
	e.l.Now = time.Now
	if retryErr != nil {
		t.Fatalf("retry: %v", retryErr)
	}
	if cleanErr == nil {
		t.Fatal("a clean of an issue retried meanwhile must be refused")
	}
	evs, _ := e.l.JobEvents(e.ctx, id)
	for _, ev := range evs {
		if ev.Type == ledger.EvIssueCleaned {
			t.Fatal("issue.cleaned must not follow issue.retried")
		}
	}
}

// A retry of a cleaned issue is refused as cleaned and holds no subject claim.
func TestRetryRefusedByCleanReleasesTheSubjectClaim(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "one", Subject: "o/r#9", Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ops.Stop(e.ctx, e.l, is.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Clean(e.ctx, is.ID, time.Time{}); err != nil {
		t.Fatalf("clean: %v", err)
	}
	if retryErr := ops.Retry(e.ctx, e.l, is.ID); !errors.Is(retryErr, ops.ErrCleaned) {
		t.Fatalf("want the retry refused as cleaned, got %v", retryErr)
	}
	ref, _ := ledger.SubjectClaimRef("one", "o/r#9")
	if owner, _, _ := e.l.ClaimOwner(e.ctx, ref); owner != "" {
		t.Fatalf("a refused retry must hold no subject claim: %q", owner)
	}
}

// The job is retried and stopped again an hour later, after clean --older-than selected it and
// before the clean of it runs. The clean checks the cutoff again and leaves the job.
func TestCleanRechecksTheCutoffWhenItRetiresTheJob(t *testing.T) {
	e := newEnv(t)
	id := stoppedJob(e)
	before := time.Now().Add(time.Minute)
	e.l.Now = func() time.Time { return time.Now().Add(time.Hour) }
	if err := ops.Retry(e.ctx, e.l, id); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if err := ops.Stop(e.ctx, e.l, id, "again"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	e.l.Now = time.Now
	err := e.srv.Clean(e.ctx, id, before)
	if err == nil || !strings.Contains(err.Error(), "cutoff") {
		t.Fatalf("a job that ended again after the cutoff must not be cleaned: %v", err)
	}
	if v, _ := job.Load(e.ctx, e.l, id); v.Cleaned {
		t.Fatal("issue.cleaned must not be recorded")
	}
	if is, _, _ := e.l.Current(e.ctx, id); len(is.Panes) == 0 || is.Tab == "" {
		t.Fatalf("nothing is torn down: %+v", is)
	}
}

func TestCleanReleasesTheSubjectClaimOfAJobStoppedWhileQueued(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	is, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: "one", Subject: "o/r#9", Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ops.Stop(e.ctx, e.l, is.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if err := ops.Retry(e.ctx, e.l, is.ID); err != nil {
		t.Fatal(err)
	}
	if err := ops.Stop(e.ctx, e.l, is.ID, "test"); err != nil {
		t.Fatal(err)
	}
	// norman stop releases the claim now, but one from before that, or on a shared ledger before
	// the mirror had the cancel, is still held.
	ref, _ := ledger.SubjectClaimRef("one", "o/r#9")
	if ok, err := ops.ClaimFor(e.ctx, e.l, ref, is.ID); err != nil || !ok {
		t.Fatalf("setup: %v %v", ok, err)
	}
	if err := e.srv.Clean(e.ctx, is.ID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if owner, _, _ := e.l.ClaimOwner(e.ctx, ref); owner != "" {
		t.Fatalf("clean must release the subject claim: %q", owner)
	}
}

func TestCleanKeepsTheWorktreeRecordedWhenTheClaimCannotBeReleased(t *testing.T) {
	e := newEnv(t)
	id := stoppedJob(e)
	wt, claim := cleanJobWorktree(t, e, id, id, false)
	lock := filepath.Join(e.l.Path, claim+".lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err == nil {
		t.Fatal("clean must fail when the claim cannot be released")
	}
	if is, _, _ := e.l.Current(e.ctx, id); len(is.Worktrees) != 1 {
		t.Fatalf("the worktree stays recorded until its claim is released: %+v", is)
	}
	_ = os.Remove(lock)
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err != nil {
		t.Fatalf("clean again: %v", err)
	}
	if owner, _, _ := e.l.ClaimOwner(e.ctx, claim); owner != "" {
		t.Fatalf("the claim must be released: %q", owner)
	}
	if _, err := os.Stat(wt.Path); !os.IsNotExist(err) {
		t.Fatalf("worktree must be removed: %v", err)
	}
}

// tabLookupFails makes GetTab fail, as when the Herdr socket does not answer.
type tabLookupFails struct{ herdr.Herdr }

func (*tabLookupFails) GetTab(context.Context, string) (herdr.Tab, bool, error) { //nostyle:getters
	return herdr.Tab{}, false, errors.New("herdr does not answer")
}

func TestCleanClosesNothingWhenTheTabLookupFails(t *testing.T) {
	e := newEnv(t)
	id := stoppedJob(e)
	before, _, _ := e.l.Current(e.ctx, id)
	e.srv.H = &tabLookupFails{e.fake}
	err := e.srv.Clean(e.ctx, id, time.Time{})
	e.srv.H = e.fake
	if err == nil {
		t.Fatal("clean must fail when the tab cannot be looked up")
	}
	if _, ok, _ := e.fake.GetTab(e.ctx, before.Tab); !ok || len(e.fake.Panes) == 0 {
		t.Fatal("no pane or tab may be closed before the workspace is known")
	}
	if is, _, _ := e.l.Current(e.ctx, id); !slices.Equal(is.Panes, before.Panes) || is.Tab != before.Tab {
		t.Fatalf("the pane and tab stay recorded: %+v", is)
	}
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err != nil {
		t.Fatalf("clean again: %v", err)
	}
	calls, _ := e.fake.Snapshot()
	if !strings.Contains(strings.Join(calls, "\n"), "workspace.close") {
		t.Fatalf("the emptied workspace must be closed: %v", calls)
	}
}

func TestCleanKeepsEverythingWhenTheWorkspaceCannotBeClosed(t *testing.T) {
	e := newEnv(t)
	id := stoppedJob(e)
	before, _, _ := e.l.Current(e.ctx, id)
	e.fake.CloseWorkspaceErr = errors.New("herdr is down")
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err == nil {
		t.Fatal("clean must fail when the workspace cannot be closed")
	}
	e.fake.CloseWorkspaceErr = nil
	if is, _, _ := e.l.Current(e.ctx, id); !slices.Equal(is.Panes, before.Panes) || is.Tab != before.Tab {
		t.Fatalf("the pane and tab stay recorded so the workspace can be found again: %+v", is)
	}
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err != nil {
		t.Fatalf("clean again: %v", err)
	}
	if len(e.fake.Workspaces) != 0 || len(e.fake.Panes) != 0 {
		t.Fatalf("the workspace must be closed: %v %v", e.fake.Workspaces, e.fake.Panes)
	}
}

func TestCleanKeepsTheListFailureRetryable(t *testing.T) {
	e := newEnv(t)
	id := stoppedJob(e)
	before, _, _ := e.l.Current(e.ctx, id)
	e.fake.LookupErr = errors.New("socket down")
	err := e.srv.Clean(e.ctx, id, time.Time{})
	e.fake.LookupErr = nil
	if err == nil {
		t.Fatal("clean must fail when the workspace's panes cannot be listed")
	}
	if _, ok, _ := e.fake.GetTab(e.ctx, before.Tab); !ok {
		t.Fatal("nothing may be closed")
	}
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err != nil {
		t.Fatalf("clean again: %v", err)
	}
}

func TestCleanLeavesAWorkspaceSharedWithAnotherJob(t *testing.T) {
	e := newEnv(t)
	a := stoppedJob(e)
	isA, _, _ := e.l.Current(e.ctx, a)
	tabA, _, _ := e.fake.GetTab(e.ctx, isA.Tab)
	b := e.file("one", "")
	e.passes(2)
	isB, _, _ := e.l.Current(e.ctx, b)
	tabB, ok, _ := e.fake.GetTab(e.ctx, isB.Tab)
	if !ok || tabB.WorkspaceID != tabA.WorkspaceID {
		t.Fatalf("setup: the second job's tab shares the workspace: %+v %+v", tabA, tabB)
	}
	if err := e.srv.Clean(e.ctx, a, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := e.fake.GetTab(e.ctx, isA.Tab); ok {
		t.Fatal("the cleaned job's tab must be closed")
	}
	if _, ok, _ := e.fake.GetTab(e.ctx, isB.Tab); !ok {
		t.Fatal("the other job's tab must stay")
	}
	if _, ok := e.fake.Workspaces[tabA.WorkspaceID]; !ok {
		t.Fatal("the shared workspace must stay")
	}
}

func TestCompleteJobWaitsForThePanesToClose(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": oneAgent})
	e.reply = func(dir, prompt string) any { return map[string]any{"status": "succeeded", "summary": "done"} }
	id := e.file("one", "")
	e.fake.CloseWorkspaceErr = errors.New("herdr is down")
	e.passes(3)
	if st := e.state_(id); st == ledger.StateDone {
		t.Fatal("a job whose panes could not be closed must not be done yet")
	}
	e.fake.CloseWorkspaceErr = nil
	e.passes(2)
	if st := e.state_(id); st != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", st)
	}
	if len(e.fake.Panes) != 0 {
		t.Fatalf("the panes must be closed: %v", e.fake.Panes)
	}
}

func TestCleanKeepsALockedWorktreeRegistration(t *testing.T) {
	e := newEnv(t)
	id := stoppedJob(e)
	repo := t.TempDir()
	wtPath := filepath.Join(repo, ".worktrees", "b")
	for _, args := range [][]string{
		{"init", "-q", repo},
		{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init"},
		{"-C", repo, "worktree", "add", "-q", "-b", "b", wtPath},
		{"-C", repo, "worktree", "lock", wtPath},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	wt := ledger.Worktree{Repo: "o/r", Branch: "b", Path: wtPath}
	claim := ledger.WorktreeClaimRef(wt.Repo, wt.Branch)
	if ok, err := e.l.Claim(e.ctx, claim, id); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if _, err := ops.Emit(e.ctx, e.l, ledger.MainRef, ledger.CommitOptions{}, ledger.EvIssueCanceled, id, "", nil, func(tx *ledger.Tx, is *ledger.Issue) error {
		is.Worktrees = []ledger.Worktree{wt}
		return tx.PutIssue(is)
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(wtPath); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err == nil {
		t.Fatal("clean must fail while git keeps the locked registration")
	}
	if owner, _, _ := e.l.ClaimOwner(e.ctx, claim); owner != id {
		t.Fatalf("the claim must stay: %q", owner)
	}
	if is, _, _ := e.l.Current(e.ctx, id); len(is.Worktrees) != 1 {
		t.Fatalf("the worktree stays recorded: %+v", is)
	}
	if out, err := exec.Command("git", "-C", repo, "worktree", "unlock", wtPath).CombinedOutput(); err != nil {
		t.Fatalf("unlock: %v %s", err, out)
	}
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err != nil {
		t.Fatalf("clean again: %v", err)
	}
	if owner, _, _ := e.l.ClaimOwner(e.ctx, claim); owner != "" {
		t.Fatalf("the claim must be released: %q", owner)
	}
}

func TestWorktreeStepGivesBackTheClaimWhenTheRepoCannotBeFound(t *testing.T) {
	e := newEnv(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ghq"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil { //nolint:gosec // a test script
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	e.push(map[string]string{"workflows/wt/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.worktree({ repo: "o/r", branch: "b" });
}`})
	id := e.file("wt", "")
	e.passes(3)
	v, _ := job.Load(e.ctx, e.l, id)
	if len(v.Steps) != 1 || v.Steps[0].Finished == nil || v.Steps[0].Finished.Status != "failed" {
		e.dump(id)
		t.Fatal("the worktree step must fail")
	}
	if owner, _, _ := e.l.ClaimOwner(e.ctx, ledger.WorktreeClaimRef("o/r", "b")); owner != "" {
		t.Fatalf("a claim for a worktree that was never made must be given back: %q", owner)
	}
}

func TestCleanKeepsTheWorktreeWhenGhqCannotFindItsRepo(t *testing.T) {
	for _, tt := range []struct {
		name string
		path func(t *testing.T) string
	}{
		{name: "ghq fails", path: func(t *testing.T) string {
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "ghq"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil { //nolint:gosec // a test script
				t.Fatal(err)
			}
			return bin + string(os.PathListSeparator) + os.Getenv("PATH")
		}},
		{name: "ghq is missing", path: func(t *testing.T) string {
			gitBin, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			if err := os.Symlink(gitBin, filepath.Join(bin, "git")); err != nil {
				t.Fatal(err)
			}
			return bin
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			id := stoppedJob(e)
			wt, claim := cleanJobWorktree(t, e, id, id, false)
			common, err := exec.Command("git", "-C", wt.Path, "rev-parse", "--path-format=absolute", "--git-common-dir").Output() //nolint:gosec // a worktree under t.TempDir
			if err != nil {
				t.Fatal(err)
			}
			repo := filepath.Dir(strings.TrimSpace(string(common)))
			if err := os.RemoveAll(wt.Path); err != nil {
				t.Fatal(err)
			}
			orig := os.Getenv("PATH")
			t.Setenv("PATH", tt.path(t))
			if err := e.srv.Clean(e.ctx, id, time.Time{}); err == nil {
				t.Fatal("clean must fail while the repository cannot be looked up")
			}
			if owner, _, _ := e.l.ClaimOwner(e.ctx, claim); owner != id {
				t.Fatalf("the claim must stay: %q", owner)
			}
			if is, _, _ := e.l.Current(e.ctx, id); len(is.Worktrees) != 1 {
				t.Fatalf("the worktree stays recorded: %+v", is)
			}
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "ghq"), []byte("#!/bin/sh\n[ \"$1\" = list ] && echo "+shellQuote(repo)+"\n"), 0o755); err != nil { //nolint:gosec // a test script
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+orig)
			if err := e.srv.Clean(e.ctx, id, time.Time{}); err != nil {
				t.Fatalf("clean again: %v", err)
			}
			if out, err := exec.Command("git", "-C", repo, "worktree", "add", wt.Path, "b").CombinedOutput(); err != nil { //nolint:gosec // paths under t.TempDir
				t.Fatalf("the branch must be free again: %v %s", err, out)
			}
		})
	}
}

func TestWorktreeStepRetriesAClaimItCouldNotGiveBack(t *testing.T) {
	e := newEnv(t)
	claim := ledger.WorktreeClaimRef("o/r", "b")
	lock := filepath.Join(e.l.Path, claim+".lock")
	// The lookup fails after the claim was taken, and leaves the claim ref locked so that giving
	// it back fails too.
	bin := t.TempDir()
	ghq := filepath.Join(bin, "ghq")
	if err := os.WriteFile(ghq, []byte("#!/bin/sh\ntouch "+shellQuote(lock)+"\nexit 1\n"), 0o755); err != nil { //nolint:gosec // a test script
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	e.push(map[string]string{"workflows/wt/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.worktree({ repo: "o/r", branch: "b" });
}`})
	id := e.file("wt", "")
	e.passes(2)
	v, _ := job.Load(e.ctx, e.l, id)
	if len(v.Steps) != 1 || v.Steps[0].Finished != nil {
		e.dump(id)
		t.Fatal("the step must stay in flight while its claim cannot be given back")
	}
	if owner, _, _ := e.l.ClaimOwner(e.ctx, claim); owner != id {
		t.Fatalf("setup: the claim is still held: %q", owner)
	}
	if err := os.WriteFile(ghq, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil { //nolint:gosec // a test script
		t.Fatal(err)
	}
	_ = os.Remove(lock)
	e.passes(2)
	v, _ = job.Load(e.ctx, e.l, id)
	if len(v.Steps) != 1 || v.Steps[0].Finished == nil || v.Steps[0].Finished.Status != "failed" {
		e.dump(id)
		t.Fatal("the worktree step must fail once the claim is given back")
	}
	if owner, _, _ := e.l.ClaimOwner(e.ctx, claim); owner != "" {
		t.Fatalf("the claim must be given back: %q", owner)
	}
}

func TestCleanPrunesAWorktreeDeletedByHandInsideItsRepo(t *testing.T) {
	e := newEnv(t)
	id := stoppedJob(e)
	repo := t.TempDir()
	// The layout stepWorktree creates, found from the nearest existing ancestor without ghq.
	wtPath := filepath.Join(repo, ".worktrees", "b")
	for _, args := range [][]string{
		{"init", "-q", repo},
		{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init"},
		{"-C", repo, "worktree", "add", "-q", "-b", "b", wtPath},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(gitBin, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if _, err := exec.LookPath("ghq"); err == nil {
		t.Fatal("ghq must not be reachable")
	}
	wt := ledger.Worktree{Repo: "o/r", Branch: "b", Path: wtPath}
	if _, err := ops.Emit(e.ctx, e.l, ledger.MainRef, ledger.CommitOptions{}, ledger.EvIssueCanceled, id, "", nil, func(tx *ledger.Tx, is *ledger.Issue) error {
		is.Worktrees = []ledger.Worktree{wt}
		return tx.PutIssue(is)
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(wtPath); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "worktree", "add", wtPath, "b").CombinedOutput(); err != nil {
		t.Fatalf("the branch must be free to check out at the same path again: %v %s", err, out)
	}
}

func TestCleanPrunesAWorktreeDeletedByHand(t *testing.T) {
	e := newEnv(t)
	id := stoppedJob(e)
	wt, claim := cleanJobWorktree(t, e, id, id, false)
	common, err := exec.Command("git", "-C", wt.Path, "rev-parse", "--path-format=absolute", "--git-common-dir").Output() //nolint:gosec // a worktree under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Dir(strings.TrimSpace(string(common)))
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ghq"), []byte("#!/bin/sh\n[ \"$1\" = list ] && echo "+shellQuote(repo)+"\n"), 0o755); err != nil { //nolint:gosec // a test script
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.RemoveAll(wt.Path); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if owner, _, _ := e.l.ClaimOwner(e.ctx, claim); owner != "" {
		t.Fatalf("the claim must be released: %q", owner)
	}
	if out, err := exec.Command("git", "-C", repo, "worktree", "add", wt.Path, "b").CombinedOutput(); err != nil {
		t.Fatalf("the branch must be free to check out at the same path again: %v %s", err, out)
	}
}

func TestLargestPane(t *testing.T) {
	tests := []struct {
		name     string
		layout   []herdr.PaneRect
		live     []string
		wantPane string
		wantDir  herdr.SplitDirection
	}{
		{
			name:     "a wide tab is split side by side",
			layout:   []herdr.PaneRect{{PaneID: "a", Width: 161, Height: 52}},
			live:     []string{"a"},
			wantPane: "a",
			wantDir:  herdr.SplitRight,
		},
		{
			name:     "a tall pane is split top and bottom",
			layout:   []herdr.PaneRect{{PaneID: "a", Width: 81, Height: 52}, {PaneID: "b", X: 81, Width: 80, Height: 52}},
			live:     []string{"a", "b"},
			wantPane: "a",
			wantDir:  herdr.SplitDown,
		},
		{
			name: "the largest pane is split",
			layout: []herdr.PaneRect{
				{PaneID: "a", Width: 81, Height: 26}, {PaneID: "c", Y: 26, Width: 81, Height: 26},
				{PaneID: "b", X: 81, Width: 80, Height: 52},
			},
			live:     []string{"a", "b", "c"},
			wantPane: "b",
			wantDir:  herdr.SplitDown,
		},
		{
			name: "an odd width that would leave a half below half the largest is split down",
			layout: []herdr.PaneRect{
				{PaneID: "a", Width: 81, Height: 26}, {PaneID: "c", Y: 26, Width: 81, Height: 26},
				{PaneID: "b", X: 81, Width: 80, Height: 26}, {PaneID: "d", X: 81, Y: 26, Width: 80, Height: 26},
			},
			live:     []string{"a", "b", "c", "d"},
			wantPane: "a",
			wantDir:  herdr.SplitDown,
		},
		{
			name:     "an odd height that would leave a half below half the largest is split right",
			layout:   []herdr.PaneRect{{PaneID: "a", Width: 51, Height: 33}, {PaneID: "b", X: 51, Width: 50, Height: 33}},
			live:     []string{"a", "b"},
			wantPane: "a",
			wantDir:  herdr.SplitRight,
		},
		{
			name:     "a pane of another job is never split",
			layout:   []herdr.PaneRect{{PaneID: "a", Width: 40, Height: 52}, {PaneID: "x", X: 40, Width: 121, Height: 52}},
			live:     []string{"a"},
			wantPane: "a",
			wantDir:  herdr.SplitDown,
		},
		{
			name:     "a layout without the job's panes falls back to the first one",
			layout:   []herdr.PaneRect{{PaneID: "x", Width: 161, Height: 52}},
			live:     []string{"a", "b"},
			wantPane: "a",
			wantDir:  herdr.SplitRight,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pane, dir := largestPane(tt.layout, tt.live)
			if pane != tt.wantPane || dir != tt.wantDir {
				t.Errorf("largestPane() = %s %s, want %s %s", pane, dir, tt.wantPane, tt.wantDir)
			}
		})
	}
}

// TestLargestPaneKeepsPanesAtLeastHalfTheLargest adds panes to tabs of many sizes and checks
// that no pane is ever smaller than half of the largest, unless no split of any pane could have
// kept that: in whole cells a pane of odd area has no two equal halves, so when the largest area
// is odd and shared, half of it cannot be reached.
func TestLargestPaneKeepsPanesAtLeastHalfTheLargest(t *testing.T) {
	ctx := context.Background()
	halves := func(r herdr.PaneRect, dir herdr.SplitDirection) (int, int) {
		if dir == herdr.SplitDown {
			return r.Width * (r.Height / 2), r.Width * (r.Height - r.Height/2)
		}
		return (r.Width / 2) * r.Height, (r.Width - r.Width/2) * r.Height
	}
	balanced := func(layout []herdr.PaneRect, split string, lo, hi int) bool {
		mn, mx := lo, hi
		for _, r := range layout {
			if r.PaneID != split {
				mn, mx = min(mn, r.Width*r.Height), max(mx, r.Width*r.Height)
			}
		}
		return 2*mn >= mx
	}
	for w := 20; w <= 240; w++ {
		for h := 10; h <= 80; h++ {
			f := herdr.NewFake()
			_, _, root, err := f.CreateWorkspace(ctx, "norman", "/", nil)
			if err != nil {
				t.Fatal(err)
			}
			f.Panes[root].Rect = herdr.PaneRect{Width: w, Height: h}
			live := []string{root}
			for n := 2; n <= 10; n++ {
				layout, err := f.PaneLayout(ctx, root)
				if err != nil {
					t.Fatal(err)
				}
				pane, dir := largestPane(layout, live)
				var target herdr.PaneRect
				for _, r := range layout {
					if r.PaneID == pane {
						target = r
					}
				}
				lo, hi := halves(target, dir)
				if !balanced(layout, pane, lo, hi) {
					for _, r := range layout {
						for _, d := range []herdr.SplitDirection{herdr.SplitRight, herdr.SplitDown} {
							if lo, hi := halves(r, d); balanced(layout, r.PaneID, lo, hi) {
								t.Fatalf("%dx%d with %d panes: split %s %s leaves a pane below half the largest, %s %s would not (%+v)", w, h, n, pane, dir, r.PaneID, d, layout)
							}
						}
					}
				}
				p, err := f.SplitPane(ctx, pane, dir, "/", nil)
				if err != nil {
					t.Fatal(err)
				}
				live = append(live, p)
			}
		}
	}
}

func TestJobPanesStayBalanced(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.agent({ label: "a", prompt: "a" });
  w.agent({ label: "b", prompt: "b" });
  w.agent({ label: "c", prompt: "c" });
  w.agent({ label: "d", prompt: "d" });
}`})
	var sizes []string
	turn := 0
	e.reply = func(dir, prompt string) any {
		turn++
		if turn == 4 {
			// The job's tab is closed once the job is done, so the layout is taken while the
			// last pane works.
			var rects []herdr.PaneRect
			for _, p := range e.fake.Panes {
				rects = append(rects, p.Rect)
			}
			slices.SortFunc(rects, func(a, b herdr.PaneRect) int {
				if a.X != b.X {
					return a.X - b.X
				}
				return a.Y - b.Y
			})
			for _, r := range rects {
				sizes = append(sizes, fmt.Sprintf("%d,%d %dx%d", r.X, r.Y, r.Width, r.Height))
			}
		}
		return map[string]any{"status": "succeeded", "summary": "done"}
	}
	id := e.file("one", "")
	e.passes(20)
	if e.state_(id) != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", e.state_(id))
	}
	want := []string{"0,0 81x26", "0,26 81x26", "81,0 80x26", "81,26 80x26"}
	if !slices.Equal(sizes, want) {
		t.Fatalf("want a 2x2 grid %v, got %v (calls %v)", want, sizes, e.fake.Calls)
	}
}

func TestJobPaneSplitsWithoutALayout(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.agent({ label: "a", prompt: "a" });
  w.agent({ label: "b", prompt: "b" });
}`})
	e.reply = func(dir, prompt string) any {
		return map[string]any{"status": "succeeded", "summary": "done"}
	}
	e.fake.LayoutErr = errors.New("layout unavailable")
	id := e.file("one", "")
	e.passes(10)
	if e.state_(id) != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", e.state_(id))
	}
	if !slices.ContainsFunc(e.fake.Calls, func(c string) bool { return strings.HasPrefix(c, "pane.split ") && strings.HasSuffix(c, " right") }) {
		t.Fatalf("want a split to the right, got %v", e.fake.Calls)
	}
}

func TestStartupSweepKeepsTheScratchOfACleanedJobWhoseTeardownFailed(t *testing.T) {
	e := newEnv(t)
	id := stoppedJob(e)
	// Another job in the same workspace makes clean close the pane and tab one by one.
	e.file("one", "")
	e.passes(2)
	scratch := e.writeScratch(id)
	e.fake.CloseErr = errors.New("herdr is down")
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err == nil {
		t.Fatal("clean must fail when the pane cannot be closed")
	}
	e.srv.sweepScratch(e.ctx)
	if !exists(filepath.Join(scratch, "ro", "y")) {
		t.Fatal("the sweep must keep the scratch while a pane of the job is still recorded")
	}
	e.fake.CloseErr = nil
	if err := e.srv.Clean(e.ctx, id, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if exists(scratch) {
		t.Fatal("scratch must go once the clean completes")
	}
}
