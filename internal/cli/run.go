package cli

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"agentopo/internal/runtime"
	"agentopo/internal/sandbox"
)

// ExitError carries the agent's non-zero exit code to the process exit status.
type ExitError struct {
	Code int
}

func (e ExitError) Error() string {
	return fmt.Sprintf("exit status %d", e.Code)
}

type runOptions struct {
	configFile string
	workspace  string
	discard    bool
	noTTY      bool
	quiet      bool
	update     bool
	allowAll   bool
	trust      bool
}

func runSandbox(cmd *cobra.Command, global *globalOptions, opts runOptions, command []string) (err error) {
	cfg, backend, err := global.loadConfig(cmd, opts.configFile, opts.workspace, opts.trust)
	if err != nil {
		return err
	}

	cfg.Network.AllowAll = opts.allowAll
	stderr := cmd.ErrOrStderr()
	var progress io.Writer
	if !opts.quiet {
		progress = stderr
	}
	writeRunWarnings(stderr, cfg)
	// A longer command is a task of its own, and scripts cannot answer.
	if len(command) == 1 && !opts.quiet && !opts.discard && !opts.noTTY && !opts.update && global.interactive(cmd) {
		earlier, err := global.offerEarlier(cmd, cfg, func(info sandbox.SessionInfo) bool { return !info.Access && info.Name == command[0] })
		if err != nil {
			return err
		}
		if earlier != nil {
			return continueSession(cmd, global, *earlier, resumeOptions{}, &cfg, nil)
		}
	}

	mgr, err := global.deps.Open(cmd.Context(), backend, progress)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, mgr.Close()) }()

	res, err := mgr.Run(cmd.Context(), sandbox.RunRequest{
		Config:  cfg,
		Command: command,
		Streams: runtime.IOStreams{
			Stdin:  cmd.InOrStdin(),
			Stdout: cmd.OutOrStdout(),
			Stderr: stderr,
		},
		TTY:    !opts.noTTY && global.interactive(cmd),
		Keep:   !opts.discard,
		ByName: cmd.ArgsLenAtDash() != 0,
		Update: opts.update,
		OnAgent: func(info sandbox.AgentInfo) {
			writeAgent(stderr, info, opts.quiet)
		},
		OnCreated: func(info runtime.SandboxInfo) {
			if !opts.quiet {
				writeRunBanner(stderr, mgr.RuntimeName(), cfg, info)
			}
		},
	})
	return finishRun(stderr, res, err, opts.quiet)
}

func finishRun(stderr io.Writer, res sandbox.RunResult, err error, quiet bool) error {
	if res.CleanupErr != nil {
		say(stderr, "warning: %v", res.CleanupErr)
	}
	if !quiet {
		writeRunSummary(stderr, res)
	}
	switch {
	case err != nil:
		return err
	case res.ExitCode != 0:
		return ExitError{Code: res.ExitCode}
	case errors.Is(res.CleanupErr, sandbox.ErrUnsaved):
		// A script must not go on with the result of an earlier run.
		return ExitError{Code: 1}
	default:
		return nil
	}
}

func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}
