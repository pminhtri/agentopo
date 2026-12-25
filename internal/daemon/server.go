package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"agentopo/internal/config"
	"agentopo/internal/runtime"
	"agentopo/internal/sandbox"
)

const (
	// DefaultIdle is how long the background process stays without anything to do.
	DefaultIdle = 10 * time.Minute

	maxBody       = 1 << 20
	maxEnded      = 16
	headerTimeout = 5 * time.Second
	finishTimeout = 5 * time.Second
	maxIdleCheck  = 30 * time.Second
	minIdleCheck  = 10 * time.Millisecond
)

// Options describes a background process.
type Options struct {
	StateDir string
	// Version tells clients whether the background process belongs to the same program.
	Version string
	// Open connects to a sandbox backend; production code passes sandbox.Open.
	Open sandbox.OpenFunc
	// Idle is how long to stay without a session; zero means DefaultIdle.
	Idle time.Duration
}

type server struct {
	options Options
	logger  *slog.Logger
	// quit is closed when a client has ended the background process.
	quit     chan struct{}
	quitOnce sync.Once

	mu       sync.Mutex
	sessions map[*hosted]struct{}
	ended    []Ended
	requests int
	idle     time.Time
	closing  bool
}

func newServer(options Options, logger *slog.Logger) *server {
	if options.Idle <= 0 {
		options.Idle = DefaultIdle
	}
	return &server{options: options, logger: logger, quit: make(chan struct{}), sessions: make(map[*hosted]struct{}), idle: time.Now()}
}

// serve ends when ctx is canceled, a client asks for it, or nothing is left to do. It closes every sandbox first.
func (s *server) serve(ctx context.Context, listener net.Listener) error {
	srv := &http.Server{Handler: s.handler(), ReadHeaderTimeout: headerTimeout, ErrorLog: slog.NewLogLogger(s.logger.Handler(), slog.LevelWarn)}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(listener) }()
	check := time.NewTicker(max(min(s.options.Idle/4, maxIdleCheck), minIdleCheck))
	defer check.Stop()

	var err error
	for waiting := true; waiting; {
		select {
		case err = <-failed:
			waiting = false
		case <-ctx.Done():
			waiting = false
		case <-s.quit:
			waiting = false
		case <-check.C:
			waiting = !s.retire()
		}
	}
	s.closeAll()
	// Clients still get the answers that they are waiting for.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	return errors.Join(err, srv.Shutdown(finishCtx))
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", s.handleStatus)
	mux.HandleFunc("POST /v1/sessions", s.handleOpen)
	mux.HandleFunc("POST /v1/sessions/{id}/resume", s.handleResume)
	mux.HandleFunc("POST /v1/sessions/{id}/close", s.handleClose)
	mux.HandleFunc("POST /v1/shutdown", s.handleShutdown)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.count(1)
		defer s.count(-1)
		mux.ServeHTTP(w, r)
	})
}

func (s *server) count(change int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests += change
	s.idle = time.Now()
}

// retire refuses new sessions from the moment it decides to end, so none can start too late.
func (s *server) retire() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.requests > 0 || len(s.sessions) > 0 || time.Since(s.idle) < s.options.Idle {
		return false
	}
	s.closing = true
	return true
}

func (s *server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	status := Status{Version: s.options.Version, PID: os.Getpid(), Closing: s.closing, Ended: append([]Ended{}, s.ended...), Sessions: make([]Session, 0, len(s.sessions))}
	for h := range s.sessions {
		status.Sessions = append(status.Sessions, h.session)
	}
	s.mu.Unlock()
	s.answer(w, http.StatusOK, status)
}

func (s *server) handleOpen(w http.ResponseWriter, r *http.Request) {
	var req OpenRequest
	if !s.decode(w, r, &req) {
		return
	}
	if err := req.Config.Validate(); err != nil {
		s.refuse(w, http.StatusBadRequest, err)
		return
	}
	// A relative folder would start at the folder of this process, not at the user's.
	if !filepath.IsAbs(req.Config.Workspace.Host) {
		s.refuse(w, http.StatusBadRequest, fmt.Errorf("workspace %q is not an absolute path", req.Config.Workspace.Host))
		return
	}
	backend := sandbox.Backend{Isolation: req.Config.Isolation, Runtime: req.Config.Runtime}
	h := newHosted(req.Config.Workspace.Host)
	s.host(w, r, h, backend, req.Keys, func(ctx context.Context, mgr *sandbox.Manager) (sandbox.RunResult, error) {
		return mgr.OpenAccess(ctx, sandbox.OpenRequest{
			Config: req.Config, Keep: req.Keep, OnCreated: s.onCreated(h, mgr.RuntimeName()), OnReady: s.onReady(h),
		})
	})
}

func (s *server) handleResume(w http.ResponseWriter, r *http.Request) {
	id, err := runtime.ParseSessionID(r.PathValue("id"))
	if err != nil {
		s.refuse(w, http.StatusBadRequest, err)
		return
	}
	var req ResumeRequest
	if !s.decode(w, r, &req) {
		return
	}
	if req.Config != nil {
		if err := req.Config.Validate(); err != nil {
			s.refuse(w, http.StatusBadRequest, err)
			return
		}
	}
	info, err := sandbox.FindSession(s.options.StateDir, "", id)
	if err != nil {
		s.refuse(w, http.StatusBadRequest, err)
		return
	}
	if !info.Access {
		s.refuse(w, http.StatusBadRequest, fmt.Errorf("session %s needs a terminal", id))
		return
	}
	h := newHosted(info.Config.Workspace.Host)
	s.forget(id)
	s.host(w, r, h, info.Backend, req.Keys, func(ctx context.Context, mgr *sandbox.Manager) (sandbox.RunResult, error) {
		return mgr.Resume(ctx, sandbox.ResumeRequest{
			SessionID: id, Config: req.Config, Keep: req.Keep, OnCreated: s.onCreated(h, mgr.RuntimeName()), OnReady: s.onReady(h),
		})
	})
}

// handleClose also answers when the client asks twice, because both wait for the same end.
func (s *server) handleClose(w http.ResponseWriter, r *http.Request) {
	id, err := runtime.ParseSessionID(r.PathValue("id"))
	if err != nil {
		s.refuse(w, http.StatusBadRequest, err)
		return
	}
	h := s.find(id)
	if h == nil {
		s.refuse(w, http.StatusNotFound, ErrNotOpen)
		return
	}
	s.end(h)
	select {
	case <-h.done:
		s.answer(w, http.StatusOK, h.outcome)
	case <-r.Context().Done():
	}
}

func (s *server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	var req shutdownRequest
	if !s.decode(w, r, &req) {
		return
	}
	s.mu.Lock()
	busy := len(s.sessions) > 0
	if !busy || req.Close {
		s.closing = true
	}
	s.mu.Unlock()
	if busy && !req.Close {
		s.refuse(w, http.StatusConflict, ErrSessionsOpen)
		return
	}
	defer s.quitOnce.Do(func() { close(s.quit) })
	s.answer(w, http.StatusOK, shutdownReply{Closed: s.closeAll()})
}

// decode reads the whole body, which is also how the server learns early that a client has left.
func (s *server) decode(w http.ResponseWriter, r *http.Request, into any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	err := dec.Decode(into)
	if err == nil {
		if _, extra := dec.Token(); !errors.Is(extra, io.EOF) {
			err = errors.New("unexpected data after the request")
		}
	}
	if err != nil {
		// The text of a decoding error can repeat a part of the body, which may hold keys.
		s.refuse(w, http.StatusBadRequest, errors.New("the request is malformed"))
		return false
	}
	return true
}

func (s *server) refuse(w http.ResponseWriter, code int, err error) {
	s.answer(w, code, errorReply{Error: err.Error()})
}

func (s *server) answer(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		s.logger.Warn("a client left before its answer", "error", err)
	}
}

// checkBackend keeps out plain containers, whose engine depends on the environment of each terminal.
func checkBackend(backend sandbox.Backend) error {
	if backend.Isolation != config.IsolationGVisor {
		return fmt.Errorf("isolation %q needs --foreground", backend.Isolation)
	}
	return nil
}
