package egress_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentopo/internal/egress"
)

// httptest certificates are valid for this name.
const allowedHost = "example.com"

const publicAddr = "93.184.215.14"

type fakeResolver []string

func (f fakeResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	if len(f) == 0 {
		return nil, errors.New("no such host")
	}
	addrs := make([]netip.Addr, 0, len(f))
	for _, raw := range f {
		addrs = append(addrs, netip.MustParseAddr(raw))
	}
	return addrs, nil
}

type harness struct {
	proxyAddr string
	upstream  *httptest.Server
	dialed    chan string
	received  atomic.Int64
	stop      context.CancelFunc
	served    chan error
	decisions chan egress.Decision
	recordErr error
	// policy is nil for one that allows only allowedHost.
	policy *egress.Policy
}

type countingConn struct {
	*net.TCPConn
	written *atomic.Int64
}

func (c countingConn) Write(b []byte) (int, error) {
	c.written.Add(int64(len(b)))
	return c.TCPConn.Write(b)
}

func newHarness() *harness {
	return &harness{dialed: make(chan string, 16), served: make(chan error, 1), decisions: make(chan egress.Decision, 16)}
}

func start(t *testing.T, resolver egress.Resolver) *harness {
	t.Helper()
	h := newHarness()
	h.start(t, resolver)
	return h
}

func (h *harness) start(t *testing.T, resolver egress.Resolver) {
	t.Helper()

	h.upstream = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "upstream response")
	}))
	t.Cleanup(h.upstream.Close)

	policy, err := egress.NewPolicy([]string{allowedHost})
	if err != nil {
		t.Fatalf("NewPolicy() error: %v", err)
	}
	if h.policy != nil {
		policy = *h.policy
	}
	proxy := egress.New(policy, func(d egress.Decision) error {
		h.decisions <- d
		return h.recordErr
	},
		egress.WithResolver(resolver),
		egress.WithDialer(func(ctx context.Context, network, address string) (net.Conn, error) {
			h.dialed <- address
			conn, err := (&net.Dialer{}).DialContext(ctx, network, h.upstream.Listener.Addr().String())
			if err != nil {
				return nil, err
			}
			return countingConn{TCPConn: conn.(*net.TCPConn), written: &h.received}, nil
		}),
	)

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	h.proxyAddr = listener.Addr().String()

	ctx, cancel := context.WithCancel(t.Context())
	h.stop = cancel
	t.Cleanup(cancel)
	go func() { h.served <- proxy.Serve(ctx, listener) }()
}

func (h *harness) connect(t *testing.T, request string) (net.Conn, *bufio.Reader, int) {
	t.Helper()

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", h.proxyAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatalf("write request: %v", err)
	}

	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	_ = resp.Body.Close()
	return conn, reader, resp.StatusCode
}

func connectRequest(target string) string {
	return fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
}

func TestProxyTunnelsAllowedHost(t *testing.T) {
	t.Parallel()

	h := start(t, fakeResolver{"10.0.0.1", publicAddr})
	transport := h.upstream.Client().Transport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: h.proxyAddr})
	t.Cleanup(transport.CloseIdleConnections)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+allowedHost+"/", http.NoBody)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		t.Fatalf("request through proxy: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "upstream response" {
		t.Fatalf("body = (%q, %v)", body, err)
	}
	if got := <-h.dialed; got != publicAddr+":443" {
		t.Errorf("dialed %q, want only the vetted public address", got)
	}
	if d, want := <-h.decisions, (egress.Decision{Host: allowedHost, Port: "443", Outcome: egress.Allowed}); d != want {
		t.Errorf("decision = %+v, want %+v", d, want)
	}
}

func TestProxyRejectsRequests(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		request string
		want    int
	}{
		{name: "other host", request: connectRequest("hostile.test:443"), want: http.StatusForbidden},
		{name: "subdomain", request: connectRequest("a.example.com:443"), want: http.StatusForbidden},
		{name: "allowed name as prefix", request: connectRequest("example.com.hostile.test:443"), want: http.StatusForbidden},
		{name: "other port", request: connectRequest("example.com:22"), want: http.StatusForbidden},
		{name: "ip literal", request: connectRequest("93.184.215.14:443"), want: http.StatusForbidden},
		{name: "ipv6 loopback", request: connectRequest("[::1]:443"), want: http.StatusForbidden},
		{name: "allowed host header only", request: "CONNECT hostile.test:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n", want: http.StatusForbidden},
		{name: "plain http", request: "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n", want: http.StatusMethodNotAllowed},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := start(t, fakeResolver{publicAddr})
			if _, _, status := h.connect(t, tc.request); status != tc.want {
				t.Errorf("status = %d, want %d", status, tc.want)
			}
			if len(h.dialed) != 0 {
				t.Errorf("proxy dialed %q for a rejected request", <-h.dialed)
			}
			if d := <-h.decisions; d.Outcome != egress.Denied || d.Reason == "" {
				t.Errorf("decision = %+v, want a denial with a reason", d)
			}
		})
	}
}

func TestProxyNormalizesAllowedHost(t *testing.T) {
	t.Parallel()

	for _, target := range []string{"EXAMPLE.com:443", "example.com.:443"} {
		h := start(t, fakeResolver{publicAddr})
		if _, _, status := h.connect(t, connectRequest(target)); status != http.StatusOK {
			t.Errorf("CONNECT %s status = %d, want 200", target, status)
		}
	}
}

func TestProxyRefusesNonPublicAddresses(t *testing.T) {
	t.Parallel()

	for _, addr := range []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "0.0.0.0",
		"198.18.0.1", "224.0.0.1", "255.255.255.255", "::1", "::", "fe80::1", "fd00::1", "ff02::1",
		"::ffff:127.0.0.1", "::ffff:192.168.1.1", "64:ff9b::a00:1", "2002:a00:1::", "2001::1",
	} {
		t.Run(addr, func(t *testing.T) {
			t.Parallel()
			h := start(t, fakeResolver{addr})
			if _, _, status := h.connect(t, connectRequest("example.com:443")); status != http.StatusForbidden {
				t.Errorf("status = %d, want 403", status)
			}
			if len(h.dialed) != 0 {
				t.Errorf("proxy dialed %q", <-h.dialed)
			}
		})
	}
}

func TestProxyReportsResolverFailure(t *testing.T) {
	t.Parallel()

	h := start(t, fakeResolver{})
	if _, _, status := h.connect(t, connectRequest("example.com:443")); status != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", status)
	}
}

func TestProxyChecksTLSServerName(t *testing.T) {
	t.Parallel()

	t.Run("mismatch", func(t *testing.T) {
		t.Parallel()
		h := start(t, fakeResolver{publicAddr})
		conn, _, status := h.connect(t, connectRequest("example.com:443"))
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200", status)
		}
		client := tls.Client(conn, &tls.Config{ServerName: "hostile.test", InsecureSkipVerify: true})
		if err := client.HandshakeContext(t.Context()); err == nil {
			t.Error("handshake with a different server name succeeded")
		}
		if n := h.received.Load(); n != 0 {
			t.Errorf("upstream received %d bytes, want 0", n)
		}
	})

	for name, payload := range map[string]string{
		"not tls": "SSH-2.0-OpenSSH_9.9\r\n",
		"garbage": strings.Repeat("\x16\x03\x01\xff\xff", 200),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := start(t, fakeResolver{publicAddr})
			conn, reader, _ := h.connect(t, connectRequest("example.com:443"))
			if _, err := io.WriteString(conn, payload); err != nil {
				t.Fatalf("write payload: %v", err)
			}
			if n, _ := io.Copy(io.Discard, reader); n != 0 {
				t.Errorf("client received %d bytes, want a closed tunnel", n)
			}
			if n := h.received.Load(); n != 0 {
				t.Errorf("upstream received %d bytes, want 0", n)
			}
		})
	}
}

func TestProxyClosesTunnelsOnCancel(t *testing.T) {
	t.Parallel()

	h := start(t, fakeResolver{publicAddr})
	conn, _, _ := h.connect(t, connectRequest("example.com:443"))
	client := tls.Client(conn, &tls.Config{ServerName: allowedHost, InsecureSkipVerify: true})
	if err := client.HandshakeContext(t.Context()); err != nil {
		t.Fatalf("handshake: %v", err)
	}

	h.stop()
	if err := <-h.served; err != nil {
		t.Errorf("Serve() error = %v, want nil after cancel", err)
	}
	_, err := client.Read(make([]byte, 1))
	if netErr, ok := errors.AsType[net.Error](err); err == nil || (ok && netErr.Timeout()) {
		t.Errorf("read after cancel = %v, want a closed connection", err)
	}
}

func TestProxySendsNothingItCannotRecord(t *testing.T) {
	t.Parallel()

	h := newHarness()
	h.recordErr = errors.New("log is gone")
	h.start(t, fakeResolver{publicAddr})
	conn, _, _ := h.connect(t, connectRequest("example.com:443"))
	client := tls.Client(conn, &tls.Config{ServerName: allowedHost, InsecureSkipVerify: true})
	if err := client.HandshakeContext(t.Context()); err == nil {
		t.Error("an unrecorded connection was tunneled")
	}
	if n := h.received.Load(); n != 0 {
		t.Errorf("upstream received %d bytes, want 0", n)
	}
}

func TestOpenPolicyStillProtectsPrivatePlaces(t *testing.T) {
	t.Parallel()

	policy, err := egress.NewOpenPolicy([]string{"API.brokered.test."})
	if err != nil {
		t.Fatalf("NewOpenPolicy() error: %v", err)
	}
	open := func(addresses ...string) *harness {
		h := newHarness()
		h.policy = &policy
		h.start(t, fakeResolver(addresses))
		return h
	}

	h := open("192.168.1.1", publicAddr)
	if _, _, status := h.connect(t, connectRequest("never-listed.test:443")); status != http.StatusOK {
		t.Errorf("a public host got %d, want 200", status)
	}
	if address := <-h.dialed; address != publicAddr+":443" {
		t.Errorf("dialed %s, want the public address", address)
	}

	for target, want := range map[string]string{
		"api.brokered.test:443":     "only through its broker",
		"API.brokered.test.:443":    "only through its broker",
		"never-listed.test:22":      "port is not 443",
		"never-listed.test:80":      "port is not 443",
		"10.0.0.1:443":              "not a host name",
		publicAddr + ":443":         "not a host name",
		"127.1:443":                 "not a host name",
		"[::1]:443":                 "not a host name",
		"localhost:443":             "not a host name",
		"host.containers..test:443": "not a host name",
	} {
		h := open(publicAddr)
		if _, _, status := h.connect(t, connectRequest(target)); status != http.StatusForbidden {
			t.Errorf("%s got %d, want 403", target, status)
		}
		if d := <-h.decisions; d.Outcome != egress.Denied || !strings.Contains(d.Reason, want) {
			t.Errorf("%s: decision = %+v, want %q", target, d, want)
		}
		if len(h.dialed) != 0 {
			t.Errorf("%s was dialed", target)
		}
	}

	// A public name may lead to a private address, such as a router or the engine's machine.
	for _, private := range []string{"192.168.1.1", "127.0.0.1", "169.254.169.254", "100.64.0.1", "fd00::1", "::ffff:10.0.0.1"} {
		h := open(private)
		if _, _, status := h.connect(t, connectRequest("never-listed.test:443")); status != http.StatusForbidden || len(h.dialed) != 0 {
			t.Errorf("a name with the address %s got %d", private, status)
		}
	}
}

func TestNewPolicyRejectsInvalidDomains(t *testing.T) {
	t.Parallel()

	for _, domain := range []string{
		"", ".", "localhost", "*", "*.example.com", "https://example.com", "example.com:443", "example.com/x",
		"127.0.0.1", "127.1", "::1", "-a.example.com", "exa mple.com", "example.com\n", "example..com",
		strings.Repeat("a", 64) + ".com",
	} {
		if _, err := egress.NewPolicy([]string{domain}); err == nil {
			t.Errorf("NewPolicy(%q) = nil error, want rejection", domain)
		}
	}

	if _, err := egress.NewPolicy([]string{"API.Example.com", "xn--bcher-kva.example", "example.com."}); err != nil {
		t.Errorf("NewPolicy(valid) error: %v", err)
	}
}
