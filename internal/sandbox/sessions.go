package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"agentopo/internal/config"
	"agentopo/internal/runtime"
	"agentopo/internal/workspace"
)

// SessionInfo describes a session that can continue.
type SessionInfo struct {
	SessionID string
	Backend   Backend
	Config    config.Config
	// Name is the agent, or the first word of the command.
	Name string
	// Access means that SSH clients use the session.
	Access bool
	// Running means that an agentopo process has the session open.
	Running bool
	// Unsaved means that the changes of the last run are not in the result folder.
	Unsaved bool
	UsedAt  time.Time
	LastRun time.Duration
}

// SavedSessions returns every session that can continue, the most recently used first.
// It returns the readable ones together with an error for the others.
func SavedSessions(stateDir string) ([]SessionInfo, error) {
	entries, err := os.ReadDir(filepath.Join(stateDir, sessionsDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	var (
		out  []SessionInfo
		errs []error
	)
	for _, entry := range entries {
		info, err := FindSession(stateDir, "", entry.Name())
		if errors.Is(err, ErrNotSaved) || errors.Is(err, runtime.ErrInvalidSessionID) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b SessionInfo) int { return b.UsedAt.Compare(a.UsedAt) })
	return out, errors.Join(errs...)
}

// FolderSessions returns the sessions whose workspace is the folder or contains it, the most recently used first.
func FolderSessions(stateDir, folder string) ([]SessionInfo, error) {
	all, err := SavedSessions(stateDir)
	return slices.DeleteFunc(all, func(info SessionInfo) bool {
		within, err := workspace.Contains(info.Config.Workspace.Host, folder)
		return err != nil || !within
	}), err
}

// FindSession returns a saved session. Without a session ID, it takes the most recently used one of the folder.
func FindSession(stateDir, folder, sessionID string) (SessionInfo, error) {
	if sessionID == "" {
		found, listErr := FolderSessions(stateDir, folder)
		if len(found) > 0 {
			return found[0], nil
		}
		return SessionInfo{}, errors.Join(fmt.Errorf("%w for %s", ErrNotSaved, folder), listErr)
	}

	id, err := runtime.ParseSessionID(sessionID)
	if err != nil {
		return SessionInfo{}, err
	}
	dir, err := sessionDir(stateDir, id)
	if err != nil {
		return SessionInfo{}, err
	}
	r, err := readRecord(dir)
	if err != nil {
		return SessionInfo{}, err
	}
	file, err := os.Stat(filepath.Join(dir, sessionRecord))
	if err != nil {
		return SessionInfo{}, fmt.Errorf("read session: %w", err)
	}
	info := SessionInfo{
		SessionID: id, Backend: r.backend(), Config: r.Config, Name: r.Command[0],
		Access: r.Access, Unsaved: r.Unsaved, UsedAt: file.ModTime(), LastRun: r.LastRun,
	}
	held, err := claimSavedSession(stateDir, id, 0)
	switch {
	case errors.Is(err, ErrBusy):
		info.Running = true
	case err != nil:
		return SessionInfo{}, err
	default:
		if err := held.close(); err != nil {
			return SessionInfo{}, fmt.Errorf("read session: %w", err)
		}
	}
	return info, nil
}
