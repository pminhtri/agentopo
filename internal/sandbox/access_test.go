package sandbox_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"agentopo/internal/sandbox"
	"agentopo/internal/sentinel"
)

type opened struct {
	info sandbox.AccessInfo
	res  sandbox.RunResult
	err  error
}

// open closes the sandbox as soon as use has returned, like a user who presses Ctrl+C.
func (r *runFixture) open(t *testing.T, use func(sandbox.AccessInfo)) opened {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	r.rt.run = func(context.Context) { <-r.rt.killed }
	var out opened
	out.res, out.err = r.manager().OpenAccess(ctx, sandbox.OpenRequest{Config: r.cfg, Keep: r.keep, OnReady: func(info sandbox.AccessInfo) {
		out.info = info
		go func() {
			defer cancel()
			if use != nil {
				use(info)
			}
		}()
	}})
	return out
}

func TestOpenAccessConnectsClients(t *testing.T) {
	t.Parallel()

	r := newRun(t, &fakeRuntime{startsLate: true, addFiles: map[string]string{"made.txt": "made"}}, healthyMonitor(t))
	r.monitor.watch = untilStopped(r)
	r.cfg.Network.AllowDomains = []string{"api.example.com"}
	r.cfg.Env = map[string]string{"QUOTED": `a "b" \c 'd'`}
	got := r.open(t, func(info sandbox.AccessInfo) {
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", net.JoinHostPort(info.Host, strconv.Itoa(info.Port)))
		if err != nil {
			t.Errorf("dial: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		buf := make([]byte, 4)
		_, _ = io.WriteString(conn, "data")
		if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "data" {
			t.Errorf("read = %q, %v", buf, err)
		}
	})
	if got.err != nil || got.res.CleanupErr != nil || got.res.Changes.Dir == "" || !r.rt.called("remove") {
		t.Fatalf("OpenAccess() = %+v, %v", got.res, got.err)
	}
	if got.info.User != "agent" || got.info.Folder != "/workspace" || got.info.Host != "127.0.0.1" || !r.rt.called("exec /usr/sbin/sshd -i -f /run/agentopo-ssh/config") {
		t.Errorf("access = %+v, calls %q", got.info, r.rt.calls)
	}

	for _, want := range []string{"AllowUsers agent", "PasswordAuthentication no", "ssh-ed25519 ", `HTTPS_PROXY="http://172.18.0.2:3128"`, `QUOTED="a \"b\" \\c '\''d'\''"`} {
		if !strings.Contains(r.rt.script, want) {
			t.Errorf("script is missing %q:\n%s", want, r.rt.script)
		}
	}
	key, err := os.ReadFile(got.info.KeyFile)
	if err != nil {
		t.Fatalf("read key: %v", err)
	}
	secret := strings.Split(string(key), "\n")[2]
	if strings.Contains(r.rt.script, secret) || strings.Contains(fmt.Sprintf("%+v", r.rt.spec), secret) {
		t.Error("the client's private key entered the sandbox")
	}
	if events := r.events(t, got.res.SessionID); events[0].Agent != "ssh" {
		t.Errorf("agent = %q, want ssh", events[0].Agent)
	}
}

func TestResumeOpensTheSameAddress(t *testing.T) {
	t.Parallel()

	r := newRun(t, &fakeRuntime{}, healthyMonitor(t))
	r.monitor.watch = untilStopped(r)
	r.keep = true
	first := r.open(t, nil)
	if first.err != nil || !first.res.Resumable {
		t.Fatalf("OpenAccess() = %+v, %v", first.res, first.err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var again sandbox.AccessInfo
	res, err := r.manager().Resume(ctx, sandbox.ResumeRequest{SessionID: first.res.SessionID, Keep: true, TTY: true, OnReady: func(info sandbox.AccessInfo) {
		again = info
		cancel()
	}})
	if err != nil || !res.Resumable || again != first.info {
		t.Errorf("Resume() = %+v, %v with %+v; want the address %+v", res, err, again, first.info)
	}
	if spec := r.rt.spec; !spec.Resume || spec.TTY || spec.Command[0] != "sh" {
		t.Errorf("sandbox = %+v", spec)
	}
	if _, err := r.manager().Resume(t.Context(), sandbox.ResumeRequest{SessionID: first.res.SessionID, Args: []string{"bash"}}); err == nil {
		t.Error("a session for SSH clients accepts a command")
	}
}

func TestOpenAccessStopsUnusableSandbox(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(r *runFixture)
		want   string
	}{
		"no SSH server":      {func(r *runFixture) { r.rt.execErr = errors.New("exit status 3") }, "exit status 3"},
		"user without name":  {func(r *runFixture) { r.rt.user = "" }, "ordinary name"},
		"user injects lines": {func(r *runFixture) { r.rt.user = "agent\nPermitRootLogin yes" }, "ordinary name"},
		"env injects lines":  {func(r *runFixture) { r.cfg.Env = map[string]string{"A": "x\"\nPermitRootLogin yes"} }, "control characters"},
	} {
		r := newRun(t, &fakeRuntime{}, healthyMonitor(t))
		r.monitor.watch = untilStopped(r)
		tc.change(r)
		got := r.open(t, func(sandbox.AccessInfo) { t.Errorf("%s: clients were told to connect", name) })
		if got.err == nil || !strings.Contains(got.err.Error(), tc.want) || !r.rt.called("kill") || !r.rt.called("remove") {
			t.Errorf("%s: OpenAccess() error = %v, calls %q", name, got.err, r.rt.calls)
		}
	}
}

func TestOpenAccessRefusesSecondSession(t *testing.T) {
	t.Parallel()

	r := newRun(t, &fakeRuntime{}, healthyMonitor(t))
	r.monitor.watch = untilStopped(r)
	first := r.open(t, func(sandbox.AccessInfo) {
		second := &runFixture{rt: &fakeRuntime{}, monitor: healthyMonitor(t), cfg: r.cfg, stateDir: r.stateDir}
		if got := second.open(t, nil); got.err == nil || !strings.Contains(got.err.Error(), "is not free") || len(second.rt.calls) != 0 {
			t.Errorf("second OpenAccess() error = %v, calls %q; want it refused before anything starts", got.err, second.rt.calls)
		}
	})
	if first.err != nil {
		t.Errorf("OpenAccess() error: %v", first.err)
	}
}

func TestRunDoesNotOpenAccess(t *testing.T) {
	t.Parallel()

	r := newRun(t, &fakeRuntime{}, healthyMonitor(t))
	if _, err := r.run(t.Context(), t); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	for _, call := range r.rt.calls {
		if strings.HasPrefix(call, "exec") {
			t.Errorf("calls = %q, want nothing executed beside the agent", r.rt.calls)
		}
	}
}

// untilStopped keeps the event stream open as long as the sandbox runs.
func untilStopped(r *runFixture) monitorFunc {
	return func(_ context.Context, _ int, _ sentinel.Request, out io.Writer) error {
		_, err := io.WriteString(out, readyLine)
		<-r.rt.killed
		return err
	}
}
