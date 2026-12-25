package sentinel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"agentopo/internal/audit"
)

const (
	mergeWindow = time.Second
	maxPending  = 4096
	streamBatch = 256

	// initPID is the sandbox's first process; the sandbox ends with it.
	initPID = 1
)

var (
	errSourceTaken = errors.New("container already has a trace connection")
	errReplaced    = errors.New("another stream took over this container")
)

// mergeKey groups repeated accesses. An event with an unknown path merges per process and operation.
type mergeKey struct {
	pid     uint32
	op      audit.Op
	outcome audit.Outcome
	path    string
}

type pendingAccess struct {
	event   audit.Event
	arrived time.Time
}

// session holds the events of one container between gVisor and the host.
type session struct {
	request   Request
	translate translator

	mu      sync.Mutex
	changed chan struct{}
	pending map[mergeKey]*pendingAccess
	order   []mergeKey
	buffer  buffer
	dropped uint32

	connected bool
	// initExited tells an ordinary end from a sandbox that died, for example at a resource limit.
	initExited bool
	ended      bool
	streamID   uint64
	streaming  bool
	idleSince  time.Time
}

func newSession(req Request, t translator, maxBytes int, now time.Time) *session {
	return &session{
		request:   req,
		translate: t,
		changed:   make(chan struct{}),
		pending:   make(map[mergeKey]*pendingAccess),
		buffer:    buffer{maxBytes: maxBytes},
		idleSince: now,
	}
}

// sameSource reports whether a reconnecting host still describes the container the same way.
func (s *session) sameSource(req Request) bool {
	return s.request.Workspace == req.Workspace && s.request.Home == req.Home && slices.Equal(s.request.DenyRead, req.DenyRead)
}

func (s *session) connect() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connected || s.ended {
		return errSourceTaken
	}
	s.connected = true
	return nil
}

func (s *session) record(r record, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// The counter wraps at 32 bits, and unsigned subtraction wraps with it.
	if lost := r.dropped - s.dropped; lost > 0 {
		s.dropped = r.dropped
		s.push(audit.Event{Time: now, Kind: audit.KindGap, Lost: uint64(lost), Reason: audit.GapSourceDropped})
	}
	if r.time.IsZero() {
		r.time = now
	}
	if r.msgType == msgSentryTaskExit {
		s.initExited = s.initExited || (r.pid == initPID && r.tid == initPID)
		if r.pid == r.tid {
			s.translate.opened.forgetProcess(r.pid)
		}
		return
	}
	e, ok := s.translate.event(r)
	if !ok {
		return
	}
	if e.Kind != audit.KindFileAccess {
		s.push(e)
		return
	}

	s.flushOlder(now.Add(-mergeWindow))
	if e.Zone == audit.ZoneSystem && e.Op == audit.OpRead && e.Outcome != audit.OutcomeDenied {
		// Loading shared libraries would otherwise drown everything else. Denied reads stay visible.
		e.SetPath("/")
	}
	key := mergeKey{pid: e.PID, op: e.Op, outcome: e.Outcome, path: e.Path + string(e.PathRaw)}
	if p, ok := s.pending[key]; ok {
		p.event.Count++
		p.event.LastTime = e.LastTime
		return
	}
	if len(s.order) >= maxPending {
		s.flushAll()
	}
	s.pending[key] = &pendingAccess{event: e, arrived: now}
	s.order = append(s.order, key)
}

// tick releases accesses that have waited long enough for repeats.
func (s *session) tick(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushOlder(now.Add(-mergeWindow))
}

// end marks the sandbox as gone; cause is nil when gVisor closed the connection.
func (s *session) end(cause error, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushAll()
	switch {
	case cause != nil:
		s.push(audit.Event{Time: now, Kind: audit.KindGap, Reason: audit.GapSourceError})
	case !s.initExited:
		s.push(audit.Event{Time: now, Kind: audit.KindGap, Reason: audit.GapSandboxDied})
	default:
	}
	s.ended = true
	s.idleSince = now
	s.notify()
}

func (s *session) flushOlder(limit time.Time) {
	for len(s.order) > 0 && !s.pending[s.order[0]].arrived.After(limit) {
		s.flushFirst()
	}
}

func (s *session) flushAll() {
	for len(s.order) > 0 {
		s.flushFirst()
	}
}

func (s *session) flushFirst() {
	key := s.order[0]
	s.order = s.order[1:]
	e := s.pending[key].event
	delete(s.pending, key)
	s.push(e)
}

func (s *session) push(e audit.Event) {
	e.SrcSeq = s.buffer.last + 1
	line, err := audit.EncodeSource(e)
	if err != nil {
		// Never lose an event silently, even one that the format cannot hold.
		line, err = audit.EncodeSource(audit.Event{
			SrcSeq: e.SrcSeq, Time: time.Now().UTC(), Kind: audit.KindGap, Lost: 1, Reason: audit.GapSourceDropped,
		})
		if err != nil {
			s.buffer.last++
			return
		}
	}
	s.buffer.add(line, e.Sensitive || e.Kind == audit.KindGap)
	s.notify()
}

func (s *session) notify() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// stream writes events after the given sequence number until the sandbox has ended and nothing is left.
// It ends early when another stream has taken over since startStream returned id.
func (s *session) stream(ctx context.Context, id, after uint64, w io.Writer) error {
	last := after
	for {
		batch, state := s.nextBatch(id, last)
		if state.replaced {
			return errReplaced
		}
		for _, item := range batch {
			if err := writeGap(w, last, item.seq-1); err != nil {
				return err
			}
			if _, err := w.Write(item.line); err != nil {
				return fmt.Errorf("write event: %w", err)
			}
			last = item.seq
		}
		if len(batch) > 0 {
			continue
		}
		if state.ended {
			return writeGap(w, last, state.last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-state.changed:
		}
	}
}

type streamState struct {
	replaced bool
	ended    bool
	last     uint64
	changed  <-chan struct{}
}

func (s *session) nextBatch(id, last uint64) ([]entry, streamState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == s.streamID {
		s.buffer.delivered = max(s.buffer.delivered, last)
	}
	return s.buffer.after(last, streamBatch), streamState{
		replaced: id != s.streamID, ended: s.ended, last: s.buffer.last, changed: s.changed,
	}
}

func (s *session) startStream(after uint64) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if after > s.buffer.last {
		return 0, fmt.Errorf("cannot resume after %d, only %d events exist", after, s.buffer.last)
	}
	// A new stream wins, because the old one may belong to a host process that is already gone.
	s.streamID++
	s.streaming = true
	s.notify()
	return s.streamID, nil
}

func (s *session) stopStream(id uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == s.streamID {
		s.streaming = false
		s.idleSince = time.Now()
	}
}

// abandoned reports whether a sandbox runs although nobody has recorded its events for a while.
func (s *session) abandoned(now time.Time, limit time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected && !s.ended && !s.streaming && now.Sub(s.idleSince) > limit
}

// expired reports whether nobody has read a finished or never started session for a while.
func (s *session) expired(now time.Time, limit time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	running := s.connected && !s.ended
	return !running && !s.streaming && now.Sub(s.idleSince) > limit
}

// writeGap reports events that were evicted between two sequence numbers.
func writeGap(w io.Writer, last, upTo uint64) error {
	if upTo <= last {
		return nil
	}
	line, err := audit.EncodeSource(audit.Event{
		SrcSeq: upTo, Time: time.Now().UTC(), Kind: audit.KindGap, Lost: upTo - last, Reason: audit.GapBufferFull,
	})
	if err != nil {
		return err
	}
	if _, err := w.Write(line); err != nil {
		return fmt.Errorf("write gap: %w", err)
	}
	return nil
}
