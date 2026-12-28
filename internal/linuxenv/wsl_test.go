package linuxenv_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"agentopo/internal/linuxenv"
)

type downloads map[string][]byte

func (d downloads) RoundTrip(req *http.Request) (*http.Response, error) {
	data, ok := d[filepath.Base(req.URL.Path)]
	status := http.StatusOK
	if !ok {
		status = http.StatusNotFound
	}
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(bytes.NewReader(data)), Request: req}, nil
}

func ubuntuArchive(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, hdr := range []*tar.Header{
		{Typeflag: tar.TypeDir, Name: "etc/", Mode: 0o711},
		{Typeflag: tar.TypeSymlink, Name: "bin", Linkname: "usr/bin"},
		{Typeflag: tar.TypeReg, Name: "etc/apt/sources.list.d/ubuntu.sources", Mode: 0o644, Size: 3},
	} {
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write header: %v", err)
		}
		if _, err := tw.Write([]byte("old")[:hdr.Size]); err != nil {
			t.Fatalf("write body: %v", err)
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatalf("close archive: %v", err)
	}
	return buf.Bytes()
}

func gvisorArchive(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "gvisor.tar.bz2"))
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	return data
}

type entry struct {
	hdr  *tar.Header
	data string
}

// fakeWSL plays wsl.exe with a single possible distro.
type fakeWSL struct {
	exists    bool
	marker    string
	ready     string
	sandboxes string
	// saved lists the sessions whose files are in volumes.
	saved      string
	unreadable bool
	// readyFails breaks only the look at the ready file, as a passing fault of wsl.exe would.
	readyFails   bool
	importErr    error
	provisionErr error

	calls    []string
	disk     string
	imported map[string][]entry
}

func (f *fakeWSL) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	if name != "wsl.exe" {
		return nil, errors.New("unexpected program " + name)
	}
	if i := slices.Index(args, "--exec"); i >= 0 {
		return f.exec(strings.Join(args[i+1:], " "))
	}
	f.calls = append(f.calls, args[0])
	switch args[0] {
	case "--list":
		if f.exists {
			return []byte("Ubuntu\r\nAgentopo\r\n"), nil
		}
		return []byte("Ubuntu\r\n"), nil
	case "--import":
		if f.importErr != nil {
			return nil, f.importErr
		}
		f.exists, f.ready = true, ""
		return nil, f.readImport(args[3])
	case "--unregister":
		f.exists = false
	default:
	}
	return nil, nil
}

func (f *fakeWSL) exec(command string) ([]byte, error) {
	switch {
	case f.unreadable:
		return nil, errors.New("distro does not start")
	case command == "/bin/cat /etc/agentopo/environment":
		return []byte(f.marker), nil
	case f.readyFails && strings.Contains(command, "ready"):
		return nil, errors.New("the service is not available")
	case strings.HasPrefix(command, "/usr/bin/find /etc/agentopo "):
		if f.ready == "" {
			return nil, nil
		}
		return []byte("/etc/agentopo/ready\n"), nil
	case command == "/bin/cat /etc/agentopo/ready":
		return []byte(f.ready), nil
	case strings.Contains(command, "provision.sh "):
		f.calls = append(f.calls, "provision")
		_, f.disk, _ = strings.Cut(command, "provision.sh ")
		if f.provisionErr == nil {
			f.ready = f.marker
		}
		return nil, f.provisionErr
	case strings.HasSuffix(command, "selftest.sh"):
		f.calls = append(f.calls, "selftest")
		return nil, nil
	case strings.HasPrefix(command, "docker container ls"):
		return []byte(f.sandboxes), nil
	case strings.HasPrefix(command, "docker volume ls"):
		return []byte(f.saved), nil
	default:
		return nil, nil
	}
}

func (f *fakeWSL) readImport(path string) error {
	archive, err := os.Open(filepath.Clean(path))
	if err != nil {
		return err
	}
	defer func() { _ = archive.Close() }()
	f.imported = map[string][]entry{}
	tr := tar.NewReader(archive)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			f.marker = f.imported["etc/agentopo/environment"][0].data
			return nil
		}
		if err != nil {
			return err
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(hdr.Name, "/")
		f.imported[name] = append(f.imported[name], entry{hdr, string(data)})
	}
}

func (f *fakeWSL) called(name string) bool { return slices.Contains(f.calls, name) }

func newTestWSL(t *testing.T, stateDir string, runner linuxenv.Runner, files downloads) *linuxenv.WSL {
	t.Helper()
	ubuntu, gvisor := ubuntuArchive(t), gvisorArchive(t)
	if files == nil {
		files = downloads{"ubuntu.tar.gz": ubuntu, "gvisor.tar.bz2": gvisor}
	}
	env, err := linuxenv.NewWSL(stateDir, linuxenv.WithRunner(runner), linuxenv.WithTestSentinel("sentinel"),
		linuxenv.WithTestFreeSpace(60<<30), linuxenv.WithTestArtifacts(files, ubuntu, gvisor))
	if err != nil {
		t.Fatalf("NewWSL() error: %v", err)
	}
	return env
}

func yes([]string) (bool, error) { return true, nil }

func TestWSLSetupCreatesDistroOnce(t *testing.T) {
	t.Parallel()

	stateDir, wsl := t.TempDir(), &fakeWSL{}
	env := newTestWSL(t, stateDir, wsl, nil)
	if err := env.Setup(t.Context(), yes); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}

	for name, want := range map[string]string{
		"etc/wsl.conf":                                           "[automount]\nenabled=false",
		"etc/apt/sources.list.d/ubuntu.sources":                  "snapshot.ubuntu.com/ubuntu/2026",
		"etc/docker/daemon.json":                                 "--overlay2=root:self,size=20g",
		"usr/local/lib/agentopo/sentinel":                        "sentinel",
		"usr/local/lib/agentopo/gvisor/runsc":                    "",
		"usr/local/lib/agentopo/gvisor/gvisor-bin/gvisor_sentry": "",
	} {
		got := wsl.imported[name]
		if len(got) != 1 || !strings.Contains(got[0].data, want) {
			t.Errorf("%s = %+v, want one entry containing %q", name, got, want)
		}
	}
	if wsl.disk != strconv.Itoa(30<<30) {
		t.Errorf("the engine may use %s bytes, want half of the free space", wsl.disk)
	}
	if etc := wsl.imported["etc"]; len(etc) != 1 || etc[0].hdr.Mode != 0o711 {
		t.Errorf("existing directory was changed: %+v", etc)
	}
	if bin := wsl.imported["bin"]; len(bin) != 1 || bin[0].hdr.Linkname != "usr/bin" {
		t.Errorf("symlink was changed: %+v", bin)
	}
	if left, _ := filepath.Glob(filepath.Join(stateDir, "environment", "downloads", "rootfs-*")); len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}

	wsl.calls = nil
	err := env.Setup(t.Context(), func([]string) (bool, error) { return false, errors.New("asked for confirmation") })
	if err != nil || wsl.called("--import") || !wsl.called("selftest") {
		t.Errorf("second Setup() = %v with calls %q, want only a self-test", err, wsl.calls)
	}
}

func TestWSLSetupLeavesOtherDistrosAlone(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		wsl  fakeWSL
		want error
	}{
		{name: "someone else's distro", wsl: fakeWSL{exists: true, marker: "unrelated"}, want: linuxenv.ErrNotOurs},
		{name: "distro that cannot be read", wsl: fakeWSL{exists: true, unreadable: true}},
		{name: "passing fault", wsl: fakeWSL{exists: true, marker: "agentopo-environment old\n", ready: "old", readyFails: true, sandboxes: "a\n"}},
		{name: "import refused", wsl: fakeWSL{importErr: errors.New("name is taken")}},
	}
	for i := range tests {
		tc := &tests[i]
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newTestWSL(t, t.TempDir(), &tc.wsl, nil)
			for name, run := range map[string]func() error{
				"Setup":  func() error { return env.Setup(t.Context(), yes) },
				"Remove": func() error { return env.Remove(t.Context(), true) },
			} {
				if err := run(); err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
					t.Errorf("%s() error = %v, want %v", name, err, tc.want)
				}
			}
			if tc.wsl.called("--unregister") {
				t.Error("a distro that may not be ours was unregistered")
			}
		})
	}
}

func TestWSLSetupReplacesOutdatedDistro(t *testing.T) {
	t.Parallel()

	const old = "agentopo-environment old\n"
	tests := []struct {
		name    string
		wsl     fakeWSL
		wantErr error
	}{
		{name: "outdated", wsl: fakeWSL{exists: true, marker: old, ready: old}},
		{name: "interrupted setup", wsl: fakeWSL{exists: true, marker: old}},
		{name: "outdated with sandboxes", wsl: fakeWSL{exists: true, marker: old, ready: old, sandboxes: "a\nb\n"}, wantErr: linuxenv.ErrInUse},
		{name: "outdated with stopped sandboxes", wsl: fakeWSL{exists: true, marker: old, ready: old, saved: "a\na\n"}, wantErr: linuxenv.ErrInUse},
	}
	for i := range tests {
		tc := &tests[i]
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newTestWSL(t, t.TempDir(), &tc.wsl, nil)
			if err := env.Check(t.Context()); !errors.Is(err, linuxenv.ErrOutdated) {
				t.Errorf("Check() error = %v, want ErrOutdated", err)
			}
			if err := env.Setup(t.Context(), yes); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Setup() error = %v, want %v", err, tc.wantErr)
			}
			if replaced := tc.wsl.called("--unregister") && tc.wsl.called("--import"); replaced != (tc.wantErr == nil) {
				t.Errorf("replaced = %t, calls %q", replaced, tc.wsl.calls)
			}
		})
	}
}

func TestWSLSetupFailuresLeaveNothingBehind(t *testing.T) {
	t.Parallel()

	t.Run("declined", func(t *testing.T) {
		t.Parallel()
		stateDir, wsl := t.TempDir(), &fakeWSL{}
		err := newTestWSL(t, stateDir, wsl, nil).Setup(t.Context(), func([]string) (bool, error) { return false, nil })
		if !errors.Is(err, linuxenv.ErrDeclined) || wsl.called("--import") {
			t.Errorf("Setup() error = %v, calls %q", err, wsl.calls)
		}
		if left, _ := os.ReadDir(stateDir); len(left) != 0 {
			t.Errorf("files were written before the user agreed: %v", left)
		}
	})

	t.Run("disk nearly full", func(t *testing.T) {
		t.Parallel()
		wsl := &fakeWSL{}
		env, err := linuxenv.NewWSL(t.TempDir(), linuxenv.WithRunner(wsl), linuxenv.WithTestSentinel("sentinel"), linuxenv.WithTestFreeSpace(19<<30))
		if err != nil {
			t.Fatalf("NewWSL() error: %v", err)
		}
		if err := env.Setup(t.Context(), yes); err == nil || !strings.Contains(err.Error(), "only 19 GB are free") || wsl.called("--import") {
			t.Errorf("Setup() error = %v, calls %q", err, wsl.calls)
		}
	})

	t.Run("wrong checksum", func(t *testing.T) {
		t.Parallel()
		stateDir, wsl := t.TempDir(), &fakeWSL{}
		files := downloads{"ubuntu.tar.gz": []byte("tampered"), "gvisor.tar.bz2": gvisorArchive(t)}
		err := newTestWSL(t, stateDir, wsl, files).Setup(t.Context(), yes)
		if err == nil || !strings.Contains(err.Error(), "checksum does not match") || wsl.called("--import") {
			t.Errorf("Setup() error = %v, calls %q", err, wsl.calls)
		}
		if left, _ := os.ReadDir(filepath.Join(stateDir, "environment", "downloads")); len(left) != 0 {
			t.Errorf("tampered download was kept: %v", left)
		}
	})

	t.Run("provisioning", func(t *testing.T) {
		t.Parallel()
		wsl := &fakeWSL{provisionErr: errors.New("apt failed")}
		err := newTestWSL(t, t.TempDir(), wsl, nil).Setup(t.Context(), yes)
		if err == nil || !strings.Contains(err.Error(), "apt failed") || wsl.exists {
			t.Errorf("Setup() error = %v, distro exists = %t", err, wsl.exists)
		}
	})
}

func TestWSLRemove(t *testing.T) {
	t.Parallel()

	stateDir, wsl := t.TempDir(), &fakeWSL{}
	env := newTestWSL(t, stateDir, wsl, nil)
	if err := env.Remove(t.Context(), true); !errors.Is(err, linuxenv.ErrNotInstalled) {
		t.Errorf("Remove() before setup = %v, want ErrNotInstalled", err)
	}
	if err := env.Setup(t.Context(), yes); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}
	wsl.sandboxes = "a\n"
	if err := env.Remove(t.Context(), false); !errors.Is(err, linuxenv.ErrInUse) || !wsl.exists {
		t.Errorf("Remove() with a sandbox = %v, want ErrInUse", err)
	}
	if err := env.Remove(t.Context(), true); err != nil || wsl.exists {
		t.Errorf("Remove(force) = %v, distro exists = %t", err, wsl.exists)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "environment", "downloads")); err == nil {
		t.Error("downloads were left behind")
	}
}
