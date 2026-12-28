package cli

import (
	"context"
	"io"
	"os"

	"github.com/spf13/cobra"

	"agentopo/internal/config"
	"agentopo/internal/linuxenv"
	"agentopo/internal/sandbox"
	"agentopo/internal/workspace"
)

// Dependencies connects the commands to the rest of agentopo, so tests can replace it.
type Dependencies struct {
	// Open connects to a sandbox backend; production code passes sandbox.Open.
	Open sandbox.OpenFunc
	// OpenEnvironment returns the environment for this host; production code passes linuxenv.Open.
	OpenEnvironment func(progress io.Writer) (linuxenv.Environment, error)
	// StateDir returns where event logs are kept; production code passes workspace.DefaultStateDir.
	StateDir func() (string, error)
	// IsTerminal reports whether somebody can answer questions; nil means to look at the input itself.
	IsTerminal func(input io.Reader) bool
	// StartDaemon starts the background process; production code passes daemon.Start.
	StartDaemon func(stateDir string) error
	// Elevated reports whether agentopo has administrator rights; nil means that it does not matter.
	Elevated func() bool
}

type globalOptions struct {
	runtime   string
	isolation string
	version   string
	deps      Dependencies
}

func (g *globalOptions) selectBackend(configured func() (config.Config, error)) (sandbox.Backend, error) {
	explicit := sandbox.Backend{Isolation: config.Isolation(g.isolation), Runtime: config.RuntimeBackend(g.runtime)}
	return sandbox.SelectBackend(explicit, os.Getenv(sandbox.EnvRuntime), func() (sandbox.Backend, error) {
		cfg, err := configured()
		return sandbox.Backend{Isolation: cfg.Isolation, Runtime: cfg.Runtime}, err
	})
}

// loadConfig reads the configuration of a new sandbox and applies the overrides to it.
// Only the user may choose a workspace outside the current folder, with the given override.
// Before it returns, the user has agreed to whatever weakens the sandbox.
func (g *globalOptions) loadConfig(cmd *cobra.Command, path, workspaceDir string, trust bool) (config.Config, sandbox.Backend, error) {
	cfg, err := config.LoadFile(path)
	if err != nil {
		return config.Config{}, sandbox.Backend{}, err
	}
	if workspaceDir != "" {
		cfg.Workspace.Host = workspaceDir
	} else if cfg.Workspace.Host, err = workspace.Confine(".", cfg.Workspace.Host); err != nil {
		return config.Config{}, sandbox.Backend{}, err
	}
	backend, err := g.selectBackend(func() (config.Config, error) { return cfg, nil })
	if err != nil {
		return config.Config{}, sandbox.Backend{}, err
	}
	cfg.Isolation, cfg.Runtime = backend.Isolation, backend.Runtime
	return cfg, backend, g.approveConfig(cmd, path, cfg, trust)
}

// openManagerOf connects to the backend that has the session, wherever the user is now.
func (g *globalOptions) openManagerOf(ctx context.Context, sessionID string) (*sandbox.Manager, error) {
	if g.runtime == "" && g.isolation == "" {
		stateDir, err := g.deps.StateDir()
		if err != nil {
			return nil, err
		}
		if info, err := sandbox.FindSession(stateDir, "", sessionID); err == nil && sessionID != "" {
			return g.deps.Open(ctx, info.Backend, nil)
		}
	}
	return g.openSessionManager(ctx)
}

// openSessionManager connects to the backend that `agentopo run` would use in the current directory.
func (g *globalOptions) openSessionManager(ctx context.Context) (*sandbox.Manager, error) {
	backend, err := g.selectBackend(func() (config.Config, error) {
		return config.LoadFileOrDefault(config.DefaultFilename)
	})
	if err != nil {
		return nil, err
	}
	return g.deps.Open(ctx, backend, nil)
}
