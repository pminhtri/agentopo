//go:build !windows

package gateway

import "os"

// Protect gives a directory to the current user only, even when it existed before.
func Protect(dir string) error {
	return os.Chmod(dir, 0o700) //nolint:gosec // A directory needs the execute bit.
}
