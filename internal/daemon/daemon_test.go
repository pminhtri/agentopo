package daemon_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"agentopo/internal/config"
	"agentopo/internal/daemon"
	"agentopo/internal/sandbox"
)

func TestOutlivesClient(t *testing.T) {
	t.Parallel()

	f := newFixture(t, &fakeEngine{}, time.Minute)
	if _, err := f.client.Status(t.Context()); !errors.Is(err, daemon.ErrNotRunning) {
		t.Fatalf("Status() error = %v, want nothing to run before it is needed", err)
	}
	cfg := newConfig(t)
	id, access := f.mustOpen(t, cfg)

	// Another client stands for another terminal.
	other := daemon.NewClient(f.stateDir, testVersion, nil)
	status, err := other.Status(t.Context())
	if err != nil || len(status.Sessions) != 1 || status.Sessions[0].ID != id || status.Sessions[0].Access == nil || *status.Sessions[0].Access != access {
		t.Fatalf("Status() = %+v, %v", status, err)
	}
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", net.JoinHostPort(access.Host, strconv.Itoa(access.Port)))
	if err != nil {
		t.Fatalf("the sandbox is closed to SSH clients: %v", err)
	}
	_, _ = io.WriteString(conn, "data")
	answer := make([]byte, 4)
	if _, err := io.ReadFull(conn, answer); err != nil || string(answer) != "data" {
		t.Errorf("read = %q, %v", answer, err)
	}
	_ = conn.Close()

	closed, err := other.Close(t.Context(), id)
	if err != nil || closed.Err != nil || closed.Result.SessionID != id || !closed.Result.Resumable || len(closed.Result.Changes.Changes) == 0 {
		t.Fatalf("Close() = %+v, %v", closed, err)
	}
	if _, err := other.Close(t.Context(), id); !errors.Is(err, daemon.ErrNotOpen) {
		t.Errorf("second Close() error = %v, want ErrNotOpen", err)
	}

	again, _, err := f.client.Resume(t.Context(), id, daemon.ResumeRequest{Keep: true}, daemon.Observer{})
	if err != nil || again == nil || *again != access {
		t.Errorf("Resume() = %+v, %v; want the same address %+v", again, err, access)
	}
}

func TestLeavingEarlyCancels(t *testing.T) {
	t.Parallel()

	f := newFixture(t, &fakeEngine{neverReady: true}, time.Minute)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, _, err := f.client.Open(ctx, daemon.OpenRequest{Config: newConfig(t), Keep: true}, daemon.Observer{OnCreated: func(daemon.Created) { cancel() }})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Open() error = %v, want it canceled", err)
	}
	eventually(t, "the abandoned sandbox closes", func() bool {
		status, err := f.client.Status(t.Context())
		return err == nil && len(status.Sessions) == 0
	})
}

func TestIdleProcessEnds(t *testing.T) {
	t.Parallel()

	f := newFixture(t, &fakeEngine{}, 300*time.Millisecond)
	id, _ := f.mustOpen(t, newConfig(t))
	select {
	case err := <-f.ended:
		t.Fatalf("the background process ended with an open sandbox: %v", err)
	case <-time.After(900 * time.Millisecond):
	}
	if _, err := f.client.Close(t.Context(), id); err != nil {
		t.Fatalf("Close() error: %v", err)
	}
	f.waitForEnd(t)
	// The next sandbox starts it again.
	f.mustOpen(t, newConfig(t))
}

// A process that is about to end must not fail the commands that reach it at that moment.
func TestAskingWhileEnding(t *testing.T) {
	t.Parallel()

	const idle = 200 * time.Millisecond
	f := newFixture(t, &fakeEngine{}, idle)
	for i := range 16 {
		id, _ := f.mustOpen(t, newConfig(t))
		if closed, err := f.client.Close(t.Context(), id); err != nil || closed.Err != nil {
			t.Fatalf("Close() = %+v, %v", closed, err)
		}
		time.Sleep(idle + time.Duration(i-2)*5*time.Millisecond)
		if _, err := f.client.Status(t.Context()); err != nil && !errors.Is(err, daemon.ErrNotRunning) {
			t.Fatalf("Status() error: %v", err)
		}
	}
}

func TestShutdown(t *testing.T) {
	t.Parallel()

	f := newFixture(t, &fakeEngine{}, time.Minute)
	first, _ := f.mustOpen(t, newConfig(t))
	second, _ := f.mustOpen(t, newConfig(t))
	if _, err := f.client.Shutdown(t.Context(), false); !errors.Is(err, daemon.ErrSessionsOpen) {
		t.Fatalf("Shutdown() error = %v, want it refused", err)
	}
	closed, err := f.client.Shutdown(t.Context(), true)
	if err != nil || len(closed) != 2 {
		t.Fatalf("Shutdown() = %+v, %v; want both sandboxes", closed, err)
	}
	for _, c := range closed {
		if c.Err != nil || c.Result.Changes.Dir == "" || (c.Result.SessionID != first && c.Result.SessionID != second) {
			t.Errorf("closed = %+v", c)
		}
	}
	f.waitForEnd(t)
	if _, err := f.client.Status(t.Context()); !errors.Is(err, daemon.ErrNotRunning) {
		t.Errorf("Status() error = %v, want ErrNotRunning", err)
	}
}

func TestOtherVersion(t *testing.T) {
	t.Parallel()

	f := newFixture(t, &fakeEngine{}, time.Minute)
	id, _ := f.mustOpen(t, newConfig(t))
	newer := daemon.NewClient(f.stateDir, "v2.0.0", f.starter(t, "v2.0.0", time.Minute))
	if _, _, err := newer.Open(t.Context(), daemon.OpenRequest{Config: newConfig(t)}, daemon.Observer{}); err == nil || !strings.Contains(err.Error(), testVersion) {
		t.Fatalf("Open() error = %v, want the open sandbox respected", err)
	}
	if _, err := f.client.Close(t.Context(), id); err != nil {
		t.Fatalf("Close() error: %v", err)
	}
	if access, _, err := newer.Open(t.Context(), daemon.OpenRequest{Config: newConfig(t)}, daemon.Observer{}); err != nil || access == nil {
		t.Fatalf("Open() = %+v, %v", access, err)
	}
	if status, err := newer.Status(t.Context()); err != nil || status.Version != "v2.0.0" {
		t.Errorf("Status() = %+v, %v", status, err)
	}
}

func TestUnseenFailure(t *testing.T) {
	t.Parallel()

	engine := &fakeEngine{attachErr: errors.New("engine failure")}
	f := newFixture(t, engine, time.Minute)
	id, _ := f.mustOpen(t, newConfig(t))
	if err := engine.Stop(t.Context(), id); err != nil {
		t.Fatalf("Stop() error: %v", err)
	}
	var status daemon.Status
	eventually(t, "the failure is reported", func() bool {
		status, _ = f.client.Status(t.Context())
		return len(status.Ended) == 1 && len(status.Sessions) == 0
	})
	if status.Ended[0].ID != id || !strings.Contains(status.Ended[0].Reason, "engine failure") {
		t.Errorf("ended = %+v", status.Ended)
	}
	if access, _, err := f.client.Resume(t.Context(), id, daemon.ResumeRequest{Keep: true}, daemon.Observer{}); err != nil || access == nil {
		t.Fatalf("Resume() = %+v, %v", access, err)
	}
	if status, err := f.client.Status(t.Context()); err != nil || len(status.Ended) != 0 {
		t.Errorf("Status() = %+v, %v; want the failure settled", status, err)
	}
}

func TestUnsavedChanges(t *testing.T) {
	t.Parallel()

	f := newFixture(t, &fakeEngine{copyOutErr: errors.New("disk full")}, time.Minute)
	id, _ := f.mustOpen(t, newConfig(t))
	closed, err := f.client.Close(t.Context(), id)
	if err != nil || !errors.Is(closed.Result.CleanupErr, sandbox.ErrUnsaved) || strings.Count(closed.Result.CleanupErr.Error(), "disk full") != 1 {
		t.Errorf("Close() = %+v, %v; want ErrUnsaved with the reason", closed, err)
	}
}

const exampleKey = "real-key-of-the-user"

func TestKeysStayInMemory(t *testing.T) {
	t.Parallel()

	engine := &fakeEngine{}
	f := newFixture(t, engine, time.Minute)
	definition := "key_env: EXAMPLE_KEY\nhost: api.example.test\nheader: Authorization\nscheme: Bearer\nallow: [POST /v1/run]\nenv: {EXAMPLE_URL: \"{{base_url}}\"}\n"
	folder := filepath.Join(f.stateDir, "providers")
	if err := errors.Join(os.Mkdir(folder, 0o750), os.WriteFile(filepath.Join(folder, "example.yaml"), []byte(definition), 0o600)); err != nil {
		t.Fatalf("write provider: %v", err)
	}
	cfg := newConfig(t)
	cfg.Credentials = []string{"example"}

	if access, closed, err := f.client.Open(t.Context(), daemon.OpenRequest{Config: cfg}, daemon.Observer{}); err != nil || access != nil || closed.Err == nil || !strings.Contains(closed.Err.Error(), "EXAMPLE_KEY") {
		t.Fatalf("Open() without a key = %+v, %+v, %v", access, closed, err)
	}
	keys, err := sandbox.ReadKeys(f.stateDir, cfg.Credentials, func(name string) (string, bool) { return exampleKey, name == "EXAMPLE_KEY" })
	if err != nil {
		t.Fatalf("ReadKeys() error: %v", err)
	}
	access, closed, err := f.client.Open(t.Context(), daemon.OpenRequest{Config: cfg, Keep: true, Keys: keys}, daemon.Observer{})
	if err != nil || access == nil {
		t.Fatalf("Open() = %+v, %+v, %v", access, closed, err)
	}
	if !strings.Contains(engine.proxySettings(), exampleKey) {
		t.Error("the broker did not get the key")
	}
	// Malformed requests must not repeat what they contain.
	for _, body := range []string{`{"keys":{"EXAMPLE_KEY":"` + exampleKey + `"},"` + exampleKey + `":1}`, `{"keys":"` + exampleKey + `"}`, `{} ` + exampleKey} {
		if code, answer := f.post(t, "/v1/sessions", body); code != http.StatusBadRequest || strings.Contains(answer, exampleKey) {
			t.Errorf("answer = %d %s", code, answer)
		}
	}
	if _, err := f.client.Shutdown(t.Context(), true); err != nil {
		t.Fatalf("Shutdown() error: %v", err)
	}
	f.waitForEnd(t)

	files := 0
	err = filepath.WalkDir(f.stateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		files++
		data, err := os.ReadFile(path)
		if bytes.Contains(data, []byte(exampleKey)) {
			t.Errorf("the key was written to %s", path)
		}
		return err
	})
	if err != nil || files < 3 {
		t.Errorf("searched %d files: %v", files, err)
	}
}

// post sends a request that Client would never send.
func (f *fixture) post(t *testing.T, path, body string) (int, string) {
	t.Helper()
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(f.stateDir, "daemon", "control.sock"))
	}}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://agentopo"+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	answer, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return res.StatusCode, string(answer)
}

func TestRefusedRequests(t *testing.T) {
	t.Parallel()

	f := newFixture(t, &fakeEngine{}, time.Minute)
	id, _ := f.mustOpen(t, newConfig(t))
	if _, err := f.client.Close(t.Context(), id); err != nil {
		t.Fatalf("Close() error: %v", err)
	}
	for name, tc := range map[string]struct {
		change func(*config.Config)
		want   string
	}{
		"relative folder": {func(c *config.Config) { c.Workspace.Host = "project" }, "not an absolute path"},
		"plain container": {func(c *config.Config) { c.Isolation = config.IsolationContainer }, "--foreground"},
		"no image":        {func(c *config.Config) { c.Image = "" }, "image is required"},
	} {
		cfg := newConfig(t)
		tc.change(&cfg)
		if access, _, err := f.client.Open(t.Context(), daemon.OpenRequest{Config: cfg}, daemon.Observer{}); err == nil || access != nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Open() = %+v, %v; want %q", name, access, err, tc.want)
		}
	}
	broken := newConfig(t)
	broken.Resources.PIDsLimit = 0
	if _, _, err := f.client.Resume(t.Context(), id, daemon.ResumeRequest{Config: &broken}, daemon.Observer{}); err == nil {
		t.Error("Resume() with an unlimited sandbox = nil, want an error")
	}
	for _, unknown := range []string{"cafebabe", "..", "a/b", ""} {
		if _, _, err := f.client.Resume(t.Context(), unknown, daemon.ResumeRequest{}, daemon.Observer{}); err == nil {
			t.Errorf("Resume(%q) = nil, want an error", unknown)
		}
		if _, err := f.client.Close(t.Context(), unknown); err == nil {
			t.Errorf("Close(%q) = nil, want an error", unknown)
		}
	}
	if status, err := f.client.Status(t.Context()); err != nil || len(status.Sessions) != 0 {
		t.Errorf("Status() = %+v, %v; want nothing started", status, err)
	}
}

func TestLogStaysSmall(t *testing.T) {
	t.Parallel()

	f := newFixture(t, &fakeEngine{}, time.Minute)
	log := daemon.LogFile(f.stateDir)
	if err := errors.Join(os.MkdirAll(filepath.Dir(log), 0o700), os.WriteFile(log, make([]byte, 5<<20), 0o600)); err != nil {
		t.Fatalf("write log: %v", err)
	}
	f.mustOpen(t, newConfig(t))
	info, err := os.Stat(log)
	old, oldErr := os.Stat(log + ".old")
	if err != nil || oldErr != nil || info.Size() > 1<<20 || old.Size() != 5<<20 {
		t.Errorf("log = %v, %v; old log = %v, %v", info, err, old, oldErr)
	}
}

func TestLongPathIsExplained(t *testing.T) {
	t.Parallel()

	err := daemon.Run(t.Context(), daemon.Options{StateDir: filepath.Join(t.TempDir(), strings.Repeat("a", 100))})
	if err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("Run() error = %v, want an explanation", err)
	}
}
