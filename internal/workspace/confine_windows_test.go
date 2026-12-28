package workspace_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"agentopo/internal/workspace"
)

// Windows gives some users a home directory with a short name, such as RUNNER~1.
func TestContainsSeesThroughShortNames(t *testing.T) {
	t.Parallel()

	long := filepath.Join(t.TempDir(), "folder with a long name")
	if err := os.MkdirAll(filepath.Join(long, "state"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	from, err := windows.UTF16PtrFromString(long)
	if err != nil {
		t.Fatalf("encode path: %v", err)
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	if _, err := windows.GetShortPathName(from, &buf[0], uint32(len(buf))); err != nil {
		t.Fatalf("GetShortPathName() error: %v", err)
	}
	short := windows.UTF16ToString(buf)
	if strings.EqualFold(filepath.Base(short), filepath.Base(long)) {
		t.Skip("this file system has no short names")
	}
	for _, name := range []string{"state", "state/notes.txt", "state/agents/new/example.yaml"} {
		for _, pair := range [][2]string{{long, short}, {short, long}} {
			within, err := workspace.Contains(filepath.Join(pair[0], "state"), filepath.Join(pair[1], filepath.FromSlash(name)))
			if err != nil || !within {
				t.Errorf("Contains(%s, %s in %s) = %t, %v; want true", "state", name, filepath.Base(pair[1]), within, err)
			}
		}
	}
}
