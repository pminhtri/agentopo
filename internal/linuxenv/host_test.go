package linuxenv_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"agentopo/internal/linuxenv"
)

const userDaemonConfig = `{"log-driver":"journald","runtimes":{"nvidia":{"path":"nvidia-container-runtime"}},"insecure-registries":["10.0.0.1:5000"]}`

type fakeHost struct {
	calls     []string
	reloadErr error
	sandboxes string
	runtimes  string
}

func (f *fakeHost) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	call := filepath.Base(name) + " " + strings.Join(args, " ")
	f.calls = append(f.calls, call)
	switch {
	case call == "systemctl reload docker":
		return nil, f.reloadErr
	case strings.HasPrefix(call, "docker container ls"):
		return []byte(f.sandboxes), nil
	case strings.HasPrefix(call, "docker container inspect"):
		return []byte(f.runtimes), nil
	case call == "sentinel trace-config":
		return []byte("{}"), nil
	default:
		return nil, nil
	}
}

type hostFixture struct {
	root string
	host *fakeHost
	env  *linuxenv.Host
}

func newHostFixture(t *testing.T, daemonConfig string) hostFixture {
	t.Helper()
	f := hostFixture{root: t.TempDir(), host: &fakeHost{}}
	if daemonConfig != "" {
		f.write(t, "etc/docker/daemon.json", daemonConfig)
	}
	ubuntu, gvisor := ubuntuArchive(t), gvisorArchive(t)
	env, err := linuxenv.NewHost(t.TempDir(), linuxenv.WithRoot(f.root), linuxenv.WithRunner(f.host), linuxenv.WithTestSentinel("sentinel"),
		linuxenv.WithTestArtifacts(downloads{"gvisor.tar.bz2": gvisor}, ubuntu, gvisor))
	if err != nil {
		t.Fatalf("NewHost() error: %v", err)
	}
	f.env = env
	return f
}

func (f hostFixture) write(t *testing.T, name, data string) {
	t.Helper()
	path := filepath.Join(f.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func (f hostFixture) read(name string) string {
	data, _ := os.ReadFile(filepath.Join(f.root, name))
	return string(data)
}

func decode(t *testing.T, raw string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	return out
}

func TestHostSetupAndRemoveKeepDockerSettings(t *testing.T) {
	t.Parallel()

	f := newHostFixture(t, userDaemonConfig)
	var shown []string
	err := f.env.Setup(t.Context(), func(changes []string) (bool, error) {
		shown = changes
		return true, nil
	})
	if err != nil {
		t.Fatalf("Setup() error: %v", err)
	}
	if !slices.ContainsFunc(shown, func(s string) bool { return strings.Contains(s, "/etc/docker/daemon.json") }) {
		t.Errorf("the change to daemon.json was not announced: %q", shown)
	}

	got, want := decode(t, f.read("etc/docker/daemon.json")), decode(t, userDaemonConfig)
	runtimes, _ := got["runtimes"].(map[string]any)
	if _, ok := runtimes[linuxenv.RuntimeName]; !ok || runtimes["nvidia"] == nil || got["log-driver"] != want["log-driver"] {
		t.Errorf("daemon.json = %v, want the user's settings plus one runtime", got)
	}
	if f.read("etc/docker/daemon.json.agentopo-backup") != userDaemonConfig {
		t.Error("the original daemon.json was not backed up")
	}
	for _, name := range []string{"usr/local/lib/agentopo/gvisor/gvisor-bin/gvisor_sentry", "usr/local/lib/agentopo/sentinel", "etc/systemd/system/agentopo-sentinel.service", "etc/agentopo/trace.json"} {
		if f.read(name) == "" {
			t.Errorf("%s was not installed", name)
		}
	}

	f.host.calls = nil
	if err := f.env.Setup(t.Context(), func([]string) (bool, error) { return false, errors.New("asked for confirmation") }); err != nil {
		t.Errorf("second Setup() error: %v", err)
	}
	if slices.Contains(f.host.calls, "systemctl reload docker") {
		t.Error("second Setup() reloaded Docker")
	}

	if err := f.env.Remove(t.Context(), false); err != nil {
		t.Fatalf("Remove() error: %v", err)
	}
	if got := decode(t, f.read("etc/docker/daemon.json")); !reflect.DeepEqual(got, want) {
		t.Errorf("daemon.json after removal = %v, want %v", got, want)
	}
	for _, name := range []string{"etc/docker/daemon.json.agentopo-backup", "usr/local/lib/agentopo", "etc/agentopo", "etc/systemd/system/agentopo-sentinel.service"} {
		if _, err := os.Stat(filepath.Join(f.root, name)); err == nil {
			t.Errorf("%s was left behind", name)
		}
	}
}

func TestHostWithoutDaemonConfig(t *testing.T) {
	t.Parallel()

	f := newHostFixture(t, "")
	if err := f.env.Setup(t.Context(), yes); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}
	if err := f.env.Remove(t.Context(), false); err != nil {
		t.Fatalf("Remove() error: %v", err)
	}
	if got := f.read("etc/docker/daemon.json"); got != "" {
		t.Errorf("daemon.json that setup created is still there: %s", got)
	}
}

func TestHostSetupRefuses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		config  string
		prepare func(t *testing.T, f hostFixture)
		want    error
	}{
		{name: "runtime name taken", config: `{"runtimes":{"agentopo-gvisor":{"path":"/opt/other"}}}`, want: linuxenv.ErrNotOurs},
		{name: "broken daemon.json", config: `{"runtimes":`},
		{name: "files of something else", config: userDaemonConfig, want: linuxenv.ErrNotOurs, prepare: func(t *testing.T, f hostFixture) {
			f.write(t, "usr/local/lib/agentopo/x", "x")
		}},
		{name: "Docker rejects the change", config: userDaemonConfig, prepare: func(_ *testing.T, f hostFixture) {
			f.host.reloadErr = errors.New("reload failed")
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newHostFixture(t, tc.config)
			if tc.prepare != nil {
				tc.prepare(t, f)
			}
			if err := f.env.Setup(t.Context(), yes); err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("Setup() error = %v, want %v", err, tc.want)
			}
			if got := f.read("etc/docker/daemon.json"); got != tc.config {
				t.Errorf("daemon.json = %s, want it unchanged", got)
			}
			if err := f.env.Check(t.Context()); err == nil {
				t.Error("Check() = nil after a failed setup")
			}
		})
	}
}

func TestHostUpdateWaitsForSandboxes(t *testing.T) {
	t.Parallel()

	f := newHostFixture(t, userDaemonConfig)
	if err := f.env.Setup(t.Context(), yes); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}
	f.write(t, "etc/agentopo/ready", "agentopo-environment old\n")
	f.host.calls, f.host.sandboxes, f.host.runtimes = nil, "a\n", "agentopo-gvisor\n"
	if err := f.env.Setup(t.Context(), yes); !errors.Is(err, linuxenv.ErrInUse) {
		t.Errorf("Setup() error = %v, want ErrInUse", err)
	}
	if slices.ContainsFunc(f.host.calls, func(c string) bool { return strings.Contains(c, "restart") }) {
		t.Errorf("sentinel was restarted under a sandbox: %q", f.host.calls)
	}
}

func TestHostRemoveCountsOnlyGVisorSandboxes(t *testing.T) {
	t.Parallel()

	f := newHostFixture(t, userDaemonConfig)
	if err := f.env.Setup(t.Context(), yes); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}
	f.host.sandboxes, f.host.runtimes = "a\nb\n", "runc\nagentopo-gvisor\n"
	if err := f.env.Remove(t.Context(), false); !errors.Is(err, linuxenv.ErrInUse) {
		t.Errorf("Remove() error = %v, want ErrInUse", err)
	}
	f.host.runtimes = "runc\nrunc\n"
	if err := f.env.Remove(t.Context(), false); err != nil {
		t.Errorf("Remove() error: %v", err)
	}
}
