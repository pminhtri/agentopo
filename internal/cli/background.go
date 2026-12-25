package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"agentopo/internal/config"
	"agentopo/internal/daemon"
	"agentopo/internal/runtime"
	"agentopo/internal/sandbox"
	"agentopo/internal/workspace"
)

const (
	foregroundUsage = "Keep the sandbox in this terminal until Ctrl+C instead of in the background"

	// interrupted is the usual exit code after Ctrl+C.
	interrupted = 130
)

// inBackground tells which sandboxes outlive the terminal.
// Plain containers do not, because their engine depends on the environment of the terminal.
func inBackground(foreground bool, isolation config.Isolation) bool {
	return !foreground && isolation == config.IsolationGVisor
}

func (g *globalOptions) daemonClient() (*daemon.Client, error) {
	stateDir, err := g.deps.StateDir()
	if err != nil {
		return nil, err
	}
	return daemon.NewClient(stateDir, buildIdentity(g.version), func(stateDir string) error {
		if g.deps.Elevated != nil && g.deps.Elevated() {
			return daemon.ErrElevated
		}
		return g.deps.StartDaemon(stateDir)
	}), nil
}

// buildIdentity tells development builds apart, which all have the same version.
func buildIdentity(version string) string {
	if version != "dev" && !strings.HasSuffix(version, "+dirty") {
		return version
	}
	program, err := os.Executable()
	if err != nil {
		return version
	}
	info, err := os.Stat(program)
	if err != nil {
		return version
	}
	return fmt.Sprintf("%s built %s", version, info.ModTime().UTC().Format(time.RFC3339Nano))
}

// openSession returns the session of the background process that has the ID, or, without an ID, that belongs to the folder.
// It returns nil when there is none, and never starts the background process.
func openSession(cmd *cobra.Command, client *daemon.Client, folder, id string) (*daemon.Session, error) {
	status, err := client.Status(cmd.Context())
	if errors.Is(err, daemon.ErrNotRunning) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	found := slices.DeleteFunc(status.Sessions, func(s daemon.Session) bool {
		if s.ID == "" || id != "" {
			return s.ID == "" || s.ID != id
		}
		within, err := workspace.Contains(s.Workspace, folder)
		return err != nil || !within
	})
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return &found[0], nil
	default:
		return nil, fmt.Errorf("%d sandboxes are open for this folder; name one, as in: %s %s", len(found), cmd.CommandPath(), found[0].ID)
	}
}

// showOpen prints the address again when a suitable sandbox is already open.
func showOpen(cmd *cobra.Command, client *daemon.Client, suits func(daemon.Session) bool) (bool, error) {
	status, err := client.Status(cmd.Context())
	if errors.Is(err, daemon.ErrNotRunning) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, s := range status.Sessions {
		if s.Access == nil || s.Closing || !suits(s) {
			continue
		}
		say(cmd.ErrOrStderr(), "session %s is already open, with the settings that it started with", s.ID)
		announceBackground(cmd, *s.Access, s.ID)
		return true, nil
	}
	return false, nil
}

func sameFolder(a, b string) bool {
	above, aboveErr := workspace.Contains(a, b)
	below, belowErr := workspace.Contains(b, a)
	return aboveErr == nil && belowErr == nil && above && below
}

// openInBackground returns as soon as SSH clients can connect.
func (g *globalOptions) openInBackground(cmd *cobra.Command, client *daemon.Client, cfg config.Config, discard bool) error {
	keys, err := g.readKeys(cfg.Credentials)
	if err != nil {
		return err
	}
	var id string
	access, closed, err := client.Open(cmd.Context(), daemon.OpenRequest{Config: cfg, Keep: !discard, Keys: keys}, daemon.Observer{
		Progress: cmd.ErrOrStderr(),
		OnCreated: func(created daemon.Created) {
			id = created.Info.SessionID
			writeRunBanner(cmd.ErrOrStderr(), created.Runtime, cfg, created.Info)
		},
	})
	return finishOpening(cmd, access, closed, err, id)
}

func (g *globalOptions) resumeInBackground(cmd *cobra.Command, client *daemon.Client, info sandbox.SessionInfo, opts resumeOptions, cfg *config.Config) error {
	if shown, err := showOpen(cmd, client, func(s daemon.Session) bool { return s.ID == info.SessionID }); shown || err != nil {
		return err
	}
	effective := info.Config
	if cfg != nil {
		effective = *cfg
	}
	keys, err := g.readKeys(effective.Credentials)
	if err != nil {
		return err
	}
	var progress io.Writer
	if !opts.quiet {
		progress = cmd.ErrOrStderr()
	}
	access, closed, err := client.Resume(cmd.Context(), info.SessionID, daemon.ResumeRequest{Config: cfg, Keep: !opts.discard, Keys: keys}, daemon.Observer{
		Progress: progress,
		OnCreated: func(created daemon.Created) {
			if !opts.quiet {
				say(cmd.ErrOrStderr(), "continuing session %s of %s", created.Info.SessionID, info.Config.Workspace.Host)
			}
		},
	})
	return finishOpening(cmd, access, closed, err, info.SessionID)
}

func finishOpening(cmd *cobra.Command, access *sandbox.AccessInfo, closed daemon.Closed, err error, id string) error {
	switch {
	case cmd.Context().Err() != nil:
		say(cmd.ErrOrStderr(), "canceled; the background process cleans up")
		return ExitError{Code: interrupted}
	case err != nil:
		return err
	case access == nil:
		return finishRun(cmd.ErrOrStderr(), closed.Result, closed.Err, false)
	default:
		announceBackground(cmd, *access, id)
		return nil
	}
}

func announceBackground(cmd *cobra.Command, info sandbox.AccessInfo, id string) {
	writeAccess(cmd.OutOrStdout(), info)
	say(cmd.ErrOrStderr(), "the sandbox stays open in the background; close it and collect its changes with: agentopo stop %s", id)
}

func (g *globalOptions) readKeys(credentials []string) (map[string]string, error) {
	stateDir, err := g.deps.StateDir()
	if err != nil {
		return nil, err
	}
	return sandbox.ReadKeys(stateDir, credentials, os.LookupEnv)
}

// writeLost tells about sandboxes that ended while nobody was watching.
func (g *globalOptions) writeLost(cmd *cobra.Command, client *daemon.Client) error {
	stateDir, err := g.deps.StateDir()
	if err != nil {
		return err
	}
	stderr := cmd.ErrOrStderr()
	// An unreachable background process is reported when it is needed.
	status, _ := client.Status(cmd.Context())
	for _, e := range status.Ended {
		say(stderr, "session %s of %s ended by itself: %s", e.ID, e.Workspace, printable(e.Reason))
	}
	// A damaged record of some other session must not keep the user from working.
	saved, _ := sandbox.SavedSessions(stateDir)
	for _, info := range saved {
		if info.Access && info.Unsaved && !info.Running {
			say(stderr, "session %s of %s ended unexpectedly; continue it with: agentopo resume %s, or only save its changes with: agentopo stop %s",
				info.SessionID, info.Config.Workspace.Host, info.SessionID, info.SessionID)
		}
	}
	return nil
}

func stopSandbox(cmd *cobra.Command, global *globalOptions, sessionID string, remove bool) error {
	client, err := global.daemonClient()
	if err != nil {
		return err
	}
	folder, err := filepath.Abs(".")
	if err != nil {
		return fmt.Errorf("find current folder: %w", err)
	}
	id := sessionID
	if id != "" {
		if id, err = runtime.ParseSessionID(id); err != nil {
			return err
		}
	}
	session, err := openSession(cmd, client, folder, id)
	if err != nil {
		return err
	}
	if session != nil {
		closed, err := client.Close(cmd.Context(), session.ID)
		if !errors.Is(err, daemon.ErrNotOpen) {
			return global.finishStop(cmd, *session, closed, err, remove)
		}
		id = session.ID
	}
	if id == "" {
		return fmt.Errorf("no sandbox of this folder is open in the background; name a session, as in: %s <session-id>", cmd.CommandPath())
	}

	mgr, err := global.openManagerOf(cmd.Context(), id)
	if err != nil {
		return err
	}
	defer func() { _ = mgr.Close() }()
	if err := mgr.Stop(cmd.Context(), id, remove); err != nil {
		return err
	}
	writeStopped(cmd.OutOrStdout(), id, mgr.RuntimeName(), remove)
	return nil
}

func (g *globalOptions) finishStop(cmd *cobra.Command, session daemon.Session, closed daemon.Closed, err error, remove bool) error {
	if err != nil {
		return err
	}
	remove = remove && closed.Result.Resumable
	if remove {
		mgr, err := g.openManagerOf(cmd.Context(), session.ID)
		if err != nil {
			return err
		}
		defer func() { _ = mgr.Close() }()
		if err := mgr.Remove(cmd.Context(), session.ID, false); err != nil {
			return err
		}
		closed.Result.Resumable = false
	}
	// How the idle command in the sandbox ended says nothing about the user's work.
	closed.Result.ExitCode = 0
	if err := finishRun(cmd.ErrOrStderr(), closed.Result, closed.Err, false); err != nil {
		return err
	}
	writeStopped(cmd.OutOrStdout(), session.ID, session.Runtime, remove)
	return nil
}

func writeStopped(w io.Writer, id, runtimeName string, removed bool) {
	fmt.Fprintf(w, "Stopped sandbox %s (%s)\n", id, runtimeName)
	if removed {
		fmt.Fprintf(w, "Removed sandbox %s\n", id)
	}
}
