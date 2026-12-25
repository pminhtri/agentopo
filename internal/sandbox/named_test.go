package sandbox_test

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agentopo/internal/agent"
	"agentopo/internal/config"
	"agentopo/internal/sandbox"
)

const exampleAgent = `command: [example, start]
resume: [--continue]
version_command: [example, --version]
builder: registry.test/builder:1
install: fetch example@{{version}}
env: {EXAMPLE_MODE: quiet, EXAMPLE_LEVEL: low}
provider: first
hosts: [login.first.test, example.com]
brokered_files: {.example/config: "url={{base_url}}/v1"}
settings:
  - {file: .example/settings.json, keep: [theme]}
`

type namedRun struct {
	*runFixture
	req  sandbox.RunRequest
	info sandbox.AgentInfo
	// version is what the agent on the host prints, or empty when it is not installed.
	version string
}

func newNamedRun(t *testing.T, credentials ...string) *namedRun {
	t.Helper()
	r := &namedRun{runFixture: newCredentialRun(t, credentials...), version: "example 1.2.3"}
	writeDefinition(t, filepath.Join(r.stateDir, agent.UserFolder), "example", exampleAgent)
	r.req = sandbox.RunRequest{Command: []string{"example", "--flag"}, ByName: true, OnAgent: func(info sandbox.AgentInfo) { r.info = info }}
	return r
}

func (r *namedRun) start(t *testing.T) (sandbox.RunResult, error) {
	t.Helper()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".example"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, ".example", "settings.json"), []byte(`{"theme":"dark","token":"SECRET"}`), 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	mgr := r.manager()
	sandbox.WithHost(func() (string, error) { return home, nil }, func(context.Context, []string) ([]byte, error) {
		if r.version == "" {
			return nil, errors.New("not installed")
		}
		return []byte(r.version), nil
	})(mgr)
	r.req.Config = r.cfg
	return mgr.Run(t.Context(), r.req)
}

func TestNamedAgentUsesBrokeredKey(t *testing.T) {
	t.Parallel()

	r := newNamedRun(t, "first")
	r.cfg.Env = map[string]string{"EXAMPLE_LEVEL": "high"}
	res, err := r.start(t)
	if err != nil || res.CleanupErr != nil {
		t.Fatalf("Run() = %+v, %v", res, err)
	}
	if a := r.rt.agent; a.Name != "example" || a.Version != "1.2.3" || a.Base != "agent:latest" || a.Builder != "registry.test/builder:1" || a.Install != "fetch example@1.2.3" || a.Fresh {
		t.Errorf("image request = %+v", a)
	}
	spec := r.rt.spec
	if spec.Image != "image-with-agent" || !slices.Equal(spec.Command, []string{"example", "start", "--flag"}) || spec.Env["EXAMPLE_MODE"] != "quiet" || spec.Env["EXAMPLE_LEVEL"] != "high" {
		t.Errorf("sandbox = %+v", spec)
	}
	want := map[string]string{
		".example/ 1000 700": "", ".example/config 1000 600": "url=http://172.18.0.2:3129/v1", ".example/settings.json 1000 600": "{\n  \"theme\": \"dark\"\n}\n",
	}
	if !maps.Equal(r.rt.files, want) || !r.rt.called("copy to /home/agent") {
		t.Errorf("files = %q, want %q", r.rt.files, want)
	}
	if !r.info.Brokered || !r.info.Matched || len(r.info.AddedHosts) != 0 || len(r.rt.proxyConfig.AllowDomains) != 0 {
		t.Errorf("info = %+v, allowed domains = %q; want no direct way out", r.info, r.rt.proxyConfig.AllowDomains)
	}
	if prepared, created := slices.Index(r.rt.calls, "prepare agent"), slices.Index(r.rt.calls, "create"); prepared < 0 || created < prepared {
		t.Errorf("calls = %q", r.rt.calls)
	}
	if events := r.events(t, res.SessionID); events[0].Agent != "example" {
		t.Errorf("agent = %q in the log", events[0].Agent)
	}
	if len(r.cfg.Env) != 1 {
		t.Errorf("the caller's configuration was changed: %v", r.cfg.Env)
	}
}

func TestNamedAgentThatLogsInMayReachItsHosts(t *testing.T) {
	t.Parallel()

	r := newNamedRun(t)
	r.version = ""
	r.cfg.Network.AllowDomains = []string{"example.com"}
	if _, err := r.start(t); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if r.info.Brokered || r.info.Matched || r.rt.agent.Version != agent.Latest || !slices.Equal(r.info.AddedHosts, []string{"login.first.test"}) {
		t.Errorf("info = %+v, version %q", r.info, r.rt.agent.Version)
	}
	if got := r.rt.proxyConfig.AllowDomains; !slices.Equal(got, []string{"example.com", "login.first.test"}) {
		t.Errorf("allowed domains = %q", got)
	}
	if _, ok := r.rt.files[".example/config 1000 600"]; ok || len(r.cfg.Network.AllowDomains) != 1 {
		t.Errorf("files = %q, configured domains = %q; want the broker's file left out and the configuration unchanged", r.rt.files, r.cfg.Network.AllowDomains)
	}
}

func TestNamedAgentUpdate(t *testing.T) {
	t.Parallel()

	r := newNamedRun(t, "first")
	r.req.Update = true
	if _, err := r.start(t); err != nil || !r.rt.agent.Fresh || r.rt.agent.Version != agent.Latest || r.info.Matched {
		t.Errorf("image request = %+v, %v; want a fresh image with the newest version", r.rt.agent, err)
	}
}

func TestCommandsAreNotTakenForAgents(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*sandbox.RunRequest){
		"after a dash":  func(req *sandbox.RunRequest) { req.ByName = false },
		"unknown agent": func(req *sandbox.RunRequest) { req.Command = []string{"bash"} },
	} {
		r := newNamedRun(t)
		change(&r.req)
		if _, err := r.start(t); err != nil {
			t.Errorf("%s: Run() error: %v", name, err)
		}
		if r.rt.called("prepare agent") || r.rt.spec.Image != "agent:latest" || !slices.Equal(r.rt.spec.Command, r.req.Command) {
			t.Errorf("%s: image %q, command %q, calls %q", name, r.rt.spec.Image, r.rt.spec.Command, r.rt.calls)
		}
	}
}

func TestNamedAgentFailures(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(*namedRun)
		want   string
	}{
		"no network":     {func(r *namedRun) { r.cfg.Network.Egress = config.NetworkEgressNone }, "network.egress"},
		"update unknown": {func(r *namedRun) { r.req.Update, r.req.Command = true, []string{"absent"} }, "known: "},
		"build fails":    {func(r *namedRun) { r.rt.agentErr = errors.New("no such version") }, "no such version"},
		"broken catalog": {func(r *namedRun) {
			writeDefinition(t, filepath.Join(r.stateDir, agent.UserFolder), "broken", "command: 1")
		}, "broken.yaml"},
		"missing key": {func(r *namedRun) {
			r.cfg.Credentials = []string{"first"}
			r.lookupEnv = func(string) (string, bool) { return "", false }
		}, "FIRST_KEY"},
		"key visible to user": {func(r *namedRun) {
			r.cfg.Credentials = []string{"first"}
			r.cfg.Env = map[string]string{"FIRST_KEY": "x"}
		}, "remove FIRST_KEY"},
	} {
		r := newNamedRun(t)
		tc.change(r)
		if _, err := r.start(t); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Run() error = %v, want %q", name, err, tc.want)
		}
		if r.rt.called("create") {
			t.Errorf("%s: a sandbox was created", name)
		}
	}
}
