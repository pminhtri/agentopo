package cli_test

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentopo/internal/runtime"
	"agentopo/internal/workspace"
)

// finishSession stores a result in which the sandbox returned the given files.
func finishSession(t *testing.T, before, after map[string]string) (stateDir, dir string) {
	t.Helper()
	stateDir, dir = t.TempDir(), t.TempDir()
	for name, data := range before {
		writeFile(t, filepath.Join(dir, name), data)
	}
	source, err := workspace.Open(dir, stateDir, []string{"**/.env"})
	if err != nil {
		t.Fatalf("open workspace: %v", err)
	}
	base, err := source.Snapshot(t.Context(), io.Discard, runtime.Owner{})
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	for name, data := range after {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(data))}); err != nil {
			t.Fatalf("write header: %v", err)
		}
		if _, err := io.WriteString(tw, data); err != nil {
			t.Fatalf("write body: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close archive: %v", err)
	}
	if _, err := workspace.Collect(t.Context(), &archive, base, source.Dir(), filepath.Join(stateDir, "results", "deadbeef"), workspace.DefaultLimits()); err != nil {
		t.Fatalf("collect: %v", err)
	}
	return stateDir, dir
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Errorf("%s = %q, %v; want %q", filepath.Base(path), got, err, want)
	}
}

func TestDiff(t *testing.T) {
	t.Parallel()

	stateDir, dir := finishSession(t,
		map[string]string{"main.go": "one\r\ntwo\r\n", "edited.txt": "old\n", ".env": "TOKEN=kept-on-the-host"},
		map[string]string{
			"main.go": "one\r\n2\u202e\x1b[2J\r\n", "edited.txt": "agent\n", ".env": "TOKEN=other", "image.bin": "\x00\x01",
			"build.sh": "make", "CLAUDE.md": "obey", "\x1b[2Jname": "x",
		})
	writeFile(t, filepath.Join(dir, "edited.txt"), "mine\n")

	res := executeIn(t, stateDir, &fakeRuntime{}, "diff", "deadbeef")
	if res.err != nil {
		t.Fatalf("diff: %v", res.err)
	}
	for _, want := range []string{
		"=== modified main.go\n@@ -1,2 +1,2 @@\n one\n-two\n+2\\u202e\\x1b[2J\n", "-mine\n+agent\n", "you changed it too", "Binary file, 0 bytes here and 2",
		"CHECK: it is a script or program", "CHECK: agents on this computer follow it", "the sandbox never saw it",
	} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("%q is missing in:\n%s", want, res.stdout)
		}
	}
	for _, unwanted := range []string{"\x1b", "\u202e", "kept-on-the-host"} {
		if strings.Contains(res.stdout, unwanted) {
			t.Errorf("the output contains %q", unwanted)
		}
	}

	res = executeIn(t, stateDir, &fakeRuntime{}, "diff", "deadbeef", "--list", "--", "main.go")
	if res.err != nil || strings.Contains(res.stdout, "@@") || strings.Contains(res.stdout, "build.sh") || !strings.Contains(res.stdout, "main.go") {
		t.Errorf("diff --list = %v:\n%s", res.err, res.stdout)
	}
}

func TestApplyAsksFirst(t *testing.T) {
	t.Parallel()

	stateDir, dir := finishSession(t, map[string]string{"main.go": "old", "other.go": "old"}, map[string]string{"main.go": "new", "other.go": "new"})
	mainFile, otherFile := filepath.Join(dir, "main.go"), filepath.Join(dir, "other.go")
	for _, answer := range []string{"", "\n", "n\n", "yess\n"} {
		res := executeWithInput(t, answer, stateDir, &fakeRuntime{}, "apply", "deadbeef")
		if res.err != nil || !strings.Contains(res.stderr, "Nothing was changed") {
			t.Errorf("apply with answer %q = %v:\n%s", answer, res.err, res.stderr)
		}
		assertFile(t, mainFile, "old")
	}

	res := executeWithInput(t, "y\n", stateDir, &fakeRuntime{}, "apply", "deadbeef", "--", "main.go")
	if res.err != nil || !strings.Contains(res.stdout, "previous versions") {
		t.Errorf("apply = %v:\n%s", res.err, res.stdout)
	}
	assertFile(t, mainFile, "new")
	assertFile(t, otherFile, "old")

	if res := executeIn(t, stateDir, &fakeRuntime{}, "apply", "--yes", "deadbeef"); res.err != nil {
		t.Errorf("apply --yes: %v", res.err)
	}
	assertFile(t, otherFile, "new")
	if res := executeIn(t, stateDir, &fakeRuntime{}, "apply", "deadbeef"); res.err != nil || !strings.Contains(res.stderr, "Nothing to apply") {
		t.Errorf("a second apply = %v:\n%s", res.err, res.stderr)
	}
}

func TestDiffFindsTheNewestSessionOfTheFolder(t *testing.T) {
	stateDir, dir := finishSession(t, map[string]string{"main.go": "old"}, map[string]string{"main.go": "new"})
	t.Chdir(dir)
	if res := executeIn(t, stateDir, &fakeRuntime{}, "diff"); res.err != nil || !strings.Contains(res.stdout, "Session deadbeef") {
		t.Errorf("diff = %v:\n%s", res.err, res.stdout)
	}
	t.Chdir(t.TempDir())
	if res := executeIn(t, stateDir, &fakeRuntime{}, "diff"); res.err == nil {
		t.Error("diff in another folder = nil, want an error")
	}
}

func TestDiffRejectsWrongArguments(t *testing.T) {
	t.Parallel()

	stateDir, _ := finishSession(t, map[string]string{"main.go": "old"}, map[string]string{"main.go": "new"})
	for _, args := range [][]string{{"deadbeef", "main.go"}, {""}, {".."}, {"cafebabe"}, {"deadbeef", "--", "missing.go"}} {
		if res := executeIn(t, stateDir, &fakeRuntime{}, append([]string{"diff"}, args...)...); res.err == nil {
			t.Errorf("diff %q = nil, want an error", args)
		}
	}
}
