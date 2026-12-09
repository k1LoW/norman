package server

import (
	"context"
	"log/slog"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
)

// mirrorRetry is how long a failed relay waits before the next try.
const mirrorRetry = time.Minute

// mirrorState is what the server knows about the relay. It is memory only: after a restart the
// first sync pushes again, which costs one round trip when the mirror is already current.
type mirrorState struct {
	url     string // the mirror the rest of the state is about
	running bool
	pushed  string // main that was last relayed successfully
	err     string
	tried   time.Time
}

// syncMirror relays main to the mirror when main moved since the last successful push. The push
// runs in the background so a slow or unreachable mirror never holds up the jobs.
func (s *Server) syncMirror(ctx context.Context) {
	url := s.L.Mirror(ctx)
	head, _ := s.L.Repo.Resolve(ctx, ledger.MainRef)
	s.mu.Lock()
	defer s.mu.Unlock()
	m := &s.mirror
	if url == "" || head == "" || m.running {
		return
	}
	if url != m.url {
		// A new mirror has received nothing and owes nothing to the old one's backoff.
		*m = mirrorState{url: url}
	}
	if head == m.pushed {
		return
	}
	if m.err != "" && s.Now().Sub(m.tried) < mirrorRetry {
		return
	}
	m.running, m.tried = true, s.Now()
	go func() {
		err := s.L.PushMirror(ctx)
		s.mu.Lock()
		m.running = false
		prev := m.err
		if err != nil {
			m.err = err.Error()
		} else {
			m.pushed, m.err = head, ""
		}
		msg := m.err
		s.mu.Unlock()
		switch {
		case err != nil && msg != prev:
			s.logf(slog.LevelWarn, "relay to the mirror failed; retrying", "mirror", url, "err", err)
		case err == nil && prev != "":
			s.logf(slog.LevelInfo, "relay to the mirror recovered", "mirror", url)
		}
	}()
}
