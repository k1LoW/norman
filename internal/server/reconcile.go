package server

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/k1LoW/norman/internal/herdr"
	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
	"github.com/k1LoW/norman/internal/workflow"
)

var ErrLimit = errors.New("too many steps for one job (limits.steps_per_job)")

// Pass is one reconcile pass over every issue. Nothing waits inside it for an agent to finish.
func (s *Server) Pass(ctx context.Context) {
	s.passMu.Lock()
	defer s.passMu.Unlock()
	if _, _, err := s.H.Ping(ctx); err != nil {
		if s.herdrOK {
			s.logf(slog.LevelWarn, "herdr session is not running; holding", "err", err)
		}
		s.mu.Lock()
		s.herdrOK = false
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	s.herdrOK = true
	s.mu.Unlock()

	issues, err := s.L.ListIssues(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.logf(slog.LevelError, "list issues", "err", err)
		}
		return
	}
	shared := s.L.Shared(ctx)
	claimable := !shared || s.caughtUp(ctx)
	var queued []*ledger.Issue
	for _, is := range issues {
		if ctx.Err() != nil {
			return
		}
		if is.State == ledger.StateDone || is.State == ledger.StateCanceled {
			if sha, _ := s.L.Repo.Resolve(ctx, ledger.JobRef(is.ID)); sha != "" {
				s.finalize(ctx, is)
			}
			continue
		}
		jobSHA, _ := s.L.Repo.Resolve(ctx, ledger.JobRef(is.ID))
		switch {
		case jobSHA != "" && !ledger.Active(is.State):
			s.finalize(ctx, is)
		case jobSHA != "":
			if err := s.reconcileJob(ctx, is.ID); err != nil {
				s.logf(slog.LevelError, "reconcile", "job", ledger.ShortID(is.ID), "err", err)
			}
		case is.State == ledger.StateQueued && claimable && (!shared || s.mayStart(ctx, is)):
			queued = append(queued, is)
		}
		s.notifyState(ctx, is.ID)
	}
	if !shared {
		s.releaseAbandonedSubjects(ctx)
	}
	sort.Slice(queued, func(i, j int) bool { return queued[i].ID < queued[j].ID })
	for _, is := range queued {
		if !s.slotAvailable(ctx) {
			break
		}
		if err := s.startJob(ctx, is); err != nil {
			s.logf(slog.LevelError, "start", "job", ledger.ShortID(is.ID), "err", err)
			continue
		}
		// A job left queued, waiting for a claim, has no revision to run yet.
		if sha, _ := s.L.Repo.Resolve(ctx, ledger.JobRef(is.ID)); sha == "" {
			continue
		}
		if err := s.reconcileJob(ctx, is.ID); err != nil {
			s.logf(slog.LevelError, "reconcile", "job", ledger.ShortID(is.ID), "err", err)
		}
	}
}

// slotAvailable counts running agent steps across the ledger (waiting jobs and polls do not
// count).
func (s *Server) slotAvailable(ctx context.Context) bool {
	return s.runningAgents(ctx) < s.Cfg.Limits.Concurrency
}

func (s *Server) runningAgents(ctx context.Context) int {
	refs, err := s.L.Repo.ForEachRef(ctx, strings.TrimSuffix(ledger.JobsPrefix, "/"))
	if err != nil {
		return 0
	}
	n := 0
	for _, r := range refs {
		id := strings.TrimPrefix(r.Name, ledger.JobsPrefix)
		v, err := job.Load(ctx, s.L, id)
		if err != nil || v.Issue.State != ledger.StateRunning {
			continue
		}
		if st := v.InFlight(); st != nil && st.Kind == job.KindAgent {
			n++
		}
	}
	return n
}

func (s *Server) notifyState(ctx context.Context, id string) {
	v, err := job.Load(ctx, s.L, id)
	if err != nil {
		return
	}
	// issue.told and issue.parked do not move the job, so they must not make an old state look
	// newly entered.
	last := time.Time{}
	for _, e := range slices.Backward(v.Events) {
		if e.Type != ledger.EvIssueTold && e.Type != ledger.EvIssueParked {
			last = e.Time
			break
		}
	}
	if last.Before(s.started.Add(-time.Second)) {
		return // entered before this server started; already notified then
	}
	if v.Cleaned {
		return
	}
	short := ledger.ShortID(id)
	switch v.Issue.State {
	case ledger.StateWaiting:
		if qs := v.OpenQuestions(); len(qs) > 0 {
			q := qs[len(qs)-1]
			s.notifyOnce(ctx, "w:"+id+":"+q.QID, "norman "+short+" waiting", q.QID+": "+firstLine(q.Question.Question))
		}
	case ledger.StateFailed:
		s.notifyOnce(ctx, "f:"+id+":"+last.String(), "norman "+short+" failed", v.Issue.Workflow+" "+v.Issue.Subject)
	case ledger.StateExternal:
		s.notifyOnce(ctx, "r:"+id+":"+v.LastWaiting.String()+ops.EnteringEvent(v), "norman "+short+" external", externalBody(v))
	}
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return s
}

// startJob takes the subject claim, cuts jobs/<id> from main and records issue.started with the
// main commit as workflow_rev.
func (s *Server) startJob(ctx context.Context, is *ledger.Issue) error {
	unlock, ok, err := s.L.TryLockIssues()
	if err != nil {
		return err
	}
	if !ok {
		return nil // a stop is deciding about an issue; the next pass looks again
	}
	defer unlock()
	// On a shared ledger the job claim comes first, so that only the node holding it decides
	// anything about the issue, even that its workflow is missing.
	if s.L.Shared(ctx) {
		s.mu.Lock()
		claiming := s.shared.claiming == is.ID
		own := s.shared.own[is.ID]
		s.mu.Unlock()
		if claiming {
			return nil // the claim is taken but not yet checked against the mirror's main
		}
		// Only a claim claimShared took and stillQueued checked starts a job. A claim norman stop
		// took is for canceling the issue, and one a stop left behind when it was killed has not
		// been checked against the mirror's main.
		if owner, sha, err := s.L.ClaimOwner(ctx, ledger.JobClaimRef(is.ID)); err != nil {
			return err
		} else if owner != is.ID || own != sha {
			s.claimShared(ctx, is)
			return nil
		}
	}
	mainHead, err := s.L.Repo.Resolve(ctx, ledger.MainRef)
	if err != nil {
		return err
	}
	// The job branches from main here, which must have what the mirror had when the claim was
	// taken, such as an earlier run of the same issue on another node. The sync merges it soon.
	if s.L.Shared(ctx) {
		if mirror, _ := s.L.Repo.Resolve(ctx, ledger.MirrorMainRef); mirror != "" && !s.L.Repo.IsAncestor(ctx, mirror, mainHead) {
			return nil
		}
	}
	if ok, _ := s.L.Repo.Exists(ctx, mainHead, "workflows/"+is.Workflow+"/main.ts"); !ok {
		_, err := ops.Emit(ctx, s.L, ledger.MainRef, ledger.CommitOptions{}, ledger.EvIssueFailed, is.ID, is.Subject,
			map[string]any{"reason": "workflow " + is.Workflow + " does not exist"}, func(tx *ledger.Tx, cur *ledger.Issue) error {
				if cur.State != ledger.StateQueued {
					return ledger.ErrAbort
				}
				cur.State = ledger.StateFailed
				cur.Body = ledger.AppendToSection(cur.Body, ledger.SectionDecisions, fmt.Sprintf("- %s not started. workflow %s does not exist", ledger.Timestamp(tx.Time), is.Workflow))
				return tx.PutIssue(cur)
			})
		if errors.Is(err, ledger.ErrAbort) {
			return nil
		}
		// A retry took the subject claim for the job that will now never start. A shared ledger
		// leaves it to ReleaseFinishedClaims, which waits until the mirror has the failure.
		if err == nil && is.Subject != "" && !s.L.Shared(ctx) {
			ref, _ := ledger.SubjectClaimRef(is.Workflow, is.Subject)
			if err := s.L.ReleaseOwned(ctx, ref, is.ID); err != nil {
				s.logf(slog.LevelWarn, "release the subject claim; the next pass retries", "job", ledger.ShortID(is.ID), "err", err)
			}
		}
		return err
	}
	claimed := ""
	if is.Subject != "" {
		ref, _ := ledger.SubjectClaimRef(is.Workflow, is.Subject)
		// On a shared ledger claimShared took it already, and asking the mirror again here would
		// hold up the pass.
		if owner, _, err := s.L.ClaimOwner(ctx, ref); err != nil {
			return err
		} else if owner != is.ID {
			ok, err := ops.ClaimFor(ctx, s.L, ref, is.ID)
			if err != nil {
				return err
			}
			if !ok {
				return nil // another job holds the subject; stay queued
			}
			claimed = ref
		}
	}
	_, err = ops.Emit(ctx, s.L, ledger.JobRef(is.ID), ledger.CommitOptions{CreateFrom: mainHead, MustNotExist: true},
		ledger.EvIssueStarted, is.ID, is.Subject, job.IssueStartedData{WorkflowRev: mainHead, Node: s.L.Node, LedgerLink: true}, func(tx *ledger.Tx, cur *ledger.Issue) error {
			// Canceled since the pass listed it, before the issue lock was taken.
			if cur.State != ledger.StateQueued {
				return ledger.ErrAbort
			}
			cur.State = ledger.StateRunning
			cur.WorkflowRev = mainHead
			cur.Body = ledger.AppendToSection(cur.Body, ledger.SectionDecisions, fmt.Sprintf("- %s started. Running workflow %s at revision %s", ledger.Timestamp(tx.Time), cur.Workflow, mainHead[:12]))
			return tx.PutIssue(cur)
		})
	if errors.Is(err, ledger.ErrAbort) {
		// The pass listed the issue before a stop canceled it, and no job will end to release
		// the subject claim taken just now, so the next issue for the subject would never start.
		// A shared ledger leaves it to ReleaseFinishedClaims, which waits until the mirror has
		// the cancel.
		if claimed != "" && !s.L.Shared(ctx) {
			if err := s.L.ReleaseOwned(ctx, claimed, is.ID); err != nil {
				s.logf(slog.LevelWarn, "release the subject claim; the next pass retries", "job", ledger.ShortID(is.ID), "err", err)
			}
		}
		return nil
	}
	if err == nil {
		s.mu.Lock()
		delete(s.shared.own, is.ID)
		s.mu.Unlock()
		s.logf(slog.LevelInfo, "started", "job", ledger.ShortID(is.ID), "workflow", is.Workflow, "subject", is.Subject)
	}
	return err
}

// reconcileJob is one reconcile step for a running job.
func (s *Server) reconcileJob(ctx context.Context, id string) error {
	for range 20 { // a pass may take several immediate steps (session, worktree, ...)
		v, err := job.Load(ctx, s.L, id)
		if err != nil {
			return err
		}
		if !ledger.Active(v.Issue.State) {
			return nil
		}
		if st := v.InFlight(); st != nil {
			again, err := s.checkInFlight(ctx, v, st)
			if err != nil || !again {
				return err
			}
			continue
		}
		b, err := s.Loader.Load(ctx, v.Issue.WorkflowRev, v.Issue.Workflow)
		if err != nil {
			return s.failJob(ctx, v, err.Error())
		}
		env, err := s.env(ctx, v)
		if err != nil {
			return err
		}
		out := workflow.Replay(ctx, s.Engine, b, env, v.StartedAt, v.Records(), nil)
		switch {
		case out.Err != nil:
			reason := out.Err.Error()
			me, mismatch := errors.AsType[*workflow.MismatchError](out.Err)
			if mismatch {
				reason += " (at " + b.OriginalSite(me.Site) + ")"
			}
			return s.failJobWith(ctx, v, job.FailedData{Reason: reason, Thrown: !mismatch})
		case out.Done:
			return s.completeJob(ctx, v)
		case out.Next == nil:
			return nil
		case v.StepCount() >= s.Cfg.Limits.StepsPerJob:
			return s.failJob(ctx, v, ErrLimit.Error())
		case out.Next.Kind == job.KindAgent && !s.slotAvailable(ctx):
			return nil
		}
		if err := s.startStep(ctx, v, out.Next, b); err != nil {
			return err
		}
	}
	return nil
}

// env builds what the workflow sees.
func (s *Server) env(ctx context.Context, v *job.View) (workflow.Env, error) {
	is := v.Issue
	ledgerPath, err := s.ledgerDir(ctx, v)
	if err != nil {
		return workflow.Env{}, err
	}
	e := workflow.Env{Subject: is.Subject, SubjectRaw: is.SubjectRaw, Params: is.Params, Ledger: ledgerPath, Request: s.request(ctx, v)}
	if e.SubjectRaw == "" {
		e.SubjectRaw = is.Subject // filed before subject_raw was recorded
	}
	if o, r, _, ok := ledger.SubjectParts(is.Subject); ok {
		e.Repo = o + "/" + r
	}
	sum := sha256.Sum256([]byte(is.ID))
	e.Seed = [2]uint64{binary.BigEndian.Uint64(sum[:8]), binary.BigEndian.Uint64(sum[8:16])}
	return e, nil
}

// request is the body at filing time, issue.created's request, or for a hand-pushed issue the
// body in the commit that added the file (provisional).
func (s *Server) request(ctx context.Context, v *job.View) string {
	for _, e := range v.Events {
		if e.Type == ledger.EvIssueCreated {
			var d struct {
				Request string `json:"request"`
			}
			if e.Decode(&d) == nil {
				return d.Request
			}
		}
	}
	out, err := s.L.Repo.Git(ctx, "log", "--diff-filter=A", "--format=%H", v.Head, "--", ledger.IssuePath(v.Issue.ID))
	if err == nil && out != "" {
		lines := strings.Split(out, "\n")
		sha := lines[len(lines)-1]
		if b, ok, _ := s.L.Repo.ReadFile(ctx, sha, ledger.IssuePath(v.Issue.ID)); ok {
			if is, err := ledger.ParseIssue(b); err == nil {
				return ledger.Request(is.Body)
			}
		}
	}
	return ledger.Request(v.Issue.Body)
}

// ledgerDir exports the job's workflow_rev and returns the path w.ledger gives. Step args are
// compared as strings on replay, so the path must not change when a retry moves workflow_rev.
func (s *Server) ledgerDir(ctx context.Context, v *job.View) (string, error) {
	rev := v.Issue.WorkflowRev
	// A job with a link needs this export too, for the system prompt its claude is launched with.
	dir, err := s.exportRev(ctx, rev)
	if err != nil || !v.LedgerLink {
		return dir, err
	}
	linked := s.Paths.LinkedExport(rev)
	if err := s.export(ctx, rev, linked); err != nil {
		return "", err
	}
	link, path := s.Paths.LedgerLink(v.Issue.ID), s.Paths.LedgerPath(v.Issue.ID)
	target, err := filepath.Rel(filepath.Dir(link), filepath.Dir(linked))
	if err != nil {
		return "", err
	}
	if cur, err := os.Readlink(link); err == nil && cur == target {
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		return "", err
	}
	// Renamed into place, so that a claude still open from before a retry never finds it missing.
	tmp := link + ".tmp-" + uuid.NewString()[:8]
	if err := os.Symlink(target, tmp); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return path, nil
}

// exportRev exports rev to rev/<sha>/ and returns that directory.
func (s *Server) exportRev(ctx context.Context, rev string) (string, error) {
	dir := s.Paths.RevDir(rev)
	return dir, s.export(ctx, rev, dir)
}

// export writes playbooks/ and settings/ at rev to dir once; it is never rewritten.
func (s *Server) export(ctx context.Context, rev, dir string) error {
	if _, err := os.Stat(dir); err == nil {
		return nil
	}
	tmp := dir + ".tmp-" + uuid.NewString()[:8]
	for _, top := range []string{"playbooks", "settings"} {
		entries, err := s.L.Repo.ListTree(ctx, rev, top, true)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.Type != "blob" {
				continue
			}
			data, _, err := s.L.Repo.ReadFile(ctx, rev, e.Path)
			if err != nil {
				return err
			}
			p := filepath.Join(tmp, filepath.FromSlash(e.Path))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(p, data, 0o444); err != nil { //nolint:gosec // a read-only export that workers and tools read
				return err
			}
		}
	}
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}
	if err := os.Rename(tmp, dir); err != nil {
		os.RemoveAll(tmp)
		if _, statErr := os.Stat(dir); statErr == nil {
			return nil
		}
		return err
	}
	return nil
}

// startStep commits step.started, the intent, before anything is done.
func (s *Server) startStep(ctx context.Context, v *job.View, n *workflow.Next, b *workflow.Bundle) error {
	d := job.StartedData{Seq: n.Seq, Kind: n.Kind, ArgsHash: n.ArgsHash, Site: n.Site, Attempt: uuid.NewString(), Args: n.Args, Checked: true}
	var label, state string
	newSession := ""
	switch n.Kind {
	case job.KindAgent:
		var a job.AgentArgs
		_ = json.Unmarshal(n.Args, &a)
		label = a.Label
		if a.Session != nil {
			d.Session = v.SessionUUID(*a.Session)
		}
		if d.Session == "" {
			d.Session = uuid.NewString()
			newSession = d.Session
		}
	case job.KindCommand, job.KindPoll:
		var a job.CommandArgs
		_ = json.Unmarshal(n.Args, &a)
		label = a.Label
		if n.Kind == job.KindPoll && a.State == ledger.StateExternal {
			state = ledger.StateExternal
		}
	}
	d.Label = label
	_, err := ops.Emit(ctx, s.L, v.Ref, ledger.CommitOptions{}, ledger.EvStepStarted, v.Issue.ID, v.Issue.Subject, d, func(tx *ledger.Tx, is *ledger.Issue) error {
		if is.State != ledger.StateRunning {
			return fmt.Errorf("issue is %s", is.State)
		}
		if newSession != "" {
			is.Sessions = append(is.Sessions, newSession)
		}
		if state != "" {
			is.State = state
		}
		return tx.PutIssue(is)
	})
	if err != nil {
		return err
	}
	s.logf(slog.LevelInfo, "step started", "job", ledger.ShortID(v.Issue.ID), "seq", n.Seq, "kind", n.Kind, "label", label, "at", b.OriginalSite(n.Site))
	return nil
}

// failUnstarted fails st, which has run nothing, with the result shape of its kind.
func (s *Server) failUnstarted(ctx context.Context, v *job.View, st *job.Step, reason string) error {
	dir := s.Paths.StepDir(v.Issue.ID, st.Seq)
	var r any = CommandResult{OK: false, Status: "failed", ExitCode: -1, Dir: dir, Outputs: json.RawMessage("{}")}
	if st.Kind == job.KindAgent {
		r = map[string]any{"ok": false, "status": "failed", "summary": reason, "dir": dir, "outputs": map[string]any{}}
	}
	return s.finishStep(ctx, v, st, "failed", r, reason, nil)
}

// finishStep commits step.finished with the step directory's result and artifacts (logs are
// left out of the ledger). mutate may change the issue in the same commit.
func (s *Server) finishStep(ctx context.Context, v *job.View, st *job.Step, status string, result any, reason string, mutate func(*ledger.Tx, *ledger.Issue) error) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	dir := s.Paths.StepDir(v.Issue.ID, st.Seq)
	files := collectArtifacts(dir)
	d := job.FinishedData{Seq: st.Seq, Status: status, Result: raw, Reason: reason}
	_, err = ops.Emit(ctx, s.L, v.Ref, ledger.CommitOptions{}, ledger.EvStepFinished, v.Issue.ID, v.Issue.Subject, d, func(tx *ledger.Tx, is *ledger.Issue) error {
		for rel, data := range files {
			tx.Put(fmt.Sprintf("jobs/%s/steps/%d/%s", is.ID, st.Seq, rel), data)
		}
		if is.State == ledger.StateExternal {
			is.State = ledger.StateRunning
		}
		if mutate != nil {
			if err := mutate(tx, is); err != nil {
				return err
			}
		}
		if status == "failed" && reason != "" {
			is.Body = ledger.AppendToSection(is.Body, ledger.SectionDecisions, fmt.Sprintf("- %s step %d (%s) failed. %s", ledger.Timestamp(tx.Time), st.Seq, st.Kind, reason))
		}
		return tx.PutIssue(is)
	})
	if err == nil {
		s.logf(slog.LevelInfo, "step finished", "job", ledger.ShortID(v.Issue.ID), "seq", st.Seq, "status", status, "reason", reason)
	}
	return err
}

// runnerFiles are what the command step's run.sh leaves in the step directory to hand the exit
// code back. result.json already carries the exit code, so the ledger does not need them.
var runnerFiles = map[string]bool{"run.sh": true, "exit_code": true, "exit_code.tmp": true, ".out.done": true, ".err.done": true}

func collectArtifacts(dir string) map[string][]byte {
	out := map[string][]byte{}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(p, ".log") {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || runnerFiles[rel] {
			return nil
		}
		if b, err := os.ReadFile(p); err == nil { //nolint:gosec // the step directory belongs to norman and the job
			out[filepath.ToSlash(rel)] = b
		}
		return nil
	})
	return out
}

// completeJob closes what the job opened, then records done with the IDs removed and the issue
// archived, and merges the job branch. Closing first keeps the commit's IDs truthful; closing
// again after a crash is harmless because closing a missing pane does nothing.
func (s *Server) completeJob(ctx context.Context, v *job.View) error {
	is := v.Issue
	left, err := s.teardown(ctx, is)
	if len(left.Panes) > 0 || left.Tab != "" {
		// Done drops the panes and tab from the record and no pass looks at a done job again, so
		// the job stays active until the next pass closes them.
		return err
	}
	if err != nil {
		s.logf(slog.LevelWarn, "teardown", "job", ledger.ShortID(is.ID), "err", err)
	}
	// Done drops the worktrees from the record, so a claim kept here would be held by no one.
	for _, w := range left.Worktrees {
		_ = s.L.ReleaseOwned(ctx, ledger.WorktreeClaimRef(w.Repo, w.Branch), is.ID)
	}
	_, err = ops.Emit(ctx, s.L, v.Ref, ledger.CommitOptions{}, ledger.EvIssueDone, is.ID, is.Subject, nil, func(tx *ledger.Tx, cur *ledger.Issue) error {
		if !ledger.Active(cur.State) {
			return ledger.ErrAbort
		}
		cur.State = ledger.StateDone
		cur.Panes, cur.Tab, cur.Worktrees = nil, "", nil
		cur.Body = ledger.AppendToSection(cur.Body, ledger.SectionDecisions, fmt.Sprintf("- %s finished", ledger.Timestamp(tx.Time)))
		return tx.MoveIssue(cur, ledger.DonePath(cur.ID, tx.Time))
	})
	if err != nil && !errors.Is(err, ledger.ErrAbort) {
		return err
	}
	s.logf(slog.LevelInfo, "done", "job", ledger.ShortID(is.ID))
	cur, _, err := s.L.Current(ctx, is.ID)
	if err != nil {
		return err
	}
	s.finalize(ctx, cur)
	// The commit is skipped when a stop landed first, and that job can still be retried into its
	// directory, so only a job recorded as done loses its scratch.
	if cur.State == ledger.StateDone {
		s.removeScratch(is.ID)
	}
	return nil
}

// removeScratch frees the disk a finished job's scratch files take and removes its ledger link,
// not the export the link points at. A failure is only logged, because the job's record is already
// final and a leftover file costs nothing but disk.
func (s *Server) removeScratch(id string) {
	if err := s.Paths.RemoveScratch(id); err != nil {
		s.logf(slog.LevelWarn, "remove job scratch", "job", ledger.ShortID(id), "err", err)
	}
	if err := os.Remove(s.Paths.LedgerLink(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.logf(slog.LevelWarn, "remove job ledger link", "job", ledger.ShortID(id), "err", err)
	}
}

// sweepScratch runs once at start and removes the scratch left by jobs that ended before norman
// removed it on done and on clean. Only a job known to be over is touched. A failed or
// canceled job that is not cleaned can be retried into its directory, and a directory whose job
// cannot be read is left alone, since nothing proves it is over.
func (s *Server) sweepScratch(ctx context.Context) {
	entries, err := os.ReadDir(filepath.Join(s.Paths.State, "jobs"))
	if err != nil {
		return
	}
	for _, e := range entries {
		if ctx.Err() != nil {
			return
		}
		if !e.IsDir() {
			continue
		}
		v, err := job.Load(ctx, s.L, e.Name())
		if err != nil {
			continue
		}
		st := v.Issue.State
		// A cleaned job whose teardown failed still records the panes, tab or worktrees it left,
		// and clean keeps its scratch for the same reason, so the sweep does too.
		is := v.Issue
		left := len(is.Panes) > 0 || is.Tab != "" || len(is.Worktrees) > 0
		if st == ledger.StateDone || (st == ledger.StateFailed || st == ledger.StateCanceled) && v.Cleaned && !left {
			s.removeScratch(e.Name())
		}
	}
}

// closePanes closes the panes and tab recorded on is, and their workspace when it holds nothing
// else, and returns the panes and tab it left open with why. It is harmless to repeat.
func (s *Server) closePanes(ctx context.Context, is *ledger.Issue) (leftPanes []string, leftTab string, err error) {
	// Herdr closes a tab with its last pane, and the tab is the only way back to the workspace, so
	// the workspace is looked up first and nothing is closed when that fails.
	var ws string
	if is.Tab != "" {
		t, ok, err := s.H.GetTab(ctx, is.Tab)
		if err != nil {
			return is.Panes, is.Tab, fmt.Errorf("look up tab %s: %w", is.Tab, err)
		}
		if ok {
			ws = t.WorkspaceID
		}
	}
	sole := false
	if ws != "" {
		panes, err := s.H.ListPanes(ctx, ws)
		if err != nil {
			return is.Panes, is.Tab, fmt.Errorf("list panes of workspace %s: %w", ws, err)
		}
		sole = true
		for _, p := range panes {
			if p.TabID != is.Tab {
				sole = false
			}
		}
	}
	var errs []error
	if sole {
		// When the job's tab is all the workspace holds, one call closes the panes, the tab and the
		// workspace. Closing them one by one would leave an empty workspace behind on a failure,
		// with nothing recorded to find it again.
		if err := s.H.CloseWorkspace(ctx, ws); err != nil {
			return is.Panes, is.Tab, fmt.Errorf("close workspace %s: %w", ws, err)
		}
	} else {
		for _, p := range is.Panes {
			if err := s.H.ClosePane(ctx, p); err != nil {
				errs = append(errs, fmt.Errorf("close pane %s: %w", p, err))
				leftPanes = append(leftPanes, p)
			}
		}
		switch {
		case len(leftPanes) > 0:
			// Closing the tab would close the panes left open too, and the record would then list
			// panes that are gone, so the tab waits for the next try.
			leftTab = is.Tab
		case ws != "":
			if err := s.H.CloseTab(ctx, is.Tab); err != nil {
				errs = append(errs, fmt.Errorf("close tab %s: %w", is.Tab, err))
				leftTab = is.Tab
			}
		}
	}
	return leftPanes, leftTab, errors.Join(errs...)
}

// teardown closes the panes and tab recorded on is, removes its worktrees and releases their
// claims, and returns what it left open with why. Each part is harmless to repeat, so a crash or
// a failure is retried by running it again. The worktrees are left alone when a pane may still be
// open, since a process in that pane may still be working in them.
func (s *Server) teardown(ctx context.Context, is *ledger.Issue) (ops.Remains, error) {
	panes, tab, err := s.closePanes(ctx, is)
	left := ops.Remains{Panes: panes, Tab: tab}
	if err != nil {
		left.Worktrees = is.Worktrees
		return left, err
	}
	var errs []error
	for _, w := range is.Worktrees {
		ref := ledger.WorktreeClaimRef(w.Repo, w.Branch)
		owner, _, err := s.L.ClaimOwner(ctx, ref)
		if err != nil {
			errs = append(errs, fmt.Errorf("read claim %s: %w", ref, err))
			left.Worktrees = append(left.Worktrees, w)
			continue
		}
		if owner != "" && owner != is.ID {
			// Another job claimed the branch after this one let it go, so the worktree is that job's now.
			continue
		}
		if err := removeWorktree(ctx, w); err != nil {
			errs = append(errs, fmt.Errorf("remove worktree %s: %w", w.Path, err))
			left.Worktrees = append(left.Worktrees, w)
			continue
		}
		if err := s.L.ReleaseOwned(ctx, ref, is.ID); err != nil {
			errs = append(errs, fmt.Errorf("release claim %s: %w", ref, err))
			left.Worktrees = append(left.Worktrees, w)
		}
	}
	return left, errors.Join(errs...)
}

// park closes the panes and tab of a job whose step st has waited for longer than s.Park, a poll
// in external or an ask, any or agent step for a human's answer, and records issue.parked with what is
// still open. The worktrees, claims and scratch stay, and the next agent step, or the agent step
// that asked once the human answers or asks back, resumes its session in a new pane.
func (s *Server) park(ctx context.Context, v *job.View, st *job.Step) error {
	due := func(v *job.View) bool {
		cur := v.InFlight()
		if cur == nil || cur.Attempt != st.Attempt || (len(v.Issue.Panes) == 0 && v.Issue.Tab == "") {
			return false
		}
		switch v.Issue.State {
		case ledger.StateExternal:
			return cur.Kind == job.KindPoll && s.Now().Sub(cur.Started) > s.Park
		case ledger.StateWaiting:
			return parkableWait(v, cur) && s.Now().Sub(v.LastWaiting) > s.Park
		}
		return false
	}
	if s.Park <= 0 || !due(v) {
		return nil
	}
	// The poll check just before may have taken minutes or failed the job.
	v, err := job.Load(ctx, s.L, v.Issue.ID)
	if err != nil || !due(v) {
		return err
	}
	is := v.Issue
	agents, err := s.H.ListAgents(ctx)
	if err != nil {
		return err
	}
	if s.inUse(v, agents) {
		return nil
	}
	// A claude that stopped at a screen while its question waits gets no question of its own, so
	// only its status tells that the human is needed in the pane.
	if is.State == ledger.StateWaiting && slices.ContainsFunc(agents, func(ag herdr.Agent) bool {
		return ag.Kind != "" && ag.Status == herdr.StatusBlocked && slices.Contains(is.Panes, ag.PaneID)
	}) {
		return nil
	}
	// Panes that are all gone already were lost outside norman, and their record stays so that the
	// job is not told as parked. A tab recorded alone is what an earlier park could not close.
	if len(is.Panes) > 0 {
		open, err := s.H.ListPanes(ctx, "")
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(open, func(p herdr.Pane) bool { return slices.Contains(is.Panes, p.PaneID) }) {
			return nil
		}
	}
	panes, tab, closeErr := s.closePanes(ctx, is)
	if !slices.Equal(panes, is.Panes) || tab != is.Tab {
		// The state is not checked, because the panes are gone also when a stop landed meanwhile.
		// A shutdown must not drop the record, because panes closed without it pass for lost ones.
		if _, err := ops.Emit(context.WithoutCancel(ctx), s.L, v.Ref, ledger.CommitOptions{}, ledger.EvIssueParked, is.ID, is.Subject, nil, func(tx *ledger.Tx, cur *ledger.Issue) error {
			cur.Panes, cur.Tab = panes, tab
			return tx.PutIssue(cur)
		}); err != nil {
			return errors.Join(closeErr, err)
		}
	}
	if closeErr != nil {
		return fmt.Errorf("park: %w", closeErr)
	}
	s.logf(slog.LevelInfo, "parked", "job", ledger.ShortID(is.ID))
	return nil
}

// parkableWait reports whether the job waits only for a human's answer to questions of st that
// its claude does not take part in. A blocked claude and one at its own question are left for the
// human to look at or answer in the pane, and an ask-back is on its way to the claude or back.
func parkableWait(v *job.View, st *job.Step) bool {
	for _, q := range v.OpenQuestions() {
		if q.Seq == nil || *q.Seq != st.Seq {
			return false
		}
		switch {
		case (st.Kind == job.KindAsk || st.Kind == job.KindAny) && q.Source == "ask":
		case st.Kind == job.KindAgent && q.Source == "needs_human":
		default:
			return false
		}
	}
	return !v.AskedBackPending(st) && !v.AwaitingAskedBackAnswer()
}

// inUse reports whether closing the job's panes would cut off a claude that works, for a human
// talking to it or on background work that reported back, or one with background work running.
func (s *Server) inUse(v *job.View, agents []herdr.Agent) bool {
	if slices.ContainsFunc(agents, func(ag herdr.Agent) bool {
		return ag.Kind != "" && ag.Status == herdr.StatusWorking && slices.Contains(v.Issue.Panes, ag.PaneID)
	}) {
		return true
	}
	// Any attempt's record counts, but only while its claude runs, since the work died with it. A
	// step that timed out leaves such a record.
	sessions := v.PaneSessions()
	pending := func(uuid string) bool { return len(job.LastBackground(s.Paths, uuid).Tasks) > 0 }
	return slices.ContainsFunc(agents, func(ag herdr.Agent) bool {
		if ag.Kind == "" {
			return false
		}
		if uuid := sessions[ag.PaneID]; uuid != "" {
			return pending(uuid)
		}
		// A claude adopted after a crash is recorded with no delivery, so it may be of any
		// session of the job.
		return slices.Contains(v.Issue.Panes, ag.PaneID) && slices.ContainsFunc(v.Issue.Sessions, pending)
	})
}

// Clean tears down a failed or canceled job and records issue.cleaned. A non-zero before is the
// --older-than cutoff, checked again when the job is retired. It runs in the server,
// which owns the Herdr connection, under the pass lock so that a pass never acts on the job while
// its panes are being closed.
func (s *Server) Clean(ctx context.Context, id string, before time.Time) error {
	// Taken before passMu, so a pass never waits on a command in another process that holds it.
	unlock, err := s.L.LockIssues(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	// passMu is held only around the commits and the teardown, not while the claim is taken on the
	// mirror, so that a slow mirror does not hold up every pass.
	err = ops.Clean(ctx, s.L, id, before, func(is *ledger.Issue) (ops.Remains, error) { return s.teardown(ctx, is) }, func(fn func() error) error {
		s.passMu.Lock()
		defer s.passMu.Unlock()
		return fn()
	})
	if err == nil {
		s.logf(slog.LevelInfo, "cleaned", "job", ledger.ShortID(id))
		s.removeScratch(id)
	}
	return err
}

// failJob records failed on the job branch; panes and worktrees stay for a human to look at.
func (s *Server) failJob(ctx context.Context, v *job.View, reason string) error {
	return s.failJobWith(ctx, v, job.FailedData{Reason: reason})
}

// failJobWith is failJob with the whole issue.failed data, for a failure the workflow threw.
func (s *Server) failJobWith(ctx context.Context, v *job.View, d job.FailedData) error {
	return s.failJobGuarded(ctx, v, d, nil)
}

// failJobGuarded fails the job unless guard, run in the commit, returns an error. That error is
// returned as is and the job is left as it was.
func (s *Server) failJobGuarded(ctx context.Context, v *job.View, d job.FailedData, guard func(*ledger.Tx) error) error {
	is, reason := v.Issue, d.Reason
	_, err := ops.Emit(ctx, s.L, v.Ref, ledger.CommitOptions{}, ledger.EvIssueFailed, is.ID, is.Subject, d, func(tx *ledger.Tx, cur *ledger.Issue) error {
		if !ledger.Active(cur.State) {
			return ledger.ErrAbort
		}
		if guard != nil {
			if err := guard(tx); err != nil {
				return err
			}
		}
		cur.State = ledger.StateFailed
		cur.Body = ledger.AppendToSection(cur.Body, ledger.SectionDecisions, fmt.Sprintf("- %s marked failed. %s", ledger.Timestamp(tx.Time), oneLine(reason)))
		return tx.PutIssue(cur)
	})
	if err != nil && !errors.Is(err, ledger.ErrAbort) {
		return err
	}
	s.logf(slog.LevelWarn, "failed", "job", ledger.ShortID(is.ID), "reason", reason)
	cur, _, err := s.L.Current(ctx, is.ID)
	if err != nil {
		return err
	}
	s.finalize(ctx, cur)
	return nil
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "\n", " ")), " ")
}

// finalize handles a job branch whose issue has finished, ends a canceled job's running work,
// merges the branch into main and releases the subject claim. A canceled job's claude is ended
// over several passes; until it is gone the job is not merged, because its background work
// could still change the worktree that the released claim lets another job take.
func (s *Server) finalize(ctx context.Context, is *ledger.Issue) {
	if is.State == ledger.StateCanceled {
		if v, err := job.Load(ctx, s.L, is.ID); err == nil {
			if st := v.InFlight(); st != nil {
				switch st.Kind {
				case job.KindAgent:
					if p := st.Pane(); p != "" {
						gone, err := s.endClaude(ctx, st.Attempt, p)
						if err != nil {
							s.logf(slog.LevelWarn, "ending a canceled job's claude", "job", ledger.ShortID(is.ID), "err", err)
						}
						if !gone {
							return
						}
					}
				case job.KindCommand:
					if p := st.Pane(); p != "" {
						_ = s.H.PaneSendKeys(ctx, p, []string{"ctrl+c"})
					}
				}
			}
		}
	}
	if err := s.L.MergeJob(ctx, is.ID); err != nil {
		s.logf(slog.LevelError, "merge job branch", "job", ledger.ShortID(is.ID), "err", err)
		s.notifyOnce(ctx, "m:"+is.ID, "norman "+ledger.ShortID(is.ID)+" merge failed", err.Error())
		return
	}
	if is.Subject != "" {
		ref, _ := ledger.SubjectClaimRef(is.Workflow, is.Subject)
		if owner, _, _ := s.L.ClaimOwner(ctx, ref); owner == is.ID {
			_ = s.L.Release(ctx, ref)
		}
	}
}

// releaseAbandonedSubjects releases, on a ledger used from one machine, the subject claim of an
// issue that ended with no job branch. The releases where such an issue ends are best effort, and
// one cut off by Ctrl-C or a ref lock would otherwise keep the next issue for the subject queued
// until a restart. It takes the issue lock, so a retry between taking the claim and recording
// issue.retried, whose issue still reads failed, is never mistaken for one. A shared ledger
// releases its claims only once the mirror has the end, in ReleaseFinishedClaims.
func (s *Server) releaseAbandonedSubjects(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	// A git call cut off by ctx reads as "no such ref", which would look like no job branch.
	ctx = context.WithoutCancel(ctx)
	refs, err := s.L.Repo.ForEachRef(ctx, strings.TrimSuffix(ledger.ClaimsPrefix+"subjects/", "/"))
	if err != nil || len(refs) == 0 {
		return
	}
	unlock, ok, err := s.L.TryLockIssues()
	if err != nil || !ok {
		return
	}
	defer unlock()
	head, err := s.L.Repo.Resolve(ctx, ledger.MainRef)
	if err != nil || head == "" {
		return
	}
	for _, r := range refs {
		owner, _, err := s.L.ClaimOwner(ctx, r.Name)
		if err != nil || owner == "" {
			continue
		}
		if sha, err := s.L.Repo.Resolve(ctx, ledger.JobRef(owner)); err != nil || sha != "" {
			continue
		}
		is, err := s.L.IssueAt(ctx, head, owner)
		if err != nil || ledger.Active(is.State) {
			continue
		}
		if err := s.L.ReleaseOwned(ctx, r.Name, owner); err != nil {
			s.logf(slog.LevelWarn, "release the subject claim of an ended issue", "ref", r.Name, "job", ledger.ShortID(owner), "err", err)
		}
	}
}

// recover runs once at start, release claims that no job owns.
func (s *Server) recover(ctx context.Context) {
	refs, err := s.L.Repo.ForEachRef(ctx, strings.TrimSuffix(ledger.ClaimsPrefix, "/"))
	if err != nil {
		return
	}
	for _, r := range refs {
		owner, _, err := s.L.ClaimOwner(ctx, r.Name)
		if err != nil {
			continue
		}
		switch {
		case strings.HasPrefix(r.Name, ledger.ClaimsPrefix+"subjects/"):
			if sha, _ := s.L.Repo.Resolve(ctx, ledger.JobRef(owner)); sha == "" {
				if is, _, err := s.L.Current(ctx, owner); err == nil && is.State == ledger.StateQueued {
					continue // claimed by retry, about to start
				}
				s.logf(slog.LevelInfo, "release orphaned claim", "ref", r.Name)
				_ = s.L.Release(ctx, r.Name)
			}
		case strings.HasPrefix(r.Name, ledger.ClaimsPrefix+"worktrees/"):
			is, _, err := s.L.Current(ctx, owner)
			keep := false
			if err == nil {
				for _, w := range is.Worktrees {
					if ledger.WorktreeClaimRef(w.Repo, w.Branch) == r.Name {
						keep = true
					}
				}
			}
			if !keep {
				s.logf(slog.LevelInfo, "release orphaned claim", "ref", r.Name)
				_ = s.L.Release(ctx, r.Name)
			}
		}
	}
}

func externalBody(v *job.View) string {
	b := v.Issue.Workflow
	if v.Issue.Subject != "" {
		b += " " + v.Issue.Subject
	}
	if st := v.InFlight(); st != nil && st.Label != "" {
		b += " " + st.Label
	}
	return b
}
