package gateway_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// The parent grants access to everyone, as shared or managed folders often do.
func TestKeysArePrivateInOpenFolder(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	if runtime.GOOS != "windows" {
		if err := os.Chmod(parent, 0o777); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		id := openIdentity(t, parent, "project")
		for path, want := range map[string]os.FileMode{filepath.Dir(id.KeyFile): 0o700, id.KeyFile: 0o600} {
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != want {
				t.Errorf("%s: mode %v, %v; want %v", path, info.Mode().Perm(), err, want)
			}
		}
		return
	}

	if out, err := exec.CommandContext(t.Context(), "icacls", parent, "/grant", "*S-1-1-0:(OI)(CI)R").CombinedOutput(); err != nil {
		t.Fatalf("icacls: %v: %s", err, out)
	}
	id := openIdentity(t, parent, "project")
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("no SSH client to ask")
	}
	if out, err := exec.CommandContext(t.Context(), keygen, "-y", "-f", id.KeyFile).CombinedOutput(); err != nil {
		t.Errorf("the SSH client refuses the key: %v: %s", err, out)
	}
}
