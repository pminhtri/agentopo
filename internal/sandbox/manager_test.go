package sandbox_test

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agentopo/internal/audit"
	"agentopo/internal/config"
	"agentopo/internal/hostgroup"
	"agentopo/internal/provider"
	"agentopo/internal/runtime"
	"agentopo/internal/sandbox"
	"agentopo/internal/sentinel"
)

// fakeRuntime keeps the workspace archive it receives and returns it with extra files.
type fakeRuntime struct {
	mu       sync.Mutex
	calls    []string
	spec     runtime.SandboxSpec
	received []byte
	killed   chan struct{}
	kill     sync.Once

	user       string
	exitCode   int
	addFiles   map[string]string
	run        func(ctx context.Context) // replaces the agent
	running    []runtime.SandboxInfo
	statsErr   map[string]error
	createErr  error
	ownerErr   error
	copyInErr  error
	onCopyIn   func(sessionID string)
	copyOutErr error
	attachErr  error
	stopErr    error
	// stopTooEarly makes Stop do nothing, as for a container that has not started yet.
	stopTooEarly bool
	// earlyStops is how many times Stop does nothing before it works.
	earlyStops int
	removeErr  error

	proxyConfig sentinel.ProxyConfig
	proxyErr    error
	proxyDies   bool

	agent    runtime.AgentImage
	agentErr error
	files    map[string]string

	startsLate bool
	execErr    error
	script     string
}

func (f *fakeRuntime) call(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name)
}

func (f *fakeRuntime) called(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.calls, name)
}

func (f *fakeRuntime) Name() string { return "fake" }

func (f *fakeRuntime) Create(_ context.Context, spec runtime.SandboxSpec) (runtime.SandboxInfo, error) {
	f.call("create")
	f.spec = spec
	f.killed, f.kill = make(chan struct{}), sync.Once{}
	return runtime.SandboxInfo{SessionID: spec.SessionID, ContainerID: "container-id", Home: "/home/agent"}, f.createErr
}

func (f *fakeRuntime) Owner(context.Context, string) (runtime.Owner, error) {
	return runtime.Owner{Name: f.user, UID: 1000, GID: 1000, Home: "/home/agent"}, f.ownerErr
}

func (f *fakeRuntime) CopyIn(_ context.Context, id string, _ runtime.Owner, archive io.Reader) error {
	f.call("copy in")
	if f.onCopyIn != nil {
		f.onCopyIn(id)
	}
	if f.copyInErr != nil {
		return f.copyInErr
	}
	data, err := io.ReadAll(archive)
	f.received = data
	return err
}

func (f *fakeRuntime) CopyOut(_ context.Context, _ string, w io.Writer) error {
	f.call("copy out")
	if f.copyOutErr != nil {
		return f.copyOutErr
	}
	tw := tar.NewWriter(w)
	tr := tar.NewReader(bytes.NewReader(f.received))
	for {
		hdr, err := tr.Next()
		if err != nil {
			break
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return err
		}
	}
	for name, data := range f.addFiles {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(data))}); err != nil {
			return err
		}
		if _, err := io.WriteString(tw, data); err != nil {
			return err
		}
	}
	return tw.Close()
}

func (f *fakeRuntime) Attach(ctx context.Context, _ string, _ runtime.IOStreams) (int, error) {
	f.call("attach")
	if f.run != nil {
		f.run(ctx)
	}
	return f.exitCode, f.attachErr
}

func (f *fakeRuntime) List(context.Context, bool) ([]runtime.SandboxInfo, error) {
	return f.running, nil
}

func (f *fakeRuntime) Stats(_ context.Context, id string) (runtime.SandboxStats, error) {
	return runtime.SandboxStats{SessionID: id, PIDs: 3}, f.statsErr[id]
}

func (f *fakeRuntime) Stop(context.Context, string) error {
	f.call("stop")
	if f.earlyStops > 0 {
		f.earlyStops--
		return nil
	}
	if f.stopErr == nil && f.killed != nil && !f.stopTooEarly {
		f.kill.Do(func() { close(f.killed) })
	}
	return f.stopErr
}

func (f *fakeRuntime) Kill(context.Context, string) error {
	f.call("kill")
	f.kill.Do(func() { close(f.killed) })
	return nil
}

// Exec keeps the script that prepares the SSH server, and echoes what SSH clients send.
func (f *fakeRuntime) Exec(_ context.Context, _ string, streams runtime.IOStreams, command ...string) error {
	f.call("exec " + strings.Join(command, " "))
	if command[0] != "sh" {
		_, err := io.Copy(streams.Stdout, streams.Stdin)
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startsLate {
		f.startsLate = false
		return runtime.ErrNotRunning
	}
	data, err := io.ReadAll(streams.Stdin)
	f.script = string(data)
	return errors.Join(err, f.execErr)
}

func (f *fakeRuntime) PrepareAgent(_ context.Context, agent runtime.AgentImage) (string, error) {
	f.call("prepare agent")
	f.agent = agent
	return "image-with-agent", f.agentErr
}

func (f *fakeRuntime) CopyTo(_ context.Context, _, folder string, archive io.Reader) error {
	f.call("copy to " + folder)
	f.files = map[string]string{}
	tr := tar.NewReader(archive)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		f.files[fmt.Sprintf("%s %d %o", hdr.Name, hdr.Uid, hdr.Mode)] = string(data)
	}
}

func (f *fakeRuntime) PrepareProxy(_ context.Context, _ string, program []byte) error {
	f.call("prepare proxy " + string(program))
	return f.proxyErr
}

func (f *fakeRuntime) ProxyAddress(context.Context, string) (string, error) { return "172.18.0.2", nil }

// ServeProxy reports one allowed connection and ends when its input closes.
func (f *fakeRuntime) ServeProxy(_ context.Context, _ string, streams runtime.IOStreams) error {
	in := bufio.NewReader(streams.Stdin)
	line, err := in.ReadBytes('\n')
	if err != nil {
		return err
	}
	if err := json.Unmarshal(line, &f.proxyConfig); err != nil {
		return err
	}
	now := time.Now().UTC()
	event, err := audit.EncodeProxy(audit.Event{Time: now, LastTime: now, Kind: audit.KindNetConnect, Host: "api.example.com", Port: "443", Outcome: audit.OutcomeOK, Count: 1})
	if err != nil {
		return err
	}
	if _, err := io.WriteString(streams.Stdout, readyLine+string(event)); err != nil || f.proxyDies {
		return err
	}
	_, _ = io.Copy(io.Discard, in)
	f.call("proxy closed")
	_, err = io.WriteString(streams.Stdout, `{"end":true}`+"\n")
	return err
}

func (f *fakeRuntime) Remove(context.Context, string, bool) error {
	f.call("remove")
	return f.removeErr
}

// Release keeps received, which plays the files of the sandbox.
func (f *fakeRuntime) Release(context.Context, string) error {
	f.call("release")
	return nil
}

// monitorFunc plays sentinel; attempt counts the connections of one session.
type monitorFunc func(ctx context.Context, attempt int, req sentinel.Request, out io.Writer) error

type fakeMonitor struct {
	mu       sync.Mutex
	requests []sentinel.Request
	watch    monitorFunc
}

func (m *fakeMonitor) Watch(ctx context.Context, req sentinel.Request, out io.Writer) error {
	m.mu.Lock()
	m.requests = append(m.requests, req)
	attempt := len(m.requests)
	m.mu.Unlock()
	return m.watch(ctx, attempt, req, out)
}

const readyLine = `{"ready":true}` + "\n"

func accessLine(t *testing.T, seq uint64, path string) string {
	t.Helper()
	now := time.Now().UTC()
	e := audit.Event{SrcSeq: seq, Time: now, LastTime: now, Kind: audit.KindFileAccess, Op: audit.OpRead, Outcome: audit.OutcomeOK, Zone: audit.ZoneWorkspace, Count: 1}
	e.SetPath(path)
	line, err := audit.EncodeSource(e)
	if err != nil {
		t.Fatalf("encode event: %v", err)
	}
	return string(line)
}

// healthyMonitor streams one event and ends with the sandbox.
func healthyMonitor(t *testing.T) *fakeMonitor {
	return &fakeMonitor{watch: func(_ context.Context, _ int, _ sentinel.Request, out io.Writer) error {
		_, err := io.WriteString(out, readyLine+accessLine(t, 1, "/workspace/seen"))
		return err
	}}
}

type runFixture struct {
	rt       *fakeRuntime
	monitor  *fakeMonitor
	cfg      config.Config
	stateDir string
	keep     bool

	lookupEnv func(string) (string, bool)
}

func newRun(t *testing.T, rt *fakeRuntime, monitor *fakeMonitor) *runFixture {
	t.Helper()
	cfg := config.Default()
	cfg.Image = "agent:latest"
	cfg.Workspace.Host = t.TempDir()
	for name, data := range map[string]string{"notes.txt": "original", ".env": "SECRET"} {
		if err := os.WriteFile(filepath.Join(cfg.Workspace.Host, name), []byte(data), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	rt.user = "agent"
	return &runFixture{rt: rt, monitor: monitor, cfg: cfg, stateDir: t.TempDir()}
}

func (r *runFixture) run(ctx context.Context, t *testing.T) (sandbox.RunResult, error) {
	t.Helper()
	return r.manager().Run(ctx, sandbox.RunRequest{Config: r.cfg, Command: []string{"/usr/bin/example-agent"}, Keep: r.keep})
}

func (r *runFixture) manager() *sandbox.Manager {
	opts := []sandbox.Option{sandbox.WithLookupEnv(r.lookupEnv), sandbox.WithStateDir(r.stateDir), sandbox.WithProxyProgram(func() ([]byte, error) { return []byte("program"), nil })}
	if r.monitor != nil {
		opts = append(opts, sandbox.WithMonitor(r.monitor))
	}
	return sandbox.NewManager(r.rt, opts...)
}

func (r *runFixture) events(t *testing.T, id string) []audit.Event {
	t.Helper()
	return liveEnv{stateDir: r.stateDir}.events(t, id)
}

func kinds(events []audit.Event) string {
	out := make([]string, 0, len(events))
	for _, e := range events {
		name := string(e.Kind)
		if e.Reason != "" {
			name += ":" + string(e.Reason)
		}
		out = append(out, name)
	}
	return strings.Join(out, " ")
}

func TestRunRecordsAndCollects(t *testing.T) {
	t.Parallel()

	r := newRun(t, &fakeRuntime{exitCode: 7, addFiles: map[string]string{"made.txt": "made"}}, healthyMonitor(t))
	r.rt.run = func(context.Context) {
		if len(r.monitor.requests) != 1 {
			t.Error("the agent started before sentinel accepted it")
		}
	}
	res, err := r.run(t.Context(), t)
	if err != nil || res.CleanupErr != nil || res.ExitCode != 7 || !res.Recorded {
		t.Fatalf("Run() = %+v, %v", res, err)
	}

	if bytes.Contains(r.rt.received, []byte("SECRET")) || !slices.Equal(res.Withheld, []string{".env"}) {
		t.Errorf("a withheld file entered the sandbox, or was not reported: %q", res.Withheld)
	}
	if got, err := os.ReadFile(filepath.Join(res.Changes.Dir, "files", "made.txt")); err != nil || string(got) != "made" {
		t.Errorf("collected file = %q, %v", got, err)
	}
	req := r.monitor.requests[0]
	if req.Container != "container-id" || req.Workspace != "/workspace" || req.Home != "/home/agent" || !slices.Contains(req.DenyRead, "**/.env") {
		t.Errorf("sentinel request = %+v", req)
	}
	if !r.rt.called("remove") {
		t.Error("the sandbox was not removed")
	}

	events := r.events(t, res.SessionID)
	if got, want := kinds(events), "session.start file.access file.change session.end"; got != want {
		t.Fatalf("events = %s, want %s", got, want)
	}
	if events[0].Agent != "example-agent" || events[0].Coverage != audit.CoverageFull || events[2].Path != "/workspace/made.txt" ||
		events[3].Result != audit.ResultFailure || *events[3].ExitCode != 7 {
		t.Errorf("events = %+v", events)
	}
}

func TestRunRefusesUnmonitoredAgent(t *testing.T) {
	t.Parallel()

	refuse := func(context.Context, int, sentinel.Request, io.Writer) error { return errors.New("sentinel is down") }
	for name, monitor := range map[string]*fakeMonitor{"no monitor": nil, "monitor refuses": {watch: refuse}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRun(t, &fakeRuntime{}, monitor)
			if _, err := r.run(t.Context(), t); err == nil {
				t.Error("Run() = nil, want error")
			}
			if r.rt.called("attach") || !r.rt.called("remove") {
				t.Errorf("calls = %q, want the sandbox removed without starting", r.rt.calls)
			}
		})
	}

	t.Run("audit off", func(t *testing.T) {
		t.Parallel()
		r := newRun(t, &fakeRuntime{}, nil)
		r.cfg.FS.Audit = false
		if res, err := r.run(t.Context(), t); err != nil || res.Recorded {
			t.Errorf("Run() = %+v, %v; want a run without a log", res, err)
		}
	})

	t.Run("plain container", func(t *testing.T) {
		t.Parallel()
		r := newRun(t, &fakeRuntime{addFiles: map[string]string{"x": "x"}}, nil)
		r.cfg.Isolation = config.IsolationContainer
		res, err := r.run(t.Context(), t)
		if err != nil {
			t.Fatalf("Run() error: %v", err)
		}
		events := r.events(t, res.SessionID)
		if got, want := kinds(events), "session.start file.change session.end"; got != want || events[0].Coverage != audit.CoverageReduced {
			t.Errorf("events = %s with coverage %q, want %s and reduced", got, events[0].Coverage, want)
		}
	})
}

func TestRunStopsAgentWhenMonitoringIsLost(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		watch monitorFunc
	}{
		{"sentinel gone", func(_ context.Context, attempt int, _ sentinel.Request, out io.Writer) error {
			if attempt == 1 {
				_, _ = io.WriteString(out, readyLine)
			}
			return errors.New("connection refused")
		}},
		{"stream ends while the agent runs", func(_ context.Context, _ int, _ sentinel.Request, out io.Writer) error {
			_, err := io.WriteString(out, readyLine)
			return err
		}},
		{"sentinel hangs after a loss", func(ctx context.Context, attempt int, _ sentinel.Request, out io.Writer) error {
			if attempt == 1 {
				_, _ = io.WriteString(out, readyLine)
				return errors.New("connection reset")
			}
			<-ctx.Done()
			return ctx.Err()
		}},
		{"invalid events", func(ctx context.Context, _ int, _ sentinel.Request, out io.Writer) error {
			_, err := io.WriteString(out, readyLine+"{}\n")
			<-ctx.Done()
			return err
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRun(t, &fakeRuntime{addFiles: map[string]string{"partial": "x"}}, &fakeMonitor{watch: tc.watch})
			r.rt.run = func(context.Context) {
				select {
				case <-r.rt.killed:
				case <-time.After(30 * time.Second):
					t.Error("the agent kept running without monitoring")
				}
			}
			res, err := r.run(t.Context(), t)
			if !errors.Is(err, sandbox.ErrMonitoringLost) || !r.rt.called("kill") {
				t.Fatalf("Run() error = %v, calls %q", err, r.rt.calls)
			}
			if res.Changes.Dir == "" {
				t.Error("work from before the loss was not collected")
			}
			events := r.events(t, res.SessionID)
			if got := kinds(events); !strings.HasSuffix(got, "audit.gap:monitor_lost session.end") || events[len(events)-1].Result != audit.ResultError {
				t.Errorf("events = %s, want the loss and an error at the end", got)
			}
		})
	}
}

// The stream of a short session can end before agentopo has noticed that it began.
func TestStreamMayEndAtOnce(t *testing.T) {
	t.Parallel()

	for _, cause := range []error{nil, errors.New("connection reset")} {
		for range 50 {
			if err := sandbox.AwaitEndedStream(t.Context(), cause); err != nil {
				t.Fatalf("after a stream that ended with %v: %v", cause, err)
			}
		}
	}
}

func TestRunSurvivesShortInterruption(t *testing.T) {
	t.Parallel()

	reconnected := make(chan struct{})
	monitor := &fakeMonitor{watch: func(_ context.Context, attempt int, req sentinel.Request, out io.Writer) error {
		switch attempt {
		case 1:
			_, _ = io.WriteString(out, readyLine+accessLine(t, 1, "/workspace/one"))
			return errors.New("connection reset")
		case 2:
			return errors.New("still down")
		default:
			if req.After != 1 || !req.Resume {
				return fmt.Errorf("resumed after %d (resume %t), want 1", req.After, req.Resume)
			}
			_, err := io.WriteString(out, readyLine+accessLine(t, 2, "/workspace/two"))
			close(reconnected)
			return err
		}
	}}
	r := newRun(t, &fakeRuntime{}, monitor)
	r.rt.run = func(context.Context) { <-reconnected }
	res, err := r.run(t.Context(), t)
	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if got, want := kinds(r.events(t, res.SessionID)), "session.start file.access file.access session.end"; got != want {
		t.Errorf("events = %s, want %s", got, want)
	}
}

func TestRunConnectsThroughProxy(t *testing.T) {
	t.Parallel()

	r := newRun(t, &fakeRuntime{}, healthyMonitor(t))
	r.cfg.Network.AllowDomains = []string{"api.example.com"}
	r.cfg.Env = map[string]string{"HTTPS_PROXY": "http://hostile.test", "KEEP": "1"}
	res, err := r.run(t.Context(), t)
	if err != nil || res.CleanupErr != nil {
		t.Fatalf("Run() = %+v, %v", res, err)
	}
	if want := []string{"prepare proxy program", "create"}; !slices.Equal(r.rt.calls[:2], want) {
		t.Errorf("calls = %q, want the proxy before the sandbox", r.rt.calls)
	}
	if stop, closed := slices.Index(r.rt.calls, "stop"), slices.Index(r.rt.calls, "proxy closed"); closed < 0 || closed < stop {
		t.Errorf("calls = %q, want the proxy closed after the sandbox stopped", r.rt.calls)
	}
	env := r.rt.spec.Env
	if env["HTTPS_PROXY"] != "http://172.18.0.2:3128" || env["https_proxy"] != env["HTTPS_PROXY"] || env["KEEP"] != "1" || !r.rt.spec.NetworkReady {
		t.Errorf("sandbox environment = %v", env)
	}
	if r.rt.proxyConfig.Listen != "172.18.0.2:3128" || !slices.Equal(r.rt.proxyConfig.AllowDomains, r.cfg.Network.AllowDomains) {
		t.Errorf("proxy config = %+v", r.rt.proxyConfig)
	}
	if got := kinds(r.events(t, res.SessionID)); !strings.HasPrefix(got, "session.start") || !strings.Contains(got, "net.connect") {
		t.Errorf("events = %s, want the connection", got)
	}
}

func TestRunAllowsHostGroups(t *testing.T) {
	t.Parallel()

	r := newRun(t, &fakeRuntime{}, healthyMonitor(t))
	r.keep = true
	writeDefinition(t, filepath.Join(r.stateDir, hostgroup.UserFolder), "own", "hosts: [packages.example.com]\n")
	r.cfg.Network.AllowDomains, r.cfg.Network.AllowGroups = []string{"api.example.com"}, []string{"own"}
	res, err := r.run(t.Context(), t)
	if err != nil || res.CleanupErr != nil {
		t.Fatalf("Run() = %+v, %v", res, err)
	}
	if got := r.rt.proxyConfig; got.AllowAll || !slices.Equal(got.AllowDomains, []string{"api.example.com", "packages.example.com"}) {
		t.Errorf("proxy config = %+v", got)
	}

	// The session follows the group, not the hosts that it had at first.
	writeDefinition(t, filepath.Join(r.stateDir, hostgroup.UserFolder), "own", "hosts: [mirror.example.com]\n")
	if _, err := r.resume(t, res.SessionID); err != nil {
		t.Fatalf("Resume() error: %v", err)
	}
	if got := r.rt.proxyConfig.AllowDomains; !slices.Equal(got, []string{"api.example.com", "mirror.example.com"}) {
		t.Errorf("allowed domains after a change = %q", got)
	}

	r.rt.calls = nil
	r.cfg.Network.AllowGroups = []string{"absent"}
	if _, err := r.run(t.Context(), t); err == nil || !strings.Contains(err.Error(), "unknown host group") || len(r.rt.calls) != 0 {
		t.Errorf("Run() with an unknown group = %v, calls %q", err, r.rt.calls)
	}
}

func TestEveryHostIsAllowedForOneRunOnly(t *testing.T) {
	t.Parallel()

	r := newCredentialRun(t, "first")
	r.keep = true
	r.cfg.Network.AllowAll = true
	res, err := r.run(t.Context(), t)
	if err != nil || res.CleanupErr != nil {
		t.Fatalf("Run() = %+v, %v", res, err)
	}
	if got := r.rt.proxyConfig; !got.AllowAll || len(got.Brokers) != 1 {
		t.Errorf("proxy config = %+v, want every host and the broker", got)
	}
	r.rt.proxyConfig = sentinel.ProxyConfig{}
	if _, err := r.resume(t, res.SessionID); err != nil {
		t.Fatalf("Resume() error: %v", err)
	}
	if r.rt.proxyConfig.AllowAll {
		t.Error("a resumed session kept a permission that was given for one run")
	}
}

func exampleProviders() map[string]string {
	return map[string]string{
		"first": `
key_env: FIRST_KEY
host: api.first.test
header: X-Api-Key
allow: [POST /v1/run]
env: {FIRST_URL: "{{base_url}}", FIRST_TOKEN: "{{placeholder}}"}
`,
		"second": `
key_env: SECOND_KEY
host: api.second.test
header: Authorization
scheme: Bearer
allow: [POST /v1/run]
env: {SECOND_URL: "{{base_url}}/v1"}
`,
		"clash": `
key_env: FIRST_KEY
host: api.clash.test
header: X-Api-Key
allow: [POST /v1/run]
env: {FIRST_URL: "{{base_url}}"}
`,
	}
}

func writeDefinition(t *testing.T, folder, name, content string) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(folder, 0o750), os.WriteFile(filepath.Join(folder, name+".yaml"), []byte(content), 0o600)); err != nil {
		t.Fatalf("write definition: %v", err)
	}
}

// newCredentialRun defines its own providers, because nothing in this package may depend on a particular one.
func newCredentialRun(t *testing.T, names ...string) *runFixture {
	t.Helper()
	r := newRun(t, &fakeRuntime{}, healthyMonitor(t))
	for name, content := range exampleProviders() {
		writeDefinition(t, filepath.Join(r.stateDir, provider.UserFolder), name, content)
	}
	r.cfg.Credentials = names
	r.lookupEnv = func(name string) (string, bool) { return "real-" + name, strings.HasSuffix(name, "_KEY") }
	return r
}

func TestRunHidesKeysFromSandbox(t *testing.T) {
	t.Parallel()

	r := newCredentialRun(t, "first", "second")
	r.cfg.Network.AllowDomains = []string{"API.first.test.", "example.com", "api.second.test"}
	res, err := r.run(t.Context(), t)
	if err != nil || res.CleanupErr != nil {
		t.Fatalf("Run() = %+v, %v", res, err)
	}

	proxy := r.rt.proxyConfig
	if len(proxy.Brokers) != 2 {
		t.Fatalf("brokers = %+v, want one for each provider", proxy.Brokers)
	}
	first, second := proxy.Brokers[0], proxy.Brokers[1]
	if first.Listen != "172.18.0.2:3129" || first.Upstream.Host != "api.first.test" || first.Key != "real-FIRST_KEY" ||
		second.Listen != "172.18.0.2:3130" || second.Upstream.Scheme != "Bearer" || second.Key != "real-SECOND_KEY" {
		t.Errorf("brokers = %+v", proxy.Brokers)
	}
	if !slices.Equal(proxy.AllowDomains, []string{"example.com"}) {
		t.Errorf("allowed domains = %q, want no direct way to a brokered host", proxy.AllowDomains)
	}
	env := r.rt.spec.Env
	if env["FIRST_URL"] != "http://172.18.0.2:3129" || env["SECOND_URL"] != "http://172.18.0.2:3130/v1" || env["FIRST_TOKEN"] == "" || !strings.Contains(env["NO_PROXY"], "172.18.0.2") {
		t.Errorf("sandbox environment = %v", env)
	}
	if strings.Contains(fmt.Sprintf("%+v", r.rt.spec), "real-") {
		t.Error("a key is part of the sandbox settings")
	}
	err = filepath.WalkDir(r.stateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if bytes.Contains(data, []byte("real-")) {
			t.Errorf("a key was written to %s", path)
		}
		return err
	})
	if err != nil {
		t.Fatalf("walk state dir: %v", err)
	}
}

func TestRunChecksCredentialsBeforeAnythingStarts(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		credentials []string
		env         map[string]string
		noKey       bool
		want        string
	}{
		"missing key":        {credentials: []string{"first"}, noKey: true, want: "FIRST_KEY"},
		"unknown provider":   {credentials: []string{"absent"}, want: "unknown provider"},
		"key visible in env": {credentials: []string{"first"}, env: map[string]string{"FIRST_KEY": "x"}, want: "remove FIRST_KEY"},
		"address replaced":   {credentials: []string{"first"}, env: map[string]string{"FIRST_URL": "x"}, want: "remove FIRST_URL"},
		"same variable":      {credentials: []string{"first", "clash"}, want: "both set FIRST_URL"},
	} {
		r := newCredentialRun(t, tc.credentials...)
		r.cfg.Env = tc.env
		if tc.noKey {
			r.lookupEnv = func(string) (string, bool) { return "", false }
		}
		if _, err := r.run(t.Context(), t); err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "real-") {
			t.Errorf("%s: Run() error = %v, want %q", name, err, tc.want)
		}
		if len(r.rt.calls) != 0 {
			t.Errorf("%s: calls = %q, want none", name, r.rt.calls)
		}
	}
}

func TestRunReportsLostProxy(t *testing.T) {
	t.Parallel()

	r := newRun(t, &fakeRuntime{proxyDies: true}, healthyMonitor(t))
	r.cfg.Network.AllowDomains = []string{"api.example.com"}
	res, err := r.run(t.Context(), t)
	if err != nil || res.CleanupErr == nil || !strings.Contains(res.CleanupErr.Error(), "connection records may be missing") {
		t.Errorf("Run() = %+v, %v", res, err)
	}
	if got := kinds(r.events(t, res.SessionID)); !strings.Contains(got, "audit.gap:proxy_lost") {
		t.Errorf("events = %s, want the gap", got)
	}
}

func TestRunLeavesNoLogWithoutSandbox(t *testing.T) {
	t.Parallel()

	for name, rt := range map[string]*fakeRuntime{"proxy": {proxyErr: errors.New("engine failure")}, "sandbox": {createErr: errors.New("engine failure")}} {
		r := newRun(t, rt, healthyMonitor(t))
		r.cfg.Network.AllowDomains = []string{"api.example.com"}
		res, err := r.run(t.Context(), t)
		if err == nil || res.Recorded || res.SessionID != "" {
			t.Errorf("%s: Run() = %+v, %v", name, res, err)
		}
		if left, _ := os.ReadDir(filepath.Join(r.stateDir, "audit")); len(left) != 0 {
			t.Errorf("%s: a log was left behind for a sandbox that never existed", name)
		}
	}
}

func TestRunReportsDeadSandbox(t *testing.T) {
	t.Parallel()

	r := newRun(t, &fakeRuntime{exitCode: 2}, &fakeMonitor{watch: func(_ context.Context, _ int, _ sentinel.Request, out io.Writer) error {
		line, err := audit.EncodeSource(audit.Event{SrcSeq: 1, Time: time.Now(), Kind: audit.KindGap, Reason: audit.GapSandboxDied})
		_, _ = io.WriteString(out, readyLine+string(line))
		return err
	}})
	_, err := r.run(t.Context(), t)
	if !errors.Is(err, sandbox.ErrSandboxDied) || !strings.Contains(err.Error(), "resources.pids_limit (1024)") {
		t.Errorf("Run() error = %v, want ErrSandboxDied with the limits", err)
	}
}

func TestRunCancelKeepsPartialWork(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	r := newRun(t, &fakeRuntime{exitCode: 137, addFiles: map[string]string{"partial": "x"}}, healthyMonitor(t))
	r.rt.run = func(context.Context) {
		cancel()
		<-r.rt.killed
	}
	res, err := r.run(ctx, t)
	if err != nil || res.ExitCode != 137 || res.Changes.Dir == "" || !r.rt.called("remove") {
		t.Errorf("Run() = %+v, %v, calls %q", res, err, r.rt.calls)
	}
}

func TestRunCancelJustBeforeStart(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	r := newRun(t, &fakeRuntime{stopTooEarly: true}, healthyMonitor(t))
	r.rt.run = func(context.Context) {
		cancel()
		select {
		case <-r.rt.killed:
		case <-time.After(20 * time.Second):
			t.Error("the agent kept running after it was canceled")
		}
	}
	if _, err := r.run(ctx, t); err != nil || !r.rt.called("kill") {
		t.Errorf("Run() error = %v, calls %q", err, r.rt.calls)
	}
}

func TestKeepWithoutSandboxLeavesNothing(t *testing.T) {
	t.Parallel()

	r := newRun(t, &fakeRuntime{createErr: errors.New("no such image"), removeErr: runtime.ErrNotFound}, healthyMonitor(t))
	r.keep = true
	r.cfg.Network.AllowDomains = []string{"api.example.com"}
	if res, err := r.run(t.Context(), t); err == nil || res.CleanupErr != nil || !r.rt.called("remove") {
		t.Errorf("Run() = %+v, %v, calls %q; want the network removed without a warning", res, err, r.rt.calls)
	}
}

func TestRunFailureOutcomes(t *testing.T) {
	t.Parallel()

	errEngine := errors.New("engine failure")
	tests := []struct {
		name           string
		rt             *fakeRuntime
		keep           bool
		wantErr        bool
		wantCleanupErr bool
		wantRemoved    bool
	}{
		{name: "create", rt: &fakeRuntime{createErr: errEngine}, wantErr: true, wantRemoved: true},
		{name: "image user", rt: &fakeRuntime{ownerErr: errEngine}, wantErr: true, wantRemoved: true},
		{name: "copy in", rt: &fakeRuntime{copyInErr: errEngine}, wantErr: true, wantRemoved: true},
		{name: "attach", rt: &fakeRuntime{attachErr: errEngine}, wantErr: true, wantRemoved: true},
		{name: "copy out keeps the sandbox", rt: &fakeRuntime{copyOutErr: errEngine}, wantCleanupErr: true},
		{name: "unsafe result keeps the sandbox", rt: &fakeRuntime{addFiles: map[string]string{"../hostile": "x"}}, wantCleanupErr: true},
		{name: "remove", rt: &fakeRuntime{removeErr: errEngine}, wantCleanupErr: true, wantRemoved: true},
		{name: "already removed", rt: &fakeRuntime{removeErr: runtime.ErrNotFound}, wantRemoved: true},
		{name: "keep", rt: &fakeRuntime{}, keep: true},
		{name: "keep after a failed start", rt: &fakeRuntime{copyInErr: errEngine}, keep: true, wantErr: true, wantRemoved: true},
		{name: "stop", rt: &fakeRuntime{stopErr: errEngine}, keep: true, wantCleanupErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRun(t, tc.rt, healthyMonitor(t))
			r.keep = tc.keep
			res, err := r.run(t.Context(), t)
			if (err != nil) != tc.wantErr || (res.CleanupErr != nil) != tc.wantCleanupErr {
				t.Errorf("Run() error = %v, CleanupErr = %v", err, res.CleanupErr)
			}
			if got := tc.rt.called("remove"); got != tc.wantRemoved {
				t.Errorf("removed = %t, want %t", got, tc.wantRemoved)
			}
			if got, _ := os.ReadFile(filepath.Join(r.cfg.Workspace.Host, "notes.txt")); string(got) != "original" {
				t.Errorf("the real workspace was changed: %q", got)
			}
		})
	}
}

func TestManagerRemove(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		id        string
		removeErr error
		wantErr   error
	}{
		{name: "bare id", id: "deadbeef"},
		{name: "container name", id: "agentopo-deadbeef"},
		{name: "empty id", id: "", wantErr: runtime.ErrInvalidSessionID},
		{name: "parent dir", id: "..", wantErr: runtime.ErrInvalidSessionID},
		{name: "not in this runtime", id: "deadbeef", removeErr: runtime.ErrNotFound, wantErr: runtime.ErrNotFound},
		{name: "runtime failure", id: "deadbeef", removeErr: context.DeadlineExceeded, wantErr: context.DeadlineExceeded},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := sandbox.NewManager(&fakeRuntime{removeErr: tc.removeErr}, sandbox.WithStateDir(t.TempDir())).Remove(t.Context(), tc.id, true); !errors.Is(err, tc.wantErr) {
				t.Errorf("Remove(%q) error = %v, want %v", tc.id, err, tc.wantErr)
			}
		})
	}
}

func TestManagerStatsSkipsExitedSandboxes(t *testing.T) {
	t.Parallel()

	rt := &fakeRuntime{
		running: []runtime.SandboxInfo{{SessionID: "gone"}, {SessionID: "stopped"}, {SessionID: "alive"}},
		statsErr: map[string]error{
			"gone":    runtime.ErrNotFound,
			"stopped": runtime.ErrNotRunning,
		},
	}
	mgr := sandbox.NewManager(rt)

	got, err := mgr.Stats(t.Context(), "")
	if err != nil || len(got) != 1 || got[0].SessionID != "alive" {
		t.Fatalf("Stats(all) = (%+v, %v), want only alive", got, err)
	}
	if _, err := mgr.Stats(t.Context(), "gone"); !errors.Is(err, runtime.ErrNotFound) {
		t.Errorf("Stats(gone) error = %v, want ErrNotFound", err)
	}

	rt.statsErr["alive"] = errors.New("daemon down")
	if _, err := mgr.Stats(t.Context(), ""); err == nil {
		t.Error("Stats(all) must report unexpected failures")
	}
}
