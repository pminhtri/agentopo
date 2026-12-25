//go:build !windows

package sandbox

import (
	"errors"
	"os"
	"syscall"
)

// LockFile reports false when another process holds the lock. The system releases it when this process ends.
func LockFile(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}
