package workspace_test

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	agentruntime "agentopo/internal/runtime"
	"agentopo/internal/workspace"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, data := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
}

func openSource(t *testing.T, dir, stateDir string, rules ...string) *workspace.Source {
	t.Helper()
	source, err := workspace.Open(dir, stateDir, rules)
	if err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	return source
}

func snapshot(t *testing.T, source *workspace.Source) (map[string]*tar.Header, map[string]string, *workspace.Baseline) {
	t.Helper()
	var buf bytes.Buffer
	base, err := source.Snapshot(t.Context(), &buf, agentruntime.Owner{UID: 1234, GID: 2345})
	if err != nil {
		t.Fatalf("Snapshot() error: %v", err)
	}
	headers, contents := map[string]*tar.Header{}, map[string]string{}
	tr := tar.NewReader(&buf)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return headers, contents, base
		}
		if err != nil {
			t.Fatalf("read snapshot: %v", err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read snapshot: %v", err)
		}
		headers[hdr.Name], contents[hdr.Name] = hdr, string(data)
	}
}

func linkDir(t *testing.T, target, link string) {
	t.Helper()
	// Junctions need no privilege on Windows, unlike symlinks.
	if runtime.GOOS == "windows" {
		if out, err := exec.CommandContext(t.Context(), "cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
			t.Fatalf("mklink: %v: %s", err, out)
		}
		return
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
}

func TestSnapshotCopiesWorkspace(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	writeFiles(t, dir, map[string]string{
		"main.go": "package main", "sub/run.sh": "#!/bin/sh\n", "state/audit/log": "private",
		".env": "SECRET", "app/.env.local": "SECRET", "vault/a/b": "SECRET", "certs/x.pem": "SECRET",
	})
	if err := os.Chmod(filepath.Join(dir, "sub", "run.sh"), 0o700); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	// The root may itself be a link, and the state directory must be recognized behind it.
	link := filepath.Join(t.TempDir(), "link")
	linkDir(t, dir, link)

	headers, contents, base := snapshot(t, openSource(t, link, stateDir, "**/.env", "**/.env.*", "vault/**", "**/*.pem"))
	if contents["main.go"] != "package main" || headers["main.go"].Uid != 1234 || headers["main.go"].Gid != 2345 {
		t.Errorf("main.go = %+v with %q", headers["main.go"], contents["main.go"])
	}
	if headers["main.go"].Mode != 0o644 || headers["sub/run.sh"].Mode != 0o755 {
		t.Errorf("modes = %o, %o; want only the script to be executable", headers["main.go"].Mode, headers["sub/run.sh"].Mode)
	}
	for name, data := range contents {
		if strings.Contains(data, "SECRET") || strings.HasPrefix(name, "state") {
			t.Errorf("%s must not be copied", name)
		}
	}
	slices.Sort(base.Withheld)
	if want := []string{".env", "app/.env.local", "certs/x.pem", "vault"}; !slices.Equal(base.Withheld, want) {
		t.Errorf("Withheld = %q, want %q", base.Withheld, want)
	}
}

func TestSnapshotNeverFollowsLinks(t *testing.T) {
	t.Parallel()

	dir, outside := t.TempDir(), t.TempDir()
	writeFiles(t, outside, map[string]string{"secret.txt": "SECRET"})
	writeFiles(t, dir, map[string]string{".env": "SECRET", "a.txt": "a"})
	for name, target := range map[string]string{"abs": filepath.Join(outside, "secret.txt"), "harmless.txt": ".env", "dir": outside} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}

	headers, contents, _ := snapshot(t, openSource(t, dir, t.TempDir(), "**/.env"))
	for name, data := range contents {
		if strings.Contains(data, "SECRET") {
			t.Errorf("%s exposed a withheld or outside file", name)
		}
	}
	if hdr := headers["harmless.txt"]; hdr == nil || hdr.Typeflag != tar.TypeSymlink || hdr.Linkname != ".env" {
		t.Errorf("harmless.txt = %+v, want a plain link", hdr)
	}
}

type item struct {
	name, data, link string
	typ              byte
	mode             int64
}

func archive(t *testing.T, items ...item) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, it := range items {
		if it.typ == 0 {
			it.typ = tar.TypeReg
		}
		if it.mode == 0 {
			it.mode = 0o644
		}
		if err := tw.WriteHeader(&tar.Header{Name: it.name, Typeflag: it.typ, Linkname: it.link, Mode: it.mode, Size: int64(len(it.data))}); err != nil {
			t.Fatalf("write header %q: %v", it.name, err)
		}
		if _, err := tw.Write([]byte(it.data)); err != nil {
			t.Fatalf("write body: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close archive: %v", err)
	}
	return buf.Bytes()
}

type collected struct {
	workspace.Result
	parent string
	err    error
}

func collect(t *testing.T, files map[string]string, limits workspace.Limits, data []byte) collected {
	t.Helper()
	dir, parent := t.TempDir(), t.TempDir()
	writeFiles(t, dir, files)
	source := openSource(t, dir, t.TempDir(), "**/.env")
	_, _, base := snapshot(t, source)
	res, err := workspace.Collect(t.Context(), bytes.NewReader(data), base, source.Dir(), filepath.Join(parent, "results", "deadbeef"), limits)

	for name, want := range files {
		if got, _ := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name))); string(got) != want {
			t.Errorf("the real %s was changed to %q", name, got)
		}
	}
	return collected{res, parent, err}
}

func TestCollectStoresOnlyChanges(t *testing.T) {
	t.Parallel()

	big := strings.Repeat("x", 2<<20)
	files := map[string]string{"same.txt": "same", "edit.txt": "old", "size.txt": "abc", "gone.txt": "bye", "big.bin": big, ".env": "SECRET"}
	res := collect(t, files, workspace.DefaultLimits(), archive(t,
		item{name: "./", typ: tar.TypeDir},
		item{name: "./same.txt", data: "same"},
		item{name: "./edit.txt", data: "new content"},
		item{name: "./size.txt", data: "abd"},
		item{name: "./big.bin", data: big},
		item{name: "./new/deep.sh", data: "#!/bin/sh", mode: 0o755},
		item{name: "./same-hard", typ: tar.TypeLink, link: "./same.txt"},
		item{name: "./edit-hard", typ: tar.TypeLink, link: "./edit.txt"},
		item{name: "./link", typ: tar.TypeSymlink, link: "/etc/passwd"},
		item{name: "./pipe", typ: tar.TypeFifo},
		item{name: "./.env", data: "from the agent"},
	))
	if res.err != nil {
		t.Fatalf("Collect() error: %v", res.err)
	}

	var got []string
	for _, c := range res.Changes {
		line := string(c.Kind) + " " + c.Path
		if c.NotSaved != "" || c.LinkTarget != "" {
			line += " (" + c.NotSaved + c.LinkTarget + ")"
		}
		if c.Withheld {
			line += " withheld"
		}
		got = append(got, line)
	}
	want := []string{
		"created .env withheld", "created edit-hard", "modified edit.txt", "deleted gone.txt", "created link (/etc/passwd)",
		"created new/deep.sh", "created pipe (not a regular file)", `created same-hard (same content as "same.txt")`, "modified size.txt",
	}
	if !slices.Equal(got, want) {
		t.Errorf("changes:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	saved := map[string]string{}
	err := filepath.WalkDir(res.Dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(res.Dir, path)
		data, err := os.ReadFile(path)
		saved[filepath.ToSlash(rel)] = string(data)
		return err
	})
	if err != nil {
		t.Fatalf("walk result: %v", err)
	}
	report := saved["changes.json"]
	delete(saved, "changes.json")
	wantSaved := map[string]string{
		"files/.env": "from the agent", "files/edit.txt": "new content", "files/edit-hard": "new content",
		"files/size.txt": "abd", "files/new/deep.sh": "#!/bin/sh",
	}
	if len(saved) != len(wantSaved) {
		t.Errorf("saved files = %v", saved)
	}
	for name, data := range wantSaved {
		if saved[name] != data {
			t.Errorf("%s = %q, want %q", name, saved[name], data)
		}
	}
	var decoded struct {
		Changes  []workspace.Change `json:"changes"`
		Withheld []string           `json:"withheld"`
	}
	if err := json.Unmarshal([]byte(report), &decoded); err != nil || len(decoded.Changes) != len(want) || !slices.Equal(decoded.Withheld, []string{".env"}) {
		t.Errorf("changes.json = %s, %v", report, err)
	}
}

func TestCollectWithoutChangesLeavesNothing(t *testing.T) {
	t.Parallel()

	res := collect(t, map[string]string{"a": "a"}, workspace.DefaultLimits(), archive(t, item{name: "a", data: "a"}))
	if res.err != nil || res.Dir != "" || len(res.Changes) != 0 {
		t.Errorf("Collect() = %+v", res)
	}
	if left, _ := os.ReadDir(filepath.Join(res.parent, "results")); len(left) != 0 {
		t.Errorf("an empty result was left behind: %v", left)
	}
}

func TestCollectRejectsHostileArchives(t *testing.T) {
	t.Parallel()

	small := workspace.Limits{Entries: 3, Bytes: 10}
	tests := []struct {
		name    string
		limits  workspace.Limits
		items   []item
		hostile bool
	}{
		{name: "parent path", items: []item{{name: "../outside", data: "x"}}, hostile: true},
		{name: "hidden parent path", items: []item{{name: "a/../../outside", data: "x"}}, hostile: true},
		{name: "parent path that returns", items: []item{{name: "a/../b", data: "x"}}, hostile: true},
		{name: "absolute path", items: []item{{name: "/outside", data: "x"}}, hostile: true},
		{name: "duplicate", items: []item{{name: "a", data: "x"}, {name: "./a", data: "y"}}, hostile: true},
		{name: "hard link outside", items: []item{{name: "a", typ: tar.TypeLink, link: "../../secret"}}, hostile: true},
		{name: "hard link to nothing", items: []item{{name: "a", typ: tar.TypeLink, link: "missing"}}, hostile: true},
		{name: "too many entries", limits: small, items: []item{{name: "a"}, {name: "b"}, {name: "c"}, {name: "d"}}},
		{name: "names that are too long", limits: small, items: []item{{name: "a", typ: tar.TypeSymlink, link: "a long target"}}},
		{name: "too much data", limits: small, items: []item{{name: "a", data: "123456"}, {name: "b", data: "123456"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			limits := tc.limits
			if limits.Entries == 0 {
				limits = workspace.DefaultLimits()
			}
			res := collect(t, nil, limits, archive(t, tc.items...))
			if res.err == nil || errors.Is(res.err, workspace.ErrHostileArchive) != tc.hostile {
				t.Errorf("Collect() error = %v, want hostile = %t", res.err, tc.hostile)
			}
			assertEmpty(t, res.parent)
		})
	}

	t.Run("truncated", func(t *testing.T) {
		t.Parallel()
		data := archive(t, item{name: "a", data: strings.Repeat("x", 5000)})
		res := collect(t, nil, workspace.DefaultLimits(), data[:2000])
		if res.err == nil {
			t.Error("Collect() = nil, want error")
		}
		assertEmpty(t, res.parent)
	})
}

// A link that comes before a file with the same prefix is the classic way out of an extraction directory.
func TestCollectCannotBeRedirectedByLinks(t *testing.T) {
	t.Parallel()

	res := collect(t, nil, workspace.DefaultLimits(), archive(t,
		item{name: "dir", typ: tar.TypeSymlink, link: "../../.."},
		item{name: "dir/outside", data: "x"},
	))
	if res.err != nil {
		t.Fatalf("Collect() error: %v", res.err)
	}
	if got, err := os.ReadFile(filepath.Join(res.Dir, "files", "dir", "outside")); err != nil || string(got) != "x" {
		t.Errorf("the file did not stay inside the result: %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(res.parent, "outside")); err == nil {
		t.Error("the file escaped the result directory")
	}
}

func TestCollectKeepsNamesTheHostCannotStore(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "windows" {
		t.Skip("these names are ordinary here")
	}

	res := collect(t, nil, workspace.DefaultLimits(), archive(t,
		item{name: "a:stream", data: "x"}, item{name: "NUL", data: "x"}, item{name: "Case", data: "1"}, item{name: "case", data: "2"}, item{name: "case/inner", data: "3"}, item{name: "ok", data: "x"},
	))
	if res.err != nil {
		t.Fatalf("Collect() error: %v", res.err)
	}
	got := map[string]string{}
	for _, c := range res.Changes {
		place := c.SavedAs
		if place == "" {
			place = "files/" + c.Path
		}
		data, err := os.ReadFile(filepath.Join(res.Dir, filepath.FromSlash(place)))
		if err != nil || c.NotSaved != "" {
			t.Errorf("%s was lost: %v, %q", c.Path, err, c.NotSaved)
		}
		got[c.Path] = string(data)
	}
	if want := map[string]string{"a:stream": "x", "NUL": "x", "Case": "1", "case": "2", "case/inner": "3", "ok": "x"}; !maps.Equal(got, want) {
		t.Errorf("content = %v, want %v", got, want)
	}
}

func assertEmpty(t *testing.T, parent string) {
	t.Helper()
	_ = filepath.WalkDir(parent, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			t.Errorf("a rejected archive left %s behind", path)
		}
		return nil
	})
	if left, _ := os.ReadDir(filepath.Join(parent, "results")); len(left) != 0 {
		t.Errorf("a rejected archive left a result directory: %v", left)
	}
}

// A second name must never hide a file from the report.
func TestCollectReportsLinksToThingsItCannotSave(t *testing.T) {
	t.Parallel()

	res := collect(t, map[string]string{"main.go": "package main"}, workspace.DefaultLimits(), archive(t,
		item{name: "a-link", typ: tar.TypeSymlink, link: "/etc/passwd"},
		item{name: "b-hidden", typ: tar.TypeLink, link: "a-link"},
		item{name: "main.go", typ: tar.TypeLink, link: "a-link"},
		item{name: "pipe", typ: tar.TypeFifo},
		item{name: "pipe-too", typ: tar.TypeLink, link: "pipe"},
	))
	if res.err != nil {
		t.Fatalf("Collect() error: %v", res.err)
	}
	got := map[string]string{}
	for _, c := range res.Changes {
		if c.SizeAfter != nil {
			t.Errorf("%s has a size, although its content is unknown", c.Path)
		}
		got[c.Path] = string(c.Kind)
	}
	if want := map[string]string{"a-link": "created", "b-hidden": "created", "main.go": "modified", "pipe": "created", "pipe-too": "created"}; !maps.Equal(got, want) {
		t.Errorf("changes = %v, want %v", got, want)
	}
}

func TestSnapshotCopiesFolderLinks(t *testing.T) {
	t.Parallel()

	dir, outside := t.TempDir(), t.TempDir()
	writeFiles(t, dir, map[string]string{"packages/lib/a.txt": "a", "app/b.txt": "b"})
	writeFiles(t, outside, map[string]string{"secret.txt": "SECRET"})
	linkDir(t, filepath.Join(dir, "packages", "lib"), filepath.Join(dir, "app", "lib"))
	linkDir(t, outside, filepath.Join(dir, "elsewhere"))

	headers, contents, base := snapshot(t, openSource(t, dir, t.TempDir()))
	if hdr := headers["app/lib"]; hdr == nil || hdr.Typeflag != tar.TypeSymlink || hdr.Linkname != "../packages/lib" {
		t.Errorf("app/lib = %+v, want a relative link", hdr)
	}
	if hdr := headers["elsewhere"]; hdr == nil || hdr.Typeflag != tar.TypeSymlink || contents["elsewhere/secret.txt"] != "" {
		t.Errorf("elsewhere = %+v, want a link that is not followed", hdr)
	}
	if len(base.Skipped) != 0 {
		t.Errorf("Skipped = %q", base.Skipped)
	}
}

func TestOpenRefusesStateDir(t *testing.T) {
	t.Parallel()

	stateDir := filepath.Join(t.TempDir(), "state")
	writeFiles(t, stateDir, map[string]string{"connections/x/id_ed25519": "SECRET"})
	link := filepath.Join(t.TempDir(), "link")
	linkDir(t, stateDir, link)
	for _, dir := range []string{stateDir, filepath.Join(stateDir, "connections"), link} {
		if _, err := workspace.Open(dir, stateDir, nil); err == nil {
			t.Errorf("Open(%q) = nil, want error", dir)
		}
	}
}

func TestConfine(t *testing.T) {
	t.Parallel()

	root, outside := t.TempDir(), t.TempDir()
	writeFiles(t, root, map[string]string{"app/a.txt": ""})
	writeFiles(t, outside, map[string]string{".ssh/id_ed25519": "SECRET"})
	linkDir(t, outside, filepath.Join(root, "link"))
	linkDir(t, filepath.Join(root, "app"), filepath.Join(root, "same"))

	for dir, want := range map[string]string{".": root, "app": filepath.Join(root, "app"), filepath.Join(root, "app"): filepath.Join(root, "app"), "same": filepath.Join(root, "same")} {
		if got, err := workspace.Confine(root, dir); err != nil || got != want {
			t.Errorf("Confine(%q) = %q, %v; want %q", dir, got, err, want)
		}
	}
	for _, dir := range []string{"..", "app/../..", outside, filepath.Dir(root), "link", "link/.ssh", filepath.Join(root, "link", ".ssh")} {
		if got, err := workspace.Confine(root, dir); err == nil {
			t.Errorf("Confine(%q) = %q, want it refused", dir, got)
		}
	}
}

func TestOpenAndResultDir(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "file")
	writeFiles(t, filepath.Dir(file), map[string]string{"file": ""})
	for _, dir := range []string{file, filepath.Join(filepath.Dir(file), "missing")} {
		if _, err := workspace.Open(dir, t.TempDir(), nil); err == nil {
			t.Errorf("Open(%q) = nil, want error", dir)
		}
	}
	if _, err := workspace.Open(t.TempDir(), t.TempDir(), []string{"/etc"}); err == nil {
		t.Error("Open() with an invalid rule = nil, want error")
	}
	for _, id := range []string{"", ".", "..", "../x", "a/b"} {
		if _, err := workspace.ResultDir(t.TempDir(), id); err == nil {
			t.Errorf("ResultDir(%q) = nil, want error", id)
		}
	}
	if _, err := workspace.ResultDir("", "deadbeef"); err == nil {
		t.Error("ResultDir() without a state directory = nil, want error")
	}
}
