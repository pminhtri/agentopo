package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"time"

	"github.com/spf13/cobra"

	"agentopo/internal/config"
	"agentopo/internal/runtime"
	"agentopo/internal/sandbox"
)

const rmUsage = "Delete the sandbox after exit, so that it cannot be resumed; the changes are still saved"

// quickFailure is too short for a user to have worked with an agent.
const quickFailure = 20 * time.Second

type resumeOptions struct {
	configFile string
	newChat    bool
	discard    bool
	noTTY      bool
	quiet      bool
	allowAll   bool
	trust      bool
	// foreground matters only for sessions of SSH clients.
	foreground bool
}

func newResumeCmd(global *globalOptions) *cobra.Command {
	var opts resumeOptions

	cmd := &cobra.Command{
		Use:   "resume [session-id] [-- <argument>...]",
		Short: "Continue in a sandbox that was closed",
		Long: "Continue an earlier session with the same project files, login, and conversation.\n" +
			"Without a session ID, it asks which session of the current folder to continue, or takes the last one in a script. Arguments after -- go to the agent.\n" +
			"Programs that were installed outside the home directory and the workspace are gone, and later edits on this computer do not reach the sandbox.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return resumeSandbox(cmd, global, opts, args)
		},
	}
	cmd.Flags().StringVarP(&opts.configFile, "file", "f", "", "Use this configuration from now on instead of the session's own")
	cmd.Flags().BoolVar(&opts.newChat, "new-chat", false, "Keep the files and the login, but start a new conversation")
	cmd.Flags().BoolVar(&opts.discard, "rm", false, rmUsage)
	cmd.Flags().BoolVar(&opts.foreground, "foreground", false, foregroundUsage+"; for sessions that SSH clients use")
	cmd.Flags().BoolVar(&opts.allowAll, "allow-all-domains", false, allowAllUsage)
	cmd.Flags().BoolVar(&opts.trust, "trust-config", false, trustConfigUsage+"; matters only with --file")
	cmd.Flags().BoolVar(&opts.noTTY, "no-tty", false, "Disable pseudo-TTY allocation")
	cmd.Flags().BoolVarP(&opts.quiet, "quiet", "q", false, "Suppress agentopo banner output on stderr")
	return cmd
}

func resumeSandbox(cmd *cobra.Command, global *globalOptions, opts resumeOptions, args []string) (err error) {
	ids, extra := splitAtDash(cmd, args)
	id, err := sessionArgument(cmd, ids, "arguments for the agent")
	if err != nil {
		return err
	}
	info, err := findSession(cmd, global, opts, id)
	if err != nil {
		return err
	}
	effective := info.Config
	var cfg *config.Config
	if opts.configFile != "" {
		loaded, err := config.LoadFile(opts.configFile)
		if err != nil {
			return err
		}
		if err := global.approveConfig(cmd, opts.configFile, loaded, opts.trust); err != nil {
			return err
		}
		cfg, effective = &loaded, loaded
	}
	if opts.allowAll {
		// The session does not remember this, so the next run asks for it again.
		effective.Network.AllowAll = true
		cfg = &effective
	}
	writeRunWarnings(cmd.ErrOrStderr(), effective)
	return continueSession(cmd, global, info, opts, cfg, extra)
}

// continueSession uses the given configuration from now on, or the session's own without one.
func continueSession(cmd *cobra.Command, global *globalOptions, info sandbox.SessionInfo, opts resumeOptions, cfg *config.Config, extra []string) (err error) {
	if info.Access && len(extra) == 0 && inBackground(opts.foreground, info.Backend.Isolation) {
		client, err := global.daemonClient()
		if err != nil {
			return err
		}
		return global.resumeInBackground(cmd, client, info, opts, cfg)
	}
	stderr := cmd.ErrOrStderr()
	var progress io.Writer
	if !opts.quiet {
		progress = stderr
	}
	mgr, err := global.deps.Open(cmd.Context(), info.Backend, progress)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, mgr.Close()) }()

	var began time.Time
	named := false
	res, err := mgr.Resume(cmd.Context(), sandbox.ResumeRequest{
		SessionID: info.SessionID, Args: extra, NewChat: opts.newChat, Config: cfg, Keep: !opts.discard,
		TTY:     !opts.noTTY && global.interactive(cmd),
		Streams: runtime.IOStreams{Stdin: cmd.InOrStdin(), Stdout: cmd.OutOrStdout(), Stderr: stderr},
		OnAgent: func(info sandbox.AgentInfo) {
			named = true
			// The settings were copied when the session began.
			info.Settings = nil
			writeAgent(stderr, info, opts.quiet)
		},
		OnCreated: func(created runtime.SandboxInfo) {
			began = time.Now()
			if !opts.quiet {
				say(stderr, "continuing session %s of %s", created.SessionID, created.WorkspaceHost)
			}
		},
		OnReady: func(access sandbox.AccessInfo) { announceAccess(cmd, access) },
	})
	if named && res.ExitCode != 0 && !opts.newChat && len(extra) == 0 && time.Since(began) < quickFailure {
		// Agents refuse to continue when nobody has talked to them yet.
		say(stderr, "if this session has no conversation yet, start one with: agentopo resume %s --new-chat", info.SessionID)
	}
	return finishRun(stderr, res, err, opts.quiet)
}

func findSession(cmd *cobra.Command, global *globalOptions, opts resumeOptions, id string) (sandbox.SessionInfo, error) {
	stateDir, err := global.deps.StateDir()
	if err != nil {
		return sandbox.SessionInfo{}, err
	}
	folder, err := filepath.Abs(".")
	if err != nil {
		return sandbox.SessionInfo{}, fmt.Errorf("find current folder: %w", err)
	}
	if id != "" {
		return sandbox.FindSession(stateDir, folder, id)
	}

	sessions, listErr := sandbox.FolderSessions(stateDir, folder)
	sessions = slices.DeleteFunc(sessions, func(info sandbox.SessionInfo) bool { return info.Running })
	switch {
	case len(sessions) == 0:
		// This also finds a running session, which gives a better message than none at all.
		return sandbox.FindSession(stateDir, folder, "")
	case len(sessions) == 1:
		return sessions[0], nil
	case opts.quiet || opts.noTTY || !global.interactive(cmd):
		if !opts.quiet {
			say(cmd.ErrOrStderr(), "taking the last of %d sessions; `agentopo ps -a` lists the others", len(sessions))
		}
		return sessions[0], nil
	}
	if listErr != nil {
		say(cmd.ErrOrStderr(), "warning: %v", listErr)
	}
	chosen, err := chooseSession(cmd, sessions, false)
	if err != nil {
		return sandbox.SessionInfo{}, err
	}
	return *chosen, nil
}

func splitAtDash(cmd *cobra.Command, args []string) (before, after []string) {
	if dash := cmd.ArgsLenAtDash(); dash >= 0 {
		return args[:dash], args[dash:]
	}
	return args, nil
}

// sessionArgument returns the one session ID before the dash, or "" without one.
func sessionArgument(cmd *cobra.Command, ids []string, rest string) (string, error) {
	switch {
	case len(ids) == 0:
		return "", nil
	case len(ids) > 1:
		return "", fmt.Errorf("expected one session ID; put %s after --, as in: %s -- %s", rest, cmd.CommandPath(), ids[1])
	case ids[0] == "":
		return "", errors.New("the session ID is empty")
	default:
		return ids[0], nil
	}
}

// newGuardCmd is only for agentopo itself, which starts it next to a sandbox that sentinel does not watch.
func newGuardCmd(deps Dependencies) *cobra.Command {
	return &cobra.Command{
		Use:    sandbox.GuardCommand + " <isolation> <engine> <session-id>",
		Hidden: true,
		Args:   cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			if sandbox.Dismissed(cmd.InOrStdin()) {
				return nil
			}
			ctx := context.WithoutCancel(cmd.Context())
			mgr, err := deps.Open(ctx, sandbox.Backend{Isolation: config.Isolation(args[0]), Runtime: config.RuntimeBackend(args[1])}, nil)
			if err != nil {
				return err
			}
			defer func() { _ = mgr.Close() }()
			return mgr.EndAbandoned(ctx, args[2])
		},
	}
}
