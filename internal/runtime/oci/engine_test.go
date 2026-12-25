package oci_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"agentopo/internal/config"
	"agentopo/internal/runtime"
	"agentopo/internal/runtime/oci"
)

type recordedCall struct {
	attached bool
	args     []string
}

type fakeRunner struct {
	calls    []recordedCall
	onOutput func(args []string) ([]byte, error)
	onAttach func(args []string, streams runtime.IOStreams) error
}

func (f *fakeRunner) RunOutput(_ context.Context, args ...string) ([]byte, error) {
	copied := slices.Clone(args)
	f.calls = append(f.calls, recordedCall{args: copied})
	if f.onOutput != nil {
		return f.onOutput(copied)
	}
	return nil, nil
}

func (f *fakeRunner) RunAttached(_ context.Context, streams runtime.IOStreams, args ...string) error {
	copied := slices.Clone(args)
	f.calls = append(f.calls, recordedCall{attached: true, args: copied})
	if f.onAttach != nil {
		return f.onAttach(copied, streams)
	}
	return nil
}

func TestStopRefusesUnmanagedContainer(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{
		onOutput: func(args []string) ([]byte, error) {
			if strings.HasPrefix(strings.Join(args, " "), "container inspect") {
				return []byte(`[{"Id":"abc123","Name":"/agentopo-unmanaged","State":{"Status":"running"},"Config":{"Image":"postgres","Labels":{}}}]`), nil
			}
			t.Fatalf("should not run stop on unmanaged container: %v", args)
			return nil, nil
		},
	}

	engine := oci.NewDocker(oci.WithRunner(runner))
	err := engine.Stop(t.Context(), "unmanaged")
	if !errors.Is(err, runtime.ErrNotManaged) {
		t.Fatalf("Stop() error = %v, want ErrNotManaged", err)
	}
}

func TestRemoveDistinguishesMissingFromUnreachable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		output       string
		err          error
		wantNotFound bool
	}{
		{name: "docker missing", err: errors.New("Error response from daemon: No such container: agentopo-deadbeef"), wantNotFound: true},
		{name: "podman missing", err: errors.New(`Error: no container with name or ID "agentopo-deadbeef" found: no such container`), wantNotFound: true},
		{name: "daemon down", err: errors.New("Cannot connect to the Docker daemon")},
		{name: "empty output", output: "[]"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			engine := oci.NewDocker(oci.WithRunner(&fakeRunner{
				onOutput: func(args []string) ([]byte, error) {
					if args[1] == "ls" {
						return nil, nil
					}
					return []byte(tc.output), tc.err
				},
			}))
			err := engine.Remove(t.Context(), "deadbeef", true)
			if err == nil {
				t.Fatal("Remove() = nil, want error")
			}
			if got := errors.Is(err, runtime.ErrNotFound); got != tc.wantNotFound {
				t.Errorf("errors.Is(%v, ErrNotFound) = %t, want %t", err, got, tc.wantNotFound)
			}
		})
	}
}

func TestStatsExplainsExitedSandbox(t *testing.T) {
	t.Parallel()

	inspect := func(status string) string {
		return `[{"Name":"/agentopo-deadbeef","State":{"Status":"` + status + `"},"Config":{"Labels":{"agentopo.managed":"true"}}}]`
	}
	errStats := errors.New("stats failed")

	tests := []struct {
		name     string
		after    string
		afterErr error
		want     error
	}{
		{name: "removed", afterErr: errors.New("no such container"), want: runtime.ErrNotFound},
		{name: "exited", after: inspect("exited"), want: runtime.ErrNotRunning},
		{name: "still running", after: inspect("running"), want: errStats},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			statsCalled := false
			engine := oci.NewDocker(oci.WithRunner(&fakeRunner{onOutput: func(args []string) ([]byte, error) {
				switch {
				case args[1] == "stats":
					statsCalled = true
					return nil, errStats
				case statsCalled:
					return []byte(tc.after), tc.afterErr
				default:
					return []byte(inspect("running")), nil
				}
			}}))
			if _, err := engine.Stats(t.Context(), "deadbeef"); !errors.Is(err, tc.want) {
				t.Errorf("Stats() error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestDockerAttachAndStats(t *testing.T) {
	t.Parallel()

	inspectCount := 0
	runner := &fakeRunner{
		onOutput: func(args []string) ([]byte, error) {
			cmd := strings.Join(args, " ")
			if strings.HasPrefix(cmd, "container stats") {
				return []byte(`{"CPUPerc":"12.50%","MemUsage":"64MiB / 4GiB","MemPerc":"1.56%","PIDs":"9"}`), nil
			}
			inspectCount++
			if inspectCount == 1 {
				return []byte(`[{"Id":"abc123","Name":"/agentopo-deadbeef","State":{"Status":"created","ExitCode":0},"Config":{"Image":"ubuntu","Labels":{"agentopo.managed":"true","agentopo.session_id":"deadbeef"}}}]`), nil
			}
			return []byte(`[{"Id":"abc123","Name":"/agentopo-deadbeef","State":{"Status":"exited","ExitCode":42},"Config":{"Image":"ubuntu","Labels":{"agentopo.managed":"true","agentopo.session_id":"deadbeef"}}}]`), nil
		},
		onAttach: func(args []string, _ runtime.IOStreams) error {
			want := "container start --attach --interactive agentopo-deadbeef"
			if got := strings.Join(args, " "); got != want {
				t.Fatalf("attach args = %q, want %q", got, want)
			}
			return errors.New("exit status 42")
		},
	}

	engine := oci.NewDocker(oci.WithRunner(runner))
	code, err := engine.Attach(t.Context(), "deadbeef", runtime.IOStreams{})
	if err != nil {
		t.Fatalf("Attach() unexpected error: %v", err)
	}
	if code != 42 {
		t.Errorf("Attach() exit code = %d, want 42", code)
	}

	st, err := engine.Stats(t.Context(), "deadbeef")
	if err != nil {
		t.Fatalf("Stats() error: %v", err)
	}
	if st.CPUPercent != 12.5 || st.PIDs != 9 {
		t.Errorf("unexpected stats: %+v", st)
	}
}

func TestPodmanDialectQuirks(t *testing.T) {
	t.Parallel()

	var attachedArgs string
	runner := &fakeRunner{
		onOutput: func(args []string) ([]byte, error) {
			cmd := strings.Join(args, " ")
			switch {
			case cmd == "info --format json":
				return []byte(`{"version":{"Version":"5.3.1"}}`), nil
			case strings.HasPrefix(cmd, "container inspect"):
				// Podman uses "configured" right after `podman container create`.
				return []byte(`[{"Id":"abc123","Name":"agentopo-c0ffee12","State":{"Status":"configured","ExitCode":0},"Config":{"Image":"ubuntu","Labels":{"agentopo.managed":"true","agentopo.session_id":"c0ffee12"}}}]`), nil
			case strings.HasPrefix(cmd, "container stats"):
				// Podman returns a snake_case JSON array with numeric pids.
				return []byte(`[{"cpu_percent":"4.25%","mem_usage":"32MiB / 2GiB","mem_percent":"1.56%","pids":7}]`), nil
			default:
				t.Fatalf("unexpected podman call: %v", args)
				return nil, nil
			}
		},
		onAttach: func(args []string, _ runtime.IOStreams) error {
			attachedArgs = strings.Join(args, " ")
			return nil
		},
	}

	engine := oci.NewPodman(oci.WithRunner(runner))
	if engine.Name() != string(config.RuntimePodman) {
		t.Fatalf("Name() = %q, want %q", engine.Name(), string(config.RuntimePodman))
	}
	if err := engine.Ping(t.Context()); err != nil {
		t.Fatalf("Ping() unexpected error: %v", err)
	}

	code, err := engine.Attach(t.Context(), "c0ffee12", runtime.IOStreams{})
	if err != nil || code != 0 {
		t.Fatalf("Attach() = (%d, %v), want (0, nil)", code, err)
	}
	if want := "container start --attach --interactive agentopo-c0ffee12"; attachedArgs != want {
		t.Errorf("attachedArgs = %q, want %q", attachedArgs, want)
	}

	st, err := engine.Stats(t.Context(), "c0ffee12")
	if err != nil {
		t.Fatalf("Stats() error: %v", err)
	}
	if st.CPUPercent != 4.25 || st.MemoryUsageBytes != 32*1024*1024 || st.PIDs != 7 {
		t.Errorf("unexpected podman stats: %+v", st)
	}
}

func TestResolverOrderAndSelection(t *testing.T) {
	t.Parallel()

	third := oci.Dialect{Backend: "nerdctl", DefaultBinary: "nerdctl", PingArgs: []string{"info"}}
	dialects := append(oci.Dialects(), third)

	tests := []struct {
		name      string
		backend   config.RuntimeBackend
		reachable []string
		want      string
		wantErr   string
	}{
		{name: "auto prefers docker", backend: config.RuntimeAuto, reachable: []string{"docker", "podman"}, want: "docker"},
		{name: "auto falls back in order", backend: config.RuntimeAuto, reachable: []string{"podman", "nerdctl"}, want: "podman"},
		{name: "added dialect needs no resolver change", backend: config.RuntimeAuto, reachable: []string{"nerdctl"}, want: "nerdctl"},
		{name: "explicit backend", backend: config.RuntimePodman, reachable: []string{"docker", "podman"}, want: "podman"},
		{name: "explicit backend never falls back", backend: config.RuntimePodman, reachable: []string{"docker"}, wantErr: "podman runtime is not reachable"},
		{name: "none reachable", backend: config.RuntimeAuto, wantErr: "tried docker and podman and nerdctl"},
		{name: "unknown backend", backend: "virtualbox", wantErr: "unsupported runtime"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resolver := oci.NewCustomResolver(func(binary string) oci.Runner {
				return &fakeRunner{onOutput: func(_ []string) ([]byte, error) {
					if slices.Contains(tc.reachable, binary) {
						return []byte("{}"), nil
					}
					return nil, errors.New("daemon down")
				}}
			}, dialects...)

			engine, err := resolver.Resolve(t.Context(), tc.backend, nil)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Resolve() error = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Resolve() unexpected error: %v", err)
			}
			if engine.Name() != tc.want {
				t.Errorf("Name() = %q, want %q", engine.Name(), tc.want)
			}
		})
	}
}

func TestEveryConfigBackendHasDialect(t *testing.T) {
	t.Parallel()

	got := []config.RuntimeBackend{config.RuntimeAuto}
	for _, d := range oci.Dialects() {
		got = append(got, d.Backend)
	}
	if want := config.RuntimeBackends(); !slices.Equal(got, want) {
		t.Errorf("dialects = %q, config backends = %q", got, want)
	}
}

func TestListAcceptsArrayAndObjectStream(t *testing.T) {
	t.Parallel()

	const (
		running = `{"Id":"a","Name":"/agentopo-aaaa","State":{"Status":"running"},"Config":{"Labels":{"agentopo.managed":"true","agentopo.session_id":"aaaa"}}}`
		dead    = `{"Id":"b","Name":"/agentopo-bbbb","State":{"Status":"dead","ExitCode":3},"Config":{"Labels":{"agentopo.managed":"true","agentopo.session_id":"bbbb"}}}`
	)

	for _, output := range []string{"[" + running + "," + dead + "]", running + "\n" + dead + "\n"} {
		engine := oci.NewDocker(oci.WithRunner(&fakeRunner{onOutput: func(args []string) ([]byte, error) {
			if args[1] == "ls" {
				return []byte("a\nb\n"), nil
			}
			return []byte(output), nil
		}}))

		got, err := engine.List(t.Context(), true)
		if err != nil || len(got) != 2 {
			t.Fatalf("List() = (%+v, %v), want 2 sandboxes", got, err)
		}
		if got[0].State != runtime.StateRunning || got[1].State != runtime.StateExited || got[1].Status != "Exited (3)" {
			t.Errorf("unexpected states: %+v", got)
		}
	}
}
