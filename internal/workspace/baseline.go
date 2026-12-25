package workspace

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

const baselineVersion = 1

// storedBaseline is encoded with gob, because file names need not be valid text.
type storedBaseline struct {
	Version  int
	Entries  []storedEntry
	Withheld []string
}

type storedEntry struct {
	Path       string
	Size       int64
	Sum        []byte
	Executable bool
	Link       string
}

// Encode writes the baseline, so that a later run of agentopo can tell changes apart.
func (b *Baseline) Encode(w io.Writer) error {
	stored := storedBaseline{Version: baselineVersion, Withheld: b.Withheld}
	for name, e := range b.entries {
		stored.Entries = append(stored.Entries, storedEntry{Path: name, Size: e.size, Sum: e.sum[:], Executable: e.executable, Link: e.link})
	}
	if err := gob.NewEncoder(w).Encode(stored); err != nil {
		return fmt.Errorf("encode baseline: %w", err)
	}
	return nil
}

// DecodeBaseline reads what Encode wrote.
func DecodeBaseline(r io.Reader) (*Baseline, error) {
	var stored storedBaseline
	if err := gob.NewDecoder(r).Decode(&stored); err != nil {
		return nil, fmt.Errorf("decode baseline: %w", err)
	}
	if stored.Version != baselineVersion {
		return nil, errors.New("another agentopo version wrote the baseline")
	}
	base := &Baseline{entries: make(map[string]baseEntry, len(stored.Entries)), Withheld: stored.Withheld}
	for _, e := range stored.Entries {
		if len(e.Sum) != sha256.Size {
			return nil, errors.New("the baseline is damaged")
		}
		base.entries[e.Path] = baseEntry{size: e.Size, sum: [sha256.Size]byte(e.Sum), executable: e.Executable, link: e.Link}
	}
	return base, nil
}

// Accept notes that the host now has these changes. Otherwise, a later change to the same file would look like a conflict.
func (b *Baseline) Accept(items []Item) error {
	for _, item := range items {
		if item.Status != Pending && item.Status != Applied {
			continue
		}
		if item.Kind == Deleted {
			delete(b.entries, item.Path)
			continue
		}
		sum, err := hex.DecodeString(item.SumAfter)
		if err != nil || len(sum) != sha256.Size || item.SizeAfter == nil {
			return fmt.Errorf("the result has no checksum for %q", item.Path)
		}
		b.entries[item.Path] = baseEntry{size: *item.SizeAfter, sum: [sha256.Size]byte(bytes.Clone(sum)), executable: item.Executable}
	}
	return nil
}
