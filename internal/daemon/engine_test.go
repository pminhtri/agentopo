package daemon_test

import (
	"archive/tar"
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agentopo/internal/config"
	"agentopo/internal/daemon"
	"agentopo/internal/runtime"
	"agentopo/internal/sandbox"
)

const (
	testVersion = "v1.0.0"
	patience    = 20 * time.Second
)

// fakeEngine runs sandboxes that last until somebody stops them.
type fakeEngine struct {
	sandbox.Runtime

	mu      sync.Mutex
	running map[string]chan struct{}
	proxy   string

	// neverReady keeps SSH clients out, as while an image is being built.
	neverReady bool
	copyOutErr error
	attachErr  error
}

func (f *fakeEngine) Name() string { return "fake" }

func (f *fakeEngine) Create(_ context.Context, spec runtime.SandboxSpec) (runtime.SandboxInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.running == nil {
		f.running = make(map[string]chan struct{})
	}
	f.running[spec.SessionID] = make(chan struct{})
	return runtime.SandboxInfo{SessionID: spec.SessionID, WorkspaceHost: spec.WorkspaceHost, Home: "/home/agent"}, nil
}

func (f *fakeEngine) Owner(context.Context, string) (runtime.Owner, error) {
	return runtime.Owner{Name: "agent", UID: 1000, GID: 1000, Home: "/home/agent"}, nil
}

func (f *fakeEngine) CopyIn(_ context.Context, _ string, _ runtime.Owner, archive io.Reader) error {
	_, err := io.Copy(io.Discard, archive)
	return err
}

func (f *fakeEngine) CopyOut(_ context.Context, _ string, w io.Writer) error {
	if f.copyOutErr != nil {
		return f.copyOutErr
	}
	tw := tar.NewWriter(w)
	return errors.Join(tw.WriteHeader(&tar.Header{Name: "made.txt", Typeflag: tar.TypeReg}), tw.Close())
}

func (f *fakeEngine) Attach(_ context.Context, id string, _ runtime.IOStreams) (int, error) {
	f.mu.Lock()
	stopped := f.running[id]
	f.mu.Unlock()
	<-stopped
	return 0, f.attachErr
}

func (f *fakeEngine) Exec(_ context.Context, _ string, streams runtime.IOStreams, _ ...string) error {
	if f.neverReady {
		return runtime.ErrNotRunning
	}
	_, err := io.Copy(streams.Stdout, streams.Stdin)
	return err
}

func (f *fakeEngine) Stop(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if stopped, ok := f.running[id]; ok {
		select {
		case <-stopped:
		default:
			close(stopped)
		}
	}
	return nil
}

func (f *fakeEngine) Kill(ctx context.Context, id string) error { return f.Stop(ctx, id) }

func (f *fakeEngine) Release(context.Context, string) error { return nil }

func (f *fakeEngine) Remove(context.Context, string, bool) error { return nil }

func (f *fakeEngine) PrepareProxy(context.Context, string, []byte) error { return nil }

func (f *fakeEngine) ProxyAddress(context.Context, string) (string, error) { return "172.18.0.2", nil }

// ServeProxy keeps the settings, which contain the keys, and ends when its input closes.
func (f *fakeEngine) ServeProxy(_ context.Context, _ string, streams runtime.IOStreams) error {
	in := bufio.NewReader(streams.Stdin)
	line, err := in.ReadString('\n')
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.proxy = line
	f.mu.Unlock()
	if _, err := io.WriteString(streams.Stdout, `{"ready":true}`+"\n"); err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, in)
	_, err = io.WriteString(streams.Stdout, `{"end":true}`+"\n")
	return err
}

func (f *fakeEngine) proxySettings() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.proxy
}

func (f *fakeEngine) open(stateDir string) sandbox.OpenFunc {
	return func(_ context.Context, _ sandbox.Backend, progress io.Writer, opts ...sandbox.Option) (*sandbox.Manager, error) {
		if _, err := io.WriteString(progress, "connecting\n"); err != nil {
			return nil, err
		}
		return sandbox.NewManager(f, append([]sandbox.Option{
			sandbox.WithStateDir(stateDir), sandbox.WithProxyProgram(func() ([]byte, error) { return []byte("program"), nil }),
		}, opts...)...), nil
	}
}

// fixture runs the background process inside the test.
type fixture struct {
	engine   *fakeEngine
	stateDir string
	client   *daemon.Client
	// ended receives the result of each background process.
	ended chan error
}

func newFixture(t *testing.T, engine *fakeEngine, idle time.Duration) *fixture {
	t.Helper()
	f := &fixture{engine: engine, stateDir: t.TempDir(), ended: make(chan error, 64)}
	f.client = daemon.NewClient(f.stateDir, testVersion, f.starter(t, testVersion, idle))
	return f
}

func (f *fixture) starter(t *testing.T, version string, idle time.Duration) func(string) error {
	return func(stateDir string) error {
		ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.ended <- daemon.Run(ctx, daemon.Options{StateDir: stateDir, Version: version, Open: f.engine.open(stateDir), Idle: idle})
		}()
		t.Cleanup(func() {
			cancel()
			<-done
		})
		return nil
	}
}

func (f *fixture) waitForEnd(t *testing.T) {
	t.Helper()
	select {
	case err := <-f.ended:
		if err != nil {
			t.Errorf("Run() error: %v", err)
		}
	case <-time.After(patience):
		t.Fatal("the background process did not end")
	}
}

func newConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.Image, cfg.FS.Audit = "agent:latest", false
	cfg.Workspace.Host = t.TempDir()
	if err := os.WriteFile(filepath.Join(cfg.Workspace.Host, "notes.txt"), []byte("original"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	return cfg
}

// mustOpen returns the session ID and the address of a new sandbox.
func (f *fixture) mustOpen(t *testing.T, cfg config.Config) (string, sandbox.AccessInfo) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	var (
		id       string
		progress strings.Builder
	)
	access, closed, err := f.client.Open(ctx, daemon.OpenRequest{Config: cfg, Keep: true}, daemon.Observer{
		Progress: &progress, OnCreated: func(c daemon.Created) { id = c.Info.SessionID },
	})
	if err != nil || access == nil || id == "" || progress.String() != "connecting\n" {
		t.Fatalf("Open() = %+v, %+v, %v with session %q and progress %q", access, closed, err, id, progress.String())
	}
	return id, *access
}

func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if check() {
			return
		}
	}
	t.Fatalf("did not happen: %s", what)
}
