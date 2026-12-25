package sandbox

import (
	"context"
	"errors"
	"fmt"
	"time"

	"agentopo/internal/agent"
	"agentopo/internal/runtime"
	"agentopo/internal/workspace"
)

// OpenChanges returns what a session changed. Without a session ID, it takes the newest session of the folder.
func OpenChanges(stateDir, folder, sessionID string) (*workspace.StoredResult, error) {
	agents, err := agent.Load(stateDir)
	if err != nil {
		return nil, err
	}
	var result *workspace.StoredResult
	if sessionID == "" {
		result, err = workspace.LatestResult(stateDir, folder)
	} else {
		var id string
		if id, err = runtime.ParseSessionID(sessionID); err != nil {
			return nil, err
		}
		result, err = workspace.OpenResult(stateDir, id)
	}
	if err != nil {
		return nil, err
	}
	// Any agent may run on the host later, not only the one that made the change.
	for _, a := range agents {
		result.Instructions = append(result.Instructions, a.Instructions...)
	}
	return result, nil
}

// ApplyChanges makes the pending changes of a review on the host, and lets a resumed session build on them.
// It returns the folder with the previous versions, or "" when nothing was replaced.
func ApplyChanges(ctx context.Context, stateDir string, result *workspace.StoredResult, items []workspace.Item, now time.Time) (string, error) {
	saved, err := openSavedSession(stateDir, result.SessionID)
	if errors.Is(err, ErrNotSaved) {
		return result.Apply(ctx, items, now)
	}
	if errors.Is(err, ErrBusy) {
		return "", fmt.Errorf("%w; close it first, because its changes are not complete", err)
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = saved.close() }()
	base, err := saved.baseline()
	if err != nil {
		return "", err
	}
	replaced, err := result.Apply(ctx, items, now)
	if err != nil {
		return "", err
	}
	if err := errors.Join(base.Accept(items), saved.saveBaseline(base)); err != nil {
		return replaced, fmt.Errorf("the changes were made, but a resumed session may report them again: %w", err)
	}
	return replaced, nil
}
