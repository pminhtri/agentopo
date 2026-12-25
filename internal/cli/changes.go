package cli

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"time"

	"github.com/spf13/cobra"

	"agentopo/internal/sandbox"
	"agentopo/internal/workspace"
)

// shownPerReason keeps a list readable when, for example, all of .git is left out.
const shownPerReason = 5

func newDiffCmd(deps Dependencies) *cobra.Command {
	var list bool

	cmd := &cobra.Command{
		Use:   "diff [session-id] [-- <path>...]",
		Short: "Show what an agent changed, compared with your files now",
		Long: "Compare the result of a session with the files on this computer as they are now.\n" +
			"Without a session ID, it takes the newest session of the current folder.",
		RunE: func(cmd *cobra.Command, args []string) error {
			result, items, err := reviewChanges(cmd, deps, args)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if !list {
				if err := writeDiffs(out, result, items); err != nil {
					return err
				}
			}
			return writeReview(out, result, items)
		},
	}
	cmd.Flags().BoolVar(&list, "list", false, "Only list the files")
	return cmd
}

func newApplyCmd(deps Dependencies) *cobra.Command {
	var yes bool

	cmd := &cobra.Command{
		Use:   "apply [session-id] [-- <path>...]",
		Short: "Copy an agent's changes into your files after asking",
		Long: "Copy the changes of a session into the folder that it worked on, after showing them and asking.\n" +
			"Without a session ID, it takes the newest session of the current folder.\n" +
			"Files that you changed in the meantime stay as they are, and replaced files are kept in the result folder.",
		RunE: func(cmd *cobra.Command, args []string) error {
			result, items, err := reviewChanges(cmd, deps, args)
			if err != nil {
				return err
			}
			if err := writeReview(cmd.ErrOrStderr(), result, items); err != nil {
				return err
			}
			pending := withStatus(items, workspace.Pending)
			if !yes && len(pending) > 0 {
				agreed, err := ask(cmd, fmt.Sprintf("Make %d change(s) in %s?", len(pending), result.Workspace))
				if err != nil {
					return err
				}
				if !agreed {
					fmt.Fprintln(cmd.ErrOrStderr(), "Nothing was changed.")
					return nil
				}
			}
			stateDir, err := deps.StateDir()
			if err != nil {
				return err
			}
			// Without pending changes, this still notes what the user has copied by hand.
			replaced, err := sandbox.ApplyChanges(cmd.Context(), stateDir, result, items, time.Now())
			if len(pending) == 0 && (err == nil || errors.Is(err, sandbox.ErrBusy)) {
				return nil
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Made %d change(s) in %s\n", len(pending), result.Workspace)
			if replaced != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "The previous versions are in %s\n", replaced)
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Apply the changes without asking")
	return cmd
}

func reviewChanges(cmd *cobra.Command, deps Dependencies, args []string) (*workspace.StoredResult, []workspace.Item, error) {
	ids, paths := splitAtDash(cmd, args)
	id, err := sessionArgument(cmd, ids, "paths")
	if err != nil {
		return nil, nil, err
	}
	stateDir, err := deps.StateDir()
	if err != nil {
		return nil, nil, err
	}
	folder, err := filepath.Abs(".")
	if err != nil {
		return nil, nil, fmt.Errorf("find current folder: %w", err)
	}
	// The result may be older than the work in the sandbox.
	if info, err := sandbox.FindSession(stateDir, folder, id); err == nil && info.Unsaved {
		if info.Running {
			say(cmd.ErrOrStderr(), "session %s is still running; its new changes appear when it ends", info.SessionID)
		} else {
			say(cmd.ErrOrStderr(), "session %s ended unexpectedly; save its changes first with: agentopo stop %s", info.SessionID, info.SessionID)
		}
	}
	result, err := sandbox.OpenChanges(stateDir, folder, id)
	if err != nil {
		return nil, nil, err
	}
	changes, err := result.Select(folder, paths)
	if err != nil {
		return nil, nil, err
	}
	items, err := result.Review(changes)
	return result, items, err
}

func withStatus(items []workspace.Item, status workspace.Status) []workspace.Item {
	var out []workspace.Item
	for _, item := range items {
		if item.Status == status {
			out = append(out, item)
		}
	}
	return out
}

func writeReview(w io.Writer, result *workspace.StoredResult, items []workspace.Item) error {
	fmt.Fprintf(w, "Session %s, compared with %s\n", result.SessionID, result.Workspace)
	if applied := withStatus(items, workspace.Applied); len(applied) > 0 {
		fmt.Fprintf(w, "\nAlready the same here: %d\n", len(applied))
	}
	if blocked := withStatus(items, workspace.Blocked); len(blocked) > 0 {
		fmt.Fprintf(w, "\nNot possible with apply: %d\n", len(blocked))
		writeByReason(w, blocked)
	}
	if conflicts := withStatus(items, workspace.Conflict); len(conflicts) > 0 {
		fmt.Fprintf(w, "\nConflicts, where apply keeps your version: %d\n", len(conflicts))
		if err := writeItems(w, conflicts, func(item workspace.Item) string { return item.Reason }); err != nil {
			return err
		}
	}

	pending := withStatus(items, workspace.Pending)
	if len(pending) == 0 {
		fmt.Fprintln(w, "\nNothing to apply.")
		return nil
	}
	fmt.Fprintf(w, "\nReady to apply: %d\n", len(pending))
	// The files that need a closer look come last, next to the question.
	slices.SortStableFunc(pending, func(a, b workspace.Item) int {
		switch {
		case (a.Risk == "") == (b.Risk == ""):
			return 0
		case a.Risk == "":
			return -1
		default:
			return 1
		}
	})
	return writeItems(w, pending, func(item workspace.Item) string {
		if item.Risk == "" {
			return ""
		}
		return "CHECK: " + item.Risk
	})
}

func writeItems(w io.Writer, items []workspace.Item, note func(workspace.Item) string) error {
	tw := newTable(w)
	for _, item := range items {
		fmt.Fprintf(tw, "  %s\t%s", item.Kind, printable(item.Path))
		if text := note(item); text != "" {
			fmt.Fprintf(tw, "\t%s", printable(text))
		}
		fmt.Fprintln(tw)
	}
	return tw.Flush()
}

func writeByReason(w io.Writer, items []workspace.Item) {
	var reasons []string
	paths := map[string][]string{}
	for _, item := range items {
		if _, ok := paths[item.Reason]; !ok {
			reasons = append(reasons, item.Reason)
		}
		paths[item.Reason] = append(paths[item.Reason], item.Path)
	}
	for _, reason := range reasons {
		fmt.Fprintf(w, "  %s:\n", printable(reason))
		all := paths[reason]
		for _, p := range all[:min(len(all), shownPerReason)] {
			fmt.Fprintf(w, "    %s\n", printable(p))
		}
		if more := len(all) - shownPerReason; more > 0 {
			fmt.Fprintf(w, "    and %d more\n", more)
		}
	}
}
