package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"agentopo/internal/runtime"
	"agentopo/internal/sandbox"
)

// hosted is one sandbox that lives in the background process.
type hosted struct {
	// session is guarded by the server's lock.
	session Session
	cancel  context.CancelFunc

	replies chan reply
	// left is closed when the client that opened the sandbox no longer listens.
	left chan struct{}
	// done is closed when the sandbox is gone. Then outcome is complete.
	done    chan struct{}
	outcome outcome
}

type runFunc func(ctx context.Context, mgr *sandbox.Manager) (sandbox.RunResult, error)

func newHosted(workspace string) *hosted {
	return &hosted{
		session: Session{Workspace: workspace, StartedAt: time.Now()},
		replies: make(chan reply), left: make(chan struct{}), done: make(chan struct{}),
	}
}

func (h *hosted) send(r reply) {
	select {
	case h.replies <- r:
	case <-h.left:
	}
}

// Write passes on progress messages.
func (h *hosted) Write(p []byte) (int, error) {
	h.send(reply{Progress: slices.Clone(p)})
	return len(p), nil
}

// host opens a sandbox and reports to the client until SSH clients can connect.
// Until then, the sandbox belongs to the request; afterwards, only a command closes it.
func (s *server) host(w http.ResponseWriter, r *http.Request, h *hosted, backend sandbox.Backend, keys map[string]string, run runFunc) {
	if err := checkBackend(backend); err != nil {
		s.refuse(w, http.StatusBadRequest, err)
		return
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	h.cancel = cancel
	if !s.add(h) {
		cancel()
		s.refuse(w, http.StatusServiceUnavailable, errClosing)
		return
	}
	go s.run(ctx, h, backend, keys, run)

	defer close(h.left)
	w.Header().Set("Content-Type", "application/x-ndjson")
	out, control := json.NewEncoder(w), http.NewResponseController(w)
	// From here on, a lost connection no longer means that nothing has happened.
	if err := control.Flush(); err != nil {
		s.end(h)
		return
	}
	for {
		select {
		case <-r.Context().Done():
			s.end(h)
			return
		case next := <-h.replies:
			if err := errors.Join(out.Encode(next), control.Flush(), r.Context().Err()); err != nil {
				s.end(h)
				return
			}
			if next.Ready != nil || next.Ended != nil {
				return
			}
		}
	}
}

func (s *server) run(ctx context.Context, h *hosted, backend sandbox.Backend, keys map[string]string, run runFunc) {
	defer h.cancel()
	mgr, err := s.options.Open(ctx, backend, h, sandbox.WithLookupEnv(func(name string) (string, bool) {
		key, ok := keys[name]
		return key, ok
	}))
	var res sandbox.RunResult
	if err == nil {
		res, err = run(ctx, mgr)
		err = errors.Join(err, mgr.Close())
	}
	h.outcome = newOutcome(res, err)
	s.remove(h, errors.Join(err, res.CleanupErr))
	close(h.done)
	h.send(reply{Ended: &h.outcome})
}

func (s *server) onCreated(h *hosted, runtimeName string) func(runtime.SandboxInfo) {
	return func(info runtime.SandboxInfo) {
		s.mu.Lock()
		h.session.ID, h.session.Runtime = info.SessionID, runtimeName
		if info.WorkspaceHost != "" {
			h.session.Workspace = info.WorkspaceHost
		}
		s.mu.Unlock()
		s.logger.Info("sandbox created", "session", info.SessionID)
		h.send(reply{Created: &Created{Runtime: runtimeName, Info: info}})
	}
}

func (s *server) onReady(h *hosted) func(sandbox.AccessInfo) {
	return func(info sandbox.AccessInfo) {
		s.mu.Lock()
		h.session.Access = &info
		s.mu.Unlock()
		h.send(reply{Ready: &info})
	}
}

func (s *server) add(h *hosted) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false
	}
	s.sessions[h] = struct{}{}
	return true
}

// remove remembers a failure that no client has seen.
func (s *server) remove(h *hosted, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, h)
	s.idle = time.Now()
	ran := time.Since(h.session.StartedAt).Round(time.Second)
	if err == nil {
		s.logger.Info("sandbox closed", "session", h.session.ID, "open_for", ran)
		return
	}
	s.logger.Error("sandbox failed", "session", h.session.ID, "open_for", ran, "error", err)
	if h.session.Access == nil || h.session.Closing {
		return
	}
	s.ended = append(s.ended, Ended{ID: h.session.ID, Workspace: h.session.Workspace, EndedAt: time.Now(), Reason: err.Error()})
	s.ended = s.ended[max(0, len(s.ended)-maxEnded):]
}

func (s *server) find(id string) *hosted {
	s.mu.Lock()
	defer s.mu.Unlock()
	for h := range s.sessions {
		if h.session.ID == id {
			return h
		}
	}
	return nil
}

func (s *server) forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended = slices.DeleteFunc(s.ended, func(e Ended) bool { return e.ID == id })
}

// end asks a sandbox to close, which also collects its changes.
func (s *server) end(h *hosted) {
	s.mu.Lock()
	h.session.Closing = true
	s.mu.Unlock()
	h.cancel()
}

func (s *server) closeAll() []outcome {
	s.mu.Lock()
	s.closing = true
	open := make([]*hosted, 0, len(s.sessions))
	for h := range s.sessions {
		open = append(open, h)
	}
	s.mu.Unlock()

	for _, h := range open {
		s.end(h)
	}
	outcomes := make([]outcome, 0, len(open))
	for _, h := range open {
		<-h.done
		outcomes = append(outcomes, h.outcome)
	}
	return outcomes
}
