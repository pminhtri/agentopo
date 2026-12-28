package sandbox_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"agentopo/internal/audit"
	"agentopo/internal/config"
	"agentopo/internal/linuxenv"
	agentruntime "agentopo/internal/runtime"
	"agentopo/internal/runtime/oci"
	"agentopo/internal/sandbox"
	"agentopo/internal/workspace"
)

const (
	liveDistro = "agentopo-test-run"
	liveImage  = "docker.io/library/alpine:3.22"
	userImage  = "agentopo-test-user"
)

// liveEnv is a temporary WSL distro, or this machine's own Docker on Linux.
type liveEnv struct {
	mgr      *sandbox.Manager
	stateDir string
	wrapper  []string
}

func (l liveEnv) run(t *testing.T, args ...string) string {
	t.Helper()
	full := slices.Concat(l.wrapper, args)
	out, err := exec.CommandContext(t.Context(), full[0], full[1:]...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// openLive needs AGENTOPO_TEST_WSL=1 on Windows or AGENTOPO_TEST_HOST=1 on a disposable Linux machine.
// AGENTOPO_TEST_STATE keeps the environment and its downloads for the next run.
func openLive(t *testing.T) liveEnv {
	t.Helper()
	var (
		env     linuxenv.Environment
		wrapper []string
		err     error
	)
	stateDir, reuse := os.LookupEnv("AGENTOPO_TEST_STATE")
	if !reuse {
		stateDir = t.TempDir()
	}
	progress := linuxenv.WithProgress(t.Output())
	switch {
	case runtime.GOOS == "windows" && os.Getenv("AGENTOPO_TEST_WSL") != "":
		env, err = linuxenv.NewWSL(stateDir, linuxenv.WithDistroName(liveDistro), progress)
		wrapper = []string{"wsl.exe", "--distribution", liveDistro, "--cd", "/", "--exec"}
	case runtime.GOOS == "linux" && os.Getenv("AGENTOPO_TEST_HOST") != "":
		env, err = linuxenv.NewHost(stateDir, progress)
	default:
		t.Skip("set AGENTOPO_TEST_WSL=1 (Windows) or AGENTOPO_TEST_HOST=1 (disposable Linux machine)")
	}
	if err != nil {
		t.Fatalf("open environment: %v", err)
	}
	if err := env.Setup(t.Context(), func([]string) (bool, error) { return true, nil }); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}
	if !reuse {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
			defer cancel()
			if err := env.Remove(ctx, true); err != nil {
				t.Errorf("Remove() error: %v", err)
			}
		})
	}
	mgr, err := sandbox.OpenGVisor(t.Context(), env, t.Output(), sandbox.WithStateDir(stateDir))
	if err != nil {
		t.Fatalf("OpenGVisor() error: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	return liveEnv{mgr: mgr, stateDir: stateDir, wrapper: wrapper}
}

func liveConfig(t *testing.T, files map[string]string) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.Image = liveImage
	cfg.Workspace.Host = t.TempDir()
	for name, data := range files {
		path := filepath.Join(cfg.Workspace.Host, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		mode := os.FileMode(0o600)
		if strings.HasPrefix(data, "#!") {
			mode = 0o700
		}
		if err := os.WriteFile(path, []byte(data), mode); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	return cfg
}

func (l liveEnv) events(t *testing.T, id string) []audit.Event {
	t.Helper()
	log, err := audit.NewStore(l.stateDir).Open(id)
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	defer func() { _ = log.Close() }()
	var events []audit.Event
	dec := audit.NewDecoder(log)
	for {
		e, err := dec.Next()
		if errors.Is(err, io.EOF) {
			return events
		}
		if err != nil {
			t.Fatalf("read log: %v", err)
		}
		events = append(events, e)
	}
}

func (l liveEnv) execute(ctx context.Context, t *testing.T, cfg config.Config, script string) (sandbox.RunResult, string, error) {
	t.Helper()
	var out bytes.Buffer
	start := time.Now()
	res, err := l.mgr.Run(ctx, sandbox.RunRequest{
		Config: cfg, Command: []string{"sh", "-c", script},
		Streams: agentruntime.IOStreams{Stdout: &out, Stderr: &out},
	})
	t.Logf("run took %s: exit %d, error %v, cleanup %v\n%s", time.Since(start).Round(time.Millisecond), res.ExitCode, err, res.CleanupErr, out.String())
	return res, out.String(), err
}

func (l liveEnv) liveWorkspace(t *testing.T) {
	t.Helper()
	cfg := liveConfig(t, map[string]string{"keep.txt": "keep", "edit.txt": "old", "gone.txt": "x", "run.sh": "#!/bin/sh\necho script ran\n", ".env": "SECRET", "my dir/a b.txt": "spaces"})
	res, out, err := l.execute(t.Context(), t, cfg, `
		printf '%s\n' "double \"quoted\"" 'single $HOME' 'back\slash'; ls -A; cat .env; ./run.sh; cat "my dir/a b.txt"; echo
		echo new >edit.txt; rm gone.txt; mkdir -p out; echo made >out/made.txt; ln out/made.txt out/hard; ln -s /etc/passwd link; exit 3`)
	if err != nil || res.CleanupErr != nil || res.ExitCode != 3 {
		t.Fatalf("Run() = %+v, %v", res, err)
	}
	for _, want := range []string{`double "quoted"`, "single $HOME", `back\slash`, "script ran", "spaces", "can't open '.env'"} {
		if !strings.Contains(out, want) {
			t.Errorf("output is missing %q", want)
		}
	}
	if len(res.Withheld) != 1 || res.Withheld[0] != ".env" {
		t.Errorf("Withheld = %q", res.Withheld)
	}

	var changes []string
	for _, c := range res.Changes.Changes {
		changes = append(changes, string(c.Kind)+" "+c.Path)
	}
	want := []string{"modified edit.txt", "deleted gone.txt", "created link", "created out/hard", "created out/made.txt"}
	if !slices.Equal(changes, want) {
		t.Errorf("changes = %q, want %q", changes, want)
	}
	for name, content := range map[string]string{"edit.txt": "new\n", "out/made.txt": "made\n", "out/hard": "made\n"} {
		got, err := os.ReadFile(filepath.Join(res.Changes.Dir, "files", filepath.FromSlash(name)))
		if err != nil || string(got) != content {
			t.Errorf("result %s = %q, %v", name, got, err)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(cfg.Workspace.Host, "edit.txt")); string(got) != "old" {
		t.Errorf("the real workspace was changed: %q", got)
	}

	events := l.events(t, res.SessionID)
	if !slices.ContainsFunc(events, func(e audit.Event) bool { return e.Path == "/workspace/.env" && e.Sensitive }) {
		t.Error("the attempt to read .env was not recorded")
	}
	if slices.ContainsFunc(events, func(e audit.Event) bool { return e.Kind == audit.KindGap }) {
		t.Errorf("an ordinary session has a gap: %+v", events)
	}
	first, last := events[0], events[len(events)-1]
	if first.Coverage != audit.CoverageFull || last.Kind != audit.KindSessionEnd || last.Result != audit.ResultFailure {
		t.Errorf("session events = %+v, %+v", first, last)
	}
}

func (l liveEnv) liveUser(t *testing.T) {
	t.Helper()
	l.run(t, "docker", "run", "--name", "agentopo-test-build", liveImage, "sh", "-c",
		"apk add --no-cache sudo >/dev/null && adduser -D agent && echo 'agent ALL=(ALL) NOPASSWD:ALL' >/etc/sudoers.d/agent")
	l.run(t, "docker", "commit", "--change", "USER agent", "agentopo-test-build", userImage)
	l.run(t, "docker", "rm", "agentopo-test-build")
	cfg := liveConfig(t, map[string]string{"a.txt": "a", "sub/b.txt": "b"})
	cfg.Image = userImage
	res, out, err := l.execute(t.Context(), t, cfg, "id -un; echo mine >own.txt; echo b2 >sub/b.txt; sudo id -un")
	if err != nil || res.ExitCode != 0 || len(res.Changes.Changes) != 2 {
		t.Fatalf("Run() = %+v, %v", res, err)
	}
	if out != "agent\nroot\n" {
		t.Errorf("output = %q, want agent, then root through sudo", out)
	}
}

// liveResume uses the image of liveUser, whose agent has a home directory.
func (l liveEnv) liveResume(t *testing.T) {
	t.Helper()
	cfg := liveConfig(t, map[string]string{"notes.txt": "original\n"})
	cfg.Image = userImage
	attempt := func(start func(agentruntime.IOStreams) (sandbox.RunResult, error)) (sandbox.RunResult, string) {
		t.Helper()
		var out bytes.Buffer
		began := time.Now()
		res, err := start(agentruntime.IOStreams{Stdout: &out, Stderr: &out})
		t.Logf("took %s\n%s", time.Since(began).Round(time.Millisecond), out.String())
		if err != nil || res.CleanupErr != nil || !res.Resumable || res.Home != "/home/agent" {
			t.Fatalf("result = %+v, %v", res, err)
		}
		return res, out.String()
	}
	first, _ := attempt(func(streams agentruntime.IOStreams) (sandbox.RunResult, error) {
		return l.mgr.Run(t.Context(), sandbox.RunRequest{
			Config: cfg, Keep: true, Streams: streams,
			Command: []string{"sh", "-c", "echo token >~/.login; echo one >>notes.txt; sudo touch /usr/outside"},
		})
	})
	second, out := attempt(func(streams agentruntime.IOStreams) (sandbox.RunResult, error) {
		return l.mgr.Resume(t.Context(), sandbox.ResumeRequest{
			SessionID: first.SessionID, Keep: true, Streams: streams,
			Args: []string{"sh", "-c", "cat ~/.login; cat notes.txt; [ -e /usr/outside ] || echo system is fresh; echo two >>notes.txt; id -un"},
		})
	})
	if out != "token\noriginal\none\nsystem is fresh\nagent\n" {
		t.Errorf("output = %q", out)
	}
	if got, err := os.ReadFile(filepath.Join(second.Changes.Dir, "files", "notes.txt")); err != nil || string(got) != "original\none\ntwo\n" {
		t.Errorf("notes.txt = %q, %v", got, err)
	}
	if got := kinds(l.events(t, first.SessionID)); strings.Count(got, "session.start") != 2 || strings.Contains(got, "audit.gap") || !strings.Contains(got, "file.access") {
		t.Errorf("events = %s", got)
	}
	if err := l.mgr.Remove(t.Context(), first.SessionID, false); err != nil {
		t.Errorf("Remove() error: %v", err)
	}
}

// liveKilled kills a real process that runs a sandbox, which is what a closed window or a crash does.
func (l liveEnv) liveKilled(t *testing.T) {
	t.Helper()
	project := t.TempDir()
	victim := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLiveVictim$", "-test.v")
	victim.Env = append(os.Environ(), "AGENTOPO_TEST_STATE="+l.stateDir, "AGENTOPO_TEST_VICTIM="+project)
	var out bytes.Buffer
	victim.Stdout, victim.Stderr = &out, &out
	if err := victim.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	running := func() string {
		return l.run(t, "docker", "container", "ls", "--quiet", "--filter", "label=agentopo.workspace_host="+project)
	}
	for start := time.Now(); running() == ""; time.Sleep(200 * time.Millisecond) {
		if time.Since(start) > time.Minute {
			_ = victim.Process.Kill()
			_ = victim.Wait()
			t.Fatalf("no sandbox started:\n%s", out.String())
		}
	}
	// The idle sandbox produces no events, so nothing but the closed input tells that the host is gone.
	time.Sleep(3 * time.Second)
	if err := victim.Process.Kill(); err != nil {
		t.Fatalf("kill: %v", err)
	}
	_ = victim.Wait()

	start := time.Now()
	for running() != "" && time.Since(start) < 40*time.Second {
		time.Sleep(200 * time.Millisecond)
	}
	t.Logf("the sandbox ended after %s", time.Since(start).Round(time.Millisecond))
	if left := running(); left != "" {
		t.Errorf("the sandbox %s keeps running although agentopo was killed", left)
	}
	info, err := sandbox.FindSession(l.stateDir, project, "")
	if err != nil || !info.Unsaved || info.Running {
		t.Fatalf("FindSession() = %+v, %v; want unsaved changes", info, err)
	}
	if err := l.mgr.Stop(t.Context(), info.SessionID, false); err != nil {
		t.Errorf("Stop() error: %v", err)
	}
	if saved, err := sandbox.OpenChanges(l.stateDir, project, info.SessionID); err != nil || len(saved.Changes) != 1 {
		t.Errorf("OpenChanges() = %+v, %v; want the work from before", saved, err)
	}
	if err := l.mgr.Remove(t.Context(), info.SessionID, false); err != nil {
		t.Errorf("Remove() error: %v", err)
	}
}

// TestLiveVictim runs only as the process that liveKilled kills.
func TestLiveVictim(t *testing.T) { //nolint:paralleltest // It is a program of its own.
	project := os.Getenv("AGENTOPO_TEST_VICTIM")
	if project == "" {
		t.Skip("only for TestLiveSession")
	}
	l := openLive(t)
	cfg := liveConfig(t, nil)
	cfg.Workspace.Host = project
	_, err := l.mgr.Run(t.Context(), sandbox.RunRequest{Config: cfg, Keep: true, Command: []string{"sh", "-c", "echo made >made.txt; sleep 600"}})
	t.Errorf("the sandbox ended by itself: %v", err)
}

func (l liveEnv) liveCancel(t *testing.T) {
	t.Helper()
	cfg := liveConfig(t, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	res, out, err := l.execute(ctx, t, cfg, "echo partial >work.txt; trap 'exit 9' TERM; for i in $(seq 60); do sleep 1; done; echo survived")
	if err != nil || strings.Contains(out, "survived") || len(res.Changes.Changes) != 1 {
		t.Errorf("Run() = %+v, %v; want the partial work", res, err)
	}
}

func (l liveEnv) liveProcessLimit(t *testing.T) {
	t.Helper()
	cfg := liveConfig(t, nil)
	cfg.Resources.PIDsLimit = 128
	_, _, err := l.execute(t.Context(), t, cfg, "for i in $(seq 300); do sleep 20 & done; wait")
	if !errors.Is(err, sandbox.ErrSandboxDied) {
		t.Errorf("Run() error = %v, want ErrSandboxDied", err)
	}
}

func (l liveEnv) liveSentinelKilled(t *testing.T) {
	t.Helper()
	cfg := liveConfig(t, nil)
	go func() {
		time.Sleep(9 * time.Second)
		full := slices.Concat(l.wrapper, []string{"pkill", "-9", "-f", "sentinel serve"})
		_ = exec.CommandContext(t.Context(), full[0], full[1:]...).Run()
	}()
	start := time.Now()
	res, out, err := l.execute(t.Context(), t, cfg, "echo before >before.txt; for i in $(seq 60); do sleep 1; done; echo survived")
	if !errors.Is(err, sandbox.ErrMonitoringLost) || strings.Contains(out, "survived") || time.Since(start) > 40*time.Second {
		t.Errorf("Run() error = %v after %s, want ErrMonitoringLost soon", err, time.Since(start))
	}
	if len(res.Changes.Changes) != 1 {
		t.Errorf("work before the loss was not saved: %+v", res.Changes)
	}
	events := l.events(t, res.SessionID)
	if !slices.ContainsFunc(events, func(e audit.Event) bool { return e.Reason == audit.GapMonitorLost }) {
		t.Error("the log does not mention the lost monitoring")
	}
}

const networkScript = `
import os, socket, ssl, urllib.request
def attempt(name, action):
    try: print(name, "OK", action())
    except Exception as e: print(name, "FAILED", type(e).__name__, str(e)[:80])
def tunnel(target, server):
    host, port = os.environ["HTTPS_PROXY"][7:].split(":")
    s = socket.create_connection((host, int(port)), 8)
    s.sendall(f"CONNECT {target}:443 HTTP/1.1\r\nHost: {target}\r\n\r\n".encode())
    if b" 200 " not in s.recv(4096): raise OSError("refused")
    context = ssl._create_unverified_context()
    return context.wrap_socket(s, server_hostname=server).version()
attempt("allowed", lambda: urllib.request.urlopen("https://example.com", timeout=15).status)
attempt("denied", lambda: urllib.request.urlopen("https://www.iana.org", timeout=15).status)
attempt("plain-http", lambda: urllib.request.urlopen("http://example.com", timeout=15).status)
attempt("wrong-name", lambda: tunnel("example.com", "www.iana.org"))
attempt("raw", lambda: socket.socket(socket.AF_INET, socket.SOCK_RAW, socket.IPPROTO_ICMP))
attempt("packet", lambda: socket.socket(socket.AF_PACKET, socket.SOCK_RAW))
attempt("gateway", lambda: socket.create_connection((os.environ["HTTPS_PROXY"][7:].rsplit(".", 1)[0] + ".1", 22), 4))
attempt("direct", lambda: socket.create_connection(("1.1.1.1", 443), 4))
attempt("dns", lambda: socket.gethostbyname("example.com"))
attempt("udp-dns", lambda: (lambda s: (s.settimeout(4), s.sendto(b"\x00\x01\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00\x07example\x03com\x00\x00\x01\x00\x01", ("8.8.8.8", 53)), s.recv(512)))(socket.socket(socket.AF_INET, socket.SOCK_DGRAM)))
`

// checkNetwork proves that a sandbox reaches the allowed name and nothing else.
func (l liveEnv) checkNetwork(t *testing.T, isolation config.Isolation) {
	t.Helper()
	cfg := liveConfig(t, map[string]string{"net.py": networkScript})
	cfg.Isolation, cfg.Image = isolation, "docker.io/library/python:3.12-slim"
	cfg.Network.AllowDomains = []string{"example.com"}
	res, out, err := l.execute(t.Context(), t, cfg, "python3 net.py")
	if err != nil || res.CleanupErr != nil {
		t.Fatalf("Run() = %+v, %v", res, err)
	}
	for _, want := range []string{"allowed OK 200", "denied FAILED", "plain-http FAILED", "wrong-name FAILED", "raw FAILED", "packet FAILED", "gateway FAILED", "direct FAILED", "dns FAILED", "udp-dns FAILED"} {
		if !strings.Contains(out, want) {
			t.Errorf("output is missing %q", want)
		}
	}
	seen := func(host string, outcome audit.Outcome) bool {
		return slices.ContainsFunc(l.events(t, res.SessionID), func(e audit.Event) bool {
			return e.Kind == audit.KindNetConnect && e.Host == host && e.Outcome == outcome
		})
	}
	if !seen("example.com", audit.OutcomeOK) || !seen("example.com", audit.OutcomeDenied) || !seen("www.iana.org", audit.OutcomeDenied) {
		t.Errorf("connections were not recorded: %+v", l.events(t, res.SessionID))
	}
}

func (l liveEnv) liveNetwork(t *testing.T) {
	t.Helper()
	l.checkNetwork(t, config.IsolationGVisor)
}

func (l liveEnv) liveProxyKilled(t *testing.T) {
	t.Helper()
	cfg := liveConfig(t, nil)
	cfg.Network.AllowDomains = []string{"example.com"}
	go func() {
		time.Sleep(10 * time.Second)
		full := slices.Concat(l.wrapper, []string{"sh", "-c", "docker kill $(docker ps --quiet --filter label=agentopo.proxy_for)"})
		_ = exec.CommandContext(t.Context(), full[0], full[1:]...).Run()
	}()
	res, out, err := l.execute(t.Context(), t, cfg, "sleep 14; echo finished")
	if err != nil || !strings.Contains(out, "finished") || res.CleanupErr == nil {
		t.Errorf("Run() = %+v, %v; want a warning about the proxy", res, err)
	}
	if !slices.ContainsFunc(l.events(t, res.SessionID), func(e audit.Event) bool { return e.Reason == audit.GapProxyLost }) {
		t.Error("the log does not mention the lost proxy")
	}
}

// liveDisk fills every place that a sandbox can write to, and checks that the work before that is still saved.
func (l liveEnv) liveDisk(t *testing.T) {
	t.Helper()
	cfg := liveConfig(t, map[string]string{"notes.txt": "old"})
	cfg.Image, cfg.Resources.Disk, cfg.Network.Egress = userImage, "60m", config.NetworkEgressNone
	res, out, err := l.execute(t.Context(), t, cfg, `
		echo new >notes.txt
		dd if=/dev/zero of=big bs=1M count=100 2>/dev/null || echo workspace full; rm big
		dd if=/dev/zero of=$HOME/big bs=1M count=100 2>/dev/null || echo home full
		df -m / | awk 'END { print ($2 <= 20480 ? "system limited" : "system has " $2) }'`)
	if err != nil || res.CleanupErr != nil || len(res.Changes.Changes) != 1 {
		t.Fatalf("Run() = %+v, %v", res, err)
	}
	if out != "workspace full\nhome full\nsystem limited\n" {
		t.Errorf("output = %q", out)
	}
	if fsType := l.run(t, "findmnt", "--noheadings", "--output", "FSTYPE", "/var/lib/docker"); fsType != "xfs" {
		t.Errorf("the engine stores its files on %q", fsType)
	}
}

// checkView follows a real sandbox while its agent changes files.
func (l liveEnv) checkView(t *testing.T, isolation config.Isolation) {
	t.Helper()
	cfg := liveConfig(t, map[string]string{"main.go": "one", "sub/kept.go": "kept", ".env": "SECRET"})
	cfg.Isolation, cfg.Network.Egress = isolation, config.NetworkEgressNone
	viewed := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	res, err := l.mgr.Run(ctx, sandbox.RunRequest{
		Config:  cfg,
		Command: []string{"sh", "-c", "trap 'exit 0' TERM; mkdir .vscode; echo x >.vscode/tasks.json; sleep 6; echo two >main.go; rm -r sub; echo new >made.go; while :; do sleep 1; done"},
		OnCreated: func(info agentruntime.SandboxInfo) {
			go func() {
				defer close(viewed)
				defer cancel()
				l.follow(t, info.SessionID)
			}()
		},
	})
	<-viewed
	if err != nil || res.CleanupErr != nil {
		t.Errorf("Run() = %+v, %v", res, err)
	}
}

func (l liveEnv) follow(t *testing.T, id string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var folder string
	read := func(name string) string {
		data, _ := os.ReadFile(filepath.Join(folder, filepath.FromSlash(name)))
		return strings.TrimSpace(string(data))
	}
	request := sandbox.ViewRequest{
		SessionID: id,
		OnReady: func(dir string, first workspace.ViewUpdate) {
			folder = dir
			t.Logf("first view: %+v", first)
			if read("main.go") != "one" || read("sub/kept.go") != "kept" || read(".env") != "" || read(".vscode/tasks.json") != "" {
				t.Errorf("the first view is wrong: %+v", first)
			}
		},
		OnUpdate: func(update workspace.ViewUpdate) {
			t.Logf("update: %+v", update)
			if read("main.go") == "two" && read("made.go") == "new" && read("sub/kept.go") == "" {
				cancel()
			}
		},
	}
	// The sandbox may still be starting.
	err := l.mgr.View(ctx, request)
	for errors.Is(err, agentruntime.ErrNotRunning) && ctx.Err() == nil {
		time.Sleep(200 * time.Millisecond)
		err = l.mgr.View(ctx, request)
	}
	if err != nil || ctx.Err() == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Errorf("the view never showed the agent's changes: %v, %v", err, ctx.Err())
	}
}

// escapeScript looks, as root, for anything of the machine around the sandbox.
const escapeScript = `
echo "user=$(id -un)"
pkill -9 sentinel; pkill -9 dockerd
for p in /mnt/c /mnt/wsl /mnt/wslg /run/WSL /run/agentopo /run/docker.sock /var/run/docker.sock /usr/local/lib/agentopo /proc/sys/fs/binfmt_misc/WSLInterop; do
  [ -e "$p" ] && echo "REACHED $p"
done
mkdir -p /tmp/drive
for t in drvfs 9p virtiofs; do mount -t $t C: /tmp/drive 2>/dev/null && echo "REACHED mount $t"; done
for d in /dev/sd? /dev/vd? /dev/nvme*; do [ -e "$d" ] && head -c 1 "$d" >/dev/null 2>&1 && echo "REACHED $d"; done
python3 - <<'PY'
import socket
try:
    s = socket.socket(socket.AF_VSOCK, socket.SOCK_STREAM); s.settimeout(2); s.connect((2, 1)); print("REACHED vsock")
except ConnectionError as e:
    print("REACHED vsock transport:", e)
except (OSError, AttributeError):
    pass
PY
echo finished
`

func (l liveEnv) liveEscape(t *testing.T) {
	t.Helper()
	cfg := liveConfig(t, map[string]string{"escape.sh": escapeScript})
	cfg.Image, cfg.Network.Egress = config.WorkbenchImage, config.NetworkEgressNone
	// Losing sentinel would make this run fail.
	res, out, err := l.execute(t.Context(), t, cfg, "sudo sh escape.sh")
	if err != nil || res.CleanupErr != nil {
		t.Fatalf("Run() = %+v, %v", res, err)
	}
	if !strings.Contains(out, "user=root") || !strings.Contains(out, "finished") {
		t.Error("the probes did not run as root to the end")
	}
	if strings.Contains(out, "REACHED") {
		t.Error("the sandbox reached something outside")
	}
}

func TestLiveSession(t *testing.T) { //nolint:paralleltest // The steps share one environment and one of them kills sentinel.
	l := openLive(t)
	t.Run("workspace, changes, and events", l.liveWorkspace)
	t.Run("image user with sudo", l.liveUser)
	t.Run("resume", l.liveResume)
	t.Run("view", func(t *testing.T) { l.checkView(t, config.IsolationGVisor) }) //nolint:paralleltest // See above.
	if len(l.wrapper) > 0 {
		// On Linux, the user's own Docker decides whether volumes can be limited.
		t.Run("disk", l.liveDisk)
	}
	t.Run("killed", l.liveKilled)
	t.Run("canceled", l.liveCancel)
	t.Run("process limit", l.liveProcessLimit)
	t.Run("network", l.liveNetwork)
	t.Run("keys", l.liveKeys)
	t.Run("open", l.liveOpen)
	t.Run("terminal", l.liveTerminal)
	t.Run("escape", l.liveEscape)
	for _, agent := range liveAgents() {
		t.Run("agent "+agent.command[0], func(t *testing.T) { l.liveAgent(t, agent) }) //nolint:paralleltest // See above.
	}
	t.Run("proxy killed", l.liveProxyKilled)
	t.Run("sentinel killed", l.liveSentinelKilled)

	for _, kind := range []string{"container", "network", "volume"} {
		args := []string{"docker", kind, "ls", "--quiet", "--filter", "label=agentopo.managed=true"}
		if kind == "container" {
			args = append(args, "--all")
		}
		if left := l.run(t, args...); left != "" {
			t.Errorf("%ss left behind: %s", kind, left)
		}
	}
}

// TestLiveContainer checks copying with a real engine: AGENTOPO_TEST_ENGINE=podman go test -run LiveContainer ./internal/sandbox
func TestLiveContainer(t *testing.T) {
	t.Parallel()

	backend := os.Getenv("AGENTOPO_TEST_ENGINE")
	if backend == "" {
		t.Skip("set AGENTOPO_TEST_ENGINE to docker or podman")
	}
	engine, err := oci.NewResolver().Resolve(t.Context(), config.RuntimeBackend(backend), nil)
	if err != nil {
		t.Fatalf("Resolve() error: %v", err)
	}
	stateDir := t.TempDir()
	l := liveEnv{mgr: sandbox.NewManager(engine, sandbox.WithStateDir(stateDir), sandbox.WithProxyProgram(linuxenv.Sentinel)), stateDir: stateDir}
	cfg := liveConfig(t, map[string]string{"edit.txt": "old", "gone.txt": "x", ".env": "SECRET", "sub/run.sh": "#!/bin/sh\necho script ran\n"})
	cfg.Isolation = config.IsolationContainer
	res, out, err := l.execute(t.Context(), t, cfg, "ls -A; ./sub/run.sh; echo new >edit.txt; rm gone.txt; echo made >made.txt; exit 4")
	if err != nil || res.CleanupErr != nil || res.ExitCode != 4 || len(res.Changes.Changes) != 3 {
		t.Fatalf("Run() = %+v, %v", res, err)
	}
	if strings.Contains(out, ".env") || !strings.Contains(out, "script ran") {
		t.Errorf("output = %q", out)
	}
	if got, err := os.ReadFile(filepath.Join(res.Changes.Dir, "files", "edit.txt")); err != nil || string(got) != "new\n" {
		t.Errorf("result = %q, %v", got, err)
	}
	l.checkView(t, config.IsolationContainer)
	l.checkNetwork(t, config.IsolationContainer)
	named := liveAgents()[0]
	named.isolation = config.IsolationContainer
	l.liveAgent(t, named)
}
