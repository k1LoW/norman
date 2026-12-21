package server

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/version"
)

const (
	// sharedInterval is how often a shared ledger looks at the mirror while nothing here changed.
	sharedInterval    = 15 * time.Second
	heartbeatInterval = time.Minute
)

// sharedState is what the server knows about a shared ledger's mirror. It is memory only.
type sharedState struct {
	running  bool
	synced   string // main here after the last sync that succeeded
	last     time.Time
	err      string
	beat     time.Time
	claiming string // the issue whose claims are being taken
	claimErr time.Time
}

// syncShared brings main together with the mirror's, and then releases the claims that are no
// longer needed. It runs in the background so a slow or unreachable mirror never holds up jobs.
func (s *Server) syncShared(ctx context.Context) {
	head, _ := s.L.Repo.Resolve(ctx, ledger.MainRef)
	s.mu.Lock()
	st := &s.shared
	now := s.Now()
	switch {
	case st.running:
		s.mu.Unlock()
		return
	case st.err != "" && now.Sub(st.last) < mirrorRetry:
		s.mu.Unlock()
		return
	case st.err == "" && head == st.synced && now.Sub(st.last) < sharedInterval:
		s.mu.Unlock()
		return
	}
	beat := now.Sub(st.beat) >= heartbeatInterval
	st.running = true
	s.mu.Unlock()

	go func() {
		changed, err := s.L.SyncMain(ctx)
		if err == nil {
			err = errors.Join(s.L.SweepClaims(ctx), s.L.ReleaseFinishedJobClaims(ctx))
		}
		beatErr := error(nil)
		if beat {
			beatErr = s.L.PushHeartbeat(ctx, version.Version)
		}
		head, _ := s.L.Repo.Resolve(ctx, ledger.MainRef)
		s.mu.Lock()
		st.running, st.last = false, s.Now()
		if beat && beatErr == nil {
			st.beat = now
		}
		prev := st.err
		if err != nil {
			st.err = err.Error()
		} else {
			st.err, st.synced = "", head
		}
		msg := st.err
		s.mu.Unlock()
		switch {
		case errors.Is(err, ledger.ErrMainConflict):
			if msg != prev {
				s.logf(slog.LevelError, "main conflicts with the mirror; it is not pushed until merged", "mirror", s.L.Mirror(ctx), "err", err)
			}
			s.notifyOnce(ctx, "shared:conflict", "norman main conflicts with the mirror", err.Error())
		case err != nil && msg != prev:
			s.logf(slog.LevelWarn, "sync with the mirror failed; retrying", "mirror", s.L.Mirror(ctx), "err", err)
		case err == nil && prev != "":
			s.logf(slog.LevelInfo, "sync with the mirror recovered", "mirror", s.L.Mirror(ctx))
		}
		if changed {
			s.Wake()
		}
	}()
}

// mayStart reports whether this node may start a queued issue of a shared ledger. Its affinity
// must allow this node, and the last fetch saw no other job or node holding its claims. The claims are
// taken for real by claimShared.
func (s *Server) mayStart(ctx context.Context, is *ledger.Issue) bool {
	if !ledger.NodeAllows(is.Node, s.L.Node) {
		return false
	}
	for _, ref := range claimRefs(is) {
		job, node, sha, _ := s.L.ClaimInfo(ctx, ledger.MirrorClaimRef(ref))
		if sha != "" && (job != is.ID || node != s.L.Node) {
			return false
		}
	}
	return true
}

func claimRefs(is *ledger.Issue) []string {
	refs := []string{ledger.JobClaimRef(is.ID)}
	if ref, ok := ledger.SubjectClaimRef(is.Workflow, is.Subject); ok {
		refs = append(refs, ref)
	}
	return refs
}

// claimShared takes the job claim and the subject claim of a queued issue on the mirror, one issue
// at a time and in the background, and wakes the loop so that the next pass starts the job.
func (s *Server) claimShared(ctx context.Context, is *ledger.Issue) {
	s.mu.Lock()
	if s.shared.claiming != "" || (!s.shared.claimErr.IsZero() && s.Now().Sub(s.shared.claimErr) < mirrorRetry) {
		s.mu.Unlock()
		return
	}
	s.shared.claiming = is.ID
	s.mu.Unlock()
	go func() {
		var failed bool
		defer func() {
			s.mu.Lock()
			s.shared.claiming = ""
			if failed {
				s.shared.claimErr = s.Now()
			} else {
				s.shared.claimErr = time.Time{}
			}
			s.mu.Unlock()
			s.Wake()
		}()
		refs := claimRefs(is)
		ok, err := s.L.ClaimShared(ctx, refs, is.ID)
		if err != nil {
			failed = true
			s.logf(slog.LevelWarn, "taking a claim on the mirror failed; retrying", "job", ledger.ShortID(is.ID), "err", err)
			return
		}
		if !ok {
			return
		}
		queued, err := s.stillQueued(ctx, is.ID)
		if err == nil && queued {
			// startJob waits for main here to have the mirror's main, so sync now.
			s.mu.Lock()
			s.shared.synced = ""
			s.shared.last = time.Time{}
			s.mu.Unlock()
			return
		}
		for _, ref := range refs {
			_ = s.L.ReleaseOwned(ctx, ref, is.ID)
		}
		if err != nil {
			failed = true
			s.logf(slog.LevelWarn, "checking a claimed issue on the mirror failed; released", "job", ledger.ShortID(is.ID), "err", err)
		}
	}()
}

// stillQueued reads the issue again once its job claim is taken. The node that ran the job last
// releases the claim only after the mirror's main has the job's end, so main on the mirror read
// now shows whether the job already ran, even when main here has not caught up yet.
func (s *Server) stillQueued(ctx context.Context, id string) (bool, error) {
	if err := s.L.FetchMirror(ctx); err != nil {
		return false, err
	}
	for _, ref := range []string{ledger.MirrorMainRef, ledger.MainRef} {
		sha, err := s.L.Repo.Resolve(ctx, ref)
		if err != nil {
			return false, err
		}
		if sha == "" {
			continue
		}
		is, err := s.L.IssueAt(ctx, sha, id)
		if err != nil {
			if ref == ledger.MirrorMainRef {
				continue // filed here and not pushed yet
			}
			return false, err
		}
		if is.State != ledger.StateQueued {
			return false, nil
		}
	}
	return true, nil
}

// claimRunningJobs takes the job claim of every job running here. A job started before the ledger
// was shared has none, and its issue is still queued on main, so another node would start it again.
func (s *Server) claimRunningJobs(ctx context.Context) {
	refs, err := s.L.Repo.ForEachRef(ctx, strings.TrimSuffix(ledger.JobsPrefix, "/"))
	if err != nil {
		s.logf(slog.LevelWarn, "list running jobs", "err", err)
		return
	}
	for _, r := range refs {
		id := strings.TrimPrefix(r.Name, ledger.JobsPrefix)
		if owner, _, _ := s.L.ClaimOwner(ctx, ledger.JobClaimRef(id)); owner == id {
			continue
		}
		ok, err := s.L.ClaimShared(ctx, []string{ledger.JobClaimRef(id)}, id)
		switch {
		case err != nil:
			s.logf(slog.LevelWarn, "taking the claim of a running job on the mirror failed", "job", ledger.ShortID(id), "err", err)
		case !ok:
			s.logf(slog.LevelError, "another node holds a job that also runs here", "job", ledger.ShortID(id))
			s.notifyOnce(ctx, "shared:dup:"+id, "norman "+ledger.ShortID(id)+" runs on two nodes", "another node holds the claim of a job that also runs here")
		}
	}
}
