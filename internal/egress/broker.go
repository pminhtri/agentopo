package egress

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"regexp"
	"slices"
	"strings"
)

const (
	maxKeyLength   = 1 << 10
	brokeredReason = "with the brokered key"
	// A wildcard never matches "." or "..", which a server could resolve to another path.
	wildcardPattern = `[A-Za-z0-9_-][A-Za-z0-9._-]*`
)

var (
	headerPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]*$`)
	schemePattern = regexp.MustCompile(`^[A-Za-z]*$`)
	routePattern  = regexp.MustCompile(`^(GET|POST) ((?:/[A-Za-z0-9_*:-][A-Za-z0-9._*:-]*)+)$`)
	// credentialName matches headers and query parameters that could select another account.
	credentialName = regexp.MustCompile(`(?i)(^key|authorization|cookie|api[-_]?key|token|secret)$`)
	// methodOverride matches headers that make some servers act on another method than the one that was checked.
	methodOverride = regexp.MustCompile(`(?i)^x-(http-)?method(-override)?$`)
)

// Upstream describes the one host that a key is for, and the least that an agent needs from it.
type Upstream struct {
	Host string `json:"host" yaml:"host"`
	// Header carries the key, after Scheme and a space when Scheme is set.
	Header string `json:"header" yaml:"header"`
	Scheme string `json:"scheme,omitempty" yaml:"scheme"`
	// Allow lists requests as "METHOD /path", where * stands for one name. The same key also reaches other data.
	Allow []string `json:"allow" yaml:"allow"`
	// DropHeaders lists headers that choose an account, in addition to those that carry credentials.
	DropHeaders []string `json:"drop_headers,omitempty" yaml:"drop_headers"`
	// DropQuery is the same for query parameters.
	DropQuery []string `json:"drop_query,omitempty" yaml:"drop_query"`
}

// Validate checks that the description is complete and cannot widen what a key is used for.
func (u Upstream) Validate() error {
	_, err := u.routes()
	if err != nil {
		return err
	}
	if _, err := NewPolicy([]string{u.Host}); err != nil {
		return err
	}
	if !schemePattern.MatchString(u.Scheme) {
		return fmt.Errorf("invalid authorization scheme %q", u.Scheme)
	}
	for _, name := range append([]string{u.Header}, u.DropHeaders...) {
		if !headerPattern.MatchString(name) {
			return fmt.Errorf("invalid header name %q", name)
		}
	}
	if !credentialName.MatchString(u.Header) {
		return fmt.Errorf("header %q does not look like one that carries a key", u.Header)
	}
	return nil
}

// Serves reports whether host is the one that receives the key.
func (u Upstream) Serves(host string) bool {
	return normalizeHost(strings.TrimSpace(host)) == normalizeHost(u.Host)
}

func (u Upstream) routes() (map[string][]*regexp.Regexp, error) {
	if len(u.Allow) == 0 {
		return nil, errors.New("allow must list at least one request")
	}
	routes := make(map[string][]*regexp.Regexp)
	for _, entry := range u.Allow {
		parts := routePattern.FindStringSubmatch(entry)
		if parts == nil {
			return nil, fmt.Errorf("invalid request %q (example: POST /v1/responses)", entry)
		}
		expression := strings.ReplaceAll(regexp.QuoteMeta(parts[2]), `\*`, wildcardPattern)
		pattern, err := regexp.Compile("^" + expression + "$")
		if err != nil {
			return nil, fmt.Errorf("invalid request %q: %w", entry, err)
		}
		routes[parts[1]] = append(routes[parts[1]], pattern)
	}
	return routes, nil
}

// CheckKey rejects keys that cannot be sent in a header. Its errors never contain the key.
func CheckKey(key string) error {
	switch {
	case key == "":
		return errors.New("the key is empty")
	case len(key) > maxKeyLength || strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r > '~' }):
		return errors.New("the key contains spaces or characters that no API key has")
	default:
		return nil
	}
}

// WithRootCAs overrides the certificate authorities that a Broker trusts.
func WithRootCAs(pool *x509.CertPool) Option {
	return func(p *Proxy) { p.rootCAs = pool }
}

// Broker forwards requests to one upstream and adds a key that the client never sees.
type Broker struct {
	proxy   *Proxy
	host    string
	routes  map[string][]*regexp.Regexp
	forward *httputil.ReverseProxy
}

// NewBroker creates a Broker that passes every decision to record, like New.
func NewBroker(upstream Upstream, key string, record func(Decision) error, opts ...Option) (*Broker, error) {
	if err := upstream.Validate(); err != nil {
		return nil, err
	}
	if err := CheckKey(key); err != nil {
		return nil, err
	}
	routes, err := upstream.routes()
	if err != nil {
		return nil, err
	}
	b := &Broker{proxy: New(Policy{}, record, opts...), host: normalizeHost(upstream.Host), routes: routes}
	b.forward = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = "https", b.host, b.host
			removeCredentials(r.Out, upstream)
			r.Out.Header.Set(upstream.Header, strings.TrimSpace(upstream.Scheme+" "+key))
		},
		ModifyResponse: func(r *http.Response) error {
			r.Header.Del("Set-Cookie")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			_ = record(b.decision(Failed, reason(err)))
			http.Error(w, http.StatusText(http.StatusBadGateway), http.StatusBadGateway)
		},
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return b.proxy.dialPublic(ctx, b.host, httpsPort)
			},
			TLSClientConfig:     &tls.Config{RootCAs: b.proxy.rootCAs, MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout: setupTimeout,
			IdleConnTimeout:     drainTimeout,
			ForceAttemptHTTP2:   true,
		},
		// Model responses arrive in small pieces that must not wait for each other.
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
	}
	return b, nil
}

// removeCredentials keeps the client from choosing who it acts as, or another action than the one that was checked.
func removeCredentials(r *http.Request, upstream Upstream) {
	for name := range r.Header {
		if credentialName.MatchString(name) || methodOverride.MatchString(name) {
			r.Header.Del(name)
		}
	}
	for _, name := range upstream.DropHeaders {
		r.Header.Del(name)
	}
	query, removed := r.URL.Query(), false
	for name := range query {
		// Some APIs accept system parameters with a leading $ as well.
		plain := strings.TrimPrefix(name, "$")
		if credentialName.MatchString(plain) || slices.ContainsFunc(upstream.DropQuery, func(drop string) bool { return strings.EqualFold(drop, plain) }) {
			query.Del(name)
			removed = true
		}
	}
	if removed {
		r.URL.RawQuery = query.Encode()
	}
}

// Serve accepts requests until ctx is canceled.
func (b *Broker) Serve(ctx context.Context, listener net.Listener) error {
	return serve(ctx, listener, b)
}

// ServeHTTP forwards one request if the agent needs it to use the model.
func (b *Broker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !b.covers(r) {
		_ = b.proxy.record(b.decision(Denied, "the brokered key does not cover this request"))
		http.Error(w, "agentopo: the brokered key does not cover this request", http.StatusForbidden)
		return
	}
	// Record first, so the key is never used unrecorded.
	if err := b.proxy.record(b.decision(Allowed, brokeredReason)); err != nil {
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	b.forward.ServeHTTP(w, r)
}

func (b *Broker) covers(r *http.Request) bool {
	if r.URL.IsAbs() || r.Header.Get("Upgrade") != "" {
		return false
	}
	// EscapedPath shows encoded slashes and dots that Path would hide.
	path := r.URL.EscapedPath()
	return slices.ContainsFunc(b.routes[r.Method], func(route *regexp.Regexp) bool { return route.MatchString(path) })
}

func (b *Broker) decision(outcome Outcome, reason string) Decision {
	return Decision{Host: b.host, Port: httpsPort, Outcome: outcome, Reason: reason}
}
