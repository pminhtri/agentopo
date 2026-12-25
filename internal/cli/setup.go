package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"agentopo/internal/linuxenv"
)

type environmentFunc func(progress io.Writer) (linuxenv.Environment, error)

func newSetupCmd(open environmentFunc) *cobra.Command {
	var yes bool

	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Install the environment for gVisor sandboxes",
		Long: "Install Docker, gVisor, and sentinel in a dedicated WSL distro on Windows, or add gVisor and sentinel to Docker on Linux.\n" +
			"Running it again verifies the environment and updates it when this agentopo version needs another one.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := open(cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			return env.Setup(cmd.Context(), func(changes []string) (bool, error) {
				return confirmChanges(cmd, changes, yes)
			})
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Apply the changes without asking")
	cmd.AddCommand(newSetupCheckCmd(open), newSetupRemoveCmd(open))
	return cmd
}

func newSetupCheckCmd(open environmentFunc) *cobra.Command {
	return &cobra.Command{
		Use:   "check",
		Short: "Prove that a monitored gVisor sandbox works",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := open(cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			return env.Check(cmd.Context())
		},
	}
}

func newSetupRemoveCmd(open environmentFunc) *cobra.Command {
	var force bool

	cmd := &cobra.Command{
		Use:   "remove",
		Short: "Remove what setup installed",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := open(cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			return env.Remove(cmd.Context(), force)
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Remove it even if sandboxes still exist")
	return cmd
}

func confirmChanges(cmd *cobra.Command, changes []string, yes bool) (bool, error) {
	out := cmd.ErrOrStderr()
	fmt.Fprintln(out, "agentopo setup will:")
	for _, change := range changes {
		fmt.Fprintf(out, "  - %s\n", change)
	}
	if yes {
		return true, nil
	}
	return ask(cmd, "Continue?")
}

func ask(cmd *cobra.Command, question string) (bool, error) {
	fmt.Fprintf(cmd.ErrOrStderr(), "%s [y/N] ", question)
	answer, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read answer: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true, nil
	default:
		return false, nil
	}
}
