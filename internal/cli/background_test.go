package cli_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agentopo/internal/cli"
	"agentopo/internal/daemon"
	"agentopo/internal/runtime"
	"agentopo/internal/sandbox"
)

const backgroundConfig = "image: alpine\nfs:\n  audit: false\n"

// openRuntime runs sandboxes that SSH clients can enter until somebody stops them.
type openRuntime struct {
	*fakeRuntime
	mu      sync.Mutex
	stopped chan struct{}
	removed string
}

func (o *openRuntime) Create(_ context.Context, spec runtime.SandboxSpec) (runtime.SandboxInfo, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stopped = make(chan struct{})
	return runtime.SandboxInfo{SessionID: spec.SessionID, WorkspaceHost: spec.WorkspaceHost, Network: "none"}, nil
}

func (o *openRuntime) Attach(context.Context, string, runtime.IOStreams) (int, error) {
	o.mu.Lock()
	stopped := o.stopped
	o.mu.Unlock()
	<-stopped
	return 143, nil
}

func (o *openRuntime) Exec(context.Context, string, runtime.IOStreams, ...string) error { return nil }

func (o *openRuntime) Stop(context.Context, string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	select {
	case <-o.stopped:
	default:
		close(o.stopped)
	}
	return nil
}

func (o *openRuntime) Remove(_ context.Context, id string, _ bool) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.removed = id
	return nil
}

type background struct {
	rt       *openRuntime
	stateDir string
	elevated bool
	starts   int
	// view replaces rt while a command looks at the running sandbox.
	view *viewedRuntime
}

func newBackground(t *testing.T) *background {
	t.Helper()
	writeConfig(t, backgroundConfig)
	b := &background{rt: &openRuntime{fakeRuntime: &fakeRuntime{}}, stateDir: t.TempDir()}
	agree(t, b.stateDir)
	return b
}

func (b *background) execute(t *testing.T, input string, args ...string) result {
	t.Helper()
	var (
		res            result
		stdout, stderr bytes.Buffer
	)
	deps := cli.Dependencies{
		Open: func(_ context.Context, _ sandbox.Backend, _ io.Writer, opts ...sandbox.Option) (*sandbox.Manager, error) {
			if b.view != nil {
				return sandbox.NewManager(b.view, append([]sandbox.Option{sandbox.WithStateDir(b.stateDir), sandbox.WithViewPause(0)}, opts...)...), nil
			}
			return sandbox.NewManager(b.rt, append([]sandbox.Option{sandbox.WithStateDir(b.stateDir)}, opts...)...), nil
		},
		StateDir:   func() (string, error) { return b.stateDir, nil },
		IsTerminal: func(io.Reader) bool { return input != "" },
		Elevated:   func() bool { return b.elevated },
	}
	deps.StartDaemon = func(string) error {
		b.starts++
		ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
		done := make(chan struct{})
		serve := cli.NewRootCmd("dev", deps)
		serve.SetArgs([]string{daemon.Command, daemon.ServeCommand})
		go func() {
			defer close(done)
			if err := serve.ExecuteContext(ctx); err != nil {
				t.Errorf("daemon serve: %v", err)
			}
		}()
		t.Cleanup(func() {
			cancel()
			<-done
		})
		return nil
	}
	root := cli.NewRootCmd("dev", deps)
	root.SetIn(strings.NewReader(input))
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(args)
	res.err = root.ExecuteContext(t.Context())
	res.stdout, res.stderr = stdout.String(), stderr.String()
	return res
}

func sessionOf(t *testing.T, res result) string {
	t.Helper()
	_, rest, found := strings.Cut(res.stderr, "agentopo stop ")
	id := strings.TrimSpace(rest)
	if res.err != nil || !found || !strings.Contains(res.stdout, "open for SSH clients") {
		t.Fatalf("command = %v:\n%s\n%s", res.err, res.stdout, res.stderr)
	}
	return id
}

func TestOpenAndStop(t *testing.T) {
	b := newBackground(t)
	first := b.execute(t, "", "open")
	id := sessionOf(t, first)

	// A second call from a folder inside the project must not start another sandbox.
	if again := b.execute(t, "", "open"); sessionOf(t, again) != id || again.stdout != first.stdout || !strings.Contains(again.stderr, "already open") {
		t.Errorf("second open:\n%s\n%s", again.stdout, again.stderr)
	}
	if status := b.execute(t, "", "daemon", "status"); status.err != nil || !strings.Contains(status.stdout, id) {
		t.Errorf("daemon status = %v:\n%s", status.err, status.stdout)
	}
	if refused := b.execute(t, "", "daemon", "stop"); refused.err == nil || !strings.Contains(refused.err.Error(), "--close") || !strings.Contains(refused.stderr, id) {
		t.Errorf("daemon stop = %v:\n%s", refused.err, refused.stderr)
	}

	if err := os.Mkdir("inside", 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	t.Chdir("inside")
	res := b.execute(t, "", "stop")
	if res.err != nil || !strings.Contains(res.stdout, "Stopped sandbox "+id+" (fake)") || !strings.Contains(res.stderr, "changes: 1 created") || !strings.Contains(res.stderr, "agentopo resume "+id) {
		t.Errorf("stop = %v:\n%s\n%s", res.err, res.stdout, res.stderr)
	}
	if res := b.execute(t, "", "stop"); res.err == nil || !strings.Contains(res.err.Error(), "no sandbox of this folder") {
		t.Errorf("second stop = %v, want an explanation", res.err)
	}

	// Another process may have had it, so a known session is stopped the usual way.
	if res := b.execute(t, "", "stop", id); res.err != nil || !strings.Contains(res.stdout, "Stopped sandbox "+id) {
		t.Errorf("stop %s = %v:\n%s", id, res.err, res.stdout)
	}
	if b.starts != 1 {
		t.Errorf("the background process was started %d times", b.starts)
	}
}

func TestResumeInBackground(t *testing.T) {
	b := newBackground(t)
	id := sessionOf(t, b.execute(t, "", "open"))
	if res := b.execute(t, "", "stop", "agentopo-"+id); res.err != nil {
		t.Fatalf("stop = %v", res.err)
	}
	if got := sessionOf(t, b.execute(t, "", "resume")); got != id {
		t.Errorf("resumed %s, want %s", got, id)
	}
	// Whoever forgot the address can ask for it again.
	if res := b.execute(t, "", "resume", id); sessionOf(t, res) != id || !strings.Contains(res.stderr, "already open") {
		t.Errorf("second resume:\n%s", res.stderr)
	}
	if res := b.execute(t, "", "stop", "--rm", id); res.err != nil || b.rt.removed != id || strings.Contains(res.stderr, "agentopo resume") {
		t.Errorf("stop --rm = %v, removed %q:\n%s", res.err, b.rt.removed, res.stderr)
	}
	if _, err := os.Stat(filepath.Join(b.stateDir, "sessions", id)); err == nil {
		t.Error("the session is still there")
	}

	id = sessionOf(t, b.execute(t, "", "open"))
	if res := b.execute(t, "", "daemon", "stop", "--close"); res.err != nil || !strings.Contains(res.stderr, "agentopo resume "+id) || !strings.Contains(res.stdout, "Ended") {
		t.Errorf("daemon stop --close = %v:\n%s", res.err, res.stderr)
	}
	// Choosing an earlier session keeps it in the background as well.
	if got := sessionOf(t, b.execute(t, "1\n", "open")); got != id {
		t.Errorf("opened %s, want the earlier session %s", got, id)
	}
}

func TestOpenInForeground(t *testing.T) {
	b := newBackground(t)
	b.elevated = true
	if res := b.execute(t, "", "open"); !errors.Is(res.err, daemon.ErrElevated) || b.starts != 0 {
		t.Errorf("open with administrator rights = %v after %d starts", res.err, b.starts)
	}

	ended := make(chan result, 1)
	go func() { ended <- b.execute(t, "", "open", "--foreground") }()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		b.rt.mu.Lock()
		created := b.rt.stopped != nil
		b.rt.mu.Unlock()
		if created {
			break
		}
	}
	select {
	case res := <-ended:
		t.Fatalf("open --foreground returned at once: %v", res.err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := b.rt.Stop(t.Context(), ""); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if res := <-ended; b.starts != 0 || !strings.Contains(res.stderr, "changes: 1 created") {
		t.Errorf("open --foreground = %v after %d starts:\n%s", res.err, b.starts, res.stderr)
	}
}

func TestOpenAfterCrash(t *testing.T) {
	b := newBackground(t)
	id := sessionOf(t, b.execute(t, "", "open"))
	if res := b.execute(t, "", "daemon", "stop", "--close"); res.err != nil {
		t.Fatalf("daemon stop = %v", res.err)
	}
	// This is how a killed background process leaves the record.
	record := filepath.Join(b.stateDir, "sessions", id, "session.yaml")
	data, err := os.ReadFile(record)
	if err != nil || !bytes.Contains(data, []byte("unsaved: false")) {
		t.Fatalf("record = %s, %v", data, err)
	}
	if err := os.WriteFile(record, bytes.Replace(data, []byte("unsaved: false"), []byte("unsaved: true"), 1), 0o600); err != nil {
		t.Fatalf("write record: %v", err)
	}
	t.Chdir(t.TempDir())
	if err := os.WriteFile("agentopo.yaml", []byte(backgroundConfig), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	agree(t, b.stateDir)
	if res := b.execute(t, "", "open"); res.err != nil || !strings.Contains(res.stderr, "session "+id) || !strings.Contains(res.stderr, "ended unexpectedly") {
		t.Errorf("open = %v:\n%s", res.err, res.stderr)
	}
}

func TestDaemonNotRunning(t *testing.T) {
	b := newBackground(t)
	for _, args := range [][]string{{"daemon", "status"}, {"daemon", "stop"}} {
		if res := b.execute(t, "", args...); res.err != nil || !strings.Contains(res.stdout, "not running") {
			t.Errorf("%q = %v:\n%s", args, res.err, res.stdout)
		}
	}
	if b.starts != 0 {
		t.Error("looking at the background process started it")
	}
}
