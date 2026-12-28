package oci_test

import (
	"archive/tar"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"agentopo/internal/config"
	"agentopo/internal/runtime"
	"agentopo/internal/runtime/oci"
)

const (
	dockerIsolated = `[{"Internal":true,"IPAM":{"Config":[{"Subnet":"172.18.0.0/16","IPRange":"","Gateway":""}]}}]`
	podmanIsolated = `[{"internal":true,"subnets":[{"subnet":"10.89.4.0/24"}]}]`
	limitsApplied  = `{"Runtime":"gv","Memory":4294967296,"MemorySwap":4294967296,"NanoCpus":2000000000,"PidsLimit":256}`
)

// fakeEngine answers the calls Create and Remove make; empty fields mean a healthy engine.
type fakeEngine struct {
	network    string
	limits     string
	createErr  error
	inspectErr error
	noNetwork  bool
	// passwd is the image's user list; the default has a root user only.
	passwd string
	// volumes answers a look at a session's files.
	volumes string
	// extra is added to what the engine reports about the container.
	extra string
}

func (f fakeEngine) runner() *fakeRunner {
	if f.passwd == "" {
		f.passwd = passwd
	}
	return &fakeRunner{onAttach: f.copyPasswd, onOutput: func(args []string) ([]byte, error) {
		switch strings.Join(args[:2], " ") {
		case "network inspect":
			return []byte(f.network), nil
		case "network ls", "volume ls":
			if f.noNetwork {
				return nil, nil
			}
			return []byte(args[0] + "-123\n"), nil
		case "volume inspect":
			if f.volumes == "" {
				return nil, errors.New("Error response from daemon: get agentopo-4f8c2a1b: no such volume")
			}
			return []byte(f.volumes), nil
		case "container cp":
			// Podman copies to a file instead of standard output.
			return nil, os.WriteFile(args[len(args)-1], []byte(f.passwd), 0o600)
		case "container create":
			return []byte("0123456789abcdef0123456789abcdef\n"), f.createErr
		case "container inspect":
			if f.inspectErr != nil {
				return nil, f.inspectErr
			}
			return []byte(`[{"Name":"/agentopo-4f8c2a1b","Config":{"Labels":{"agentopo.managed":"true"}},"HostConfig":` + f.limits + f.extra + `}]`), nil
		default:
			return nil, nil
		}
	}}
}

func (f fakeEngine) copyPasswd(_ []string, streams runtime.IOStreams) error {
	tw := tar.NewWriter(streams.Stdout)
	hdr := &tar.Header{Name: "passwd", Typeflag: tar.TypeReg, Size: int64(len(f.passwd))}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := io.WriteString(tw, f.passwd)
	return errors.Join(err, tw.Close())
}

func (f *fakeRunner) commands() []string {
	out := make([]string, 0, len(f.calls))
	for _, call := range f.calls {
		out = append(out, strings.Join(call.args, " "))
	}
	return out
}

func findCommand(t *testing.T, commands []string, prefix string) string {
	t.Helper()
	i := slices.IndexFunc(commands, func(c string) bool { return strings.HasPrefix(c, prefix) })
	if i < 0 {
		t.Fatalf("no %q command in:\n%s", prefix, strings.Join(commands, "\n"))
	}
	return commands[i]
}

func testSpec() runtime.SandboxSpec {
	return runtime.SandboxSpec{
		SessionID:          "4f8c2a1b",
		Image:              "ubuntu:24.04",
		Command:            []string{"bash", "-l"},
		WorkspaceHost:      `C:\workspace\demo`,
		WorkspaceContainer: "/workspace",
		CPUs:               2,
		Memory:             "4g",
		PIDsLimit:          256,
		NetworkEgress:      config.NetworkEgressProxy,
		Env:                map[string]string{"LOG_LEVEL": "debug"},
		TTY:                true,
	}
}

func TestCreateIsolatesNetworkAndLimitsResources(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		newEngine   func(...oci.Option) *oci.Engine
		network     string
		wantNetwork string
		wantSandbox string
		notWant     string
	}{
		{
			name: "docker", newEngine: oci.NewDocker, network: dockerIsolated,
			wantNetwork: "--opt com.docker.network.bridge.gateway_mode_ipv4=isolated",
			wantSandbox: "--security-opt no-new-privileges:true --cap-drop NET_RAW", notWant: "--runtime",
		},
		{
			name: "gvisor", network: dockerIsolated, wantNetwork: "--internal",
			newEngine: func(opts ...oci.Option) *oci.Engine {
				return oci.NewDocker(append(opts, oci.WithSandboxRuntime("gv"))...)
			},
			wantSandbox: "--runtime gv", notWant: "no-new-privileges",
		},
		{
			name: "podman", newEngine: oci.NewPodman, network: podmanIsolated,
			wantNetwork: "--disable-dns --opt isolate=strict",
			wantSandbox: "--sysctl net.ipv6.conf.all.disable_ipv6=1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			runner := fakeEngine{network: tc.network, limits: limitsApplied}.runner()
			info, err := tc.newEngine(oci.WithRunner(runner)).Create(t.Context(), testSpec())
			if err != nil {
				t.Fatalf("Create() unexpected error: %v", err)
			}
			if info.ContainerID != "0123456789abcdef0123456789abcdef" || info.Network != "agentopo-4f8c2a1b" {
				t.Errorf("info = %+v, want the full ID and the session's own network", info)
			}

			network := findCommand(t, runner.commands(), "network create")
			for _, want := range []string{"--internal", "--label agentopo.managed=true", "--label agentopo.session_id=4f8c2a1b", tc.wantNetwork} {
				if !strings.Contains(network, want) {
					t.Errorf("network args missing %q in:\n%s", want, network)
				}
			}
			container := findCommand(t, runner.commands(), "container create")
			for _, want := range []string{
				"--network agentopo-4f8c2a1b", "--cpus 2", "--memory 4g", "--memory-swap 4g", "--pids-limit 256",
				"--volume agentopo-4f8c2a1b:/workspace:nocopy", "--tty", "--env LOG_LEVEL=debug", "--env HTTP_PROXY= ", "--env no_proxy= ", "--log-driver none", "ubuntu:24.04 bash -l", tc.wantSandbox,
			} {
				if !strings.Contains(container, want) {
					t.Errorf("create args missing %q in:\n%s", want, container)
				}
			}
			if tc.notWant != "" && strings.Contains(container, tc.notWant) {
				t.Errorf("create args contain %q:\n%s", tc.notWant, container)
			}
			if strings.Contains(container, "--mount") || strings.Count(container, "--volume") != 1 || strings.Count(container, `C:\workspace\demo`) != 1 {
				t.Errorf("the host folder may appear only in its label:\n%s", container)
			}
			if volume := findCommand(t, runner.commands(), "volume create"); !strings.Contains(volume, "--label agentopo.session_id=4f8c2a1b") {
				t.Errorf("volume is not labeled: %s", volume)
			}
		})
	}
}

func TestCreateFailsClosedAndCleansUp(t *testing.T) {
	t.Parallel()

	added := func(settings string) string { return strings.TrimSuffix(limitsApplied, "}") + "," + settings + "}" }
	limits := func(memory, swap, cpus, pids string) string {
		return `{"Memory":` + memory + `,"MemorySwap":` + swap + `,"NanoCpus":` + cpus + `,"PidsLimit":` + pids + `}`
	}
	tests := []struct {
		name          string
		engine        fakeEngine
		wantErr       string
		wantContainer bool
		opts          []oci.Option
	}{
		{
			name: "runtime replaced", engine: fakeEngine{network: dockerIsolated, limits: limitsApplied}, opts: []oci.Option{oci.WithSandboxRuntime("other")},
			wantErr: `used the runtime "gv" instead of "other"`, wantContainer: true,
		},
		{name: "not internal", engine: fakeEngine{network: `[{"Internal":false,"IPAM":{"Config":[{"Gateway":""}]}}]`}, wantErr: "not marked --internal"},
		{name: "docker gateway", engine: fakeEngine{network: `[{"Internal":true,"IPAM":{"Config":[{"Gateway":"172.18.0.1"}]}}]`}, wantErr: "through a gateway"},
		{name: "podman gateway", engine: fakeEngine{network: `[{"internal":true,"subnets":[{"gateway":"10.89.4.1"}]}]`}, wantErr: "through a gateway"},
		{name: "unknown subnets", engine: fakeEngine{network: `[{"Internal":true}]`}, wantErr: "through a gateway"},
		{name: "container create", engine: fakeEngine{network: dockerIsolated, createErr: errors.New("boom")}, wantErr: "boom"},
		{name: "swap unlimited", engine: fakeEngine{network: dockerIsolated, limits: limits("268435456", "-1", "1", "256")}, wantErr: "swap is not limited", wantContainer: true},
		{name: "memory unlimited", engine: fakeEngine{network: dockerIsolated, limits: limits("0", "0", "1", "256")}, wantErr: "memory is unlimited", wantContainer: true},
		{name: "cpu unlimited", engine: fakeEngine{network: dockerIsolated, limits: limits("1", "1", "0", "256")}, wantErr: "CPU is unlimited", wantContainer: true},
		{name: "pids unlimited", engine: fakeEngine{network: dockerIsolated, limits: limits("1", "1", "1", "null")}, wantErr: "process count", wantContainer: true},
		{name: "privileged", engine: fakeEngine{network: dockerIsolated, limits: added(`"Privileged":true`)}, wantErr: "privileged", wantContainer: true},
		{name: "extra capability", engine: fakeEngine{network: dockerIsolated, limits: added(`"CapAdd":["CAP_SYS_ADMIN"]`)}, wantErr: "extra capabilities", wantContainer: true},
		{name: "host device", engine: fakeEngine{network: dockerIsolated, limits: added(`"Devices":[{"PathOnHost":"/dev/sda"}]`)}, wantErr: "devices of the host", wantContainer: true},
		{name: "host processes", engine: fakeEngine{network: dockerIsolated, limits: added(`"PidMode":"host"`)}, wantErr: "shares a namespace", wantContainer: true},
		{name: "another container", engine: fakeEngine{network: dockerIsolated, limits: added(`"IpcMode":"container:abc"`)}, wantErr: "shares a namespace", wantContainer: true},
		{
			name: "host folder", wantErr: `"/home/user" is mounted at "/mnt"`, wantContainer: true,
			engine: fakeEngine{network: dockerIsolated, limits: limitsApplied, extra: `,"Mounts":[{"Type":"volume"},{"Type":"bind","Source":"/home/user","Destination":"/mnt"}]`},
		},
		{
			name: "second network", wantErr: `also connected to the network "bridge"`, wantContainer: true,
			engine: fakeEngine{network: dockerIsolated, limits: limitsApplied, extra: `,"NetworkSettings":{"Networks":{"agentopo-4f8c2a1b":{},"bridge":{}}}`},
		},
		{name: "limits unknown", engine: fakeEngine{network: dockerIsolated, inspectErr: errors.New("daemon down")}, wantErr: "daemon down", wantContainer: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			runner := tc.engine.runner()
			_, err := oci.NewDocker(append(tc.opts, oci.WithRunner(runner))...).Create(t.Context(), testSpec())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Create() error = %v, want containing %q", err, tc.wantErr)
			}
			commands := runner.commands()
			if !slices.Contains(commands, "network rm network-123") || !slices.Contains(commands, "volume rm volume-123") {
				t.Errorf("session network or volume was left behind:\n%s", strings.Join(commands, "\n"))
			}
			if got := slices.Contains(commands, "container rm --force --volumes agentopo-4f8c2a1b"); got != tc.wantContainer {
				t.Errorf("container removed = %t, want %t", got, tc.wantContainer)
			}
		})
	}
}

func TestCreateKeepsHomeDirectory(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ passwd, workspace, want string }{
		"user":                  {"root:x:0:0::/home/agent:/bin/sh\n", "/workspace", "/home/agent"},
		"workspace inside home": {"root:x:0:0::/home/agent:/bin/sh\n", "/home/agent/project", "/home/agent"},
		"home inside workspace": {"root:x:0:0::/home/agent:/bin/sh\n", "/home", ""},
		"system folder":         {"root:x:0:0::/usr/sbin:/bin/sh\n", "/workspace", ""},
		"no home":               {"root:x:0:0::/:/bin/sh\n", "/workspace", ""},
		"option in the name":    {"root:x:0:0::/home/a:ro,z:/bin/sh\n", "/workspace", "/home/a"},
	} {
		runner := fakeEngine{network: dockerIsolated, limits: limitsApplied, passwd: tc.passwd}.runner()
		spec := testSpec()
		spec.WorkspaceContainer = tc.workspace
		info, err := oci.NewDocker(oci.WithRunner(runner)).Create(t.Context(), spec)
		if err != nil || info.Home != tc.want {
			t.Errorf("%s: Create() = %+v, %v; want home %q", name, info, err, tc.want)
		}
		commands := runner.commands()
		last := commands[len(commands)-1]
		for _, command := range commands {
			if strings.HasPrefix(command, "container create") {
				last = command
			}
		}
		if tc.want != "" && !strings.Contains(last, " --volume agentopo-4f8c2a1b-home:"+tc.want+" ") {
			t.Errorf("%s: the home directory is not kept: %s", name, last)
		}
		if tc.want == "" && slices.ContainsFunc(commands, func(c string) bool { return strings.Contains(c, "-home") }) {
			t.Errorf("%s: a volume was made: %q", name, commands)
		}
	}
}

func TestCreateResumesOnlyExistingFiles(t *testing.T) {
	t.Parallel()

	const own = `[{"Labels":{"agentopo.managed":"true","agentopo.session_id":"4f8c2a1b"}}]`
	for name, tc := range map[string]struct {
		volumes string
		wantErr error
	}{
		"kept":            {volumes: own},
		"gone":            {wantErr: runtime.ErrFilesGone},
		"another session": {volumes: strings.Replace(own, "4f8c2a1b", "cafebabe", 1), wantErr: runtime.ErrNotManaged},
		"someone else's":  {volumes: `[{"Labels":null}]`, wantErr: runtime.ErrNotManaged},
	} {
		runner := fakeEngine{network: dockerIsolated, limits: limitsApplied, volumes: tc.volumes}.runner()
		spec := testSpec()
		spec.Resume, spec.Home = true, "/home/agent"
		if _, err := oci.NewDocker(oci.WithRunner(runner)).Create(t.Context(), spec); !errors.Is(err, tc.wantErr) {
			t.Errorf("%s: Create() = %v, want %v", name, err, tc.wantErr)
		}
		for _, command := range runner.commands() {
			if strings.HasPrefix(command, "volume create") || strings.HasPrefix(command, "volume rm") || (tc.wantErr != nil && strings.HasPrefix(command, "container create")) {
				t.Errorf("%s: unexpected %q", name, command)
			}
		}
	}
}

func TestResumeFailureKeepsFiles(t *testing.T) {
	t.Parallel()

	runner := fakeEngine{network: dockerIsolated, limits: limitsApplied, createErr: errors.New("boom"), volumes: `[{"Labels":{"agentopo.managed":"true","agentopo.session_id":"4f8c2a1b"}}]`}.runner()
	spec := testSpec()
	spec.Resume = true
	engine := oci.NewDocker(oci.WithRunner(runner))
	if _, err := engine.Create(t.Context(), spec); err == nil {
		t.Fatal("Create() = nil, want an error")
	}
	if err := engine.Release(t.Context(), "4f8c2a1b"); err != nil {
		t.Errorf("Release() error: %v", err)
	}
	commands := runner.commands()
	if !slices.Contains(commands, "network rm network-123") || slices.ContainsFunc(commands, func(c string) bool { return strings.HasPrefix(c, "volume rm") }) {
		t.Errorf("want the network removed and the files kept:\n%s", strings.Join(commands, "\n"))
	}
}

func TestCreateWithoutNetworkCreatesNone(t *testing.T) {
	t.Parallel()

	runner := fakeEngine{createErr: errors.New("boom")}.runner()
	spec := testSpec()
	spec.NetworkEgress = config.NetworkEgressNone
	if _, err := oci.NewDocker(oci.WithRunner(runner)).Create(t.Context(), spec); err == nil {
		t.Fatal("Create() = nil, want error")
	}
	for _, command := range runner.commands() {
		if strings.HasPrefix(command, "network create") {
			t.Errorf("unexpected network command %q", command)
		}
	}
}

func TestRemoveDeletesSessionNetwork(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		engine  fakeEngine
		wantErr error
		wantRm  bool
	}{
		{name: "with container", engine: fakeEngine{limits: limitsApplied}, wantRm: true},
		{name: "stopped sandbox without a container", engine: fakeEngine{inspectErr: errors.New("no such container")}, wantRm: true},
		{name: "nothing left", engine: fakeEngine{inspectErr: errors.New("no such container"), noNetwork: true}, wantErr: runtime.ErrNotFound},
		{name: "no network", engine: fakeEngine{limits: limitsApplied, noNetwork: true}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			runner := tc.engine.runner()
			if err := oci.NewDocker(oci.WithRunner(runner)).Remove(t.Context(), "agentopo-4f8c2a1b", true); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Remove() error = %v, want %v", err, tc.wantErr)
			}
			commands := runner.commands()
			ls := findCommand(t, commands, "network ls")
			if !strings.Contains(ls, "label=agentopo.managed=true") || !strings.Contains(ls, "label=agentopo.session_id=4f8c2a1b") {
				t.Errorf("network lookup is not limited to this session: %s", ls)
			}
			if got := slices.Contains(commands, "network rm network-123") && slices.Contains(commands, "volume rm volume-123"); got != tc.wantRm {
				t.Errorf("network removed = %t, want %t", got, tc.wantRm)
			}
		})
	}
}

func TestRemoveKeepsNetworkOnAmbiguousFailure(t *testing.T) {
	t.Parallel()

	runner := fakeEngine{inspectErr: errors.New("daemon down")}.runner()
	if err := oci.NewDocker(oci.WithRunner(runner)).Remove(t.Context(), "4f8c2a1b", true); err == nil {
		t.Fatal("Remove() = nil, want error")
	}
	if got := len(runner.calls); got != 1 {
		t.Errorf("Remove() ran %d commands after an ambiguous failure, want only the inspect", got)
	}
}

func TestCreateKeepsOwnProxySettings(t *testing.T) {
	t.Parallel()

	runner := fakeEngine{network: dockerIsolated, limits: limitsApplied}.runner()
	spec := testSpec()
	spec.Env = map[string]string{"HTTPS_PROXY": "http://172.18.0.2:3128"}
	if _, err := oci.NewDocker(oci.WithRunner(runner)).Create(t.Context(), spec); err != nil {
		t.Fatalf("Create() error: %v", err)
	}
	container := findCommand(t, runner.commands(), "container create")
	if !strings.Contains(container, "--env HTTPS_PROXY=http://172.18.0.2:3128 ") || strings.Count(container, "--env HTTPS_PROXY=") != 1 {
		t.Errorf("the session's own proxy is missing:\n%s", container)
	}
}
