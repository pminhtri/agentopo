package oci

import (
	"context"
	"fmt"

	"agentopo/internal/config"
	"agentopo/internal/runtime"
)

const noNetwork = "none"

// resourceName is the name of the container, network, and volume that belong to one session.
func resourceName(sessionID string) string {
	return runtime.ContainerPrefix + sessionID
}

func (e *Engine) prepareNetwork(ctx context.Context, sessionID string, egress config.NetworkEgress) (string, error) {
	switch egress {
	case config.NetworkEgressNone:
		return noNetwork, nil
	case config.NetworkEgressProxy:
		return e.createSessionNetwork(ctx, sessionID)
	default:
		return "", fmt.Errorf("unsupported network egress mode %q", egress)
	}
}

// createSessionNetwork gives each session its own network, so sandboxes cannot reach each other.
func (e *Engine) createSessionNetwork(ctx context.Context, sessionID string) (string, error) {
	name := resourceName(sessionID)
	args := []string{
		"network", "create",
		"--driver", "bridge",
		"--internal",
		"--label", LabelManaged + "=true",
		"--label", LabelSessionID + "=" + sessionID,
	}
	args = append(args, e.dialect.NetworkArgs...)
	if _, err := e.runner.RunOutput(ctx, append(args, name)...); err != nil {
		return "", fmt.Errorf("create isolated network %q (update %s or set network.egress to none): %w", name, e.dialect.Backend, err)
	}
	return name, e.verifyIsolated(ctx, name)
}

func (e *Engine) verifyIsolated(ctx context.Context, name string) error {
	out, err := e.runner.RunOutput(ctx, "network", "inspect", name)
	if err != nil {
		return fmt.Errorf("inspect network %q: %w", name, err)
	}
	network, err := parseNetworkInspect(out)
	if err != nil {
		return err
	}
	if !network.Internal {
		return fmt.Errorf("%s network %q is not marked --internal; refusing to attach sandbox", e.dialect.Backend, name)
	}
	// --internal alone still lets a sandbox reach services on the engine's machine through the gateway.
	if !network.withoutGateway() {
		return fmt.Errorf("%s network %q exposes the engine's machine through a gateway; update %s or set network.egress to none",
			e.dialect.Backend, name, e.dialect.Backend)
	}
	return nil
}
