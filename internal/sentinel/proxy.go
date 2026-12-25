package sentinel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"

	"agentopo/internal/audit"
	"agentopo/internal/egress"
)

const maxMergedTargets = 4096

// ProxyConfig is the first line that the host sends to a session's egress proxy.
type ProxyConfig struct {
	// Listen is the proxy's address on the sandbox network, so no other network can use it.
	Listen       string   `json:"listen"`
	AllowDomains []string `json:"allow_domains"`
	// AllowAll opens every public host except those of the brokers.
	AllowAll bool `json:"allow_all,omitempty"`
	// Brokers hold API keys. They reach the proxy only through this line, never through its settings.
	Brokers []BrokerConfig `json:"brokers,omitempty"`
}

// BrokerConfig describes one key that the proxy adds to requests on behalf of the sandbox.
type BrokerConfig struct {
	Listen   string          `json:"listen"`
	Upstream egress.Upstream `json:"upstream"`
	Key      string          `json:"key"`
}

func (c ProxyConfig) policy() (egress.Policy, error) {
	if !c.AllowAll {
		return egress.NewPolicy(c.AllowDomains)
	}
	brokered := make([]string, 0, len(c.Brokers))
	for _, b := range c.Brokers {
		brokered = append(brokered, b.Upstream.Host)
	}
	return egress.NewOpenPolicy(brokered)
}

// RunProxy serves one sandbox until in closes, and writes a ready line, its decisions, and an end line to out.
// The host holds in open, so the network closes with the host process whatever happens to it.
func RunProxy(ctx context.Context, in io.Reader, out io.Writer, opts ...egress.Option) error {
	line, err := readLine(in, maxRequest)
	if err != nil {
		return fmt.Errorf("read proxy config: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	var cfg ProxyConfig
	if err := dec.Decode(&cfg); err != nil {
		return fmt.Errorf("decode proxy config: %w", err)
	}
	policy, err := cfg.policy()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, in)
		cancel()
	}()

	log := &decisionLog{out: out, merged: make(map[egress.Decision]*repeat)}
	brokers := make([]*egress.Broker, 0, len(cfg.Brokers))
	addresses := []string{cfg.Listen}
	for _, b := range cfg.Brokers {
		broker, err := egress.NewBroker(b.Upstream, b.Key, log.record, opts...)
		if err != nil {
			return fmt.Errorf("credential for %q: %w", b.Upstream.Host, err)
		}
		brokers, addresses = append(brokers, broker), append(addresses, b.Listen)
	}
	listeners, err := listenAll(ctx, addresses)
	if err != nil {
		return err
	}
	listener, brokerListeners := listeners[0], listeners[1:]
	if _, err := io.WriteString(out, readyLine+"\n"); err != nil {
		return errors.Join(fmt.Errorf("write ready line: %w", err), closeAll(listeners))
	}
	flushed := make(chan struct{})
	go func() {
		defer close(flushed)
		log.flushUntil(ctx)
	}()

	servers := []func() error{func() error { return egress.New(policy, log.record, opts...).Serve(ctx, listener) }}
	for i, broker := range brokers {
		servers = append(servers, func() error { return broker.Serve(ctx, brokerListeners[i]) })
	}
	errs := make(chan error, len(servers))
	for _, serve := range servers {
		go func() {
			// One failed listener ends the whole proxy, so the host notices.
			defer cancel()
			errs <- serve()
		}()
	}
	var serveErr error
	for range servers {
		serveErr = errors.Join(serveErr, <-errs)
	}
	<-flushed
	return errors.Join(serveErr, log.finish())
}

func listenAll(ctx context.Context, addresses []string) ([]net.Listener, error) {
	listeners := make([]net.Listener, 0, len(addresses))
	for _, address := range addresses {
		// Listening everywhere would include the network with a way out.
		if parsed, err := netip.ParseAddrPort(address); err != nil || parsed.Addr().IsUnspecified() {
			return nil, errors.Join(fmt.Errorf("listen for the sandbox: %q is not one address", address), closeAll(listeners))
		}
		listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("listen for the sandbox: %w", err), closeAll(listeners))
		}
		listeners = append(listeners, listener)
	}
	return listeners, nil
}

func closeAll(listeners []net.Listener) error {
	var errs []error
	for _, listener := range listeners {
		errs = append(errs, listener.Close())
	}
	return errors.Join(errs...)
}

// decisionLog writes the first decision of a kind at once, and counts repeats for a while.
type decisionLog struct {
	mu     sync.Mutex
	out    io.Writer
	merged map[egress.Decision]*repeat
	err    error
	closed bool
}

type repeat struct {
	since time.Time
	first time.Time
	last  time.Time
	count uint64
}

// record fails when the decision cannot reach the host, which also refuses the connection.
func (l *decisionLog) record(d egress.Decision) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now().UTC()
	if r, ok := l.merged[d]; ok && l.err == nil && !l.closed {
		if r.count == 0 {
			r.first = now
		}
		r.count++
		r.last = now
		return nil
	}
	if len(l.merged) < maxMergedTargets {
		l.merged[d] = &repeat{since: now}
	}
	return l.write(d, repeat{first: now, last: now, count: 1})
}

func (l *decisionLog) flushUntil(ctx context.Context) {
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.flush(time.Now().Add(-mergeWindow))
		}
	}
}

func (l *decisionLog) flush(before time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for d, r := range l.merged {
		if r.since.After(before) {
			continue
		}
		if r.count == 0 {
			delete(l.merged, d)
			continue
		}
		_ = l.write(d, *r)
		*r = repeat{since: time.Now()}
	}
}

func (l *decisionLog) finish() error {
	l.flush(time.Now())
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	if l.err != nil {
		return l.err
	}
	_, err := io.WriteString(l.out, endLine+"\n")
	return err
}

func (l *decisionLog) write(d egress.Decision, r repeat) error {
	if l.closed {
		return errors.New("the proxy is closing")
	}
	if l.err != nil {
		return l.err
	}
	line, err := audit.EncodeProxy(audit.Event{
		Time: r.first, LastTime: r.last, Kind: audit.KindNetConnect, Count: r.count,
		Host: shorten(d.Host), Port: shorten(d.Port), Outcome: audit.Outcome(d.Outcome), Detail: d.Reason,
	})
	if err == nil {
		_, err = l.out.Write(line)
	}
	l.err = err
	return err
}

// ReadProxy passes a proxy's decisions to handle. It returns nil only when the proxy confirmed that none are missing.
func ReadProxy(r io.Reader, handle func(audit.Event) error) error {
	lines := bufio.NewReaderSize(r, audit.MaxLine)
	for {
		line, err := lines.ReadSlice('\n')
		if err != nil {
			return fmt.Errorf("%w: %w", ErrInterrupted, err)
		}
		if string(bytes.TrimSuffix(line, []byte("\n"))) == endLine {
			return nil
		}
		e, err := audit.NewProxyDecoder(bytes.NewReader(line)).Next()
		if err != nil {
			return err
		}
		if err := handle(e); err != nil {
			return err
		}
	}
}
