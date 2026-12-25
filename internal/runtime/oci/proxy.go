package oci

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"

	"agentopo/internal/runtime"
)

const (
	// LabelProxyFor marks the egress proxy of a session, which is not a sandbox itself.
	LabelProxyFor = "agentopo.proxy_for"

	proxySuffix = "-proxy"
	proxyImage  = "agentopo-proxy"
	proxyPIDs   = 128
)

// PrepareProxy creates a session's network and its egress proxy, the only container that also has a way out.
// The program must be a static binary that serves with the argument "proxy".
func (e *Engine) PrepareProxy(ctx context.Context, sessionID string, program []byte) error {
	id, err := runtime.ParseSessionID(sessionID)
	if err != nil {
		return err
	}
	image, err := e.ensureProxyImage(ctx, program)
	if err != nil {
		return err
	}
	if err := e.createProxy(ctx, id, image); err != nil {
		return e.undo(ctx, err, func(ctx context.Context) error { return e.removeConnections(ctx, id) })
	}
	return nil
}

func (e *Engine) createProxy(ctx context.Context, sessionID, image string) error {
	network, err := e.createSessionNetwork(ctx, sessionID)
	if err != nil {
		return err
	}
	name := resourceName(sessionID) + proxySuffix
	args := []string{
		"container", "create",
		"--name", name,
		"--rm", "--interactive",
		"--label", LabelManaged + "=true",
		"--label", LabelProxyFor + "=" + sessionID,
		"--network", e.dialect.UplinkNetwork,
		// Without this, the sandbox could use the proxy's two networks as a router and skip the proxy.
		"--sysctl", "net.ipv4.ip_forward=0",
		"--sysctl", "net.ipv6.conf.all.disable_ipv6=1",
		"--sysctl", "net.ipv6.conf.default.disable_ipv6=1",
		"--user", "65534:65534",
		"--read-only",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges:true",
		"--cpus", "1", "--memory", "128m", "--memory-swap", "128m", "--pids-limit", strconv.Itoa(proxyPIDs),
		// The host reads the decisions directly, and a second copy could fill the disk.
		"--log-driver", "none",
		"--entrypoint", "/sentinel",
		image, "proxy",
	}
	if _, err := e.runner.RunOutput(ctx, args...); err != nil {
		return fmt.Errorf("create egress proxy: %w", err)
	}
	ins, err := e.inspectManaged(ctx, sessionID+proxySuffix)
	if err != nil {
		return fmt.Errorf("verify egress proxy: %w", err)
	}
	if err := ins.HostConfig.checkLimits(proxyPIDs); err != nil {
		return fmt.Errorf("%s did not apply every limit of the egress proxy: %w", e.dialect.Backend, err)
	}
	if _, err := e.runner.RunOutput(ctx, "network", "connect", network, name); err != nil {
		return fmt.Errorf("connect egress proxy: %w", err)
	}
	return nil
}

// ServeProxy runs the prepared proxy until its input closes.
func (e *Engine) ServeProxy(ctx context.Context, sessionID string, streams runtime.IOStreams) error {
	ins, err := e.inspectManaged(ctx, sessionID+proxySuffix)
	if err != nil {
		return err
	}
	return e.runner.RunAttached(ctx, streams, "container", "start", "--attach", "--interactive", ins.cleanName())
}

// ProxyAddress returns the running proxy's IP address on the session network, or "" while it is starting.
func (e *Engine) ProxyAddress(ctx context.Context, sessionID string) (string, error) {
	ins, err := e.inspectManaged(ctx, sessionID+proxySuffix)
	if err != nil {
		return "", err
	}
	if mapContainerState(ins.State.Status) != runtime.StateRunning {
		return "", nil
	}
	return ins.NetworkSettings.Networks[resourceName(sessionID)].IPAddress, nil
}

// ensureProxyImage names the image after its content, so every agentopo version uses its own.
func (e *Engine) ensureProxyImage(ctx context.Context, program []byte) (string, error) {
	name := proxyImage + ":" + digest(program)
	if _, err := e.runner.RunOutput(ctx, "image", "inspect", name); err == nil {
		return name, nil
	}

	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	hdr := &tar.Header{Typeflag: tar.TypeReg, Name: "sentinel", Mode: 0o755, Size: int64(len(program))}
	if err := tw.WriteHeader(hdr); err != nil {
		return "", fmt.Errorf("build egress proxy image: %w", err)
	}
	if _, err := tw.Write(program); err != nil {
		return "", fmt.Errorf("build egress proxy image: %w", err)
	}
	if err := tw.Close(); err != nil {
		return "", fmt.Errorf("build egress proxy image: %w", err)
	}
	if err := e.stream(ctx, &archive, io.Discard, "image", "import", "-", name); err != nil {
		return "", fmt.Errorf("import egress proxy image: %w", err)
	}
	return name, nil
}

func (e *Engine) removeProxy(ctx context.Context, sessionID string) error {
	out, err := e.runner.RunOutput(ctx, "container", "ls", "--all", "--quiet",
		"--filter", "label="+LabelManaged+"=true",
		"--filter", "label="+LabelProxyFor+"="+sessionID)
	if err != nil {
		return fmt.Errorf("find egress proxy of sandbox %q: %w", sessionID, err)
	}
	var errs []error
	for _, id := range nonEmptyLines(out) {
		// The proxy removes itself when it ends, so it may already be gone.
		if _, err := e.runner.RunOutput(ctx, "container", "rm", "--force", id); err != nil && !isNoSuchContainer(err) {
			errs = append(errs, fmt.Errorf("remove egress proxy of sandbox %q: %w", sessionID, err))
		}
	}
	return errors.Join(errs...)
}
