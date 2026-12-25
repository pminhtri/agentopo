package workspace_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"agentopo/internal/workspace"
)

const sessionID = "deadbeef"

// finished plays a session: the sandbox got files and returned items. It holds the host's folder and state.
type finished struct {
	dir, stateDir string
	saved         *workspace.StoredResult
}

func finish(t *testing.T, files map[string]string, items ...item) finished {
	t.Helper()
	dir := t.TempDir()
	f := finished{dir: dir, stateDir: filepath.Join(dir, "state")}
	writeFiles(t, dir, files)
	source := openSource(t, dir, f.stateDir, "**/.env")
	_, _, base := snapshot(t, source)
	target, err := workspace.ResultDir(f.stateDir, sessionID)
	if err != nil {
		t.Fatalf("ResultDir() error: %v", err)
	}
	if _, err := workspace.Collect(t.Context(), bytes.NewReader(archive(t, items...)), base, source.Dir(), target, workspace.DefaultLimits()); err != nil {
		t.Fatalf("Collect() error: %v", err)
	}
	if f.saved, err = workspace.OpenResult(f.stateDir, sessionID); err != nil {
		t.Fatalf("OpenResult() error: %v", err)
	}
	return f
}

func (f finished) review(t *testing.T) []workspace.Item {
	t.Helper()
	items, err := f.saved.Review(f.saved.Changes)
	if err != nil {
		t.Fatalf("Review() error: %v", err)
	}
	return items
}

func (f finished) apply(t *testing.T) string {
	t.Helper()
	replaced, err := f.saved.Apply(t.Context(), f.review(t), time.Now())
	if err != nil {
		t.Fatalf("Apply() error: %v", err)
	}
	return replaced
}

func statuses(items []workspace.Item) map[string]workspace.Status {
	out := map[string]workspace.Status{}
	for _, item := range items {
		out[item.Path] = item.Status
	}
	return out
}

// content returns every file below dir except agentopo's own state.
func content(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if rel == "state" {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			out[filepath.ToSlash(rel)] = "(link)"
			return nil
		}
		data, err := os.ReadFile(path)
		out[filepath.ToSlash(rel)] = string(data)
		return err
	})
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	return out
}

func assertContent(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	if got := content(t, dir); !maps.Equal(got, want) {
		t.Errorf("%s holds %q, want %q", dir, got, want)
	}
}

func TestApplyMakesTheChanges(t *testing.T) {
	t.Parallel()

	f := finish(t, map[string]string{"main.go": "old", "same.txt": "same", "docs/guide/old.md": "guide"},
		item{name: "main.go", data: "new"},
		item{name: "same.txt", data: "same"},
		item{name: "internal/api/api.go", data: "package api"},
	)
	replaced := f.apply(t)
	assertContent(t, f.dir, map[string]string{"main.go": "new", "same.txt": "same", "internal/api/api.go": "package api"})
	assertContent(t, replaced, map[string]string{"main.go": "old", "docs/guide/old.md": "guide"})
	if _, err := os.Stat(filepath.Join(f.dir, "docs")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the empty folder is still there: %v", err)
	}
	for path, status := range statuses(f.review(t)) {
		if status != workspace.Applied {
			t.Errorf("after Apply, %s is %s", path, status)
		}
	}
	if again := f.apply(t); again != "" {
		t.Errorf("a second Apply replaced files: %s", again)
	}
}

func TestApplyKeepsWorkOnTheHost(t *testing.T) {
	t.Parallel()

	f := finish(t, map[string]string{"edited.txt": "old", "removed.txt": "old", "kept.txt": "old", "free.txt": "old", ".env": "TOKEN"},
		item{name: "edited.txt", data: "agent"},
		item{name: "removed.txt", data: "agent"},
		item{name: "free.txt", data: "agent"},
		item{name: "fresh.txt", data: "agent"},
		item{name: "folder", data: "agent"},
		item{name: "file/below.txt", data: "agent"},
		item{name: ".env", data: "agent"},
	)
	if err := os.Remove(filepath.Join(f.dir, "removed.txt")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	writeFiles(t, f.dir, map[string]string{"edited.txt": "mine", "kept.txt": "mine", "fresh.txt": "mine", "folder/a.txt": "mine", "file": "mine"})

	want := map[string]workspace.Status{
		"edited.txt": workspace.Conflict, "removed.txt": workspace.Conflict, "kept.txt": workspace.Conflict, "fresh.txt": workspace.Conflict,
		"folder": workspace.Conflict, "file/below.txt": workspace.Conflict, ".env": workspace.Conflict, "free.txt": workspace.Pending,
	}
	if got := statuses(f.review(t)); !maps.Equal(got, want) {
		t.Errorf("Review() = %v, want %v", got, want)
	}
	f.apply(t)
	assertContent(t, f.dir, map[string]string{
		"edited.txt": "mine", "kept.txt": "mine", "fresh.txt": "mine", "folder/a.txt": "mine", "file": "mine", ".env": "TOKEN", "free.txt": "agent",
	})
}

func TestApplyNeverTouchesDangerousPlaces(t *testing.T) {
	t.Parallel()

	f := finish(t, map[string]string{"notes.txt": "old"},
		item{name: "notes.txt", data: "old"},
		item{name: ".git/hooks/pre-commit", data: "x"},
		item{name: "vendor/.GIT/config", data: "x"},
		item{name: ".g\u200cit/config", data: "x"},
		item{name: "state/agents/claude.yaml", data: "x"},
		item{name: "linked/escaped.txt", data: "x"},
		item{name: "shortcut", typ: tar.TypeSymlink, link: "/etc/passwd"},
		item{name: "bad\xff.txt", data: "first"},
		item{name: "bad\xfe.txt", data: "second"},
	)
	outside := t.TempDir()
	linkDir(t, outside, filepath.Join(f.dir, "linked"))
	before := content(t, f.dir)

	for _, item := range f.review(t) {
		if item.Status != workspace.Blocked || item.Reason == "" {
			t.Errorf("%q is %s (%s), want it blocked", item.Path, item.Status, item.Reason)
		}
		// Whatever a caller passes, Apply decides for itself.
		item.Status = workspace.Pending
		if _, err := f.saved.Apply(t.Context(), []workspace.Item{item}, time.Now()); err == nil {
			t.Errorf("Apply(%q) = nil, want an error", item.Path)
		}
	}
	assertContent(t, f.dir, before)
	assertContent(t, outside, map[string]string{})
	if _, err := os.Stat(filepath.Join(f.stateDir, "agents")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("agentopo's own folder was changed: %v", err)
	}
}

func TestApplyRefusesShortWindowsNames(t *testing.T) {
	t.Parallel()

	f := finish(t, map[string]string{"notes.txt": "old"}, item{name: "notes.txt", data: "old"}, item{name: "GIT~1/config", data: "x"})
	writeFiles(t, f.dir, map[string]string{".git/config": "mine"})
	if _, err := os.Stat(filepath.Join(f.dir, "GIT~1")); err != nil {
		t.Skip("this file system has no short names")
	}
	if got := f.review(t)[0]; got.Status != workspace.Blocked {
		t.Errorf("GIT~1/config is %s, want blocked", got.Status)
	}
}

func TestApplyHandlesNamesThatMakeRoom(t *testing.T) {
	t.Parallel()

	f := finish(t, map[string]string{"README.md": "text", "Source/a.go": "a", "tool": "one file"},
		item{name: "readme.md", data: "text"},
		item{name: "source/a.go", data: "changed"},
		item{name: "tool/main.go", data: "many files"},
	)
	f.apply(t)
	assertContent(t, f.dir, map[string]string{"readme.md": "text", "source/a.go": "changed", "tool/main.go": "many files"})
	for path, status := range statuses(f.review(t)) {
		if status != workspace.Applied {
			t.Errorf("after Apply, %s is %s", path, status)
		}
	}
}

func TestApplyKeepsAFileThatOnlyChangedItsCase(t *testing.T) {
	t.Parallel()

	f := finish(t, map[string]string{"README.md": "text"}, item{name: "readme.md", data: "text"})
	if _, err := os.Stat(filepath.Join(f.dir, "readme.md")); err != nil {
		t.Skip("this file system tells upper and lower case apart")
	}
	// Whoever selects only the old name must not lose the file.
	alone, err := f.saved.Select(f.dir, []string{"README.md"})
	if err != nil {
		t.Fatalf("Select() error: %v", err)
	}
	for _, applied := range []bool{false, true} {
		items, err := f.saved.Review(alone)
		if err != nil || len(items) != 1 || items[0].Status == workspace.Pending {
			t.Errorf("applied %t: Review(README.md) = %+v, %v; want no deletion", applied, items, err)
		}
		f.apply(t)
	}
	assertContent(t, f.dir, map[string]string{"readme.md": "text"})
}

func TestApplyIsAllOrNothing(t *testing.T) {
	t.Parallel()

	files := map[string]string{"a.txt": "old a", "gone/b.txt": "old b", "z.txt": "old z"}
	changed := []item{{name: "a.txt", data: "new a"}, {name: "new/c.txt", data: "new c"}, {name: "z.txt", data: "new z"}}

	t.Run("damaged result", func(t *testing.T) {
		t.Parallel()
		f := finish(t, files, changed...)
		items := f.review(t)
		writeFiles(t, f.saved.Dir, map[string]string{"files/z.txt": "replaced later"})
		if _, err := f.saved.Apply(t.Context(), items, time.Now()); err == nil {
			t.Error("Apply() = nil, want an error")
		}
		assertContent(t, f.dir, files)
	})
	t.Run("file in use", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS != "windows" {
			t.Skip("only Windows protects open files")
		}
		f := finish(t, files, changed...)
		items := f.review(t)
		held, err := os.Open(filepath.Join(f.dir, "z.txt"))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		_, err = f.saved.Apply(t.Context(), items, time.Now())
		_ = held.Close()
		if err == nil || strings.Contains(err.Error(), "could not all be undone") {
			t.Errorf("Apply() = %v, want an error and nothing left to undo", err)
		}
		assertContent(t, f.dir, files)
	})
	t.Run("changed after the review", func(t *testing.T) {
		t.Parallel()
		f := finish(t, files, changed...)
		items := f.review(t)
		writeFiles(t, f.dir, map[string]string{"z.txt": "mine"})
		if _, err := f.saved.Apply(t.Context(), items, time.Now()); !errors.Is(err, workspace.ErrOutdated) {
			t.Errorf("Apply() = %v, want ErrOutdated", err)
		}
		assertContent(t, f.dir, map[string]string{"a.txt": "old a", "gone/b.txt": "old b", "z.txt": "mine"})
	})
	t.Run("canceled", func(t *testing.T) {
		t.Parallel()
		f := finish(t, files, changed...)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := f.saved.Apply(ctx, f.review(t), time.Now()); !errors.Is(err, context.Canceled) {
			t.Errorf("Apply() = %v, want context.Canceled", err)
		}
		assertContent(t, f.dir, files)
	})
}

func TestApplyKeepsFileModes(t *testing.T) {
	t.Parallel()

	f := finish(t, map[string]string{"private.txt": "old", "run.sh": "#!/bin/sh", "locked.txt": "old", "obsolete.txt": "old"},
		item{name: "private.txt", data: "new"},
		item{name: "run.sh", data: "#!/bin/sh", mode: 0o755},
		item{name: "locked.txt", data: "new"},
		item{name: "made.sh", data: "#!/bin/sh", mode: 0o755},
	)
	for _, name := range []string{"locked.txt", "obsolete.txt"} {
		if err := os.Chmod(filepath.Join(f.dir, name), 0o400); err != nil {
			t.Fatalf("chmod: %v", err)
		}
	}
	f.apply(t)
	assertContent(t, f.dir, map[string]string{"private.txt": "new", "run.sh": "#!/bin/sh", "locked.txt": "new", "made.sh": "#!/bin/sh"})
	if runtime.GOOS == "windows" {
		return
	}
	for name, want := range map[string]fs.FileMode{"private.txt": 0o600, "run.sh": 0o700, "locked.txt": 0o400} {
		if info, err := os.Stat(filepath.Join(f.dir, name)); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s = %v, %v; want mode %o", name, info, err, want)
		}
	}
	if info, err := os.Stat(filepath.Join(f.dir, "made.sh")); err != nil || info.Mode()&0o100 == 0 {
		t.Errorf("made.sh = %v, %v; want a program", info, err)
	}
}

func TestReviewPointsOutRisks(t *testing.T) {
	t.Parallel()

	risky := []string{".github/workflows/ci.yml", "web/package.json", ".vscode/tasks.json", "a/Makefile", "tool.ps1", ".npmrc", "HEAD", "EXAMPLE.md", "agentopo.yaml"}
	items := []item{{name: "notes.txt", data: "x"}, {name: "main.go", data: "x"}, {name: "program", data: "x", mode: 0o755}}
	for _, name := range risky {
		items = append(items, item{name: name, data: "x"})
	}
	f := finish(t, map[string]string{"start.txt": "x"}, items...)
	f.saved.Instructions = []string{"**/EXAMPLE.md"}
	var got []string
	for _, item := range f.review(t) {
		if item.Risk != "" {
			got = append(got, item.Path)
		}
	}
	want := append(slices.Clone(risky), "program")
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("risky files = %q, want %q", got, want)
	}
}

func TestSelect(t *testing.T) {
	t.Parallel()

	f := finish(t, map[string]string{"cmd/start.txt": "x"},
		item{name: "cmd/start.txt", data: "x"}, item{name: "cmd/app/main.go", data: "x"}, item{name: "cmd/app.go", data: "x"}, item{name: "go.sum", data: "x"})
	tests := []struct {
		folder string
		paths  []string
		want   []string
	}{
		{f.dir, nil, []string{"cmd/app.go", "cmd/app/main.go", "go.sum"}},
		{f.dir, []string{"cmd/app"}, []string{"cmd/app/main.go"}},
		{filepath.Join(f.dir, "cmd"), []string{"app.go", "../go.sum"}, []string{"cmd/app.go", "go.sum"}},
		{filepath.Join(f.dir, "cmd"), []string{"."}, []string{"cmd/app.go", "cmd/app/main.go"}},
		{t.TempDir(), []string{"go.sum"}, []string{"go.sum"}},
		{t.TempDir(), []string{filepath.Join(f.dir, "go.sum")}, []string{"go.sum"}},
		{f.dir, []string{"cmd/start.txt"}, nil},
		{f.dir, []string{"../go.sum"}, nil},
	}
	for _, tc := range tests {
		changes, err := f.saved.Select(tc.folder, tc.paths)
		var got []string
		for _, c := range changes {
			got = append(got, c.Path)
		}
		if !slices.Equal(got, tc.want) || (err != nil) != (tc.want == nil) {
			t.Errorf("Select(%q) = %q, %v; want %q", tc.paths, got, err, tc.want)
		}
	}
}

func TestLatestResult(t *testing.T) {
	t.Parallel()

	stateDir, project, other := t.TempDir(), t.TempDir(), t.TempDir()
	add := func(id, dir string, age time.Duration) {
		writeFiles(t, dir, map[string]string{"sub/a.txt": "a"})
		source := openSource(t, dir, stateDir)
		_, _, base := snapshot(t, source)
		target := filepath.Join(stateDir, "results", id)
		if _, err := workspace.Collect(t.Context(), bytes.NewReader(archive(t)), base, source.Dir(), target, workspace.DefaultLimits()); err != nil {
			t.Fatalf("Collect() error: %v", err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(filepath.Join(target, workspace.ChangesFile), at, at); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
	}
	add("aaaaaaaa", project, 3*time.Hour)
	add("bbbbbbbb", project, 2*time.Hour)
	add("cccccccc", other, time.Hour)

	for _, folder := range []string{project, filepath.Join(project, "sub")} {
		if saved, err := workspace.LatestResult(stateDir, folder); err != nil || saved.SessionID != "bbbbbbbb" {
			t.Errorf("LatestResult(%s) = %+v, %v", folder, saved, err)
		}
	}
	for _, dir := range []string{stateDir, t.TempDir()} {
		if _, err := workspace.LatestResult(dir, t.TempDir()); !errors.Is(err, workspace.ErrNoResult) {
			t.Errorf("LatestResult() = %v, want ErrNoResult", err)
		}
	}
}

func TestOpenResultRejectsDamagedReports(t *testing.T) {
	t.Parallel()

	f := finish(t, map[string]string{"a.txt": "a"}, item{name: "a.txt", data: "b"})
	report := filepath.Join(f.saved.Dir, workspace.ChangesFile)
	data, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	for old, replacement := range map[string]string{`"a.txt"`: `"../a.txt"`, `"version": 2`: `"version": 1`, `"workspace": "`: `"workspace": "x`, "{": "["} {
		writeFiles(t, f.saved.Dir, map[string]string{workspace.ChangesFile: strings.Replace(string(data), old, replacement, 1)})
		if _, err := workspace.OpenResult(f.stateDir, sessionID); err == nil {
			t.Errorf("OpenResult() accepts %s", replacement)
		}
	}
	for _, id := range []string{"..", "", "cafebabe"} {
		if _, err := workspace.OpenResult(f.stateDir, id); err == nil {
			t.Errorf("OpenResult(%q) = nil, want an error", id)
		}
	}
}
