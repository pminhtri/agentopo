package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"agentopo/internal/config"
	"agentopo/internal/sandbox"
	"agentopo/internal/workspace"
)

const (
	maxChoices  = 9
	maxAttempts = 3
)

// errNoChoice means that the user ended the input instead of choosing.
var errNoChoice = errors.New("no session was chosen")

// interactive reports whether somebody can answer a question.
func (g *globalOptions) interactive(cmd *cobra.Command) bool {
	if g.deps.IsTerminal != nil {
		return g.deps.IsTerminal(cmd.InOrStdin())
	}
	return isTerminal(cmd.InOrStdin())
}

// offerEarlier lets the user continue an earlier session of the folder instead of starting a new one.
// It returns nil for a new session.
func (g *globalOptions) offerEarlier(cmd *cobra.Command, cfg config.Config, suits func(sandbox.SessionInfo) bool) (*sandbox.SessionInfo, error) {
	stateDir, err := g.deps.StateDir()
	if err != nil {
		return nil, err
	}
	folder, err := filepath.Abs(cfg.Workspace.Host)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace: %w", err)
	}
	// A damaged record of some other session must not keep the user from starting one.
	sessions, _ := sandbox.FolderSessions(stateDir, folder)
	sessions = slices.DeleteFunc(sessions, func(info sandbox.SessionInfo) bool {
		// A session of a folder above has another project in it.
		same, err := workspace.Contains(folder, info.Config.Workspace.Host)
		return err != nil || !same || info.Running || info.Backend.Isolation != cfg.Isolation || !suits(info)
	})
	if len(sessions) == 0 {
		return nil, nil
	}
	return chooseSession(cmd, sessions, true)
}

// chooseSession asks which session to continue. Without an answer, it takes a new one if allowed, and the last one otherwise.
func chooseSession(cmd *cobra.Command, sessions []sandbox.SessionInfo, allowNew bool) (*sandbox.SessionInfo, error) {
	out := cmd.ErrOrStderr()
	sessions = sessions[:min(len(sessions), maxChoices)]
	fmt.Fprintln(out, "Earlier sessions of this folder:")
	tw := newTable(out)
	for i, info := range sessions {
		fmt.Fprintf(tw, "  %d\t%s\t%s\t%s\t%s\n", i+1, info.UsedAt.Local().Format("2006-01-02 15:04"), printable(info.Name), lastRun(info), info.SessionID)
	}
	if err := tw.Flush(); err != nil {
		return nil, err
	}
	question := "Which one do you want to continue? [1] "
	if allowNew {
		question = "Continue one of them (number), or start a new session with a fresh copy of the project (Enter)? "
	}

	in := bufio.NewReader(cmd.InOrStdin())
	for range maxAttempts {
		fmt.Fprint(out, question)
		line, err := in.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("read answer: %w", err)
		}
		answer := strings.ToLower(strings.TrimSpace(line))
		if err != nil && answer == "" {
			return nil, errNoChoice
		}
		if answer == "" {
			if allowNew {
				return nil, nil
			}
			return &sessions[0], nil
		}
		number, _ := strconv.Atoi(answer)
		for i, info := range sessions {
			if number == i+1 || answer == info.SessionID {
				return &sessions[i], nil
			}
		}
	}
	return nil, errNoChoice
}

func lastRun(info sandbox.SessionInfo) string {
	switch {
	case info.Unsaved:
		return "ended unexpectedly"
	case info.LastRun <= 0:
		return ""
	case info.LastRun < time.Minute:
		return "open for " + info.LastRun.Round(time.Second).String()
	default:
		return "open for " + strings.TrimSuffix(info.LastRun.Round(time.Minute).String(), "0s")
	}
}
