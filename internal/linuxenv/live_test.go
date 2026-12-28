package linuxenv_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"agentopo/internal/linuxenv"
)

const testDistro = "agentopo-test"

func approveAll(t *testing.T) linuxenv.ConfirmFunc {
	return func(changes []string) (bool, error) {
		t.Logf("changes:\n%s", strings.Join(changes, "\n"))
		return true, nil
	}
}

// TestLiveWSL creates and removes a real distro named agentopo-test. It downloads about 120 MB:
// AGENTOPO_TEST_WSL=1 go test -run LiveWSL -v ./internal/linuxenv
func TestLiveWSL(t *testing.T) {
	t.Parallel()
	if os.Getenv("AGENTOPO_TEST_WSL") == "" {
		t.Skip("set AGENTOPO_TEST_WSL=1 to create a temporary WSL distro")
	}
	// Reusing a directory between runs saves the downloads.
	stateDir := os.Getenv("AGENTOPO_TEST_STATE")
	if stateDir == "" {
		stateDir = t.TempDir()
	}

	env, err := linuxenv.NewWSL(stateDir, linuxenv.WithDistroName(testDistro), linuxenv.WithProgress(t.Output()))
	if err != nil {
		t.Fatalf("NewWSL() error: %v", err)
	}
	if err := env.Check(t.Context()); !errors.Is(err, linuxenv.ErrNotInstalled) {
		t.Fatalf("Check() before setup = %v, want ErrNotInstalled", err)
	}
	step := func(name string, run func() error) {
		t.Helper()
		start := time.Now()
		if err := run(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		t.Logf("%s took %s", name, time.Since(start).Round(time.Second))
	}
	step("setup", func() error { return env.Setup(t.Context(), approveAll(t)) })
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
		defer cancel()
		if err := env.Remove(ctx, true); err != nil && !errors.Is(err, linuxenv.ErrNotInstalled) {
			t.Errorf("final Remove() error: %v", err)
		}
	}()

	step("setup again", func() error {
		return env.Setup(t.Context(), func([]string) (bool, error) { return false, errors.New("nothing should change") })
	})
	step("check after a restart", func() error {
		if out, err := exec.CommandContext(t.Context(), "wsl.exe", "--terminate", testDistro).CombinedOutput(); err != nil {
			t.Fatalf("terminate: %v: %s", err, out)
		}
		return env.Check(t.Context())
	})

	docker := func(args ...string) string {
		t.Helper()
		full := append([]string{"--distribution", testDistro, "--cd", "/", "--exec", "docker"}, args...)
		out, err := exec.CommandContext(t.Context(), "wsl.exe", full...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	step("pull an image", func() error {
		docker("pull", "--quiet", "docker.io/library/alpine:3.22")
		return nil
	})
	step("sandbox network stays closed", func() error {
		probe := []string{"docker.io/library/alpine:3.22", "wget", "-q", "-T", "4", "-O", "/dev/null", "http://1.1.1.1"}
		// The engine itself has a way out, so the closed network is what stops the second probe.
		docker(append([]string{"run", "--rm"}, probe...)...)
		docker("network", "create", "--internal", "--opt", "com.docker.network.bridge.gateway_mode_ipv4=isolated", "closed")
		args := append([]string{"--distribution", testDistro, "--cd", "/", "--exec", "docker", "run", "--rm", "--network", "closed"}, probe...)
		if out, err := exec.CommandContext(t.Context(), "wsl.exe", args...).CombinedOutput(); err == nil {
			t.Errorf("a sandbox reached the internet: %s", out)
		}
		docker("network", "rm", "closed")

		links, err := exec.CommandContext(t.Context(), "wsl.exe", "--distribution", testDistro, "--cd", "/", "--exec", "ip", "-o", "link").Output()
		if err != nil || strings.Contains(string(links), "docker0") {
			t.Errorf("Docker's bridge is visible to other distros: %v\n%s", err, links)
		}
		return nil
	})
	if out, err := exec.CommandContext(t.Context(), "wsl.exe", "--distribution", testDistro, "--cd", "/", "--exec", "stat", "--format", "%s", "/var/lib/agentopo/engine.xfs").Output(); err != nil || len(strings.TrimSpace(string(out))) < len("10737418240") {
		t.Errorf("the engine has no disk of its own: %q, %v", out, err)
	}
	docker("container", "create", "--name", "kept", "--label", "agentopo.managed=true", "docker.io/library/alpine:3.22", "true")
	if err := env.Remove(t.Context(), false); !errors.Is(err, linuxenv.ErrInUse) {
		t.Errorf("Remove() with a sandbox = %v, want ErrInUse", err)
	}
	docker("container", "rm", "kept")
	docker("volume", "create", "--label", "agentopo.managed=true", "--label", "agentopo.session_id=4f8c2a1b", "kept")
	if err := env.Remove(t.Context(), false); !errors.Is(err, linuxenv.ErrInUse) {
		t.Errorf("Remove() with the files of a stopped sandbox = %v, want ErrInUse", err)
	}
	docker("volume", "rm", "kept")

	step("remove", func() error { return env.Remove(t.Context(), false) })
	if err := env.Check(t.Context()); !errors.Is(err, linuxenv.ErrNotInstalled) {
		t.Errorf("Check() after removal = %v, want ErrNotInstalled", err)
	}
}

// TestLiveHost changes the Docker configuration of the machine it runs on, so use a disposable one such as
// dev/setup.Containerfile, and run it there as root with AGENTOPO_TEST_HOST=1.
func TestLiveHost(t *testing.T) {
	t.Parallel()
	if os.Getenv("AGENTOPO_TEST_HOST") == "" {
		t.Skip("set AGENTOPO_TEST_HOST=1 on a disposable Linux machine")
	}
	env, err := linuxenv.NewHost(t.TempDir(), linuxenv.WithProgress(t.Output()))
	if err != nil {
		t.Fatalf("NewHost() error: %v", err)
	}
	runtimes := func() string {
		out, err := exec.CommandContext(t.Context(), "docker", "info", "--format", "{{json .Runtimes}} {{.LoggingDriver}}").CombinedOutput()
		if err != nil {
			t.Fatalf("docker info: %v: %s", err, out)
		}
		return string(out)
	}
	before := runtimes()

	if err := env.Setup(t.Context(), approveAll(t)); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}
	if got := runtimes(); !strings.Contains(got, linuxenv.RuntimeName) {
		t.Errorf("Docker does not know the new runtime: %s", got)
	}
	if out, err := exec.CommandContext(t.Context(), "systemctl", "restart", "agentopo-sentinel", "docker").CombinedOutput(); err != nil {
		t.Fatalf("restart services: %v: %s", err, out)
	}
	if err := env.Check(t.Context()); err != nil {
		t.Errorf("Check() after a restart error: %v", err)
	}
	if err := env.Remove(t.Context(), false); err != nil {
		t.Fatalf("Remove() error: %v", err)
	}
	if after := runtimes(); after != before {
		t.Errorf("Docker after removal = %s, want %s", after, before)
	}
}
