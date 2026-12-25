package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const maxLogBytes = 5 << 20

// boundedLog keeps the current log and the one before it.
type boundedLog struct {
	path string

	mu      sync.Mutex
	file    *os.File
	written int64
}

func openLog(path string) (*boundedLog, error) {
	l := &boundedLog{path: filepath.Clean(path)}
	if err := l.open(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *boundedLog) open() error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open log of the background process: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		return errors.Join(fmt.Errorf("open log of the background process: %w", err), f.Close())
	}
	l.file, l.written = f, info.Size()
	return nil
}

func (l *boundedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.written > 0 && l.written+int64(len(p)) > maxLogBytes {
		if err := errors.Join(l.file.Close(), os.Rename(l.path, l.path+".old"), l.open()); err != nil {
			return 0, err
		}
	}
	n, err := l.file.Write(p)
	l.written += int64(n)
	return n, err
}

func (l *boundedLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.file.Close()
}
