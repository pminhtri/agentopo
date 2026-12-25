package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"strings"
	"time"

	"agentopo/internal/audit"
	"agentopo/internal/config"
	"agentopo/internal/runtime"
	"agentopo/internal/sentinel"
)

const (
	proxyPort    = "3128"
	proxyTimeout = 20 * time.Second
	proxyPoll    = 100 * time.Millisecond
)

// proxyLink is the host's side of a session's egress proxy. The proxy runs only while input stays open.
type proxyLink struct {
	ip    string
	url   string
	input *io.PipeWriter
	// ended receives nil when the proxy reported every decision, or why some may be missing.
	ended chan error
}

// startProxy gives the sandbox its only way out, and returns once the proxy enforces the allowlist.
func (s *session) startProxy(ctx context.Context) error {
	if s.m.proxyProgram == nil {
		return errors.New("network.allow_domains needs an egress proxy, but this build has none; use `task build`")
	}
	program, err := s.m.proxyProgram()
	if err != nil {
		return err
	}
	if err := s.m.rt.PrepareProxy(ctx, s.id, program); err != nil {
		return err
	}
	s.networkReady = true

	inRead, inWrite := io.Pipe()
	outRead, outWrite := io.Pipe()
	link := &proxyLink{input: inWrite, ended: make(chan error, 1)}
	s.proxy = link
	served := make(chan error, 1)
	go func() {
		var stderr bytes.Buffer
		// Ctrl+C must not cut the proxy off before its last decisions are read.
		err := s.m.rt.ServeProxy(context.WithoutCancel(ctx), s.id, runtime.IOStreams{Stdin: inRead, Stdout: outWrite, Stderr: &stderr, Background: true, DetachStdin: true})
		if err != nil {
			err = fmt.Errorf("egress proxy: %w: %s", err, strings.TrimSpace(stderr.String()))
		}
		_ = inRead.CloseWithError(errors.New("the egress proxy has stopped"))
		outWrite.CloseWithError(err)
		served <- err
	}()

	startCtx, cancel := context.WithTimeout(ctx, proxyTimeout)
	defer cancel()
	// Unblocks the reads and writes below when the proxy hangs.
	stop := context.AfterFunc(startCtx, func() {
		_ = inWrite.CloseWithError(startCtx.Err())
		_ = outRead.CloseWithError(startCtx.Err())
	})
	ip, err := s.awaitProxyAddress(startCtx, served)
	if err != nil {
		return err
	}
	address := net.JoinHostPort(ip, proxyPort)
	cfg, err := json.Marshal(s.proxyConfig(ip, address))
	if err != nil {
		return fmt.Errorf("encode proxy config: %w", err)
	}
	if _, err := inWrite.Write(append(cfg, '\n')); err != nil {
		return fmt.Errorf("configure egress proxy: %w", err)
	}
	if err := sentinel.AwaitReady(outRead); err != nil {
		return fmt.Errorf("start egress proxy: %w", err)
	}
	if !stop() {
		return fmt.Errorf("start egress proxy: %w", context.Cause(startCtx))
	}
	link.ip, link.url = ip, "http://"+address
	go func() {
		err := sentinel.ReadProxy(outRead, s.recordConnection)
		// A decision that cannot be recorded closes the network.
		_ = inWrite.Close()
		_, _ = io.Copy(io.Discard, outRead)
		link.ended <- err
	}()
	return nil
}

func (s *session) awaitProxyAddress(ctx context.Context, served <-chan error) (string, error) {
	for {
		ip, err := s.m.rt.ProxyAddress(ctx, s.id)
		// The container removes itself when it fails, which would hide its own error message.
		if err != nil && !errors.Is(err, runtime.ErrNotFound) {
			return "", fmt.Errorf("find egress proxy: %w", err)
		}
		if ip != "" {
			return ip, nil
		}
		select {
		case err := <-served:
			return "", errors.Join(errors.New("the egress proxy stopped at once"), err)
		case <-ctx.Done():
			return "", fmt.Errorf("start egress proxy: %w", ctx.Err())
		case <-time.After(proxyPoll):
		}
	}
}

func (s *session) recordConnection(e audit.Event) error {
	if s.log == nil {
		return nil
	}
	return s.log.Append(e)
}

// stopProxy closes the sandbox's network and notes in the log when decisions may be missing.
func (s *session) stopProxy() error {
	if s.proxy == nil {
		return nil
	}
	_ = s.proxy.input.Close()
	if s.proxy.url == "" {
		return nil
	}
	var err error
	select {
	case err = <-s.proxy.ended:
	case <-time.After(drainTimeout):
		err = errors.New("the egress proxy did not stop")
	}
	if err == nil || s.result.SessionID == "" {
		return nil
	}
	err = fmt.Errorf("the egress proxy stopped early, so connection records may be missing: %w", err)
	if s.log == nil {
		return err
	}
	return errors.Join(err, s.log.Append(audit.Event{Time: time.Now().UTC(), Kind: audit.KindGap, Reason: audit.GapProxyLost}))
}

// environment adds the proxy settings that common tools understand.
func (s *session) environment() map[string]string {
	env := maps.Clone(s.req.Config.Env)
	if s.proxy == nil {
		return env
	}
	if env == nil {
		env = map[string]string{}
	}
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
		env[name], env[strings.ToLower(name)] = s.proxy.url, s.proxy.url
	}
	direct := "localhost,127.0.0.1,::1," + s.proxy.ip
	for _, c := range s.credentials {
		c.provider.Configure(env, s.brokerURL(c))
	}
	env["NO_PROXY"], env["no_proxy"] = direct, direct
	return env
}

func (s *session) needsProxy() bool {
	network := s.req.Config.Network
	return network.Egress == config.NetworkEgressProxy && (network.AllowAll || len(network.AllowDomains) > 0 || len(s.credentials) > 0)
}
