// Package server is the norman server, a level-triggered loop that wakes on ref updates, socket
// kicks, Herdr events and timers, and decides each time from the ledger and Herdr what to do.
package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/k1LoW/norman/internal/config"
	"github.com/k1LoW/norman/internal/herdr"
	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/workflow"
)

type Server struct {
	L      *ledger.Ledger
	Cfg    *config.Config
	Paths  job.Paths
	Exe    string
	H      herdr.Herdr
	Loader *workflow.Loader
	Engine workflow.Engine
	Log    *slog.Logger
	Now    func() time.Time
	// Tick is the period of the full re-check (fsnotify misses packed-refs and reftable).
	Tick time.Duration
	// Grace is how long after a delivery an idle agent without a result is not yet judged.
	Grace time.Duration
	// NoResult is how long an agent stays idle without a result before the human is asked.
	NoResult time.Duration
	// Park is how long a poll waits in external, or a question waits for a human, before the job is
	// parked, 0 or less for never.
	Park time.Duration

	wake chan struct{}

	mu             sync.Mutex
	started        time.Time
	herdrOK        bool
	pollLast       map[string]time.Time // job/seq -> last poll check (memory only)
	seenWorking    map[string]bool      // attempt -> observed working after delivery
	interrupted    map[string]time.Time // attempt -> when esc was sent on timeout
	background     map[string]string    // attempt -> the background work last logged as awaited
	exiting        map[string]time.Time // attempt -> when claude was told to exit on timeout
	restarting     map[string]bool      // pane -> norman is restarting claude in it
	subscribed     map[string]bool      // pane -> status subscription running
	notified       map[string]bool
	notShownLogged bool
	wtBefore       map[string]map[string]string // attempt -> worktree list when the prompt was sent
	recent         []string                     // log lines for board
	passMu         sync.Mutex
	idleSince      map[string]time.Time // attempt -> first pass that saw the agent idle without a result
	mirror         mirrorState
	shared         sharedState
}

func New(l *ledger.Ledger, cfg *config.Config, stateDir, exe string, h herdr.Herdr, log *slog.Logger) *Server {
	return &Server{
		L: l, Cfg: cfg, Paths: job.Paths{State: stateDir}, Exe: exe, H: h,
		Loader: workflow.NewLoader(l.Repo, func(m string) { log.Warn(m) }),
		Engine: workflow.Ekuma{}, Log: log, Now: time.Now,
		Tick: 10 * time.Second, Grace: 20 * time.Second, NoResult: time.Duration(cfg.Timeouts.NoResult), Park: time.Duration(cfg.Timeouts.Park),
		idleSince:  map[string]time.Time{},
		background: map[string]string{},
		exiting:    map[string]time.Time{},
		wake:       make(chan struct{}, 1),
		pollLast:   map[string]time.Time{}, seenWorking: map[string]bool{}, interrupted: map[string]time.Time{},
		restarting: map[string]bool{}, subscribed: map[string]bool{}, notified: map[string]bool{},
		wtBefore: map[string]map[string]string{},
	}
}

// Wake asks the loop to look again. It never blocks.
func (s *Server) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run serves the socket and runs the loop until ctx ends.
func (s *Server) Run(ctx context.Context) error {
	s.started = s.Now()
	if err := os.MkdirAll(s.Paths.LogDir(), 0o755); err != nil {
		return err
	}
	sock := SocketPath(s.Paths.State)
	if resp, err := Ping(ctx, sock); err == nil {
		return fmt.Errorf("a server for %s is already running (pid %d)", resp.Ledger, resp.PID)
	}
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	defer os.Remove(sock)
	defer ln.Close()
	go s.serve(ctx, ln)
	// The hooks are rewritten only once the socket is ours, so that a norman refused as a second
	// server does not take them from the one that keeps running.
	if changed, err := ledger.SyncHooks(s.L.Path, s.Exe); err != nil {
		s.logf(slog.LevelWarn, "rewrite ledger hooks", "err", err)
	} else if changed {
		s.logf(slog.LevelInfo, "rewrote ledger hooks", "exe", s.Exe)
	}

	proto, ver, err := s.H.Ping(ctx)
	if err != nil {
		s.logf(slog.LevelWarn, "herdr is not reachable; waiting", "err", err)
	} else if proto != herdr.Protocol {
		_ = s.H.Notify(ctx, "norman", fmt.Sprintf("Herdr protocol %d is not supported (expected %d)", proto, herdr.Protocol), "request")
		return fmt.Errorf("herdr %s speaks protocol %d; norman supports %d", ver, proto, herdr.Protocol)
	} else {
		s.herdrOK = true
	}

	go s.watchRefs(ctx)
	go s.subscribeGlobal(ctx)
	if s.L.Shared(ctx) {
		if err := s.claimRunningJobs(ctx); err != nil {
			s.logf(slog.LevelWarn, "taking the claims of running jobs on the mirror failed; retried at each sync", "err", err)
		}
	}
	s.recover(ctx)
	// In the background, because the first start after an upgrade may delete gigabytes, and the
	// jobs it touches are over, so no pass acts on them.
	go s.sweepScratch(ctx)

	t := time.NewTicker(s.Tick)
	defer t.Stop()
	s.Wake()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.wake:
		case <-t.C:
		}
		// Before Pass, which returns early while Herdr is down; the relay does not need Herdr.
		if s.L.Shared(ctx) {
			s.syncShared(ctx)
		} else {
			s.syncMirror(ctx)
		}
		s.Pass(ctx)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

type BoardJob struct {
	ID       string `json:"id"`
	Short    string `json:"short"`
	State    string `json:"state"`
	Workflow string `json:"workflow"`
	Subject  string `json:"subject,omitempty"`
	Step     string `json:"step,omitempty"`
}

type BoardData struct {
	Ledger  string     `json:"ledger"`
	Herdr   bool       `json:"herdr"`
	Queue   []BoardJob `json:"queue"`
	Running []BoardJob `json:"running"`
	Log     []string   `json:"log"`
	// Mirror is where main is relayed to; MirrorErr is the last relay's failure.
	Mirror    string `json:"mirror,omitempty"`
	MirrorErr string `json:"mirror_err,omitempty"`
}

func (s *Server) Board(ctx context.Context) BoardData {
	d := BoardData{Ledger: s.L.Path, Queue: []BoardJob{}, Running: []BoardJob{}}
	s.mu.Lock()
	d.Herdr = s.herdrOK
	d.Log = append([]string{}, s.recent...)
	d.MirrorErr = s.mirror.err
	if s.shared.err != "" {
		d.MirrorErr = s.shared.err
	}
	s.mu.Unlock()
	d.Mirror = s.L.Mirror(ctx)
	issues, err := s.L.ListIssues(ctx)
	if err != nil {
		return d
	}
	for _, is := range issues {
		b := BoardJob{ID: is.ID, Short: ledger.ShortID(is.ID), State: is.State, Workflow: is.Workflow, Subject: is.Subject}
		switch is.State {
		case ledger.StateQueued, ledger.StateProposed:
			d.Queue = append(d.Queue, b)
		case ledger.StateRunning, ledger.StateWaiting, ledger.StateExternal:
			if v, err := job.Load(ctx, s.L, is.ID); err == nil {
				if st := v.InFlight(); st != nil {
					b.Step = fmt.Sprintf("%s#%d %s", st.Kind, st.Seq, st.Label)
				}
			}
			d.Running = append(d.Running, b)
		}
	}
	return d
}

func (s *Server) logf(level slog.Level, msg string, args ...any) {
	s.Log.Log(context.Background(), level, msg, args...)
	var line strings.Builder
	line.WriteString(time.Now().Format("15:04:05") + " " + msg)
	for i := 0; i+1 < len(args); i += 2 {
		fmt.Fprintf(&line, " %v=%v", args[i], args[i+1])
	}
	s.mu.Lock()
	s.recent = append(s.recent, line.String())
	if len(s.recent) > 50 {
		s.recent = s.recent[len(s.recent)-50:]
	}
	s.mu.Unlock()
}

func (s *Server) serve(ctx context.Context, ln net.Listener) {
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go s.handle(ctx, conn)
	}
}

func (s *Server) handle(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	sc := bufio.NewScanner(conn)
	if !sc.Scan() {
		return
	}
	var req Request
	reply := func(r Response) {
		b, _ := json.Marshal(r)
		_, _ = conn.Write(append(b, '\n'))
	}
	if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
		reply(Response{Error: err.Error()})
		return
	}
	switch req.Op {
	case "ping":
		reply(Response{OK: true, Ledger: s.L.Path, PID: os.Getpid(), IssueFormat: IssueFormat})
	case "kick":
		s.Wake()
		reply(Response{OK: true})
	case "stop":
		reply(Response{OK: true})
		go func() {
			time.Sleep(50 * time.Millisecond)
			p, _ := os.FindProcess(os.Getpid())
			_ = p.Signal(os.Interrupt)
		}()
	case "board":
		b, _ := json.Marshal(s.Board(ctx))
		reply(Response{OK: true, Data: b})
	case "clean":
		var before time.Time
		if req.Before != nil {
			before = *req.Before
		}
		if err := s.Clean(ctx, req.ID, before); err != nil {
			reply(Response{Error: err.Error()})
			return
		}
		reply(Response{OK: true})
	default:
		reply(Response{Error: "unknown op " + req.Op})
	}
}

// watchRefs wakes the loop when refs change. Missed changes are caught by the periodic pass.
func (s *Server) watchRefs(ctx context.Context) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		s.logf(slog.LevelWarn, "fsnotify unavailable", "err", err)
		return
	}
	defer w.Close()
	add := func() {
		for _, d := range []string{s.L.Path, filepath.Join(s.L.Path, "refs", "heads"), filepath.Join(s.L.Path, "refs", "heads", "jobs")} {
			if st, err := os.Stat(d); err == nil && st.IsDir() {
				_ = w.Add(d)
			}
		}
	}
	add()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-w.Events:
			if !ok {
				return
			}
			if strings.HasSuffix(ev.Name, ".lock") {
				continue
			}
			add()
			s.Wake()
		case err := <-w.Errors:
			s.logf(slog.LevelWarn, "watch refs", "err", err)
		}
	}
}

func (s *Server) subscribeGlobal(ctx context.Context) {
	subs := []herdr.Subscription{{Type: "pane.closed"}, {Type: "pane.exited"}, {Type: "pane.agent_detected"}}
	for ctx.Err() == nil {
		err := s.H.Subscribe(ctx, subs, s.onEvent)
		if ctx.Err() != nil {
			return
		}
		s.logf(slog.LevelDebug, "herdr subscription ended", "err", err)
		sleep(ctx, 5*time.Second)
	}
}

// onEvent logs through s.Log rather than logf, so events stay out of the status board's recent lines.
func (s *Server) onEvent(e herdr.Event) {
	s.Log.Debug("herdr event", "kind", e.Kind, "pane", e.PaneID, "status", e.Status)
	s.Wake()
}

// subscribePane adds a status subscription for a pane norman created.
func (s *Server) subscribePane(ctx context.Context, pane string) {
	s.mu.Lock()
	if s.subscribed[pane] {
		s.mu.Unlock()
		return
	}
	s.subscribed[pane] = true
	s.mu.Unlock()
	go func() {
		defer func() {
			s.mu.Lock()
			delete(s.subscribed, pane)
			s.mu.Unlock()
		}()
		for i := 0; ctx.Err() == nil && i < 100; i++ {
			err := s.H.Subscribe(ctx, []herdr.Subscription{{Type: "pane.agent_status_changed", PaneID: pane}}, s.onEvent)
			if _, ok := errors.AsType[*herdr.APIError](err); ok {
				return // the pane is gone
			}
			sleep(ctx, 5*time.Second)
		}
	}()
}

// notifyOnce shows a notification once per key (a state entered at a commit time).
func (s *Server) notifyOnce(ctx context.Context, key, title, body string) {
	s.mu.Lock()
	if s.notified[key] {
		s.mu.Unlock()
		return
	}
	s.notified[key] = true
	s.mu.Unlock()
	err := s.H.Notify(ctx, title, body, "request")
	if ns, ok := errors.AsType[*herdr.NotShownError](err); ok {
		// Delivery is the human's Herdr setting, so it is reported once, not on every notice.
		s.mu.Lock()
		first := !s.notShownLogged
		s.notShownLogged = true
		s.mu.Unlock()
		if first {
			s.logf(slog.LevelWarn, "herdr did not show the notification; check [ui.toast] delivery in the Herdr config", "reason", ns.Reason)
		}
		return
	}
	if err != nil {
		s.logf(slog.LevelWarn, "notify", "err", err)
	}
}
