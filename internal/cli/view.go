package cli

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"agentopo/internal/sandbox"
	"agentopo/internal/workspace"
)

// shownPerUpdate keeps one update on one line.
const shownPerUpdate = 4

func newViewCmd(global *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "view [session-id]",
		Short: "Follow the files of a running sandbox in your editor",
		Long: "Keep a read-only copy of all files of a running sandbox up to date, so that an editor can show what the agent does.\n" +
			"The copy goes one way: nothing that you or your editor do in it reaches the sandbox or your project.\n" +
			"Without a session ID, it takes the running sandbox of the current folder. It ends with the sandbox or with Ctrl+C.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			id, err := sessionArgument(cmd, args, "nothing else")
			if err != nil {
				return err
			}
			if id == "" {
				if id, err = global.runningSession(cmd); err != nil {
					return err
				}
			}
			mgr, err := global.openManagerOf(cmd.Context(), id)
			if err != nil {
				return err
			}
			defer func() { err = errors.Join(err, mgr.Close()) }()
			err = mgr.View(cmd.Context(), sandbox.ViewRequest{
				SessionID: id,
				OnReady:   func(dir string, first workspace.ViewUpdate) { announceView(cmd, dir, first) },
				OnUpdate:  func(update workspace.ViewUpdate) { writeViewUpdate(cmd, update) },
			})
			if err == nil {
				say(cmd.ErrOrStderr(), "the copy is no longer updated; when the sandbox has stopped, see its changes with: agentopo diff %s", id)
			}
			return err
		},
	}
}

func (g *globalOptions) runningSession(cmd *cobra.Command) (string, error) {
	stateDir, err := g.deps.StateDir()
	if err != nil {
		return "", err
	}
	folder, err := filepath.Abs(".")
	if err != nil {
		return "", fmt.Errorf("find current folder: %w", err)
	}
	// A damaged record of some other session must not keep the user from seeing this one.
	sessions, _ := sandbox.FolderSessions(stateDir, folder)
	sessions = slices.DeleteFunc(sessions, func(info sandbox.SessionInfo) bool { return !info.Running })
	switch {
	case len(sessions) == 0:
		return "", errors.New("no sandbox of this folder is running; `agentopo diff` shows what the last one changed")
	case len(sessions) == 1:
		return sessions[0].SessionID, nil
	case !g.interactive(cmd):
		return "", fmt.Errorf("%d sandboxes of this folder are running; name one, as in: %s %s", len(sessions), cmd.CommandPath(), sessions[0].SessionID)
	}
	chosen, err := chooseSession(cmd, sessions, false)
	if err != nil {
		return "", err
	}
	return chosen.SessionID, nil
}

func announceView(cmd *cobra.Command, dir string, first workspace.ViewUpdate) {
	fmt.Fprintln(cmd.OutOrStdout(), dir)
	out := cmd.ErrOrStderr()
	say(out, "this folder shows all %d files of the sandbox and follows the agent until Ctrl+C", first.Files)
	say(out, "open it in your editor, and do NOT mark it as trusted: the agent wrote it")
	if len(first.Omitted) > 0 {
		say(out, "left out, because opening them could start something or this system cannot show them: %s", someOf(first.Omitted))
	}
}

func writeViewUpdate(cmd *cobra.Command, update workspace.ViewUpdate) {
	now := time.Now().Format("15:04:05")
	if len(update.Changed) > 0 {
		fmt.Fprintf(cmd.ErrOrStderr(), "%s  written  %s\n", now, someOf(update.Changed))
	}
	if len(update.Removed) > 0 {
		fmt.Fprintf(cmd.ErrOrStderr(), "%s  deleted  %s\n", now, someOf(update.Removed))
	}
}

func someOf(names []string) string {
	shown := make([]string, 0, shownPerUpdate)
	for _, name := range names[:min(len(names), shownPerUpdate)] {
		shown = append(shown, printable(name))
	}
	if more := len(names) - len(shown); more > 0 {
		return fmt.Sprintf("%s and %d more", strings.Join(shown, ", "), more)
	}
	return strings.Join(shown, ", ")
}
