package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"time"

	"agentopo/internal/gateway"
	"agentopo/internal/sandbox"
)

const (
	folderName = "daemon"
	socketName = "control.sock"
	lockName   = "lock"
	logName    = "daemon.log"

	// maxSocketPath is what every supported system accepts for the address of a Unix socket.
	maxSocketPath = 103

	// lockWait covers another background process that is just ending.
	lockWait = 3 * time.Second
	lockPoll = 50 * time.Millisecond
)

// LogFile is where the background process of a state directory writes what happened.
func LogFile(stateDir string) string {
	return filepath.Join(stateDir, folderName, logName)
}

func socketPath(stateDir string) string {
	return filepath.Join(stateDir, folderName, socketName)
}

// prepareFolder makes sure that only the user reaches the socket. Whoever does controls every sandbox.
func prepareFolder(stateDir string) (string, error) {
	if stateDir == "" {
		return "", errors.New("state directory is required")
	}
	if path := socketPath(stateDir); len(path) > maxSocketPath {
		return "", fmt.Errorf("the path %s is too long for a socket (at most %d bytes); use --foreground", path, maxSocketPath)
	}
	dir := filepath.Join(stateDir, folderName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create folder of the background process: %w", err)
	}
	return dir, gateway.Protect(dir)
}

// Run is the background process. It returns nil at once when another one is already running.
func Run(ctx context.Context, options Options) (err error) {
	dir, err := prepareFolder(options.StateDir)
	if err != nil {
		return err
	}
	lock, err := claim(ctx, options.StateDir, filepath.Join(dir, lockName))
	if lock == nil || err != nil {
		return err
	}
	// The next background process starts only when this one has closed its socket.
	defer func() { err = errors.Join(err, lock.Close()) }()

	log, err := openLog(LogFile(options.StateDir))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, log.Close()) }()
	logger := slog.New(slog.NewTextHandler(log, nil))

	listener, err := listen(ctx, socketPath(options.StateDir))
	if err != nil {
		logger.Error("cannot listen", "error", err)
		return err
	}
	logger.Info("background process started", "version", options.Version, "pid", os.Getpid())
	if err := newServer(options, logger).serve(ctx, listener); err != nil {
		logger.Error("background process failed", "error", err)
		return err
	}
	logger.Info("background process ended")
	return nil
}

// claim returns nil without an error when another background process holds the lock.
func claim(ctx context.Context, stateDir, path string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Clean(path), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock background process: %w", err)
	}
	other := NewClient(stateDir, "", nil)
	for deadline := time.Now().Add(lockWait); ; {
		locked, err := sandbox.LockFile(f)
		if locked {
			return f, nil
		}
		if err != nil {
			return nil, errors.Join(fmt.Errorf("lock background process: %w", err), f.Close())
		}
		// Waiting makes sense only for one that is ending.
		status, err := other.Status(ctx)
		if (err == nil && !status.Closing) || time.Now().After(deadline) {
			return nil, f.Close()
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), f.Close())
		case <-time.After(lockPoll):
		}
	}
}

// listen replaces the socket of a killed process. The caller holds the lock, so no living one uses it.
func listen(ctx context.Context, path string) (net.Listener, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("replace old socket: %w", err)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("open control socket: %w", err)
	}
	return listener, nil
}
