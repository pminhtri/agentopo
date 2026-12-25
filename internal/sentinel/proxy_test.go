package sentinel_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"agentopo/internal/audit"
	"agentopo/internal/egress"
	"agentopo/internal/sentinel"
)

type noNames struct{}

func (noNames) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return nil, &net.DNSError{Err: "no such host", Name: "example.com"}
}

type proxyRun struct {
	address string
	input   *io.PipeWriter
	output  *io.PipeReader
	done    chan error
}

func startProxy(t *testing.T) *proxyRun {
	t.Helper()
	return startProxyWith(t, sentinel.ProxyConfig{AllowDomains: []string{"example.com"}})
}

func startProxyWith(t *testing.T, config sentinel.ProxyConfig) *proxyRun {
	t.Helper()
	// Reserving a port first keeps parallel tests apart.
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	p := &proxyRun{address: listener.Addr().String(), done: make(chan error, 1)}
	_ = listener.Close()

	in, input := io.Pipe()
	output, out := io.Pipe()
	p.input, p.output = input, output
	go func() {
		err := sentinel.RunProxy(t.Context(), in, out, egress.WithResolver(noNames{}))
		out.CloseWithError(err)
		p.done <- err
	}()
	config.Listen = p.address
	cfg, err := json.Marshal(config)
	if err != nil {
		t.Fatalf("encode config: %v", err)
	}
	if _, err := input.Write(append(cfg, '\n')); err != nil {
		t.Fatalf("send config: %v", err)
	}
	if err := sentinel.AwaitReady(output); err != nil {
		t.Fatalf("AwaitReady() error: %v", err)
	}
	return p
}

func (p *proxyRun) request(t *testing.T, target string) string {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", p.address)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		t.Fatalf("send request: %v", err)
	}
	status, _ := bufio.NewReader(conn).ReadString('\n')
	return status
}

func TestProxyWithEveryHostAllowed(t *testing.T) {
	t.Parallel()

	broker := sentinel.BrokerConfig{Listen: "127.0.0.1:0", Key: "key", Upstream: egress.Upstream{Host: "api.brokered.test", Header: "X-Api-Key", Allow: []string{"POST /v1/run"}}}
	p := startProxyWith(t, sentinel.ProxyConfig{AllowAll: true, Brokers: []sentinel.BrokerConfig{broker}})
	events := make(chan audit.Event, 8)
	go func() {
		_ = sentinel.ReadProxy(p.output, func(e audit.Event) error {
			events <- e
			return nil
		})
	}()
	// The lookup fails in this test, which is one step after the policy.
	if got := p.request(t, "never-listed.test:443"); !strings.Contains(got, "502") {
		t.Errorf("a host that nobody listed got %q, want it past the policy", got)
	}
	if e := <-events; e.Host != "never-listed.test" {
		t.Errorf("event = %+v, want the connection recorded", e)
	}
	if got := p.request(t, "api.brokered.test:443"); !strings.Contains(got, "403") {
		t.Errorf("the brokered host got %q, want it refused", got)
	}
	_ = p.input.Close()
	if err := <-p.done; err != nil {
		t.Errorf("RunProxy() error: %v", err)
	}
}

func TestProxyReportsAndMergesDecisions(t *testing.T) {
	t.Parallel()

	p := startProxy(t)
	collected := make(chan []audit.Event, 1)
	readErr := make(chan error, 1)
	go func() {
		var events []audit.Event
		readErr <- sentinel.ReadProxy(p.output, func(e audit.Event) error {
			events = append(events, e)
			return nil
		})
		collected <- events
	}()

	for range 20 {
		if got := p.request(t, "hostile.test:443"); !strings.Contains(got, "403") {
			t.Fatalf("denied request got %q", got)
		}
	}
	if got := p.request(t, "example.com:443"); !strings.Contains(got, "502") {
		t.Errorf("failed lookup got %q", got)
	}
	_ = p.input.Close()
	if err := <-p.done; err != nil {
		t.Errorf("RunProxy() error: %v", err)
	}
	if err := <-readErr; err != nil {
		t.Errorf("ReadProxy() error: %v", err)
	}

	counts, lines := map[string]uint64{}, 0
	for _, e := range <-collected {
		counts[e.Host+":"+e.Port+" "+string(e.Outcome)+" "+e.Detail] += e.Count
		lines++
	}
	if counts["hostile.test:443 denied host is not in the allowlist"] != 20 || counts["example.com:443 error name lookup failed: no such host"] != 1 || len(counts) != 2 {
		t.Errorf("decisions = %v", counts)
	}
	if lines > 10 {
		t.Errorf("%d lines for 21 requests, want repeats merged", lines)
	}
}

func TestProxyRefusesWhatItCannotReport(t *testing.T) {
	t.Parallel()

	p := startProxy(t)
	_ = p.output.Close()
	p.request(t, "hostile.test:443")
	_ = p.input.Close()
	if err := <-p.done; !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("RunProxy() error = %v, want the lost report", err)
	}
}

func TestProxyRejectsBadConfig(t *testing.T) {
	t.Parallel()

	for _, config := range []string{
		"", "{}\n", "not json\n", `{"listen":"0.0.0.0:0"}` + "\n", `{"listen":":0"}` + "\n", `{"listen":"127.0.0.1:0","allow_domains":["*.example.com"]}` + "\n", `{"listen":"127.0.0.1:0","extra":1}` + "\n",
		`{"listen":"127.0.0.1:0","brokers":[{"listen":"127.0.0.1:0","key":"SECRET"}]}` + "\n",
		`{"listen":"127.0.0.1:0","brokers":[{"listen":"127.0.0.1:0","upstream":{"host":"api.example.com","header":"X-Api-Key","allow":["POST /v1"]},"key":"SECRET "}]}` + "\n",
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		if err := sentinel.RunProxy(ctx, strings.NewReader(config), io.Discard); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("RunProxy(%q) = %v, want an error without the key", config, err)
		}
		cancel()
	}
}

func TestReadProxyRejectsIncompleteOrForeignRecords(t *testing.T) {
	t.Parallel()

	const connect = `{"v":1,"time":"2026-12-24T09:00:00Z","kind":"net.connect","host":"a.test","port":"443","outcome":"ok","count":1,"last_time":"2026-12-24T09:00:00Z"}` + "\n"
	accept := func(audit.Event) error { return nil }
	if err := sentinel.ReadProxy(strings.NewReader(connect+`{"end":true}`+"\n"), accept); err != nil {
		t.Errorf("ReadProxy() error: %v", err)
	}
	if err := sentinel.ReadProxy(strings.NewReader(connect), accept); !errors.Is(err, sentinel.ErrInterrupted) {
		t.Errorf("ReadProxy() without an end = %v, want ErrInterrupted", err)
	}
	for _, line := range []string{
		strings.Replace(connect, "net.connect", "session.end", 1),
		strings.Replace(connect, `"host"`, `"seq":4,"host"`, 1),
		strings.Replace(connect, `"count":1,`, "", 1),
	} {
		if err := sentinel.ReadProxy(strings.NewReader(line), accept); !errors.Is(err, audit.ErrMalformed) {
			t.Errorf("ReadProxy(%q) error = %v, want ErrMalformed", line, err)
		}
	}
}
