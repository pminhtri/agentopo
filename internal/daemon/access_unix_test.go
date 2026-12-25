//go:build !windows

package daemon_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPrivateSocket(t *testing.T) {
	t.Parallel()

	f := newFixture(t, &fakeEngine{}, time.Minute)
	folder := filepath.Join(f.stateDir, "daemon")
	// An earlier version or the user may have left the folder open.
	if err := os.Mkdir(folder, 0o777); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	f.mustOpen(t, newConfig(t))
	info, err := os.Stat(folder)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("mode = %v, %v; want 0700", info.Mode().Perm(), err)
	}
}
