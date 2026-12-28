package sandbox

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"go.yaml.in/yaml/v3"

	"agentopo/internal/config"
	"agentopo/internal/runtime"
	"agentopo/internal/workspace"
)

const (
	sessionsDir     = "sessions"
	sessionLock     = "lock"
	sessionRecord   = "session.yaml"
	sessionBaseline = "baseline"

	recordVersion = 1
	// brieflyHeld covers another command that only looks at the session.
	brieflyHeld = time.Second
	lockPoll    = 50 * time.Millisecond
	// Windows refuses to replace or delete a file while another command reads it.
	sharingTries = 20
	sharingPause = 50 * time.Millisecond
)

var (
	// ErrBusy means that another agentopo process is using a session.
	ErrBusy = errors.New("the session is still running")
	// ErrNotSaved means that agentopo has no record of a session.
	ErrNotSaved = errors.New("no saved session")
	// ErrUnreadable means that a session's record is damaged or comes from another agentopo version.
	ErrUnreadable = errors.New("the record of the session cannot be read")
)

// record is what agentopo needs to continue a session. It names credentials without their keys,
// but it holds the values of env in agentopo.yaml, so only the user may read it.
type record struct {
	Version int           `yaml:"version"`
	Config  config.Config `yaml:"config"`
	// Runtime is the engine that has the session's files.
	Runtime string   `yaml:"runtime"`
	Command []string `yaml:"command"`
	// ByName means that Command starts with the name of an agent.
	ByName bool `yaml:"by_name"`
	// Access means that SSH clients use the session.
	Access bool   `yaml:"access"`
	Home   string `yaml:"home"`
	// Unsaved is true from the moment an agent may run until its changes are in the result folder.
	Unsaved bool `yaml:"unsaved"`
	// LastRun is how long the agent ran the last time, which helps users to tell sessions apart.
	LastRun time.Duration `yaml:"last_run"`
}

func (r record) backend() Backend {
	return Backend{Isolation: r.Config.Isolation, Runtime: config.RuntimeBackend(r.Runtime)}
}

// savedSession is a session's folder on the host, locked by this process.
type savedSession struct {
	record
	id   string
	dir  string
	lock *os.File
}

func sessionDir(stateDir, id string) (string, error) {
	parsed, err := runtime.ParseSessionID(id)
	if err != nil {
		return "", err
	}
	if parsed != id || stateDir == "" {
		return "", fmt.Errorf("%w: %q", runtime.ErrInvalidSessionID, id)
	}
	return filepath.Join(stateDir, sessionsDir, id), nil
}

// newSavedSession claims the folder of a new session. Nothing can continue it until save was called.
func newSavedSession(stateDir, id string, r record) (*savedSession, error) {
	dir, err := sessionDir(stateDir, id)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create session folder: %w", err)
	}
	s := &savedSession{record: r, id: id, dir: dir}
	s.Version = recordVersion
	if err := s.acquire(0); err != nil {
		return nil, err
	}
	return s, nil
}

// openSavedSession returns ErrBusy while another process uses the session, even one that is only starting it,
// and ErrNotSaved when there is none.
func openSavedSession(stateDir, id string) (*savedSession, error) {
	return claimSavedSession(stateDir, id, brieflyHeld)
}

func claimSavedSession(stateDir, id string, wait time.Duration) (*savedSession, error) {
	dir, err := sessionDir(stateDir, id)
	if err != nil {
		return nil, err
	}
	s := &savedSession{id: id, dir: dir}
	if err := s.acquire(wait); err != nil {
		return nil, err
	}
	if s.record, err = readRecord(dir); err != nil {
		return nil, errors.Join(err, s.close())
	}
	return s, nil
}

func readRecord(dir string) (record, error) {
	data, err := os.ReadFile(filepath.Join(dir, sessionRecord))
	if errors.Is(err, fs.ErrNotExist) {
		return record{}, fmt.Errorf("%w: %s", ErrNotSaved, filepath.Base(dir))
	}
	if err != nil {
		return record{}, fmt.Errorf("read session: %w", err)
	}
	var r record
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&r); err != nil {
		return record{}, fmt.Errorf("%w: %s: %w", ErrUnreadable, filepath.Base(dir), err)
	}
	if r.Version != recordVersion || len(r.Command) == 0 {
		return record{}, fmt.Errorf("%w: another agentopo version saved %s", ErrUnreadable, filepath.Base(dir))
	}
	return r, nil
}

// acquire waits for a short time, because other commands hold the lock while they look at a session.
func (s *savedSession) acquire(wait time.Duration) error {
	for deadline := time.Now().Add(wait); ; time.Sleep(lockPoll) {
		locked, err := s.tryLock()
		// Windows denies access to a file that is being deleted.
		if locked || (err != nil && !errors.Is(err, fs.ErrPermission)) {
			return err
		}
		if time.Now().Before(deadline) {
			continue
		}
		if err != nil {
			return err
		}
		return fmt.Errorf("%w: %s", ErrBusy, s.id)
	}
}

// tryLock keeps the file open only when it got the lock, because Windows deletes no folder with an open file.
func (s *savedSession) tryLock() (bool, error) {
	f, err := os.OpenFile(filepath.Join(s.dir, sessionLock), os.O_CREATE|os.O_RDWR, 0o600)
	if errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("%w: %s", ErrNotSaved, s.id)
	}
	if err != nil {
		return false, fmt.Errorf("lock session: %w", err)
	}
	locked, err := LockFile(f)
	if locked {
		s.lock = f
		return true, nil
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return false, fmt.Errorf("lock session: %w", err)
	}
	return false, nil
}

func (s *savedSession) close() error {
	if s.lock == nil {
		return nil
	}
	lock := s.lock
	s.lock = nil
	return lock.Close()
}

// spec describes a sandbox with the session's limits and files. The caller adds what should run in it.
func (s *savedSession) spec() runtime.SandboxSpec {
	return runtime.SandboxSpec{
		SessionID:          s.id,
		Image:              s.Config.Image,
		WorkspaceHost:      s.Config.Workspace.Host,
		WorkspaceContainer: s.Config.Workspace.Container,
		CPUs:               s.Config.Resources.CPUs,
		Memory:             s.Config.Resources.Memory,
		PIDsLimit:          s.Config.Resources.PIDsLimit,
		Disk:               cmp.Or(s.Config.Resources.Disk, config.DefaultDisk),
		NetworkEgress:      s.Config.Network.Egress,
		Home:               s.Home,
	}
}

func (s *savedSession) save() error {
	data, err := yaml.Marshal(s.record)
	if err != nil {
		return fmt.Errorf("encode session: %w", err)
	}
	return s.write(sessionRecord, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

func (s *savedSession) saveBaseline(base *workspace.Baseline) error {
	return s.write(sessionBaseline, base.Encode)
}

func (s *savedSession) baseline() (*workspace.Baseline, error) {
	f, err := os.Open(filepath.Join(s.dir, sessionBaseline))
	if err != nil {
		return nil, fmt.Errorf("read session: %w", err)
	}
	defer func() { _ = f.Close() }()
	return workspace.DecodeBaseline(f)
}

// write replaces a file in one step, so a crash never leaves half of it.
func (s *savedSession) write(name string, content func(io.Writer) error) error {
	temporary := filepath.Join(s.dir, name+"."+rand.Text())
	f, err := os.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("save session: %w", err)
	}
	if err = errors.Join(content(f), f.Sync(), f.Close()); err == nil {
		err = whileShared(func() error { return os.Rename(temporary, filepath.Join(s.dir, name)) })
	}
	if err != nil {
		return errors.Join(fmt.Errorf("save session: %w", err), os.Remove(temporary))
	}
	return nil
}

// delete forgets the session and releases its lock. The caller has already deleted its files in the engine.
func (s *savedSession) delete() error {
	// Without its record, nothing opens the session while the lock is gone.
	err := whileShared(func() error { return os.Remove(filepath.Join(s.dir, sessionRecord)) })
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err = errors.Join(err, s.close()); err == nil {
		err = whileShared(func() error { return os.RemoveAll(s.dir) })
	}
	if err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	return nil
}

// whileShared repeats a change to files that another command may be reading at the moment.
func whileShared(change func() error) error {
	var err error
	for range sharingTries {
		if err = change(); err == nil || errors.Is(err, fs.ErrNotExist) {
			return err
		}
		time.Sleep(sharingPause)
	}
	return err
}
