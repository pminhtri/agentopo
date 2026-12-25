package audit

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	eventsFile      = "events.jsonl"
	defaultMaxBytes = 256 << 20
)

// StoreOption configures a Store.
type StoreOption func(*Store)

// WithMaxBytes limits how much one run may log. A resumed session starts afresh, so its new activity is never lost.
func WithMaxBytes(n int64) StoreOption {
	return func(s *Store) { s.maxBytes = n }
}

// Store keeps one event log per session in <state dir>/audit.
type Store struct {
	dir      string
	maxBytes int64
}

// NewStore returns a Store below the given agentopo state directory.
func NewStore(stateDir string, opts ...StoreOption) *Store {
	s := &Store{dir: filepath.Join(stateDir, "audit"), maxBytes: defaultMaxBytes}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Create starts the log of a new session and fails if one already exists.
func (s *Store) Create(sessionID string) (*Writer, error) {
	if err := checkSessionID(sessionID); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.dir, 0o750); err != nil {
		return nil, fmt.Errorf("create audit dir: %w", err)
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return nil, fmt.Errorf("open audit dir: %w", err)
	}
	defer func() { _ = root.Close() }()

	if err := root.Mkdir(sessionID, 0o750); err != nil {
		return nil, fmt.Errorf("create audit log for session %q: %w", sessionID, err)
	}
	f, err := root.OpenFile(filepath.Join(sessionID, eventsFile), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create audit log for session %q: %w", sessionID, err)
	}
	return &Writer{file: f, session: sessionID, maxBytes: s.maxBytes}, nil
}

// Open returns the raw log of a session for NewDecoder.
func (s *Store) Open(sessionID string) (io.ReadCloser, error) {
	if err := checkSessionID(sessionID); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return nil, fmt.Errorf("open audit dir: %w", err)
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filepath.Join(sessionID, eventsFile))
	if err != nil {
		return nil, fmt.Errorf("open audit log for session %q: %w", sessionID, err)
	}
	return f, nil
}

// Delete removes the log of a session; a missing log is not an error.
func (s *Store) Delete(sessionID string) error {
	if err := checkSessionID(sessionID); err != nil {
		return err
	}
	root, err := os.OpenRoot(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open audit dir: %w", err)
	}
	defer func() { _ = root.Close() }()
	if err := root.RemoveAll(sessionID); err != nil {
		return fmt.Errorf("delete audit log for session %q: %w", sessionID, err)
	}
	return nil
}

// checkSessionID keeps the recursive delete to a direct child of the audit directory.
func checkSessionID(id string) error {
	if id == "." || id != filepath.Base(id) || !filepath.IsLocal(id) {
		return fmt.Errorf("invalid session id %q", id)
	}
	return nil
}

// Writer appends events to one session's log.
type Writer struct {
	mu       sync.Mutex
	file     *os.File
	session  string
	maxBytes int64
	written  int64
	seq      uint64
	srcSeq   uint64
	lost     uint64
	lostAt   time.Time
	err      error
}

// Append stamps an event with the session and next sequence number, then writes it.
func (w *Writer) Append(e Event) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if e.SrcSeq != 0 {
		if err := w.trackSource(e); err != nil {
			return err
		}
	}
	if e.Kind == KindSessionEnd {
		if err := w.reportLost(); err != nil {
			return err
		}
	}
	return w.write(e)
}

// LastSourceSeq is the point from which an interrupted sentinel stream should resume.
func (w *Writer) LastSourceSeq() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.srcSeq
}

// Close reports events dropped by the size limit and closes the log.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return errors.Join(w.reportLost(), w.file.Close())
}

func (w *Writer) trackSource(e Event) error {
	if e.SrcSeq <= w.srcSeq {
		return malformed("src_seq %d after %d", e.SrcSeq, w.srcSeq)
	}
	missing := e.SrcSeq - w.srcSeq - 1
	// A gap that stands for skipped events carries the last skipped number.
	if missing > 0 && (e.Kind != KindGap || e.Lost != missing+1) {
		if err := w.write(Event{Time: e.Time, Kind: KindGap, Lost: missing, Reason: GapSequence}); err != nil {
			return err
		}
	}
	w.srcSeq = e.SrcSeq
	return nil
}

func (w *Writer) reportLost() error {
	if w.lost == 0 {
		return nil
	}
	e := Event{Time: w.lostAt, Kind: KindGap, Lost: w.lost, Reason: GapSizeLimit}
	w.lost = 0
	return w.write(e)
}

func (w *Writer) write(e Event) error {
	if w.err != nil {
		return w.err
	}
	e.V, e.Session, e.Seq = SchemaVersion, w.session, w.seq+1
	line, err := encode(e, Event.validateStored)
	if err != nil {
		return err
	}

	// Session events and the final gap always fit, so a full log still ends properly.
	limited := e.Kind != KindSessionStart && e.Kind != KindSessionEnd && e.Reason != GapSizeLimit
	if limited && w.written+int64(len(line)) > w.maxBytes {
		w.lost += max(e.Lost, 1)
		w.lostAt = e.Time
		return nil
	}

	n, err := w.file.Write(line)
	w.written += int64(n)
	if err != nil {
		// A partial line would corrupt whatever follows it.
		w.err = fmt.Errorf("write audit log: %w", err)
		return w.err
	}
	w.seq = e.Seq
	return nil
}
