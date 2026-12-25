package audit

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Reopen continues the log of an earlier session and notes when that session did not end properly.
func (s *Store) Reopen(sessionID string) (*Writer, error) {
	if err := checkSessionID(sessionID); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return nil, fmt.Errorf("open audit dir: %w", err)
	}
	defer func() { _ = root.Close() }()
	f, err := root.OpenFile(filepath.Join(sessionID, eventsFile), os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open audit log for session %q: %w", sessionID, err)
	}

	end, seq, last, err := findEnd(f)
	if err == nil {
		// A partial last line would corrupt whatever follows it.
		err = f.Truncate(end)
	}
	if err == nil {
		_, err = f.Seek(end, io.SeekStart)
	}
	w := &Writer{file: f, session: sessionID, maxBytes: s.maxBytes, seq: seq}
	if err == nil && last != KindSessionEnd {
		err = w.write(Event{Time: time.Now().UTC(), Kind: KindGap, Reason: GapMonitorLost})
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("continue audit log for session %q: %w", sessionID, err), f.Close())
	}
	return w, nil
}

// findEnd returns the length of all complete lines, and what the last of them says.
func findEnd(r io.Reader) (end int64, seq uint64, last Kind, err error) {
	lines := bufio.NewReaderSize(r, MaxLine)
	for {
		line, err := lines.ReadSlice('\n')
		if errors.Is(err, io.EOF) {
			return end, seq, last, nil
		}
		if err != nil {
			return 0, 0, "", err
		}
		var event struct {
			Seq  uint64 `json:"seq"`
			Kind Kind   `json:"kind"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(line), &event); err != nil {
			return 0, 0, "", fmt.Errorf("%w: %w", ErrMalformed, err)
		}
		end += int64(len(line))
		seq, last = max(seq, event.Seq), event.Kind
	}
}
