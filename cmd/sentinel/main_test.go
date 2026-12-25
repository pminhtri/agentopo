package main

import (
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunRejectsBadUsage(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{nil, {"unknown"}, {"serve", "extra"}, {"stream", "--no-such-flag"}} {
		if err := run(t.Context(), args, strings.NewReader(""), io.Discard, io.Discard); err == nil {
			t.Errorf("run(%q) = nil, want error", args)
		}
	}
}

func TestStreamRejectsBadRequestBeforeConnecting(t *testing.T) {
	t.Parallel()

	err := run(t.Context(), []string{"stream"}, strings.NewReader(`{"container":"a","extra":1}`), io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "decode request") {
		t.Errorf("run(stream) error = %v, want a decode error", err)
	}
}

func TestStreamEndsWithItsInput(t *testing.T) {
	t.Parallel()

	dir, err := os.MkdirTemp("", "s") //nolint:usetesting // Socket paths must be short, unlike those of t.TempDir.
	if err != nil {
		t.Fatalf("create folder: %v", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	socket := filepath.Join(dir, "c")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Skipf("Unix sockets are unavailable: %v", err)
	}
	defer func() { _ = listener.Close() }()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		_, _ = io.WriteString(conn, `{"ready":true}`+"\n")
		_, _ = io.Copy(io.Discard, conn)
	}()

	stdin, host := io.Pipe()
	stdout, ready := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- run(t.Context(), []string{"stream", "--control-socket", socket}, stdin, ready, io.Discard)
	}()
	if _, err := io.WriteString(host, `{"container":"a","workspace":"/workspace","home":"/root"}`+"\n"); err != nil {
		t.Fatalf("send request: %v", err)
	}
	if _, err := stdout.Read(make([]byte, 64)); err != nil {
		t.Fatalf("read ready line: %v", err)
	}
	select {
	case err := <-done:
		t.Fatalf("the stream ended while its input is open: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	_ = host.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Error("run() = nil, although the sandbox has not ended")
		}
	case <-time.After(20 * time.Second):
		t.Error("the stream outlives its input")
	}
}

func TestTraceConfigUsesSocket(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	if err := run(t.Context(), []string{"trace-config", "--trace-socket", "/x/t.sock"}, nil, &out, io.Discard); err != nil {
		t.Fatalf("run(trace-config) error: %v", err)
	}
	if !strings.Contains(out.String(), `"/x/t.sock"`) {
		t.Errorf("trace config does not use the socket:\n%s", out.String())
	}
}
