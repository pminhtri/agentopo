package egress_test

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agentopo/internal/egress"
)

const testKey = "real-key"

func testUpstream() egress.Upstream {
	return egress.Upstream{
		Host: "api.example.com", Header: "Authorization", Scheme: "Bearer", DropHeaders: []string{"Example-Project"}, DropQuery: []string{"exampleProject"},
		Allow: []string{"POST /v1/responses", "POST /v1/models/*:generate", "GET /v1/models", "GET /v1/models/*"},
	}
}

// certificateFor returns a server certificate for name and a pool that trusts it.
func certificateFor(t *testing.T, name string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{name}, NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

type brokerHarness struct {
	url       string
	requests  chan *http.Request
	decisions chan egress.Decision
	dialed    chan string
	recordErr error
}

func startBroker(t *testing.T, h *brokerHarness, certName string, resolver egress.Resolver) *brokerHarness {
	t.Helper()
	h.requests, h.decisions, h.dialed = make(chan *http.Request, 8), make(chan egress.Decision, 8), make(chan string, 8)
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.requests <- r.Clone(context.WithoutCancel(r.Context()))
		w.Header().Set("Set-Cookie", "session=1")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		if r.Header.Get("X-Wait") != "" {
			<-r.Context().Done()
		}
	}))
	cert, pool := certificateFor(t, certName)
	upstream.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	upstream.StartTLS()
	t.Cleanup(upstream.Close)

	broker, err := egress.NewBroker(testUpstream(), testKey, func(d egress.Decision) error {
		h.decisions <- d
		return h.recordErr
	}, egress.WithResolver(resolver), egress.WithRootCAs(pool), egress.WithDialer(func(ctx context.Context, network, address string) (net.Conn, error) {
		h.dialed <- address
		return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
	}))
	if err != nil {
		t.Fatalf("NewBroker() error: %v", err)
	}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- broker.Serve(ctx, listener) }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("Serve() error: %v", err)
		}
	})
	h.url = "http://" + listener.Addr().String()
	return h
}

func (h *brokerHarness) send(t *testing.T, method, target string, header http.Header) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, h.url+target, strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	maps.Copy(req.Header, header)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("send request: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestBrokerReplacesCredentials(t *testing.T) {
	t.Parallel()

	h := startBroker(t, &brokerHarness{}, "api.example.com", fakeResolver{"10.0.0.1", publicAddr})
	resp := h.send(t, http.MethodPost, "/v1/responses?beta=true&key=own&$key=own&api_key=own&$exampleProject=other&exampleproject=other", http.Header{
		"Authorization": {"Bearer placeholder"}, "X-Api-Key": {"own"}, "X-Goog-Api-Key": {"own"}, "X-Auth-Token": {"own"}, "Example-Project": {"other"},
		"Cookie": {"a=b"}, "X-Forwarded-For": {"1.2.3.4"}, "Example-Version": {"2026-01-01"}, "X-Http-Method-Override": {"DELETE"}, "X-Method-Override": {"DELETE"},
	})
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Set-Cookie") != "" {
		t.Errorf("response = %d with cookie %q", resp.StatusCode, resp.Header.Get("Set-Cookie"))
	}

	got := <-h.requests
	if got.Host != "api.example.com" || got.URL.String() != "/v1/responses?beta=true" {
		t.Errorf("upstream request = %s %s", got.Host, got.URL)
	}
	if keys := got.Header["Authorization"]; len(keys) != 1 || keys[0] != "Bearer "+testKey {
		t.Errorf("Authorization = %q, want only the real key", keys)
	}
	for _, name := range []string{"X-Api-Key", "X-Goog-Api-Key", "X-Auth-Token", "Example-Project", "Cookie", "X-Forwarded-For", "X-Http-Method-Override", "X-Method-Override"} {
		if value := got.Header.Get(name); value != "" {
			t.Errorf("%s = %q reached the provider", name, value)
		}
	}
	if got.Header.Get("Example-Version") == "" {
		t.Error("headers that the API needs were dropped")
	}
	if address := <-h.dialed; address != publicAddr+":443" {
		t.Errorf("dialed %q, want only the vetted public address", address)
	}
	if d := <-h.decisions; d.Outcome != egress.Allowed || d.Host != "api.example.com" || strings.Contains(d.Reason, testKey) {
		t.Errorf("decision = %+v", d)
	}
}

func TestBrokerStreamsResponses(t *testing.T) {
	t.Parallel()

	h := startBroker(t, &brokerHarness{}, "api.example.com", fakeResolver{publicAddr})
	resp := h.send(t, http.MethodPost, "/v1/responses", http.Header{"X-Wait": {"1"}})
	// The provider has not finished, so this blocks unless pieces are passed on at once.
	if line, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil || line != "data: one\n" {
		t.Errorf("first piece = %q, %v", line, err)
	}
}

func TestBrokerCoversOnlyModelRequests(t *testing.T) {
	t.Parallel()

	h := startBroker(t, &brokerHarness{}, "api.example.com", fakeResolver{publicAddr})
	for _, allowed := range [][2]string{
		{http.MethodPost, "/v1/models/example-1:generate"}, {http.MethodGet, "/v1/models?limit=1000"}, {http.MethodGet, "/v1/models/example-1.5"},
	} {
		if resp := h.send(t, allowed[0], allowed[1], nil); resp.StatusCode != http.StatusOK {
			t.Errorf("%s %s = %d, want 200", allowed[0], allowed[1], resp.StatusCode)
		}
		<-h.requests
		<-h.decisions
	}

	for _, denied := range [][2]string{
		{http.MethodGet, "/v1/files"},
		{http.MethodPost, "/v1/files"},
		{http.MethodPost, "/v1/responses/batches"},
		{http.MethodGet, "/v1/responses/batches"},
		{http.MethodGet, "/v1/organizations/me"},
		{http.MethodDelete, "/v1/models/x"},
		{http.MethodGet, "/v1/responses"},
		{http.MethodGet, "/"},
		{http.MethodPost, "/v1/responses/"},
		{http.MethodPost, "//v1/responses"},
		{http.MethodGet, "/v1/models/..%2ffiles"},
		{http.MethodGet, "/v1/models/%2e%2e"},
		{http.MethodPost, "/v1/models/example-1:delete"},
		{http.MethodPost, "/v1/responses%2fbatches"},
	} {
		if resp := h.send(t, denied[0], denied[1], nil); resp.StatusCode == http.StatusOK {
			t.Errorf("%s %s was forwarded", denied[0], denied[1])
		}
		if d := <-h.decisions; d.Outcome != egress.Denied {
			t.Errorf("%s %s decision = %+v", denied[0], denied[1], d)
		}
	}
	if len(h.requests) != 0 {
		t.Errorf("%d refused requests reached the provider", len(h.requests))
	}
}

func TestBrokerKeepsKeyFromWrongServers(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		certName string
		resolver egress.Resolver
	}{
		"other certificate": {"hostile.test", fakeResolver{publicAddr}},
		"private address":   {"api.example.com", fakeResolver{"10.0.0.1"}},
		"unknown host":      {"api.example.com", fakeResolver{}},
	} {
		h := startBroker(t, &brokerHarness{}, tc.certName, tc.resolver)
		if resp := h.send(t, http.MethodPost, "/v1/responses", nil); resp.StatusCode != http.StatusBadGateway {
			t.Errorf("%s: status = %d, want 502", name, resp.StatusCode)
		}
		if len(h.requests) != 0 {
			t.Errorf("%s: the key was sent", name)
		}
	}
}

func TestBrokerRefusesWhatItCannotRecord(t *testing.T) {
	t.Parallel()

	h := startBroker(t, &brokerHarness{recordErr: errors.New("log is gone")}, "api.example.com", fakeResolver{publicAddr})
	if resp := h.send(t, http.MethodPost, "/v1/responses", nil); resp.StatusCode != http.StatusServiceUnavailable || len(h.requests) != 0 {
		t.Errorf("status = %d with %d requests sent, want none", resp.StatusCode, len(h.requests))
	}
}

func TestCheckKeyNeverRepeatsTheKey(t *testing.T) {
	t.Parallel()

	if err := egress.CheckKey(testKey); err != nil {
		t.Errorf("CheckKey(valid) error: %v", err)
	}
	for _, key := range []string{"", "secret value", "secret\n", "secret\u00e9", "secret" + strings.Repeat("x", 2000)} {
		if err := egress.CheckKey(key); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("CheckKey(%.20q) error = %v, want one without the key", key, err)
		}
	}
}
