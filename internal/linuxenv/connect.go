package linuxenv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"agentopo/internal/runtime"
	"agentopo/internal/sentinel"
)

// stopGrace is how long a canceled event stream may take to end by itself.
const stopGrace = 5 * time.Second

// Connection reaches the engine and sentinel of a running environment.
type Connection struct {
	// Wrapper is the program and arguments that lead into the environment; it is empty on Linux.
	Wrapper []string
	// LimitsDisk tells that the engine can limit the size of volumes.
	LimitsDisk bool
	close      func() error
}

// Connect starts the environment if needed. Close the connection when no sandbox needs it anymore.
func (w *WSL) Connect(ctx context.Context) (*Connection, error) {
	if err := w.verifyInstalled(ctx); err != nil {
		return nil, err
	}
	c := &Connection{Wrapper: append([]string{"wsl.exe"}, w.execArgs()...), LimitsDisk: true}

	// WSL stops a distro within seconds of its last session, even while Docker runs in it.
	// This session lasts until its input closes, which also happens when agentopo dies.
	keepAlive := exec.CommandContext(context.WithoutCancel(ctx), c.Wrapper[0], append(c.Wrapper[1:], "/bin/cat")...)
	runtime.IgnoreTerminalSignals(keepAlive)
	input, err := keepAlive.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("open WSL session: %w", err)
	}
	if err := keepAlive.Start(); err != nil {
		return nil, fmt.Errorf("open WSL session: %w", err)
	}
	c.close = func() error {
		return errors.Join(input.Close(), keepAlive.Wait())
	}

	if _, err := w.exec(ctx, "/bin/bash", libDir+"/start.sh"); err != nil {
		return nil, errors.Join(fmt.Errorf("start the environment: %w", err), c.Close())
	}
	return c, nil
}

// Connect checks that Docker and sentinel of this machine are ready.
func (h *Host) Connect(ctx context.Context) (*Connection, error) {
	if err := h.verifyInstalled(); err != nil {
		return nil, err
	}
	if _, err := h.runner.Run(ctx, "docker", "version", "--format", "{{.Server.Version}}"); err != nil {
		return nil, fmt.Errorf("reach Docker: %w", err)
	}
	return &Connection{}, nil
}

// Close ends the connection. The environment itself may keep running.
func (c *Connection) Close() error {
	if c.close == nil {
		return nil
	}
	return c.close()
}

// Watch streams the events of one sandbox to out until the sandbox has ended, as sentinel.Stream does.
// The input stays open until then. It closes when agentopo is killed, which tells sentinel that nobody records anymore.
func (c *Connection) Watch(ctx context.Context, req sentinel.Request, out io.Writer) error {
	input, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("encode request: %w", err)
	}
	command := slices.Concat(c.Wrapper, []string{sentinelPath, "stream"})
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	runtime.IgnoreTerminalSignals(cmd)
	cmd.WaitDelay = stopGrace
	cmd.Env = append(os.Environ(), "WSL_UTF8=1")
	cmd.Stdout = out
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("event stream: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("event stream: %w", err)
	}
	// When this fails, the program has ended early and its own message says more.
	_, _ = stdin.Write(append(input, '\n'))
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("event stream: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}
