package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"agentopo/internal/runtime"
	"agentopo/internal/workspace"
)

const (
	viewLock = "lock"
	// defaultViewPause is the shortest time between two updates. A large workspace gets longer ones, so that copying never takes most of the time.
	defaultViewPause = 2 * time.Second
	viewRest         = 3
	viewAttempts     = 5
	viewTimeout      = 10 * time.Minute
)

// ErrViewed means that another agentopo process already keeps the view of a session up to date.
var ErrViewed = errors.New("another agentopo already shows the files of this session")

// WithViewPause overrides the shortest time between two updates of a view.
func WithViewPause(pause time.Duration) Option {
	return func(m *Manager) {
		m.viewPause = pause
	}
}

// ViewRequest describes who wants to see the files of a running sandbox.
type ViewRequest struct {
	SessionID string
	// OnReady receives the folder once it holds every file.
	OnReady func(dir string, first workspace.ViewUpdate)
	// OnUpdate receives each later update that changed something.
	OnUpdate func(update workspace.ViewUpdate)
}

// View keeps a read-only copy of a running sandbox's workspace up to date until the sandbox ends or ctx is canceled.
func (m *Manager) View(ctx context.Context, req ViewRequest) (err error) {
	id, stateDir, err := m.locate(req.SessionID)
	if err != nil {
		return err
	}
	running, err := m.runs(ctx, id)
	if err != nil {
		return err
	}
	if !running {
		return fmt.Errorf("%w: %s; `agentopo diff %s` shows what it changed", runtime.ErrNotRunning, id, id)
	}
	info, err := FindSession(stateDir, "", id)
	if err != nil {
		return err
	}
	lock, err := lockView(stateDir, id)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, lock.Close())
		// Whoever deleted the session in the meantime had to leave the view to this process.
		if _, findErr := FindSession(stateDir, "", id); errors.Is(findErr, ErrNotSaved) {
			err = errors.Join(err, workspace.RemoveView(stateDir, id))
		}
	}()
	view, err := workspace.OpenView(stateDir, id, viewName(info.Config.Workspace.Host), workspace.DefaultLimits())
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, view.Close()) }()
	return m.follow(ctx, id, view, req)
}

func (m *Manager) follow(ctx context.Context, id string, view *workspace.View, req ViewRequest) error {
	for ready, failures := false, 0; ; {
		began := time.Now()
		update, err := m.updateView(ctx, id, view)
		// A copy also fails when the sandbox ends in the middle of it.
		running, statusErr := m.runs(ctx, id)
		if ctx.Err() != nil || (statusErr == nil && !running && err != nil) {
			return nil //nolint:nilerr // The end of the sandbox or of the user's interest is the expected end.
		}
		switch {
		case err != nil:
			if failures++; failures == viewAttempts {
				return fmt.Errorf("copy the files of sandbox %s: %w", id, err)
			}
		case !ready:
			ready, failures = true, 0
			req.OnReady(view.Dir(), update)
		default:
			failures = 0
			if len(update.Changed)+len(update.Removed) > 0 {
				req.OnUpdate(update)
			}
		}
		if statusErr == nil && !running {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(max(m.viewPause, viewRest*time.Since(began))):
		}
	}
}

func (m *Manager) runs(ctx context.Context, id string) (bool, error) {
	running, err := m.rt.List(ctx, false)
	return slices.ContainsFunc(running, func(info runtime.SandboxInfo) bool { return info.SessionID == id }), err
}

func (m *Manager) updateView(ctx context.Context, id string, view *workspace.View) (workspace.ViewUpdate, error) {
	ctx, cancel := context.WithTimeout(ctx, viewTimeout)
	defer cancel()
	in, out := io.Pipe()
	copied := make(chan error, 1)
	go func() {
		err := m.rt.CopyOut(ctx, id, out)
		out.CloseWithError(err)
		copied <- err
	}()
	update, err := view.Update(ctx, in)
	if err == nil {
		// Engines pad the archive after its end marker.
		_, err = io.Copy(io.Discard, in)
	}
	_ = in.CloseWithError(errors.New("the view was closed"))
	if copyErr := <-copied; err == nil {
		err = copyErr
	}
	return update, err
}

// viewName lets the window of an editor show the name of the project.
func viewName(project string) string {
	name := filepath.Base(project)
	if !filepath.IsLocal(name) || name == "." || name[0] == '.' || name == viewLock {
		return "workspace"
	}
	return name
}

// discardView deletes the view of a session that is gone. A process that still updates it does that itself.
func discardView(stateDir, id string) error {
	dir, err := workspace.ViewDir(stateDir, id)
	if err != nil {
		return err
	}
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	lock, err := lockView(stateDir, id)
	if errors.Is(err, ErrViewed) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.Join(lock.Close(), workspace.RemoveView(stateDir, id))
}

func lockView(stateDir, id string) (*os.File, error) {
	dir, err := workspace.ViewDir(stateDir, id)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create view: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, viewLock), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock view: %w", err)
	}
	locked, err := LockFile(f)
	if locked {
		return f, nil
	}
	if err == nil {
		err = fmt.Errorf("%w: %s", ErrViewed, id)
	}
	return nil, errors.Join(err, f.Close())
}
