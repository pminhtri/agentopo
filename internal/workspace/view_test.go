package workspace_test

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"agentopo/internal/workspace"
)

type viewer struct {
	*workspace.View
	stateDir string
}

func openView(t *testing.T, stateDir string, limits workspace.Limits) viewer {
	t.Helper()
	view, err := workspace.OpenView(stateDir, "deadbeef", "project", limits)
	if err != nil {
		t.Fatalf("OpenView() error: %v", err)
	}
	t.Cleanup(func() { _ = view.Close() })
	return viewer{view, stateDir}
}

func (v viewer) update(t *testing.T, items ...item) workspace.ViewUpdate {
	t.Helper()
	update, err := v.Update(t.Context(), bytes.NewReader(archive(t, items...)))
	if err != nil {
		t.Fatalf("Update() error: %v", err)
	}
	return update
}

func TestViewFollowsTheSandbox(t *testing.T) {
	t.Parallel()

	v := openView(t, t.TempDir(), workspace.DefaultLimits())
	first := v.update(t, item{name: "./", typ: tar.TypeDir}, item{name: "./main.go", data: "one"}, item{name: "./src/a.go", data: "a"}, item{name: "./src/b.go", data: "b"})
	if first.Files != 3 || len(first.Changed) != 3 {
		t.Errorf("first update = %+v", first)
	}
	assertContent(t, v.Dir(), map[string]string{"main.go": "one", "src/a.go": "a", "src/b.go": "b"})
	if info, err := os.Stat(filepath.Join(v.Dir(), "main.go")); err != nil || info.Mode().Perm()&0o222 != 0 {
		t.Errorf("mode = %v, %v; want a read-only file", info.Mode(), err)
	}

	second := v.update(t, item{name: "main.go", data: "two"}, item{name: "src/a.go", data: "a"}, item{name: "again.go", typ: tar.TypeLink, link: "main.go"})
	if !slices.Equal(second.Changed, []string{"main.go", "again.go"}) || !slices.Equal(second.Removed, []string{"src/b.go"}) {
		t.Errorf("second update = %+v", second)
	}
	assertContent(t, v.Dir(), map[string]string{"main.go": "two", "again.go": "two", "src/a.go": "a"})

	// A file becomes a folder and a folder a file. Making room may take one update.
	for range 2 {
		v.update(t, item{name: "main.go/inner.go", data: "x"}, item{name: "src", data: "y"})
	}
	assertContent(t, v.Dir(), map[string]string{"main.go/inner.go": "x", "src": "y"})
}

func TestViewContinuesAnEarlierOne(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	v := openView(t, stateDir, workspace.DefaultLimits())
	v.update(t, item{name: "kept.go", data: "old"}, item{name: "sub/gone.go", data: "x"})
	if err := v.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}
	again := openView(t, stateDir, workspace.DefaultLimits())
	if update := again.update(t, item{name: "kept.go", data: "new"}); !slices.Equal(update.Removed, []string{"sub/gone.go"}) {
		t.Errorf("update = %+v", update)
	}
	assertContent(t, again.Dir(), map[string]string{"kept.go": "new"})

	if err := errors.Join(again.Close(), workspace.RemoveView(stateDir, "deadbeef")); err != nil {
		t.Fatalf("RemoveView() error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "views", "deadbeef")); err == nil {
		t.Error("the view is still there")
	}
}

func TestViewStoresLargeFilesOnlyWhenTheyChange(t *testing.T) {
	t.Parallel()

	v := openView(t, t.TempDir(), workspace.DefaultLimits())
	old, next := strings.Repeat("a", 2<<20), strings.Repeat("b", 2<<20)
	v.update(t, item{name: "big.bin", data: old})
	for i, want := range []string{old, old, next, next} {
		data := next
		if i == 0 {
			data = old
		}
		update := v.update(t, item{name: "big.bin", data: data})
		if got := len(update.Changed) == 1; got != (i == 2) {
			t.Errorf("update %d: stored = %t", i, got)
		}
		if got, err := os.ReadFile(filepath.Join(v.Dir(), "big.bin")); err != nil || string(got) != want {
			t.Errorf("update %d: wrong content, %v", i, err)
		}
	}
}

func TestViewLeavesOutWhatOpeningCouldStart(t *testing.T) {
	t.Parallel()

	v := openView(t, t.TempDir(), workspace.DefaultLimits())
	unsafe := []string{".vscode/tasks.json", "web/.IDEA/run.xml", ".envrc", "HEAD", "docs/desktop.ini", "readme.url", "team.code-workspace"}
	items := []item{
		{name: "main.go", data: "x"},
		{name: ".github/workflows/ci.yml", data: "x"},
		{name: ".git/config", data: "x"},
		{name: "sub/.GIT/hooks/pre-commit", data: "x"},
		{name: "link", typ: tar.TypeSymlink, link: "/etc/passwd"},
		{name: "pipe", typ: tar.TypeFifo},
	}
	for _, name := range unsafe {
		items = append(items, item{name: name, data: "x"})
	}
	want := append(slices.Clone(unsafe), "link", "pipe")
	if runtime.GOOS == "windows" {
		for _, name := range []string{"trailing.", "stream.txt:hidden", "NUL"} {
			items, want = append(items, item{name: name, data: "x"}), append(want, name)
		}
	}
	update := v.update(t, items...)
	slices.Sort(update.Omitted)
	slices.Sort(want)
	if !slices.Equal(update.Omitted, want) {
		t.Errorf("Omitted = %q, want %q", update.Omitted, want)
	}
	assertContent(t, v.Dir(), map[string]string{"main.go": "x", ".github/workflows/ci.yml": "x"})
}

func TestViewRejectsHostileArchives(t *testing.T) {
	t.Parallel()

	limits := workspace.Limits{Entries: 5, Bytes: 1000}
	for name, items := range map[string][]item{
		"outside":           {{name: "../../escape.txt", data: "x"}},
		"absolute":          {{name: "/escape.txt", data: "x"}},
		"too many files":    {{name: "a"}, {name: "b"}, {name: "c"}, {name: "d"}, {name: "e"}, {name: "f"}},
		"too large":         {{name: "a", data: strings.Repeat("x", 2000)}},
		"many hard links":   {{name: "a", data: strings.Repeat("x", 600)}, {name: "b", typ: tar.TypeLink, link: "a"}},
		"hard link outside": {{name: "a", typ: tar.TypeLink, link: "../secret"}},
	} {
		v := openView(t, t.TempDir(), limits)
		v.update(t, item{name: "kept.txt", data: "old"})
		if _, err := v.Update(t.Context(), bytes.NewReader(archive(t, items...))); err == nil {
			t.Errorf("%s: Update() = nil, want an error", name)
		}
		if got, err := os.ReadFile(filepath.Join(v.Dir(), "kept.txt")); err != nil || string(got) != "old" {
			t.Errorf("%s: an incomplete update deleted a file: %q, %v", name, got, err)
		}
		if _, err := os.Stat(filepath.Join(v.stateDir, "escape.txt")); err == nil {
			t.Errorf("%s: a file was written outside the view", name)
		}
	}

	whole := archive(t, item{name: "a", data: "x"})
	v := openView(t, t.TempDir(), limits)
	v.update(t, item{name: "a", data: "x"}, item{name: "b", data: "y"})
	// This is what the engine leaves behind when it fails after the first file.
	cut := io.MultiReader(bytes.NewReader(whole[:1024]), iotest.ErrReader(errors.New("engine stopped")))
	if _, err := v.Update(t.Context(), cut); err == nil {
		t.Error("a cut archive was accepted")
	}
	assertContent(t, v.Dir(), map[string]string{"a": "x", "b": "y"})
}

func TestViewStaysBelowTheStateDirectory(t *testing.T) {
	t.Parallel()

	for _, tc := range [][2]string{{"..", "project"}, {".", "project"}, {"a/b", "project"}, {"deadbeef", ".."}, {"deadbeef", "a/b"}, {"deadbeef", ".incoming"}} {
		if view, err := workspace.OpenView(t.TempDir(), tc[0], tc[1], workspace.DefaultLimits()); err == nil {
			_ = view.Close()
			t.Errorf("OpenView(%q) = nil, want an error", tc)
		}
	}
	if err := workspace.RemoveView(t.TempDir(), ".."); err == nil {
		t.Error("RemoveView(..) = nil, want an error")
	}
}
