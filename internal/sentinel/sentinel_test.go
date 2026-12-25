package sentinel_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"agentopo/internal/audit"
	"agentopo/internal/sentinel"
)

const testContainer = "c1"

// pipeListener hands out in-memory connections, which keep message boundaries like gVisor's socket.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "unix"} }

func (l *pipeListener) dial(t testing.TB) net.Conn {
	t.Helper()
	client, server := net.Pipe()
	select {
	case l.conns <- server:
	case <-l.done:
		t.Fatal("listener is closed")
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

type harness struct {
	trace, control *pipeListener
	stop           context.CancelFunc
}

func startServer(t testing.TB, opts ...sentinel.Option) *harness {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	h := &harness{trace: newPipeListener(), control: newPipeListener(), stop: cancel}
	done := make(chan error, 1)
	server := sentinel.NewServer("amd64", slog.New(slog.DiscardHandler), opts...)
	go func() { done <- server.Serve(ctx, h.trace, h.control) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve() error: %v", err)
		}
	})
	return h
}

// streamOutput signals once the first line, which announces readiness, has been written.
type streamOutput struct {
	bytes.Buffer
	ready chan struct{}
	once  sync.Once
}

func (o *streamOutput) Write(p []byte) (int, error) {
	n, err := o.Buffer.Write(p)
	o.once.Do(func() { close(o.ready) })
	return n, err
}

type hostStream struct {
	out  *streamOutput
	done chan error
	conn net.Conn
}

func testRequest() sentinel.Request {
	return sentinel.Request{
		Container: testContainer, Workspace: "/workspace", Home: "/home/agent",
		DenyRead: []string{"**/.env", "**/*.pem"},
	}
}

func (h *harness) open(t testing.TB, req sentinel.Request) *hostStream {
	t.Helper()
	s := &hostStream{out: &streamOutput{ready: make(chan struct{})}, done: make(chan error, 1), conn: h.control.dial(t)}
	go func() { s.done <- sentinel.Stream(t.Context(), s.conn, req, s.out) }()
	select {
	case <-s.out.ready:
	case err := <-s.done:
		t.Fatalf("Stream() ended before it was ready: %v", err)
	}
	return s
}

func (s *hostStream) events(t testing.TB) []audit.Event {
	t.Helper()
	if err := <-s.done; err != nil {
		t.Fatalf("Stream() error: %v", err)
	}
	ready, rest, _ := strings.Cut(s.out.String(), "\n")
	if ready != `{"ready":true}` {
		t.Fatalf("first line = %q, want the ready line", ready)
	}
	var events []audit.Event
	dec := audit.NewSourceDecoder(strings.NewReader(rest))
	for {
		e, err := dec.Next()
		if errors.Is(err, io.EOF) {
			return events
		}
		if err != nil {
			t.Fatalf("decode event: %v", err)
		}
		events = append(events, e)
	}
}

// sandbox plays gVisor for a sandbox whose first process ends normally.
func (h *harness) sandbox(t testing.TB, messages ...[]byte) {
	t.Helper()
	h.crashingSandbox(t, append(slices.Clone(messages), taskExit(1, 1))...)
}

// crashingSandbox shakes hands, sends the messages, and hangs up.
func (h *harness) crashingSandbox(t testing.TB, messages ...[]byte) {
	t.Helper()
	conn := h.trace.dial(t)
	if _, err := conn.Write([]byte{0x08, 0x01}); err != nil {
		t.Fatalf("send handshake: %v", err)
	}
	if n, err := conn.Read(make([]byte, 64)); err != nil || n == 0 {
		t.Fatalf("read handshake reply: %d, %v", n, err)
	}
	for _, m := range messages {
		if _, err := conn.Write(m); err != nil {
			break
		}
	}
	_ = conn.Close()
}

type openCall struct {
	path, cwd, dirPath string
	dirFD              int64
	flags, errno       uint64
	pid, result        uint64
	dropped            uint32
	container          string
}

func message(msgType uint16, dropped uint32, payload []byte) []byte {
	out := binary.NativeEndian.AppendUint16(nil, 8)
	out = binary.NativeEndian.AppendUint16(out, msgType)
	out = binary.NativeEndian.AppendUint32(out, dropped)
	return append(out, payload...)
}

func number(b []byte, num protowire.Number, v uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(b, num, protowire.VarintType), v)
}

func text(b []byte, num protowire.Number, v string) []byte {
	return protowire.AppendString(protowire.AppendTag(b, num, protowire.BytesType), v)
}

func (c openCall) context() string {
	container := c.container
	if container == "" {
		container = testContainer
	}
	ctx := number(nil, 1, uint64(time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC).UnixNano()))
	ctx = number(ctx, 4, max(c.pid, 1))
	return string(text(text(text(ctx, 6, container), 8, c.cwd), 9, "tool"))
}

func (c openCall) message() []byte {
	dirFD := c.dirFD
	if dirFD == 0 {
		dirFD = -100
	}
	body := text(nil, 1, c.context())
	body = text(body, 2, string(number(number(nil, 1, c.result), 2, c.errno)))
	body = number(body, 4, uint64(dirFD))
	body = text(text(body, 5, c.dirPath), 6, c.path)
	return message(7, c.dropped, number(body, 7, c.flags))
}

func rawCall(sysno uint64) []byte {
	return message(6, 0, number(text(nil, 1, openCall{}.context()), 4, sysno))
}

func rawResult(sysno, result uint64) []byte {
	body := text(nil, 1, openCall{}.context())
	body = text(body, 2, string(number(nil, 1, result)))
	return message(6, 0, number(body, 4, sysno))
}

func taskExit(pid, tid uint64) []byte {
	return message(5, 0, text(nil, 1, string(number(number(text(nil, 6, testContainer), 4, pid), 2, tid))))
}

func recordedSession(t testing.TB) [][]byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "session.bin"))
	if err != nil {
		t.Fatalf("read recording: %v", err)
	}
	var messages [][]byte
	for len(data) > 0 {
		n := binary.LittleEndian.Uint32(data)
		messages = append(messages, data[4:4+n])
		data = data[4+n:]
	}
	return messages
}

// The recording holds the raw messages of gVisor release-20261221.0 for a short shell script.
func TestReplayRecordedSession(t *testing.T) {
	t.Parallel()

	messages := recordedSession(t)
	container := string(findContainerID(t, messages[1]))
	req := testRequest()
	req.Container = container

	h := startServer(t)
	stream := h.open(t, req)
	h.sandbox(t, messages[1:]...)
	events := stream.events(t)

	for i, e := range events {
		if e.SrcSeq != uint64(i+1) {
			t.Fatalf("event %d has src_seq %d", i, e.SrcSeq)
		}
	}
	tests := []struct {
		name  string
		match func(audit.Event) bool
	}{
		{"process start", func(e audit.Event) bool {
			return e.Kind == audit.KindProcessExec && e.Exe == "/usr/bin/cat" && e.PPID != 0
		}},
		{"workspace read", func(e audit.Event) bool {
			return e.Path == "/workspace/notes.txt" && e.Op == audit.OpRead && e.Outcome == audit.OutcomeOK && e.Process == "cat" && !e.Sensitive
		}},
		{"missing secret", func(e audit.Event) bool {
			return e.Path == "/workspace/.env" && e.Outcome == audit.OutcomeNotFound && e.Rule == "**/.env"
		}},
		{"write", func(e audit.Event) bool { return e.Path == "/workspace/new.txt" && e.Op == audit.OpWrite }},
		{"denied system read keeps its path", func(e audit.Event) bool { return e.Path == "/root/x" && e.Outcome == audit.OutcomeDenied }},
		{"rename without path", func(e audit.Event) bool {
			return e.Op == audit.OpRename && e.PathUnknown && e.Outcome == audit.OutcomeOK
		}},
		{"delete without path", func(e audit.Event) bool { return e.Op == audit.OpDelete && e.PathUnknown }},
		{"libraries merged", func(e audit.Event) bool { return e.Path == "/" && e.Zone == audit.ZoneSystem && e.Count > 1 }},
	}
	for _, tc := range tests {
		if !slices.ContainsFunc(events, tc.match) {
			t.Errorf("no event for %s in:\n%s", tc.name, stream.out.String())
		}
	}
}

// findContainerID finds the 64-digit container ID in a raw message.
func findContainerID(t *testing.T, raw []byte) []byte {
	t.Helper()
	start := -1
	for i, b := range raw {
		hex := (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')
		switch {
		case !hex:
			start = -1
		case start < 0:
			start = i
		case i-start == 63:
			return raw[start : i+1]
		default:
		}
	}
	t.Fatal("no container ID in the recording")
	return nil
}

func TestOpenClassification(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		call openCall
		want audit.Event
	}{
		{"relative to cwd", openCall{path: "../b", cwd: "/workspace/a"}, audit.Event{Path: "/workspace/b", Zone: audit.ZoneWorkspace, Op: audit.OpRead}},
		{"relative to directory", openCall{path: ".env", cwd: "/", dirFD: 5, dirPath: "/workspace/d"}, audit.Event{Path: "/workspace/d/.env", Zone: audit.ZoneWorkspace, Op: audit.OpRead, Rule: "**/.env"}},
		{"unknown base", openCall{path: "a"}, audit.Event{PathUnknown: true, Op: audit.OpRead}},
		{"home secret", openCall{path: "/home/agent/k.pem"}, audit.Event{Path: "/home/agent/k.pem", Zone: audit.ZoneHome, Op: audit.OpRead, Rule: "**/*.pem"}},
		{"system certificate is not a secret", openCall{path: "/etc/ssl/ca.pem", flags: 1}, audit.Event{Path: "/etc/ssl/ca.pem", Zone: audit.ZoneSystem, Op: audit.OpWrite}},
		{"similar prefix", openCall{path: "/workspace2/.env", flags: 2}, audit.Event{Path: "/workspace2/.env", Zone: audit.ZoneSystem, Op: audit.OpWrite}},
		{"create", openCall{path: "/tmp/x", flags: 0x40}, audit.Event{Path: "/tmp/x", Zone: audit.ZoneTemp, Op: audit.OpWrite}},
		{"invalid UTF-8 secret", openCall{path: "/workspace/\xff/.env"}, audit.Event{Path: "/workspace/\uFFFD/.env", Zone: audit.ZoneWorkspace, Op: audit.OpRead, Rule: "**/.env"}},
		{"endless path", openCall{path: "/" + strings.Repeat("a", 100_000)}, audit.Event{PathUnknown: true, Op: audit.OpRead}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := startServer(t)
			stream := h.open(t, testRequest())
			h.sandbox(t, tc.call.message())
			events := stream.events(t)
			if len(events) != 1 {
				t.Fatalf("got %d events, want 1: %+v", len(events), events)
			}
			got := events[0]
			if got.Path != tc.want.Path || got.PathUnknown != tc.want.PathUnknown || got.Zone != tc.want.Zone || got.Op != tc.want.Op || got.Rule != tc.want.Rule {
				t.Errorf("event = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestRepeatedAccessesMerge(t *testing.T) {
	t.Parallel()

	h := startServer(t)
	stream := h.open(t, testRequest())
	var messages [][]byte
	for range 500 {
		messages = append(messages, openCall{path: "/workspace/a"}.message(), openCall{path: "/workspace/a", pid: 2}.message())
	}
	h.sandbox(t, messages...)

	var total uint64
	events := stream.events(t)
	for _, e := range events {
		total += e.Count
	}
	if total != 1000 || len(events) > 20 {
		t.Errorf("%d events count %d accesses, want 1000 in a few events", len(events), total)
	}
}

func TestOverloadIsReportedAndKeepsSensitiveEvents(t *testing.T) {
	t.Parallel()

	const total = 500
	h := startServer(t, sentinel.WithBufferBytes(8<<10))
	first := h.open(t, testRequest())
	_ = first.conn.Close()
	if err := <-first.done; !errors.Is(err, sentinel.ErrInterrupted) {
		t.Fatalf("Stream() error = %v, want ErrInterrupted", err)
	}

	messages := [][]byte{openCall{path: "/workspace/.env"}.message()}
	for i := range total - 1 {
		messages = append(messages, openCall{path: fmt.Sprintf("/workspace/f%d", i)}.message())
	}
	h.sandbox(t, messages...)

	events := h.open(t, testRequest()).events(t)
	var kept, lost uint64
	for _, e := range events {
		if e.Kind == audit.KindGap {
			lost += e.Lost
			if e.Reason != audit.GapBufferFull {
				t.Errorf("gap reason = %q, want %q", e.Reason, audit.GapBufferFull)
			}
			continue
		}
		kept++
	}
	if lost == 0 || kept+lost != total {
		t.Errorf("kept %d and lost %d, want a loss and %d together", kept, lost, total)
	}
	if !events[0].Sensitive {
		t.Errorf("first event = %+v, want the sensitive one to survive", events[0])
	}
}

func TestSourceProblemsBecomeGaps(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		messages [][]byte
		reason   audit.GapReason
		lost     uint64
	}{
		{"dropped by gVisor", [][]byte{openCall{path: "/workspace/a"}.message(), openCall{path: "/workspace/b", dropped: 7}.message()}, audit.GapSourceDropped, 7},
		{"malformed message", [][]byte{openCall{path: "/workspace/a"}.message(), {1, 2, 3}}, audit.GapSourceError, 0},
		{"container changed", [][]byte{openCall{path: "/workspace/a"}.message(), openCall{path: "/x", container: "c2"}.message()}, audit.GapSourceError, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := startServer(t)
			stream := h.open(t, testRequest())
			h.sandbox(t, tc.messages...)
			events := stream.events(t)
			if !slices.ContainsFunc(events, func(e audit.Event) bool {
				return e.Kind == audit.KindGap && e.Reason == tc.reason && e.Lost == tc.lost
			}) {
				t.Errorf("no %q gap of %d in %+v", tc.reason, tc.lost, events)
			}
			if !slices.ContainsFunc(events, func(e audit.Event) bool { return e.Path == "/workspace/a" }) {
				t.Errorf("earlier event is missing in %+v", events)
			}
		})
	}
}

func TestDeadSandboxIsReported(t *testing.T) {
	t.Parallel()

	died := func(e audit.Event) bool { return e.Reason == audit.GapSandboxDied }
	first := openCall{path: "/workspace/a"}.message()
	for name, exits := range map[string][][]byte{
		"no exit at all":              {first},
		"only another process exited": {first, taskExit(2, 2)},
		"only another thread exited":  {first, taskExit(1, 5)},
	} {
		h := startServer(t)
		stream := h.open(t, testRequest())
		h.crashingSandbox(t, exits...)
		if events := stream.events(t); !slices.ContainsFunc(events, died) {
			t.Errorf("%s: no sign of the dead sandbox in %+v", name, events)
		}
	}

	h := startServer(t)
	stream := h.open(t, testRequest())
	h.sandbox(t, first)
	if events := stream.events(t); slices.ContainsFunc(events, died) {
		t.Errorf("an ordinary end was reported as a crash: %+v", events)
	}
}

func TestAbandonedSandboxIsEnded(t *testing.T) {
	t.Parallel()

	killed := make(chan string, 100)
	h := startServer(t, sentinel.WithAbandonLimit(300*time.Millisecond), sentinel.WithKill(func(_ context.Context, id string) error {
		killed <- id
		return nil
	}))
	host := h.open(t, testRequest())
	conn := h.trace.dial(t)
	if _, err := conn.Write([]byte{0x08, 0x01}); err != nil {
		t.Fatalf("send handshake: %v", err)
	}
	if _, err := conn.Read(make([]byte, 64)); err != nil {
		t.Fatalf("read handshake reply: %v", err)
	}
	if _, err := conn.Write(openCall{path: "/workspace/a"}.message()); err != nil {
		t.Fatalf("send event: %v", err)
	}
	select {
	case id := <-killed:
		t.Fatalf("%s was ended while the host still reads", id)
	case <-time.After(time.Second):
	}

	_ = host.conn.Close()
	select {
	case id := <-killed:
		if id != testContainer {
			t.Errorf("ended %q, want %q", id, testContainer)
		}
	case <-time.After(20 * time.Second):
		t.Error("the sandbox keeps running although nobody records it")
	}
}

func TestAwaitReady(t *testing.T) {
	t.Parallel()

	r := strings.NewReader("{\"ready\":true}\nrest")
	if err := sentinel.AwaitReady(r); err != nil {
		t.Fatalf("AwaitReady() error: %v", err)
	}
	if rest, _ := io.ReadAll(r); string(rest) != "rest" {
		t.Errorf("AwaitReady() consumed events, left %q", rest)
	}
	for _, input := range []string{"", "{\"ready\":true}", "{\"error\":\"no\"}\n", strings.Repeat("x", 100)} {
		if err := sentinel.AwaitReady(strings.NewReader(input)); err == nil {
			t.Errorf("AwaitReady(%.20q) = nil, want error", input)
		}
	}
}

func TestStreamResumesAndReplaces(t *testing.T) {
	t.Parallel()

	h := startServer(t)
	old := h.open(t, testRequest())
	current := h.open(t, testRequest())
	if err := <-old.done; !errors.Is(err, sentinel.ErrInterrupted) {
		t.Errorf("replaced Stream() error = %v, want ErrInterrupted", err)
	}
	h.sandbox(t, rawCall(87), rawCall(82), rawCall(437), rawCall(1))
	if got := len(current.events(t)); got != 3 {
		t.Fatalf("got %d events, want 3 (unknown system calls are ignored)", got)
	}

	resumed := testRequest()
	resumed.After = 2
	events := h.open(t, resumed).events(t)
	if len(events) != 1 || events[0].SrcSeq != 3 || events[0].Op != audit.OpOpen {
		t.Errorf("resumed events = %+v, want only the third", events)
	}
}

func TestServerRefusesRequests(t *testing.T) {
	t.Parallel()

	h := startServer(t)
	h.open(t, testRequest())

	tests := []struct {
		name   string
		change func(*sentinel.Request)
		want   string
	}{
		{"no container", func(r *sentinel.Request) { r.Container = "" }, "container is required"},
		{"relative workspace", func(r *sentinel.Request) { r.Workspace = "ws" }, "clean absolute path"},
		{"root home", func(r *sentinel.Request) { r.Home = "/" }, "clean absolute path"},
		{"bad rule", func(r *sentinel.Request) { r.DenyRead = []string{"/etc"} }, "deny_read"},
		{"other settings", func(r *sentinel.Request) { r.DenyRead = nil }, "different settings"},
		{"resume unknown", func(r *sentinel.Request) { r.Container, r.After = "c9", 4 }, "unknown container"},
		{"resume unknown without events", func(r *sentinel.Request) { r.Container, r.Resume = "c9", true }, "unknown container"},
		{"resume too far", func(r *sentinel.Request) { r.After = 99 }, ""},
	}
	for _, tc := range tests {
		req := testRequest()
		tc.change(&req)
		err := sentinel.Stream(t.Context(), h.control.dial(t), req, io.Discard)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Stream() error = %v, want containing %q", tc.name, err, tc.want)
		}
	}
}

func TestStreamReportsLostSentinel(t *testing.T) {
	t.Parallel()

	h := startServer(t)
	stream := h.open(t, testRequest())
	h.stop()
	if err := <-stream.done; !errors.Is(err, sentinel.ErrInterrupted) {
		t.Errorf("Stream() error = %v, want ErrInterrupted", err)
	}
}

func TestUnannouncedContainerIsDisconnected(t *testing.T) {
	t.Parallel()

	h := startServer(t)
	conn := h.trace.dial(t)
	if _, err := conn.Write([]byte{0x08, 0x01}); err != nil {
		t.Fatalf("send handshake: %v", err)
	}
	if _, err := conn.Read(make([]byte, 64)); err != nil {
		t.Fatalf("read handshake reply: %v", err)
	}
	if _, err := conn.Write(openCall{path: "/a"}.message()); err != nil {
		t.Fatalf("send message: %v", err)
	}
	if _, err := conn.Read(make([]byte, 64)); !errors.Is(err, io.EOF) {
		t.Errorf("Read() error = %v, want EOF", err)
	}
}

func TestTraceConfig(t *testing.T) {
	t.Parallel()

	for arch, want := range map[string][]string{
		"amd64": {"syscall/openat/exit", "syscall/open/exit", "syscall/sysno/87/exit", "syscall/sysno/437/exit"},
		"arm64": {"syscall/openat/exit", "syscall/sysno/35/exit", "syscall/sysno/437/exit"},
	} {
		raw, err := sentinel.TraceConfig(arch, "/run/x.sock")
		if err != nil {
			t.Fatalf("TraceConfig(%s) error: %v", arch, err)
		}
		var config struct {
			Session struct {
				Points []struct{ Name string }
				Sinks  []map[string]any
			} `json:"trace_session"`
		}
		if err := json.Unmarshal(raw, &config); err != nil {
			t.Fatalf("decode config: %v", err)
		}
		for _, name := range want {
			if !slices.ContainsFunc(config.Session.Points, func(p struct{ Name string }) bool { return p.Name == name }) {
				t.Errorf("%s config has no point %q", arch, name)
			}
		}
		if _, ignored := config.Session.Sinks[0]["ignore_setup_error"]; ignored || !bytes.Contains(raw, []byte("/run/x.sock")) {
			t.Errorf("%s sink must use the socket and fail when it is missing: %s", arch, raw)
		}
	}
	if _, err := sentinel.TraceConfig("mips", "/run/x.sock"); err == nil {
		t.Error("TraceConfig(mips) = nil, want error")
	}
}

func TestListen(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("sentinel sockets are Linux only")
	}

	dir := t.TempDir()
	socket := filepath.Join(dir, "sub", "control.sock")
	first, err := sentinel.Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatalf("Listen() error: %v", err)
	}
	if info, err := os.Stat(socket); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("socket mode = %v, %v; want 0600", info, err)
	}
	if _, err := sentinel.Listen(t.Context(), "unix", socket); err == nil || !strings.Contains(err.Error(), "already listens") {
		t.Errorf("second Listen() error = %v, want refusal", err)
	}

	// A killed sentinel leaves its socket file behind.
	first.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = first.Close()
	again, err := sentinel.Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatalf("Listen() over a stale socket error: %v", err)
	}
	_ = again.Close()

	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := sentinel.Listen(t.Context(), "unix", file); err == nil {
		t.Error("Listen() over a regular file = nil, want error")
	}
	if _, err := os.Stat(file); errors.Is(err, fs.ErrNotExist) {
		t.Error("Listen() deleted a regular file")
	}
}

func FuzzTraceMessage(f *testing.F) {
	for _, m := range recordedSession(f)[1:] {
		f.Add(m)
	}
	f.Add(openCall{path: "/workspace/.env", dropped: 3}.message())
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) == 0 || len(raw) > 64<<10 {
			return
		}
		h := startServer(t)
		stream := h.open(t, testRequest())
		// The known message comes first, so the session exists whatever the fuzzed one contains.
		h.sandbox(t, openCall{path: "/workspace/a"}.message(), raw)
		if events := stream.events(t); len(events) == 0 {
			t.Error("the known event is missing")
		}
	})
}
