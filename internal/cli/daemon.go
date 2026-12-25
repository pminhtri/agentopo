package cli

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"agentopo/internal/daemon"
)

func newDaemonCmd(global *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   daemon.Command,
		Short: "Show or end the background process that keeps sandboxes open",
		Long: "Show or end the background process that keeps sandboxes open after `agentopo open`.\n" +
			"It starts by itself when it is needed, and ends when it has had nothing to do for a while.",
		Args: cobra.NoArgs,
	}
	cmd.AddCommand(newDaemonStatusCmd(global), newDaemonStopCmd(global), newDaemonServeCmd(global))
	return cmd
}

func newDaemonStatusCmd(global *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show whether the background process runs, and its sandboxes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := global.daemonClient()
			if err != nil {
				return err
			}
			status, err := client.Status(cmd.Context())
			if errors.Is(err, daemon.ErrNotRunning) {
				fmt.Fprintln(cmd.OutOrStdout(), "The background process is not running. It starts when it is needed.")
				return nil
			}
			if err != nil {
				return err
			}
			return writeDaemonStatus(cmd.OutOrStdout(), status)
		},
	}
}

func newDaemonStopCmd(global *globalOptions) *cobra.Command {
	var closeAll bool
	cmd := &cobra.Command{
		Use:   "stop",
		Short: "End the background process",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := global.daemonClient()
			if err != nil {
				return err
			}
			return stopDaemon(cmd, client, closeAll)
		},
	}
	cmd.Flags().BoolVar(&closeAll, "close", false, "Close open sandboxes and collect their changes first")
	return cmd
}

func stopDaemon(cmd *cobra.Command, client *daemon.Client, closeAll bool) error {
	closed, err := client.Shutdown(cmd.Context(), closeAll)
	switch {
	case errors.Is(err, daemon.ErrNotRunning):
		fmt.Fprintln(cmd.OutOrStdout(), "The background process is not running.")
		return nil
	case errors.Is(err, daemon.ErrSessionsOpen):
		if status, statusErr := client.Status(cmd.Context()); statusErr == nil {
			if err := writeDaemonStatus(cmd.ErrOrStderr(), status); err != nil {
				return err
			}
		}
		return fmt.Errorf("%w; close them and collect their changes with: %s --close", err, cmd.CommandPath())
	case err != nil:
		return err
	default:
	}
	var errs []error
	for _, c := range closed {
		c.Result.ExitCode = 0
		errs = append(errs, finishRun(cmd.ErrOrStderr(), c.Result, c.Err, false))
	}
	fmt.Fprintln(cmd.OutOrStdout(), "Ended the background process")
	return errors.Join(errs...)
}

// newDaemonServeCmd is only for agentopo itself, which starts it detached from the terminal.
func newDaemonServeCmd(global *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:    daemon.ServeCommand,
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if global.deps.Elevated != nil && global.deps.Elevated() {
				return daemon.ErrElevated
			}
			stateDir, err := global.deps.StateDir()
			if err != nil {
				return err
			}
			return daemon.Run(cmd.Context(), daemon.Options{StateDir: stateDir, Version: buildIdentity(global.version), Open: global.deps.Open})
		},
	}
}

func writeDaemonStatus(w io.Writer, status daemon.Status) error {
	fmt.Fprintf(w, "The background process runs (process %d, version %s).\n", status.PID, status.Version)
	if len(status.Sessions) > 0 {
		tw := newTable(w)
		fmt.Fprintln(tw, "SESSION\tSTATE\tOPEN FOR\tWORKSPACE")
		for _, s := range status.Sessions {
			id, state := s.ID, "open"
			switch {
			case s.Closing:
				state = "closing"
			case s.Access == nil:
				state = "starting"
			default:
			}
			if id == "" {
				id = "-"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", id, state, time.Since(s.StartedAt).Round(time.Second), s.Workspace)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	for _, e := range status.Ended {
		fmt.Fprintf(w, "Session %s of %s ended by itself: %s\n", e.ID, e.Workspace, printable(e.Reason))
	}
	return nil
}
