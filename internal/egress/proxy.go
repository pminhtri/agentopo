package egress

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	httpsPort      = "443"
	setupTimeout   = 15 * time.Second
	drainTimeout   = 30 * time.Second
	maxHeaderBytes = 16 << 10
	maxTunnels     = 256
)

// ErrDenied indicates a request rejected by the egress policy.
var ErrDenied = errors.New("egress denied")

// Outcome is what the proxy did with a request.
type Outcome string

const (
	Allowed Outcome = "ok"
	Denied  Outcome = "denied"
	Failed  Outcome = "error"
)

// Decision describes one request. The client chooses Host and Port, which may be anything.
type Decision struct {
	Host    string
	Port    string
	Outcome Outcome
	Reason  string
}

// Resolver looks up the addresses of a host.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// DialFunc opens a TCP connection to an already vetted address.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Option configures a Proxy.
type Option func(*Proxy)

// WithResolver overrides DNS resolution.
func WithResolver(r Resolver) Option {
	return func(p *Proxy) { p.resolver = r }
}

// WithDialer overrides how upstream connections are opened.
func WithDialer(dial DialFunc) Option {
	return func(p *Proxy) { p.dial = dial }
}

// Proxy is an HTTP CONNECT proxy that only tunnels TLS to allowlisted public hosts.
type Proxy struct {
	policy   Policy
	record   func(Decision) error
	tunnels  chan struct{}
	resolver Resolver
	dial     DialFunc
	// rootCAs is nil for the system's own list.
	rootCAs *x509.CertPool
}

// New creates a Proxy that passes every decision to record. A connection that cannot be recorded is refused.
func New(policy Policy, record func(Decision) error, opts ...Option) *Proxy {
	p := &Proxy{
		policy:   policy,
		record:   record,
		tunnels:  make(chan struct{}, maxTunnels),
		resolver: net.DefaultResolver,
		dial:     (&net.Dialer{}).DialContext,
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// Serve accepts connections until ctx is canceled, then closes all tunnels.
func (p *Proxy) Serve(ctx context.Context, listener net.Listener) error {
	return serve(ctx, listener, p)
}

func serve(ctx context.Context, listener net.Listener, handler http.Handler) error {
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: setupTimeout,
		IdleTimeout:       setupTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          log.New(io.Discard, "", 0),
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()

	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve egress proxy: %w", err)
	}
	return nil
}

// ServeHTTP handles one CONNECT request.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		_ = p.record(decision(r.URL.Host, Denied, "method is not CONNECT"))
		http.Error(w, "only CONNECT is supported", http.StatusMethodNotAllowed)
		return
	}

	select {
	case p.tunnels <- struct{}{}:
		defer func() { <-p.tunnels }()
	default:
		_ = p.record(decision(r.URL.Host, Denied, "too many connections"))
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}

	target := r.URL.Host
	if err := p.connect(w, r, target); err != nil {
		outcome := Failed
		if errors.Is(err, ErrDenied) {
			outcome = Denied
		}
		_ = p.record(decision(target, outcome, reason(err)))
	}
}

func decision(target string, outcome Outcome, reason string) Decision {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		host, port = target, ""
	}
	return Decision{Host: normalizeHost(host), Port: port, Outcome: outcome, Reason: reason}
}

// reason leaves out details such as port numbers, which would make every repeated failure look new.
func reason(err error) string {
	if dnsErr, ok := errors.AsType[*net.DNSError](err); ok {
		return "name lookup failed: " + dnsErr.Err
	}
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return "connection failed"
	}
	return strings.TrimPrefix(err.Error(), ErrDenied.Error()+": ")
}

func (p *Proxy) connect(w http.ResponseWriter, r *http.Request, target string) error {
	setupCtx, cancel := context.WithTimeout(r.Context(), setupTimeout)
	defer cancel()

	host, upstream, err := p.open(setupCtx, target)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, ErrDenied) {
			status = http.StatusForbidden
		}
		http.Error(w, http.StatusText(status), status)
		return err
	}
	defer func() { _ = upstream.Close() }()

	client, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return fmt.Errorf("hijack client connection: %w", err)
	}
	defer func() { _ = client.Close() }()

	if err := client.SetDeadline(time.Now().Add(setupTimeout)); err != nil {
		return fmt.Errorf("set client deadline: %w", err)
	}
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return fmt.Errorf("confirm tunnel: %w", err)
	}

	// A CDN address serves many sites, so the TLS server name must match the approved host too.
	serverName, handshake, err := readServerName(setupCtx, client, buffered)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrDenied, err)
	}
	if normalizeHost(serverName) != host {
		return fmt.Errorf("%w: tls server name %q does not match", ErrDenied, serverName)
	}
	if err := client.SetDeadline(time.Time{}); err != nil {
		return fmt.Errorf("clear client deadline: %w", err)
	}
	// Record first, so nothing leaves the sandbox unrecorded.
	if err := p.record(decision(target, Allowed, "")); err != nil {
		return fmt.Errorf("record decision: %w", err)
	}
	if _, err := upstream.Write(handshake); err != nil {
		return fmt.Errorf("forward tls handshake: %w", err)
	}

	tunnel(r.Context(), client, buffered, upstream)
	return nil
}

func (p *Proxy) open(ctx context.Context, target string) (string, net.Conn, error) {
	rawHost, port, err := net.SplitHostPort(target)
	if err != nil {
		return "", nil, fmt.Errorf("%w: malformed target", ErrDenied)
	}
	host := normalizeHost(rawHost)
	if port != httpsPort {
		return "", nil, fmt.Errorf("%w: port is not %s", ErrDenied, httpsPort)
	}
	if err := p.policy.check(host); err != nil {
		return "", nil, err
	}

	conn, err := p.dialPublic(ctx, host, port)
	return host, conn, err
}

func (p *Proxy) dialPublic(ctx context.Context, host, port string) (net.Conn, error) {
	addrs, err := p.resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", host, err)
	}

	dialErr := fmt.Errorf("%w: host has no public address", ErrDenied)
	for _, addr := range addrs {
		if !isPublic(addr) {
			continue
		}
		// Dial the vetted address, never the name, so a second DNS answer cannot redirect the tunnel.
		conn, err := p.dial(ctx, "tcp", net.JoinHostPort(addr.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		dialErr = fmt.Errorf("dial %q: %w", host, err)
	}
	return nil, dialErr
}

func tunnel(ctx context.Context, client net.Conn, clientReader io.Reader, upstream net.Conn) {
	stop := context.AfterFunc(ctx, func() {
		_ = client.Close()
		_ = upstream.Close()
	})
	defer stop()

	var wg sync.WaitGroup
	wg.Go(func() {
		_, _ = io.Copy(upstream, clientReader)
		closeWrite(upstream)
	})
	wg.Go(func() {
		_, _ = io.Copy(client, upstream)
		closeWrite(client)
		// Once upstream is done, do not let an idle client hold the tunnel open.
		_ = client.SetReadDeadline(time.Now().Add(drainTimeout))
	})
	wg.Wait()
}

func closeWrite(conn net.Conn) {
	if half, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = half.CloseWrite()
		return
	}
	_ = conn.Close()
}
