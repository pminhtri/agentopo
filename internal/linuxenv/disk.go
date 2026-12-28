package linuxenv

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const (
	maxEngineDisk = 100 << 30
	minEngineDisk = 10 << 30
)

// engineDisk returns how much space images and sandboxes may take together, so that they never fill the user's disk.
func (b *base) engineDisk() (uint64, error) {
	dir := b.dir
	for {
		_, err := os.Stat(dir)
		if err == nil {
			break
		}
		// Setup creates the folder only after the user has agreed.
		if parent := filepath.Dir(dir); errors.Is(err, fs.ErrNotExist) && parent != dir {
			dir = parent
			continue
		}
		return 0, fmt.Errorf("check free disk space: %w", err)
	}
	free, err := b.free(dir)
	if err != nil {
		return 0, fmt.Errorf("check free disk space: %w", err)
	}
	limit := min(free/2, maxEngineDisk)
	if limit < minEngineDisk {
		return 0, fmt.Errorf("sandboxes may use half of the free disk space, which must be at least %d GB; only %d GB are free on the disk of %s", minEngineDisk>>30, free>>30, dir)
	}
	return limit, nil
}
