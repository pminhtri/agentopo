package cli_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"agentopo/internal/cli"
	"agentopo/internal/config"
	"agentopo/internal/runtime"
	"agentopo/internal/sandbox"
)

type fakeRuntime struct {
	sandbox.Runtime
	exitCode   int
	stopped    string
	removeErr  error
	copyOutErr error
	// agentImage lets a named agent run.
	agentImage string

	// killed makes Attach wait for Kill when it is set.
	killed chan struct{}
	kill   sync.Once
}

func (f *fakeRuntime) Name() string { return "fake" }

func (f *fakeRuntime) Owner(context.Context, string) (runtime.Owner, error) {
	return runtime.Owner{Name: "agent"}, nil
}

func (f *fakeRuntime) CopyIn(_ context.Context, _ string, _ runtime.Owner, archive io.Reader) error {
	_, err := io.Copy(io.Discard, archive)
	return err
}

// CopyOut returns one new file, whatever the workspace was.
func (f *fakeRuntime) CopyOut(_ context.Context, _ string, w io.Writer) error {
	if f.copyOutErr != nil {
		return f.copyOutErr
	}
	tw := tar.NewWriter(w)
	if err := tw.WriteHeader(&tar.Header{Name: "made.txt", Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	return tw.Close()
}

func (f *fakeRuntime) Create(_ context.Context, spec runtime.SandboxSpec) (runtime.SandboxInfo, error) {
	return runtime.SandboxInfo{SessionID: spec.SessionID, Network: "none"}, nil
}

func (f *fakeRuntime) Attach(_ context.Context, _ string, streams runtime.IOStreams) (int, error) {
	if f.killed != nil {
		<-f.killed
	}
	_, err := io.WriteString(streams.Stdout, "agent output\n")
	return f.exitCode, err
}

func (f *fakeRuntime) Exec(context.Context, string, runtime.IOStreams, ...string) error {
	return errors.New("no SSH server")
}

func (f *fakeRuntime) PrepareAgent(context.Context, runtime.AgentImage) (string, error) {
	if f.agentImage != "" {
		return f.agentImage, nil
	}
	return "", errors.New("the build was requested")
}

func (f *fakeRuntime) PrepareProxy(context.Context, string, []byte) error {
	return errors.New("no egress proxy")
}

func (f *fakeRuntime) Kill(context.Context, string) error {
	f.kill.Do(func() { close(f.killed) })
	return nil
}

func (f *fakeRuntime) List(_ context.Context, _ bool) ([]runtime.SandboxInfo, error) {
	return []runtime.SandboxInfo{{SessionID: "deadbeef", Status: "Up 5m"}}, nil
}

func (f *fakeRuntime) Stats(_ context.Context, id string) (runtime.SandboxStats, error) {
	return runtime.SandboxStats{SessionID: id, CPUPercent: 12.5, PIDs: 9}, nil
}

func (f *fakeRuntime) Stop(_ context.Context, id string) error {
	f.stopped = id
	return nil
}

func (f *fakeRuntime) Release(context.Context, string) error { return nil }

func (f *fakeRuntime) Remove(_ context.Context, _ string, _ bool) error { return f.removeErr }

type result struct {
	stdout, stderr string
	backend        sandbox.Backend
	err            error
}

func execute(t *testing.T, rt *fakeRuntime, args ...string) result {
	t.Helper()
	return executeIn(t, t.TempDir(), rt, args...)
}

func executeIn(t *testing.T, stateDir string, rt *fakeRuntime, args ...string) result {
	t.Helper()
	return executeWithInput(t, "", stateDir, rt, args...)
}

// executeWithInput plays a user who has already agreed to the configuration file.
func executeWithInput(t *testing.T, input, stateDir string, rt *fakeRuntime, args ...string) result {
	t.Helper()
	agree(t, stateDir)
	return executeAsIs(t, input, stateDir, rt, args...)
}

func executeAsIs(t *testing.T, input, stateDir string, rt *fakeRuntime, args ...string) result {
	t.Helper()

	var (
		res            result
		stdout, stderr bytes.Buffer
	)
	root := cli.NewRootCmd("dev", cli.Dependencies{
		Open: func(_ context.Context, backend sandbox.Backend, _ io.Writer, _ ...sandbox.Option) (*sandbox.Manager, error) {
			res.backend = backend
			return sandbox.NewManager(rt, sandbox.WithStateDir(stateDir)), nil
		},
		StateDir: func() (string, error) { return stateDir, nil },
		// Whoever gives input can answer questions.
		IsTerminal: func(io.Reader) bool { return input != "" },
	})
	root.SetIn(strings.NewReader(input))
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(args)

	res.err = root.ExecuteContext(t.Context())
	res.stdout, res.stderr = stdout.String(), stderr.String()
	return res
}

func writeConfig(t *testing.T, content string) {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv(sandbox.EnvRuntime, "")
	if content == "" {
		return
	}
	if err := os.WriteFile(config.DefaultFilename, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func TestSessionCommandsUseConfiguredRuntime(t *testing.T) {
	tests := []struct {
		name, config  string
		args          []string
		want          config.RuntimeBackend
		wantErr       bool
		wantIsolation config.Isolation
	}{
		{name: "no config", args: []string{"ps"}, want: config.RuntimeAuto, wantIsolation: config.IsolationGVisor},
		{name: "ps", config: "isolation: container\nruntime: podman\nimage: alpine\n", args: []string{"ps"}, want: config.RuntimePodman},
		{name: "stats", config: "isolation: container\nruntime: podman\nimage: alpine\n", args: []string{"stats"}, want: config.RuntimePodman},
		{name: "stop", config: "isolation: container\nruntime: podman\nimage: alpine\n", args: []string{"stop", "deadbeef"}, want: config.RuntimePodman},
		{name: "rm", config: "isolation: container\nruntime: podman\nimage: alpine\n", args: []string{"rm", "deadbeef"}, want: config.RuntimePodman},
		{name: "flag overrides", config: "isolation: container\nruntime: podman\nimage: alpine\n", args: []string{"--runtime", "docker", "ps"}, want: config.RuntimeDocker},
		{name: "flags bypass broken config", config: "broken: [", args: []string{"--isolation", "container", "--runtime", "docker", "ps"}, want: config.RuntimeDocker},
		{name: "gvisor flag", config: "isolation: container\nruntime: podman\nimage: alpine\n", args: []string{"--isolation", "gvisor", "ps"}, want: config.RuntimeAuto, wantIsolation: config.IsolationGVisor},
		{name: "broken config", config: "broken: [", args: []string{"ps"}, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			writeConfig(t, tc.config)
			res := execute(t, &fakeRuntime{}, tc.args...)
			if (res.err != nil) != tc.wantErr {
				t.Fatalf("error = %v, wantErr %t", res.err, tc.wantErr)
			}
			if tc.wantIsolation == "" && !tc.wantErr {
				tc.wantIsolation = config.IsolationContainer
			}
			if res.backend.Runtime != tc.want || res.backend.Isolation != tc.wantIsolation {
				t.Errorf("backend = %q, want %q", res.backend, tc.want)
			}
		})
	}
}

func TestCommandOutput(t *testing.T) {
	writeConfig(t, "")

	tests := []struct {
		args []string
		want []string
	}{
		{args: []string{"ps"}, want: []string{"SESSION", "deadbeef", "Up 5m"}},
		{args: []string{"stats"}, want: []string{"CPU %", "deadbeef", "12.50%"}},
		{args: []string{"stop", "deadbeef", "--rm"}, want: []string{"Stopped sandbox deadbeef (fake)", "Removed sandbox deadbeef"}},
		{args: []string{"rm", "deadbeef"}, want: []string{"Removed sandbox deadbeef (fake)"}},
		{args: []string{"version"}, want: []string{"agentopo dev"}},
	}

	for _, tc := range tests {
		t.Run(tc.args[0], func(t *testing.T) {
			res := execute(t, &fakeRuntime{}, tc.args...)
			if res.err != nil {
				t.Fatalf("unexpected error: %v", res.err)
			}
			for _, want := range tc.want {
				if !strings.Contains(res.stdout, want) {
					t.Errorf("stdout missing %q:\n%s", want, res.stdout)
				}
			}
		})
	}
}

func TestRunKeepsAgentOutputSeparateAndPropagatesExitCode(t *testing.T) {
	writeConfig(t, "isolation: container\nruntime: docker\nimage: alpine\n")

	res := execute(t, &fakeRuntime{exitCode: 7}, "run", "--", "true")
	if exitErr, ok := errors.AsType[cli.ExitError](res.err); !ok || exitErr.Code != 7 {
		t.Fatalf("error = %v, want exit code 7", res.err)
	}
	if res.backend.Runtime != config.RuntimeDocker {
		t.Errorf("backend = %q, want docker", res.backend)
	}
	if res.stdout != "agent output\n" {
		t.Errorf("stdout = %q, want only agent output", res.stdout)
	}
	for _, want := range []string{"image=alpine", "warning: isolation", "changes: 1 created", "agentopo events "} {
		if !strings.Contains(res.stderr, want) {
			t.Errorf("stderr missing %q:\n%s", want, res.stderr)
		}
	}
}

func TestRunWarnsAboutVisibleSecrets(t *testing.T) {
	writeConfig(t, "isolation: container\nimage: alpine\nenv:\n  GITHUB_TOKEN: x\n  MONKEY_NAME: y\n")

	res := execute(t, &fakeRuntime{}, "run", "--quiet", "--", "true")
	if !strings.Contains(res.stderr, "can read GITHUB_TOKEN") || strings.Contains(res.stderr, "MONKEY") {
		t.Errorf("stderr = %q, want a warning about the token only", res.stderr)
	}
}

func TestOpenExplainsWhyNobodyCanEnter(t *testing.T) {
	writeConfig(t, "isolation: container\nimage: alpine\n")

	res := execute(t, &fakeRuntime{killed: make(chan struct{})}, "open")
	if res.err == nil || !strings.Contains(res.err.Error(), "no SSH server") {
		t.Errorf("error = %v, want the reason", res.err)
	}
	if strings.Contains(res.stdout, "open for SSH") || !strings.Contains(res.stderr, "changes: 1 created") {
		t.Errorf("stdout = %q, stderr = %q; want no address, but the collected changes", res.stdout, res.stderr)
	}
	if res := execute(t, &fakeRuntime{}, "open", "extra"); res.err == nil {
		t.Error("open with an argument = nil, want error")
	}
}

func TestRunTellsAgentsFromCommands(t *testing.T) {
	writeConfig(t, "isolation: container\nimage: alpine\n")
	stateDir := t.TempDir()
	definition := "command: [example]\nbuilder: builder\ninstall: fetch\nprovider: example-provider\nhosts: [login.example.test]\n"
	folder := filepath.Join(stateDir, "agents")
	if err := errors.Join(os.Mkdir(folder, 0o750), os.WriteFile(filepath.Join(folder, "example.yaml"), []byte(definition), 0o600)); err != nil {
		t.Fatalf("write agents: %v", err)
	}

	res := executeIn(t, stateDir, &fakeRuntime{}, "run", "example", "--rm", "-p", "text")
	if res.err == nil || !strings.Contains(res.err.Error(), "the build was requested") {
		t.Errorf("error = %v, want the agent to be installed", res.err)
	}
	for _, want := range []string{"also allows: login.example.test", "agent=example version=latest (the newest one)", `add "example-provider" to credentials`} {
		if !strings.Contains(res.stderr, want) {
			t.Errorf("stderr missing %q:\n%s", want, res.stderr)
		}
	}
	if res := executeIn(t, stateDir, &fakeRuntime{}, "run", "--quiet", "--", "example", "-p"); res.err != nil || strings.Contains(res.stderr, "example.test") {
		t.Errorf("run -- example: error = %v, stderr = %q; want an ordinary command", res.err, res.stderr)
	}
}

func TestProjectCannotChooseFoldersOutsideIt(t *testing.T) {
	outside := t.TempDir()
	content := "isolation: container\nimage: alpine\nfs:\n  audit: false\nworkspace:\n  host: '" + outside + "'\n"
	writeConfig(t, content)

	for _, args := range [][]string{{"run", "--", "true"}, {"open"}} {
		if res := execute(t, &fakeRuntime{}, args...); res.err == nil || !strings.Contains(res.err.Error(), "outside the current folder") {
			t.Errorf("%q: error = %v, want the folder refused", args, res.err)
		}
	}
	res := execute(t, &fakeRuntime{}, "run", "--workspace", outside, "--", "true")
	if res.err != nil || !strings.Contains(res.stderr, "fs.audit is off") {
		t.Errorf("error = %v, stderr = %q; want it allowed by the user, with a warning about the missing record", res.err, res.stderr)
	}
}

func TestInitRefusesToOverwrite(t *testing.T) {
	writeConfig(t, "")

	if res := execute(t, &fakeRuntime{}, "init"); res.err != nil {
		t.Fatalf("init: %v", res.err)
	}
	if res := execute(t, &fakeRuntime{}, "init"); res.err == nil {
		t.Fatal("second init: expected error, got nil")
	}
	if res := execute(t, &fakeRuntime{}, "init", "--force"); res.err != nil {
		t.Fatalf("init --force: %v", res.err)
	}
}

func TestRunWarnsWhenCleanupFails(t *testing.T) {
	writeConfig(t, "isolation: container\nimage: alpine\n")

	res := execute(t, &fakeRuntime{exitCode: 7, removeErr: errors.New("engine failure")}, "run", "--rm", "--quiet", "--", "true")
	if exitErr, ok := errors.AsType[cli.ExitError](res.err); !ok || exitErr.Code != 7 {
		t.Errorf("error = %v, want exit code 7", res.err)
	}
	if !strings.Contains(res.stderr, "warning: sandbox") || !strings.Contains(res.stderr, "engine failure") {
		t.Errorf("stderr missing cleanup warning: %q", res.stderr)
	}
}
