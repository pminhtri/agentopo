package sandbox

import (
	"context"
	"fmt"
	"io"
	"strings"

	"agentopo/internal/config"
	"agentopo/internal/linuxenv"
	"agentopo/internal/runtime/oci"
	"agentopo/internal/workspace"
)

// EnvRuntime is the environment variable that overrides the configured runtime backend.
const EnvRuntime = "AGENTOPO_RUNTIME"

// Backend names what runs sandboxes.
type Backend struct {
	Isolation config.Isolation
	// Runtime chooses the engine for plain containers; gVisor sandboxes always use Docker.
	Runtime config.RuntimeBackend
}

// OpenFunc is the type of Open, which callers replace in tests.
type OpenFunc func(ctx context.Context, backend Backend, progress io.Writer, opts ...Option) (*Manager, error)

// Open connects to the given backend and returns a Manager for it. Close the Manager after use.
func Open(ctx context.Context, backend Backend, progress io.Writer, opts ...Option) (*Manager, error) {
	stateDir, err := workspace.DefaultStateDir()
	if err != nil {
		return nil, err
	}
	switch backend.Isolation {
	case config.IsolationGVisor:
		if progress == nil {
			progress = io.Discard
		}
		env, err := linuxenv.Open(progress)
		if err != nil {
			return nil, err
		}
		guarded := Backend{Isolation: config.IsolationGVisor, Runtime: config.RuntimeDocker}
		return OpenGVisor(ctx, env, progress, append([]Option{WithStateDir(stateDir), WithGuard(startGuard(guarded))}, opts...)...)
	case config.IsolationContainer:
		engine, err := oci.NewResolver().Resolve(ctx, backend.Runtime, progress)
		if err != nil {
			return nil, err
		}
		return NewManager(engine, append([]Option{
			WithStateDir(stateDir), WithProxyProgram(linuxenv.Sentinel), WithIsolation(backend.Isolation),
			WithGuard(startGuard(Backend{Isolation: backend.Isolation, Runtime: config.RuntimeBackend(engine.Name())})),
		}, opts...)...), nil
	default:
		return nil, config.ValidateIsolation(backend.Isolation)
	}
}

// OpenGVisor connects to an installed environment and returns a Manager for monitored gVisor sandboxes.
func OpenGVisor(ctx context.Context, env linuxenv.Environment, progress io.Writer, opts ...Option) (*Manager, error) {
	conn, err := env.Connect(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w\nPlain containers work without it, but share the kernel and are not monitored: set `isolation: container`", err)
	}
	engine := oci.NewDocker(
		oci.WithRunner(oci.NewWrappedRunner(conn.Wrapper, "docker")),
		oci.WithSandboxRuntime(linuxenv.RuntimeName),
		oci.WithProgressWriter(progress),
		oci.WithDiskLimit(conn.LimitsDisk),
	)
	return NewManager(engine, append([]Option{WithIsolation(config.IsolationGVisor), WithMonitor(conn), WithCloser(conn.Close), WithProxyProgram(linuxenv.Sentinel)}, opts...)...), nil
}

// SelectBackend picks isolation and runtime by precedence: explicit value, environment value, then configuration.
func SelectBackend(explicit Backend, envRuntime string, configured func() (Backend, error)) (Backend, error) {
	chosen := Backend{Isolation: config.Isolation(normalize(string(explicit.Isolation)))}
	for _, candidate := range []string{string(explicit.Runtime), envRuntime} {
		if name := normalize(candidate); name != "" && chosen.Runtime == "" {
			chosen.Runtime = config.RuntimeBackend(name)
		}
	}
	// Read configuration last so overrides still work when agentopo.yaml is broken.
	if chosen.Isolation == "" || chosen.Runtime == "" {
		fromConfig, err := configured()
		if err != nil {
			return Backend{}, err
		}
		if chosen.Runtime == "" {
			chosen.Runtime = fromConfig.Runtime
			if explicit.Isolation != "" && chosen.Isolation == config.IsolationGVisor {
				// The configured engine is for the isolation that was just overridden.
				chosen.Runtime = config.RuntimeAuto
			}
		}
		if chosen.Isolation == "" {
			chosen.Isolation = fromConfig.Isolation
		}
	}

	if err := config.ValidateIsolation(chosen.Isolation); err != nil {
		return Backend{}, err
	}
	if err := config.ValidateRuntimeBackend(chosen.Runtime); err != nil {
		return Backend{}, err
	}
	return chosen, config.CheckRuntime(chosen.Isolation, chosen.Runtime)
}

func normalize(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}
