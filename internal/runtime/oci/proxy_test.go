package oci_test

import (
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"agentopo/internal/runtime"
	"agentopo/internal/runtime/oci"
)

const proxyLimits = `{"Memory":134217728,"MemorySwap":134217728,"NanoCpus":1000000000,"PidsLimit":128}`

func proxyRunner(limits string, connectErr error) *fakeRunner {
	return &fakeRunner{
		onOutput: func(args []string) ([]byte, error) {
			switch strings.Join(args[:2], " ") {
			case "network inspect":
				return []byte(dockerIsolated), nil
			case "network connect":
				return nil, connectErr
			case "image inspect":
				return nil, errors.New("no such image")
			case "container ls", "network ls":
				return []byte(args[0] + "-id\n"), nil
			case "container inspect":
				return []byte(`[{"Name":"/agentopo-4f8c2a1b-proxy","State":{"Status":"running"},"Config":{"Labels":{"agentopo.managed":"true"}},"HostConfig":` + limits + `,
					"NetworkSettings":{"Networks":{"bridge":{"IPAddress":"172.17.0.9"},"agentopo-4f8c2a1b":{"IPAddress":"172.18.0.2"}}}}]`), nil
			default:
				return nil, nil
			}
		},
		onAttach: func(_ []string, streams runtime.IOStreams) error {
			_, err := io.Copy(io.Discard, streams.Stdin)
			return err
		},
	}
}

func TestPrepareProxyLocksItDown(t *testing.T) {
	t.Parallel()

	runner := proxyRunner(proxyLimits, nil)
	engine := oci.NewDocker(oci.WithRunner(runner), oci.WithSandboxRuntime("gv"))
	if err := engine.PrepareProxy(t.Context(), "4f8c2a1b", []byte("program")); err != nil {
		t.Fatalf("PrepareProxy() error: %v", err)
	}
	commands := runner.commands()
	create := findCommand(t, commands, "container create")
	for _, want := range []string{
		"--network bridge", "--sysctl net.ipv4.ip_forward=0", "--user 65534:65534", "--read-only", "--cap-drop ALL", "no-new-privileges:true",
		"--memory 128m --memory-swap 128m", "--rm", "--label agentopo.proxy_for=4f8c2a1b", "--entrypoint /sentinel agentopo-proxy:",
	} {
		if !strings.Contains(create, want) {
			t.Errorf("proxy args missing %q in:\n%s", want, create)
		}
	}
	if !slices.Contains(commands, "network connect agentopo-4f8c2a1b agentopo-4f8c2a1b-proxy") {
		t.Errorf("the proxy did not join the sandbox network:\n%s", strings.Join(commands, "\n"))
	}
	if ip, err := engine.ProxyAddress(t.Context(), "4f8c2a1b"); err != nil || ip != "172.18.0.2" {
		t.Errorf("ProxyAddress() = %q, %v; want the address on the sandbox network", ip, err)
	}
}

func TestPrepareProxyCleansUpInOrder(t *testing.T) {
	t.Parallel()

	for name, runner := range map[string]*fakeRunner{
		"connect fails": proxyRunner(proxyLimits, errors.New("connect failed")),
		"limit dropped": proxyRunner(strings.Replace(proxyLimits, `"MemorySwap":134217728`, `"MemorySwap":-1`, 1), nil),
	} {
		assertProxyRemoved(t, name, runner)
	}
}

func assertProxyRemoved(t *testing.T, name string, runner *fakeRunner) {
	t.Helper()
	if err := oci.NewDocker(oci.WithRunner(runner)).PrepareProxy(t.Context(), "4f8c2a1b", nil); err == nil {
		t.Fatalf("%s: PrepareProxy() = nil, want error", name)
	}
	commands := runner.commands()
	proxy, network := slices.Index(commands, "container rm --force container-id"), slices.Index(commands, "network rm network-id")
	if proxy < 0 || network < proxy {
		t.Errorf("%s: the proxy must be removed before its network:\n%s", name, strings.Join(commands, "\n"))
	}
}

func TestCreateReusesProxyNetwork(t *testing.T) {
	t.Parallel()

	runner := fakeEngine{network: dockerIsolated, limits: limitsApplied}.runner()
	spec := testSpec()
	spec.NetworkReady = true
	if _, err := oci.NewDocker(oci.WithRunner(runner)).Create(t.Context(), spec); err != nil {
		t.Fatalf("Create() error: %v", err)
	}
	if slices.ContainsFunc(runner.commands(), func(c string) bool { return strings.HasPrefix(c, "network create") }) {
		t.Error("Create() made a second network")
	}
	if create := findCommand(t, runner.commands(), "container create"); !strings.Contains(create, "--network agentopo-4f8c2a1b") {
		t.Errorf("the sandbox did not join the proxy's network: %s", create)
	}
}

func TestListHidesProxies(t *testing.T) {
	t.Parallel()

	engine := oci.NewDocker(oci.WithRunner(&fakeRunner{onOutput: func(args []string) ([]byte, error) {
		if args[1] == "ls" {
			return []byte("a\nb\n"), nil
		}
		return []byte(`[{"Name":"/agentopo-aaaa","Config":{"Labels":{"agentopo.managed":"true","agentopo.session_id":"aaaa"}}},
			{"Name":"/agentopo-aaaa-proxy","Config":{"Labels":{"agentopo.managed":"true","agentopo.proxy_for":"aaaa"}}}]`), nil
	}}))
	got, err := engine.List(t.Context(), true)
	if err != nil || len(got) != 1 || got[0].SessionID != "aaaa" {
		t.Errorf("List() = %+v, %v; want only the sandbox", got, err)
	}
}
