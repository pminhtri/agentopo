package sentinel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"
)

const (
	defaultBufferBytes = 8 << 20
	maxSessions        = 256
	maxRequest         = 64 << 10
	setupTimeout       = 5 * time.Second
	tickInterval       = 250 * time.Millisecond
	idleLimit          = 5 * time.Minute
	// abandonLimit is longer than a host needs to reconnect or to stop the sandbox itself.
	abandonLimit = 15 * time.Second
	killTimeout  = 10 * time.Second

	readyLine = `{"ready":true}`
	endLine   = `{"end":true}`
)

// Option configures a Server.
type Option func(*Server)

// WithBufferBytes limits how much each session may hold for a slow or absent host.
func WithBufferBytes(n int) Option {
	return func(s *Server) { s.bufferBytes = n }
}

// WithKill sets how to end a sandbox whose host has gone away. Without it, such a sandbox keeps running.
func WithKill(kill func(ctx context.Context, container string) error) Option {
	return func(s *Server) { s.kill = kill }
}

// WithAbandonLimit overrides how long a sandbox may run without a host that records its events.
func WithAbandonLimit(limit time.Duration) Option {
	return func(s *Server) { s.abandonLimit = limit }
}

// Server receives trace events from gVisor sandboxes and streams them to the host.
type Server struct {
	arch        string
	logger      *slog.Logger
	bufferBytes int

	kill         func(ctx context.Context, container string) error
	abandonLimit time.Duration

	mu       sync.Mutex
	sessions map[string]*session
}

// NewServer creates a Server for sandboxes of the given architecture.
func NewServer(arch string, logger *slog.Logger, opts ...Option) *Server {
	s := &Server{arch: arch, logger: logger, bufferBytes: defaultBufferBytes, abandonLimit: abandonLimit, sessions: make(map[string]*session)}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Serve handles gVisor connections on trace and host connections on control until ctx is canceled.
func (s *Server) Serve(ctx context.Context, trace, control net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	accept := func(listener net.Listener, handle func(context.Context, net.Conn) error) {
		// Losing either listener makes sentinel useless, so it stops as a whole.
		defer cancel()
		errs <- s.accept(ctx, &wg, listener, handle)
	}
	wg.Go(func() { accept(trace, s.handleTrace) })
	wg.Go(func() { accept(control, s.handleControl) })
	wg.Go(func() { s.maintain(ctx) })
	wg.Go(func() { s.endAbandoned(ctx) })
	wg.Wait()
	return errors.Join(<-errs, <-errs)
}

func (s *Server) accept(ctx context.Context, wg *sync.WaitGroup, listener net.Listener, handle func(context.Context, net.Conn) error) error {
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	defer func() { _ = listener.Close() }()

	for {
		conn, err := listener.Accept()
		if ctx.Err() != nil {
			if err == nil {
				_ = conn.Close()
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("accept on %s: %w", listener.Addr(), err)
		}
		wg.Go(func() {
			connCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			stop := context.AfterFunc(connCtx, func() { _ = conn.Close() })
			defer stop()
			defer func() { _ = conn.Close() }()
			if err := handle(connCtx, conn); err != nil && ctx.Err() == nil {
				s.logger.WarnContext(ctx, "connection failed", "listener", listener.Addr().String(), "error", err.Error())
			}
		})
	}
}

func (s *Server) maintain(ctx context.Context) {
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			s.mu.Lock()
			for id, session := range s.sessions {
				session.tick(now)
				if session.expired(now, idleLimit) {
					delete(s.sessions, id)
				}
			}
			s.mu.Unlock()
		}
	}
}

// endAbandoned works apart from maintain, because the engine may take a while to answer.
func (s *Server) endAbandoned(ctx context.Context) {
	if s.kill == nil {
		return
	}
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			for _, id := range s.abandoned(now) {
				killCtx, cancel := context.WithTimeout(ctx, killTimeout)
				err := s.kill(killCtx, id)
				cancel()
				if err != nil {
					s.logger.ErrorContext(ctx, "cannot end a sandbox that nobody records", "container", id, "error", err.Error())
					continue
				}
				s.logger.WarnContext(ctx, "ended a sandbox that nobody records", "container", id)
			}
		}
	}
}

func (s *Server) abandoned(now time.Time) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for id, session := range s.sessions {
		if session.abandoned(now, s.abandonLimit) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (s *Server) handleTrace(_ context.Context, conn net.Conn) error {
	buf := make([]byte, maxMessage)
	if err := acceptHandshake(conn, buf); err != nil {
		return err
	}

	// The first message names the container.
	first, err := readRecord(conn, buf)
	if err != nil {
		return err
	}
	session := s.lookup(first.container)
	if session == nil {
		return fmt.Errorf("container %.80q was not announced by the host", first.container)
	}
	if err := session.connect(); err != nil {
		return err
	}
	session.record(first, time.Now())

	for {
		r, err := readRecord(conn, buf)
		switch {
		case errors.Is(err, io.EOF):
			session.end(nil, time.Now())
			return nil
		case err == nil && r.container != first.container:
			err = fmt.Errorf("%w: container changed", errWire)
		default:
		}
		if err != nil {
			session.end(err, time.Now())
			return err
		}
		session.record(r, time.Now())
	}
}

func acceptHandshake(conn net.Conn, buf []byte) error {
	if err := conn.SetDeadline(time.Now().Add(setupTimeout)); err != nil {
		return fmt.Errorf("set handshake deadline: %w", err)
	}
	n, err := conn.Read(buf)
	if err != nil {
		return fmt.Errorf("read handshake: %w", err)
	}
	if err := checkHandshake(buf[:n]); err != nil {
		return err
	}
	if _, err := conn.Write(handshakeReply()); err != nil {
		return fmt.Errorf("write handshake: %w", err)
	}
	return conn.SetDeadline(time.Time{})
}

func readRecord(conn net.Conn, buf []byte) (record, error) {
	n, err := conn.Read(buf)
	if err != nil {
		return record{}, err
	}
	return parseMessage(buf[:n])
}

func (s *Server) lookup(container string) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[container]
}

func (s *Server) handleControl(ctx context.Context, conn net.Conn) error {
	req, session, err := s.openStream(conn)
	var id uint64
	if err == nil {
		// Claim the stream before announcing it. Otherwise a slow older connection could take it back.
		id, err = session.startStream(req.After)
	}
	if err != nil {
		reply, encodeErr := json.Marshal(map[string]string{"error": err.Error()})
		if encodeErr == nil {
			_, _ = conn.Write(append(reply, '\n'))
		}
		return err
	}
	defer session.stopStream(id)
	if _, err := io.WriteString(conn, readyLine+"\n"); err != nil {
		return fmt.Errorf("write ready line: %w", err)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		// The host sends nothing more, so a finished read means it went away.
		_, _ = io.Copy(io.Discard, conn)
		cancel()
	}()
	if err := session.stream(ctx, id, req.After, conn); err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	if _, err := io.WriteString(conn, endLine+"\n"); err != nil {
		return fmt.Errorf("write end line: %w", err)
	}
	return nil
}

func (s *Server) openStream(conn net.Conn) (Request, *session, error) {
	req, err := readRequest(conn)
	if err != nil {
		return Request{}, nil, err
	}
	translator, err := newTranslator(req, s.arch)
	if err != nil {
		return Request{}, nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.sessions[req.Container]; ok {
		if !existing.sameSource(req) {
			return Request{}, nil, errors.New("container was announced with different settings")
		}
		return req, existing, nil
	}
	if req.After != 0 || req.Resume {
		return Request{}, nil, errors.New("cannot resume an unknown container")
	}
	if len(s.sessions) >= maxSessions {
		return Request{}, nil, errors.New("too many sessions")
	}
	created := newSession(req, translator, s.bufferBytes, time.Now())
	s.sessions[req.Container] = created
	return req, created, nil
}

func readRequest(conn net.Conn) (Request, error) {
	if err := conn.SetReadDeadline(time.Now().Add(setupTimeout)); err != nil {
		return Request{}, fmt.Errorf("set request deadline: %w", err)
	}
	line, err := readLine(conn, maxRequest)
	if err != nil {
		return Request{}, fmt.Errorf("read request: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	var req Request
	if err := dec.Decode(&req); err != nil {
		return Request{}, fmt.Errorf("decode request: %w", err)
	}
	return req, conn.SetReadDeadline(time.Time{})
}

func readLine(r io.Reader, limit int) ([]byte, error) {
	var line []byte
	chunk := make([]byte, 4096)
	for len(line) < limit {
		n, err := r.Read(chunk)
		line = append(line, chunk[:n]...)
		if i := bytes.IndexByte(line, '\n'); i >= 0 {
			return line[:i], nil
		}
		if err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("line is longer than %d bytes", limit)
}
