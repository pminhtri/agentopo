package sandbox

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"agentopo/internal/runtime"
)

const (
	// GuardCommand is the hidden command that waits for Dismissed and otherwise calls EndAbandoned.
	GuardCommand = "guard-session"

	guardDone     = "done"
	guardAttempts = 10
	guardInterval = 300 * time.Millisecond
)

// WithGuard sets how to end a sandbox when agentopo itself is killed. The returned function calls the guard off.
// Recorded sandboxes do not need it, because sentinel ends them.
func WithGuard(start func(sessionID string) (func() error, error)) Option {
	return func(m *Manager) {
		m.guard = start
	}
}

// startGuard runs this program a second time. The new process outlives the terminal window and notices when its input closes.
func startGuard(backend Backend) func(sessionID string) (func() error, error) {
	return func(sessionID string) (func() error, error) {
		program, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("find agentopo: %w", err)
		}
		//nolint:noctx // The guard must outlive every context of this process.
		cmd := exec.Command(program, GuardCommand, string(backend.Isolation), string(backend.Runtime), sessionID)
		runtime.IgnoreTerminalSignals(cmd)
		input, err := cmd.StdinPipe()
		if err != nil {
			return nil, fmt.Errorf("start guard: %w", err)
		}
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("start guard: %w", err)
		}
		return func() error {
			_, writeErr := io.WriteString(input, guardDone+"\n")
			if err := errors.Join(writeErr, input.Close(), cmd.Wait()); err != nil {
				return fmt.Errorf("end guard: %w", err)
			}
			return nil
		}, nil
	}
}

// Dismissed waits until the process that started a guard ends, and reports whether it said farewell.
// Otherwise it was killed.
func Dismissed(input io.Reader) bool {
	line, _ := bufio.NewReader(input).ReadString('\n')
	return line == guardDone+"\n"
}

// EndAbandoned stops a sandbox whose agentopo process was killed. Its files stay as they are.
func (m *Manager) EndAbandoned(ctx context.Context, sessionID string) error {
	id, stateDir, err := m.locate(sessionID)
	if err != nil {
		return err
	}
	saved, err := openSavedSession(stateDir, id)
	switch {
	case errors.Is(err, ErrBusy):
		// The user was faster and has already resumed it.
		return nil
	case errors.Is(err, ErrNotSaved):
	case err != nil:
		return err
	default:
		// Nobody can resume the session before its old container has stopped.
		defer func() { _ = saved.close() }()
	}
	// The container may only be about to start.
	for range guardAttempts {
		if err = m.rt.Kill(ctx, id); err == nil || errors.Is(err, runtime.ErrNotFound) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(guardInterval):
		}
	}
	return err
}
