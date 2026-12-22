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
	// own maps an issue to the commit of the job claim claimShared took and stillQueued checked,
	// the only claim startJob starts its job on. Keyed by the commit, a claim taken later in any
	// other way, such as by a stop that was killed, is checked again.
	own map[string]string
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
			// Every sync brings the claims to what this node runs, so a claim step that failed or
			// was cut off, or sharing turned on under a running server, is caught up here.
			// The sweep goes last, so that it also deletes on the mirror what this sync and the
			// passes since the last one released here.
			err = errors.Join(s.L.ReleaseFinishedClaims(ctx, s.startsOn), s.claimRunningJobs(ctx), s.L.SweepClaims(ctx))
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

// startsOn reports whether sha is the job claim of queued issue id that this server is taking or
// took and checked to start the job on. ReleaseFinishedClaims keeps that one and releases one a
// command left, so that the issue goes to whichever node has a free slot.
func (s *Server) startsOn(id, sha string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shared.claiming == id || s.shared.own[id] == sha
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
			_, sha, _ := s.L.ClaimOwner(ctx, ledger.JobClaimRef(is.ID))
			s.mu.Lock()
			if s.shared.own == nil {
				s.shared.own = map[string]string{}
			}
			s.shared.own[is.ID] = sha
			// startJob waits for main here to have the mirror's main, so sync now.
			s.shared.synced = ""
			s.shared.last = time.Time{}
			s.mu.Unlock()
			return
		}
		// The claim is not given back here. The issue ended elsewhere or was stopped here, and
		// ReleaseFinishedClaims releases the claim once main on the mirror has that end. Given back
		// now, it could be swept off the mirror before a stop's cancel reaches it, and another node
		// could act on the issue as still queued.
		if err != nil {
			failed = true
			s.logf(slog.LevelWarn, "checking a claimed issue on the mirror failed; retrying", "job", ledger.ShortID(is.ID), "err", err)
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

// claimRunningJobs puts every claim of the jobs running here on the mirror under this node's name.
// A job started before the ledger was shared has no job claim, and its issue is still queued on
// main, so another node would start it again. Its subject and worktree claims are not on the
// mirror either, with or without this node's name.
func (s *Server) claimRunningJobs(ctx context.Context) error {
	refs, err := s.L.Repo.ForEachRef(ctx, strings.TrimSuffix(ledger.JobsPrefix, "/"))
	if err != nil {
		return err
	}
	want := map[string][]string{}
	for _, r := range refs {
		id := strings.TrimPrefix(r.Name, ledger.JobsPrefix)
		job, node, sha, _ := s.L.ClaimInfo(ctx, ledger.JobClaimRef(id))
		mirror, _ := s.L.Repo.Resolve(ctx, ledger.MirrorClaimRef(ledger.JobClaimRef(id)))
		if job != id || node != s.L.Node || mirror != sha {
			want[id] = append(want[id], ledger.JobClaimRef(id))
		}
	}
	claims, err := s.L.Repo.ForEachRef(ctx, ledger.ClaimsPrefix+"subjects", ledger.ClaimsPrefix+"worktrees")
	if err != nil {
		return err
	}
	for _, c := range claims {
		job, node, _, err := s.L.ClaimInfo(ctx, c.Name)
		if err != nil {
			continue
		}
		// A claim taken under this node's name before the mirror was set is not on the mirror
		// either, so what the last fetch saw there decides, not the name alone.
		if mirror, _ := s.L.Repo.Resolve(ctx, ledger.MirrorClaimRef(c.Name)); node == s.L.Node && mirror == c.SHA {
			continue
		}
		if sha, _ := s.L.Repo.Resolve(ctx, ledger.JobRef(job)); sha != "" {
			want[job] = append(want[job], c.Name)
		}
	}
	var errs []error
	for id, refs := range want {
		ok, err := s.L.ClaimShared(ctx, refs, id)
		switch {
		case err != nil:
			errs = append(errs, err)
		case !ok:
			s.logf(slog.LevelError, "another node holds a claim of a job that runs here", "job", ledger.ShortID(id))
			s.notifyOnce(ctx, "shared:dup:"+id, "norman "+ledger.ShortID(id)+" runs on two nodes", "another node holds a claim of a job that also runs here")
		}
	}
	return errors.Join(errs...)
}

// caughtUp reports whether main here has everything the last fetch saw on the mirror's main. A node
// that has not caught up, such as one whose main conflicts with the mirror's, takes no claim, since
// startJob would hold it without starting the job.
func (s *Server) caughtUp(ctx context.Context) bool {
	mirror, _ := s.L.Repo.Resolve(ctx, ledger.MirrorMainRef)
	if mirror == "" {
		return true
	}
	head, _ := s.L.Repo.Resolve(ctx, ledger.MainRef)
	return s.L.Repo.IsAncestor(ctx, mirror, head)
}
