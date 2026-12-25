package gateway_test

import (
	"context"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"agentopo/internal/gateway"
)

func openIdentity(t *testing.T, stateDir, project string) gateway.Identity {
	t.Helper()
	id, err := gateway.OpenIdentity(stateDir, project)
	if err != nil {
		t.Fatalf("OpenIdentity() error: %v", err)
	}
	return id
}

func TestIdentityStaysTheSame(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	first := openIdentity(t, stateDir, "/projects/one")
	listener, port, err := first.Listen(t.Context())
	if err != nil {
		t.Fatalf("Listen() error: %v", err)
	}
	if host, _, _ := net.SplitHostPort(listener.Addr().String()); host != "127.0.0.1" {
		t.Errorf("listening on %s, want only this machine", host)
	}
	if _, _, err := first.Listen(t.Context()); err == nil || !strings.Contains(err.Error(), "agentopo open") {
		t.Errorf("second Listen() error = %v, want a hint about the other session", err)
	}
	_ = listener.Close()

	second := openIdentity(t, stateDir, "/projects/one")
	if second != first {
		t.Error("the identity changed, so apps would have to be connected again")
	}
	again, samePort, err := second.Listen(t.Context())
	if err != nil || samePort != port {
		t.Fatalf("Listen() = port %d, %v; want %d", samePort, err, port)
	}
	_ = again.Close()

	if other := openIdentity(t, stateDir, "/projects/two"); other.AuthorizedKey == first.AuthorizedKey || other.HostKey == first.HostKey {
		t.Error("two projects share a key")
	}
}

func TestIdentityRejectsDamagedFiles(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	id := openIdentity(t, stateDir, "project")
	port := strings.TrimSuffix(id.KeyFile, "id_ed25519") + "port"
	for _, content := range []string{"", "22", "99999", "text"} {
		if err := os.WriteFile(port, []byte(content), 0o600); err != nil {
			t.Fatalf("write port: %v", err)
		}
		if _, _, err := id.Listen(t.Context()); err == nil {
			t.Errorf("Listen() with port file %q = nil, want error", content)
		}
	}
	if err := os.WriteFile(id.KeyFile, []byte("damaged"), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	if _, err := gateway.OpenIdentity(stateDir, "project"); err == nil {
		t.Error("OpenIdentity() with a damaged key = nil, want error")
	}
}

func TestServeEndsWithItsContext(t *testing.T) {
	t.Parallel()

	listener, _, err := openIdentity(t, t.TempDir(), "project").Listen(t.Context())
	if err != nil {
		t.Fatalf("Listen() error: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() {
		served <- gateway.Serve(ctx, listener, func(_ context.Context, conn net.Conn) { _, _ = io.Copy(conn, conn) })
	}()

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	buf := make([]byte, 4)
	if _, err := io.WriteString(conn, "data"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "data" {
		t.Errorf("read = %q, %v", buf, err)
	}

	cancel()
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("Serve() error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve() did not end while a client stayed connected")
	}
	if _, err := conn.Read(buf); err == nil {
		t.Error("the connection outlived the gateway")
	}
}
