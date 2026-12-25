package cli

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/spf13/cobra"

	"agentopo/internal/config"
	"agentopo/internal/daemon"
	"agentopo/internal/runtime"
	"agentopo/internal/sandbox"
)

func newOpenCmd(global *globalOptions) *cobra.Command {
	var (
		configFile string
		discard    bool
		foreground bool
		allowAll   bool
		workspace  string
	)
	cmd := &cobra.Command{
		Use:   "open",
		Short: "Open a sandbox for desktop apps and editors that connect through SSH",
		Long: "Open a sandbox for this project and let programs on this machine enter it through SSH.\n" +
			"It stays open in the background until `agentopo stop`, which also collects its changes. Address and key stay the same for a project.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return openSandbox(cmd, global, configFile, workspace, discard, foreground, allowAll)
		},
	}
	cmd.Flags().StringVarP(&configFile, "file", "f", config.DefaultFilename, "Path to agentopo.yaml")
	cmd.Flags().StringVarP(&workspace, "workspace", "w", "", workspaceUsage)
	cmd.Flags().BoolVar(&discard, "rm", false, rmUsage)
	cmd.Flags().BoolVar(&foreground, "foreground", false, foregroundUsage)
	cmd.Flags().BoolVar(&allowAll, "allow-all-domains", false, allowAllUsage)
	return cmd
}

func openSandbox(cmd *cobra.Command, global *globalOptions, configFile, workspace string, discard, foreground, allowAll bool) (err error) {
	cfg, backend, err := global.loadConfig(configFile, workspace)
	if err != nil {
		return err
	}
	cfg.Network.AllowAll = allowAll
	stderr := cmd.ErrOrStderr()
	writeRunWarnings(stderr, cfg)
	client, err := global.daemonClient()
	if err != nil {
		return err
	}
	background := inBackground(foreground, cfg.Isolation)
	if background {
		if cfg.Workspace.Host, err = filepath.Abs(cfg.Workspace.Host); err != nil {
			return fmt.Errorf("resolve workspace: %w", err)
		}
		if shown, err := showOpen(cmd, client, func(s daemon.Session) bool { return sameFolder(s.Workspace, cfg.Workspace.Host) }); shown || err != nil {
			return err
		}
		if err := global.writeLost(cmd, client); err != nil {
			return err
		}
	}
	if !discard && global.interactive(cmd) {
		earlier, err := global.offerEarlier(cmd, cfg, func(info sandbox.SessionInfo) bool { return info.Access })
		if err != nil {
			return err
		}
		if earlier != nil {
			return continueSession(cmd, global, *earlier, resumeOptions{foreground: foreground}, &cfg, nil)
		}
	}

	if background {
		return global.openInBackground(cmd, client, cfg, discard)
	}
	mgr, err := global.deps.Open(cmd.Context(), backend, stderr)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, mgr.Close()) }()

	res, err := mgr.OpenAccess(cmd.Context(), sandbox.OpenRequest{
		Config: cfg,
		Keep:   !discard,
		OnCreated: func(info runtime.SandboxInfo) {
			writeRunBanner(stderr, mgr.RuntimeName(), cfg, info)
		},
		OnReady: func(info sandbox.AccessInfo) { announceAccess(cmd, info) },
	})
	return finishRun(stderr, res, err, false)
}

func announceAccess(cmd *cobra.Command, info sandbox.AccessInfo) {
	writeAccess(cmd.OutOrStdout(), info)
	say(cmd.ErrOrStderr(), "press Ctrl+C to close the sandbox and collect its changes")
}

func writeAccess(w io.Writer, info sandbox.AccessInfo) {
	fmt.Fprintf(w, "The sandbox is open for SSH clients on this machine:\n"+
		"  host         %s@%s\n"+
		"  port         %d\n"+
		"  key file     %s\n"+
		"  folder       %s\n"+
		"  fingerprint  %s\n"+
		"  terminal     ssh -p %d -i \"%s\" %s@%s\n",
		info.User, info.Host, info.Port, info.KeyFile, info.Folder, info.Fingerprint, info.Port, info.KeyFile, info.User, info.Host)
}
