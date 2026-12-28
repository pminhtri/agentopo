package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"agentopo/internal/config"
	"agentopo/internal/runtime"
	"agentopo/internal/sentinel"
	"agentopo/internal/workspace"
)

// Runtime is the isolation backend a Manager drives.
type Runtime interface {
	Name() string
	Create(ctx context.Context, spec runtime.SandboxSpec) (runtime.SandboxInfo, error)
	Owner(ctx context.Context, sessionID string) (runtime.Owner, error)
	CopyIn(ctx context.Context, sessionID string, owner runtime.Owner, archive io.Reader) error
	CopyOut(ctx context.Context, sessionID string, w io.Writer) error
	// CopyTo unpacks files into a folder of a sandbox that has not started.
	CopyTo(ctx context.Context, sessionID, folder string, archive io.Reader) error
	// PrepareAgent returns an image that adds an agent to another image.
	PrepareAgent(ctx context.Context, agent runtime.AgentImage) (string, error)
	Attach(ctx context.Context, sessionID string, streams runtime.IOStreams) (int, error)
	List(ctx context.Context, all bool) ([]runtime.SandboxInfo, error)
	Stats(ctx context.Context, sessionID string) (runtime.SandboxStats, error)
	Stop(ctx context.Context, sessionID string) error
	Kill(ctx context.Context, sessionID string) error
	// Exec runs a command as root in a running sandbox, or returns runtime.ErrNotRunning.
	Exec(ctx context.Context, sessionID string, streams runtime.IOStreams, command ...string) error
	// PrepareProxy creates the session's network with an egress proxy, which ServeProxy then runs.
	PrepareProxy(ctx context.Context, sessionID string, program []byte) error
	ServeProxy(ctx context.Context, sessionID string, streams runtime.IOStreams) error
	ProxyAddress(ctx context.Context, sessionID string) (string, error)
	// Release deletes the container and the network but keeps the files. Without a container, it does nothing.
	Release(ctx context.Context, sessionID string) error
	Remove(ctx context.Context, sessionID string, force bool) error
}

// Monitor streams the activity of one sandbox, with the same contract as sentinel.Stream.
type Monitor interface {
	Watch(ctx context.Context, req sentinel.Request, out io.Writer) error
}

// Option configures a sandbox Manager.
type Option func(*Manager)

// WithStateDir sets the host directory for event logs and results.
func WithStateDir(dir string) Option {
	return func(m *Manager) {
		m.stateDir = dir
	}
}

// WithMonitor records file activity. Without it, only the session and its changes are recorded.
func WithMonitor(monitor Monitor) Option {
	return func(m *Manager) {
		m.monitor = monitor
	}
}

// WithProxyProgram provides the static Linux binary that egress proxies run.
func WithProxyProgram(read func() ([]byte, error)) Option {
	return func(m *Manager) {
		m.proxyProgram = read
	}
}

// WithLookupEnv overrides where API keys named in the configuration are read from.
func WithLookupEnv(lookup func(string) (string, bool)) Option {
	return func(m *Manager) {
		m.lookupEnv = lookup
	}
}

// WithHost overrides where an agent's preferences and version on the host come from.
func WithHost(home func() (string, error), command func(ctx context.Context, command []string) ([]byte, error)) Option {
	return func(m *Manager) {
		m.hostHome, m.hostCommand = home, command
	}
}

// WithCloser sets what Close releases.
func WithCloser(closeFn func() error) Option {
	return func(m *Manager) {
		m.close = closeFn
	}
}

// Manager coordinates workspace isolation, monitoring, container lifecycle, and cleanup across runtimes.
type Manager struct {
	rt       Runtime
	monitor  Monitor
	stateDir string
	close    func() error

	// isolation tells engines with the same name apart. It is empty when that does not matter.
	isolation    config.Isolation
	guard        func(sessionID string) (func() error, error)
	proxyProgram func() ([]byte, error)
	lookupEnv    func(string) (string, bool)
	hostHome     func() (string, error)
	hostCommand  func(ctx context.Context, command []string) ([]byte, error)
	viewPause    time.Duration
}

// NewManager creates a sandbox Manager backed by the given runtime.
func NewManager(rt Runtime, opts ...Option) *Manager {
	m := &Manager{rt: rt, lookupEnv: os.LookupEnv, hostHome: os.UserHomeDir, hostCommand: runHostCommand, viewPause: defaultViewPause}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// Close releases the connection to the backend.
func (m *Manager) Close() error {
	if m.close == nil {
		return nil
	}
	return m.close()
}

// RuntimeName returns the active runtime driver identifier (e.g. "docker" or "podman").
func (m *Manager) RuntimeName() string {
	return m.rt.Name()
}

// WithIsolation tells which saved sessions belong to this Manager.
func WithIsolation(isolation config.Isolation) Option {
	return func(m *Manager) {
		m.isolation = isolation
	}
}

// List returns running sandboxes, or also the stopped ones that can continue.
// It returns them together with an error for sessions that it cannot read.
func (m *Manager) List(ctx context.Context, all bool) ([]runtime.SandboxInfo, error) {
	found, err := m.rt.List(ctx, all)
	if err != nil || !all {
		return found, err
	}
	stateDir, err := m.resolveStateDir()
	if err != nil {
		return nil, err
	}
	saved, err := SavedSessions(stateDir)
	for _, info := range saved {
		if !m.has(info.Backend) ||
			slices.ContainsFunc(found, func(sb runtime.SandboxInfo) bool { return sb.SessionID == info.SessionID }) {
			continue
		}
		status := "Saved " + info.UsedAt.Local().Format("2006-01-02 15:04")
		if info.Unsaved {
			status = "Ended unexpectedly"
		}
		found = append(found, runtime.SandboxInfo{
			SessionID: info.SessionID, ContainerName: "-", Image: info.Config.Image, State: runtime.StateExited, Status: status,
			WorkspaceHost: info.Config.Workspace.Host, NetworkEgress: string(info.Config.Network.Egress),
		})
	}
	return found, err
}

// Stats returns resource usage snapshots for one session or all running sessions when sessionID is empty.
func (m *Manager) Stats(ctx context.Context, sessionID string) ([]runtime.SandboxStats, error) {
	if sessionID != "" {
		st, err := m.rt.Stats(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		return []runtime.SandboxStats{st}, nil
	}

	running, err := m.rt.List(ctx, false)
	if err != nil {
		return nil, err
	}

	out := make([]runtime.SandboxStats, 0, len(running))
	for _, sb := range running {
		st, err := m.rt.Stats(ctx, sb.SessionID)
		if errors.Is(err, runtime.ErrNotFound) || errors.Is(err, runtime.ErrNotRunning) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

// Stop ends a sandbox and makes sure that its changes are saved, even when the agentopo process that ran it is gone.
func (m *Manager) Stop(ctx context.Context, sessionID string, remove bool) error {
	id, stateDir, err := m.locate(sessionID)
	if err != nil {
		return err
	}
	saved, err := openSavedSession(stateDir, id)
	switch {
	case errors.Is(err, ErrNotSaved):
		err = m.rt.Stop(ctx, id)
	case errors.Is(err, ErrBusy):
		// The process that runs the session collects its changes.
		if saved, err = m.interrupt(ctx, stateDir, id); errors.Is(err, ErrNotSaved) {
			// It was not meant to be kept.
			return nil
		}
	default:
	}
	if saved != nil {
		if err == nil && saved.Unsaved {
			err = m.salvage(ctx, stateDir, saved)
		}
		err = errors.Join(err, saved.close())
	}
	if err != nil || !remove {
		return err
	}
	return m.Remove(ctx, id, false)
}

// interrupt stops a sandbox that another agentopo process runs, and takes over the session when that process is done.
func (m *Manager) interrupt(ctx context.Context, stateDir, id string) (*savedSession, error) {
	ctx, cancel := context.WithTimeout(ctx, collectTimeout)
	defer cancel()
	for {
		// Stopping a sandbox that is just about to start does nothing, so once is not enough.
		if err := m.rt.Stop(ctx, id); err != nil && !errors.Is(err, runtime.ErrNotFound) {
			return nil, err
		}
		saved, err := openSavedSession(stateDir, id)
		if !errors.Is(err, ErrBusy) {
			return saved, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(lockPoll):
		}
	}
}

// locate refuses a session of another backend. Its engine would not find the files, which must not look like success.
func (m *Manager) locate(sessionID string) (id, stateDir string, err error) {
	if id, err = runtime.ParseSessionID(sessionID); err != nil {
		return "", "", err
	}
	if stateDir, err = m.resolveStateDir(); err != nil {
		return "", "", err
	}
	dir, err := sessionDir(stateDir, id)
	if err != nil {
		return "", "", err
	}
	if r, err := readRecord(dir); err == nil && !m.has(r.backend()) {
		return "", "", fmt.Errorf("session %s belongs to isolation %q with %s; leave out --isolation and --runtime", id, r.Config.Isolation, r.Runtime)
	}
	return id, stateDir, nil
}

func (m *Manager) has(b Backend) bool {
	return string(b.Runtime) == m.rt.Name() && (m.isolation == "" || b.Isolation == m.isolation)
}

// Remove deletes a sandbox and its files. Event logs and collected results stay.
// Unless forced, it refuses a running sandbox and saves changes that are not in the result folder yet.
func (m *Manager) Remove(ctx context.Context, sessionID string, force bool) error {
	id, stateDir, err := m.locate(sessionID)
	if err != nil {
		return err
	}
	saved, err := openSavedSession(stateDir, id)
	if errors.Is(err, ErrBusy) && force {
		if saved, err = m.interrupt(ctx, stateDir, id); errors.Is(err, ErrNotSaved) {
			return nil
		}
	}
	switch {
	case errors.Is(err, ErrNotSaved):
		return m.removeUnknown(ctx, id, force)
	case errors.Is(err, ErrUnreadable) && force:
		return m.removeUnreadable(ctx, stateDir, id)
	case err != nil:
		return err
	default:
	}
	// The lock stays until everything is deleted, so nobody can resume the session in between.
	defer func() { _ = saved.close() }()
	if saved.Unsaved && !force {
		if err := m.salvage(ctx, stateDir, saved); err != nil {
			return fmt.Errorf("the changes were not saved; use --force to delete them: %w", err)
		}
	}
	// The files may have gone with the engine's environment, which leaves only the record.
	if err := m.rt.Remove(ctx, id, true); err != nil && !errors.Is(err, runtime.ErrNotFound) {
		return err
	}
	return errors.Join(saved.delete(), discardView(stateDir, id))
}

// removeUnreadable cannot tell which backend has the files, so it forgets the session only when this one had them.
func (m *Manager) removeUnreadable(ctx context.Context, stateDir, id string) error {
	dir, err := sessionDir(stateDir, id)
	if err != nil {
		return err
	}
	s := &savedSession{id: id, dir: dir}
	if err := s.acquire(brieflyHeld); err != nil {
		return err
	}
	defer func() { _ = s.close() }()
	if err := m.rt.Remove(ctx, id, true); err != nil {
		if errors.Is(err, runtime.ErrNotFound) {
			return fmt.Errorf("%s has no files of session %s; name its backend with --isolation and --runtime, or delete %s if the files are gone: %w", m.rt.Name(), id, dir, err)
		}
		return err
	}
	return s.delete()
}

// removeUnknown handles a sandbox without a record, for example one that never started.
func (m *Manager) removeUnknown(ctx context.Context, id string, force bool) error {
	if err := m.rt.Remove(ctx, id, force); err != nil {
		if errors.Is(err, runtime.ErrNotFound) {
			// The session may live in another runtime.
			return fmt.Errorf("%w (runtime %s)", err, m.rt.Name())
		}
		return err
	}
	return nil
}

func (m *Manager) resolveStateDir() (string, error) {
	if m.stateDir != "" {
		return m.stateDir, nil
	}
	return workspace.DefaultStateDir()
}
