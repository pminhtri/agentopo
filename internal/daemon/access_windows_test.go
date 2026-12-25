package daemon_test

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// The parent grants access to everyone, as shared or managed folders often do.
func TestPrivateSocket(t *testing.T) {
	t.Parallel()

	f := newFixture(t, &fakeEngine{}, time.Minute)
	if out, err := exec.CommandContext(t.Context(), "icacls", f.stateDir, "/grant", "*S-1-1-0:(OI)(CI)F").CombinedOutput(); err != nil {
		t.Fatalf("icacls: %v: %s", err, out)
	}
	f.mustOpen(t, newConfig(t))

	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatalf("current user: %v", err)
	}
	for _, path := range []string{filepath.Join(f.stateDir, "daemon"), filepath.Join(f.stateDir, "daemon", "control.sock")} {
		descriptor, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatalf("read permissions: %v", err)
		}
		_, list, _ := strings.Cut(descriptor.String(), "D:")
		entries := strings.Split(list, "(")[1:]
		if len(entries) != 3 {
			t.Errorf("%s: permissions %s, want three entries", path, list)
		}
		for _, entry := range entries {
			who := strings.TrimSuffix(entry[strings.LastIndex(entry, ";")+1:], ")")
			if who != "SY" && who != "BA" && who != user.User.Sid.String() {
				t.Errorf("%s: %s may use it", path, who)
			}
		}
	}
}
