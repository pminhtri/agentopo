package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"agentopo/internal/config"
	"agentopo/internal/sandbox"
)

const allowAllUsage = "Let the sandbox reach every public host for this run; connections are still recorded, but the agent can send your files anywhere"

const workspaceUsage = "Folder that the sandbox gets a copy of; replaces workspace.host and may be outside the current folder"

// NewRootCmd builds the agentopo command tree.
func NewRootCmd(version string, deps Dependencies) *cobra.Command {
	global := globalOptions{version: version, deps: deps}

	root := &cobra.Command{
		Use:           "agentopo",
		Short:         "Local-first sandbox control plane for AI agents",
		Long:          "agentopo isolates AI agents in resource-limited sandboxes with filesystem auditing, egress filtering, and observability.",
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.PersistentFlags().StringVar(
		&global.runtime,
		"runtime",
		"",
		`Container engine for isolation "container" ("auto", "docker", or "podman"; overrides AGENTOPO_RUNTIME and agentopo.yaml)`,
	)
	root.PersistentFlags().StringVar(
		&global.isolation,
		"isolation",
		"",
		`Sandbox boundary ("gvisor" or "container"; overrides agentopo.yaml)`,
	)

	root.AddCommand(
		newInitCmd(),
		newSetupCmd(deps.OpenEnvironment),
		newRunCmd(&global),
		newResumeCmd(&global),
		newOpenCmd(&global),
		newEventsCmd(deps),
		newViewCmd(&global),
		newDiffCmd(deps),
		newApplyCmd(deps),
		newPsCmd(&global),
		newStatsCmd(&global),
		newStopCmd(&global),
		newRmCmd(&global),
		newDaemonCmd(&global),
		newVersionCmd(version),
		newGuardCmd(deps),
	)

	return root
}

func newInitCmd() *cobra.Command {
	var (
		output string
		force  bool
	)

	cmd := &cobra.Command{
		Use:   "init",
		Short: "Create a starter agentopo.yaml in the current directory",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := writeStarterConfig(output, force)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Created %s\n", path)
			return nil
		},
	}

	cmd.Flags().StringVarP(&output, "output", "o", config.DefaultFilename, "Path to write the config file")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Overwrite existing config file")
	return cmd
}

func newRunCmd(global *globalOptions) *cobra.Command {
	var opts runOptions

	cmd := &cobra.Command{
		Use:   "run [flags] <agent> [args...] | run [flags] -- <command> [args...]",
		Short: "Run an AI agent inside an isolated sandbox",
		Long: "Run an agent by its name and let agentopo install it in the sandbox's image.\n" +
			"After --, run any command that the image already has. Flags for agentopo come before the agent or command.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSandbox(cmd, global, opts, args)
		},
	}

	cmd.Flags().StringVarP(&opts.configFile, "file", "f", config.DefaultFilename, "Path to agentopo.yaml")
	cmd.Flags().StringVarP(&opts.workspace, "workspace", "w", "", workspaceUsage)
	cmd.Flags().BoolVar(&opts.discard, "rm", false, rmUsage)
	cmd.Flags().BoolVar(&opts.allowAll, "allow-all-domains", false, allowAllUsage)
	cmd.Flags().BoolVar(&opts.trust, "trust-config", false, trustConfigUsage)
	cmd.Flags().BoolVar(&opts.update, "update", false, "Install the newest version of the named agent")
	// Everything after the agent's name belongs to the agent.
	cmd.Flags().SetInterspersed(false)
	cmd.Flags().BoolVar(&opts.noTTY, "no-tty", false, "Disable pseudo-TTY allocation")
	cmd.Flags().BoolVarP(&opts.quiet, "quiet", "q", false, "Suppress agentopo banner output on stderr")
	return cmd
}

func newPsCmd(global *globalOptions) *cobra.Command {
	var all bool

	cmd := &cobra.Command{
		Use:   "ps",
		Short: "List agentopo sandboxes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			mgr, err := global.openSessionManager(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = mgr.Close() }()
			sandboxes, err := mgr.List(cmd.Context(), all)
			if errors.Is(err, sandbox.ErrUnreadable) {
				say(cmd.ErrOrStderr(), "warning: %v", err)
			} else if err != nil {
				return err
			}
			return writeSandboxTable(cmd.OutOrStdout(), mgr.RuntimeName(), sandboxes)
		},
	}

	cmd.Flags().BoolVarP(&all, "all", "a", false, "Show also the sandboxes that can be resumed (default shows only running)")
	return cmd
}

func newStatsCmd(global *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "stats [session-id]",
		Short: "Show resource usage snapshot for running sandboxes",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			mgr, err := global.openSessionManager(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = mgr.Close() }()

			var target string
			if len(args) == 1 {
				target = args[0]
			}
			snapshots, err := mgr.Stats(cmd.Context(), target)
			if err != nil {
				return err
			}
			return writeStatsTable(cmd.OutOrStdout(), mgr.RuntimeName(), snapshots)
		},
	}
}

func newStopCmd(global *globalOptions) *cobra.Command {
	var remove bool

	cmd := &cobra.Command{
		Use:   "stop [session-id]",
		Short: "Stop a sandbox and save its changes",
		Long: "Stop a sandbox and save its changes.\n" +
			"Without a session ID, it stops the sandbox of the current folder that `agentopo open` left in the background.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionID, err := sessionArgument(cmd, args, "nothing else")
			if err != nil {
				return err
			}
			return stopSandbox(cmd, global, sessionID, remove)
		},
	}

	cmd.Flags().BoolVar(&remove, "rm", false, "Also delete the sandbox and its files after stopping")
	return cmd
}

func newRmCmd(global *globalOptions) *cobra.Command {
	var force bool

	cmd := &cobra.Command{
		Use:   "rm <session-id>",
		Short: "Delete a sandbox with its files and login",
		Long:  "Delete a sandbox, so that it cannot be resumed. Saved changes and the activity log stay.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionID := args[0]
			mgr, err := global.openManagerOf(cmd.Context(), sessionID)
			if err != nil {
				return err
			}
			defer func() { _ = mgr.Close() }()
			if err := mgr.Remove(cmd.Context(), sessionID, force); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed sandbox %s (%s)\n", sessionID, mgr.RuntimeName())
			return nil
		},
	}

	cmd.Flags().BoolVarP(&force, "force", "f", false, "Also delete a running sandbox, or changes that cannot be saved")
	return cmd
}

func newVersionCmd(version string) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the agentopo version",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintf(cmd.OutOrStdout(), "agentopo %s\n", version)
		},
	}
}
