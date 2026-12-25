package sentinel

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"agentopo/internal/audit"
)

// ErrInterrupted means the stream stopped before sentinel confirmed that it was complete.
var ErrInterrupted = errors.New("event stream was interrupted")

// Stream sends req over conn and copies the reply to out: a ready line, then one event per line.
// It returns nil only when the sandbox has ended and every remaining event was delivered.
func Stream(ctx context.Context, conn net.Conn, req Request, out io.Writer) error {
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	line, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("encode request: %w", err)
	}
	if _, err := conn.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("send request: %w", err)
	}

	r := bufio.NewReaderSize(conn, audit.MaxLine)
	first, err := r.ReadSlice('\n')
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInterrupted, err)
	}
	if strings.TrimSuffix(string(first), "\n") != readyLine {
		var refusal struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(first, &refusal); err != nil || refusal.Error == "" {
			return errors.New("sentinel sent an unexpected reply")
		}
		return fmt.Errorf("sentinel refused the stream: %s", refusal.Error)
	}

	for {
		if _, err := out.Write(first); err != nil {
			return fmt.Errorf("write event: %w", err)
		}
		if first, err = r.ReadSlice('\n'); err != nil {
			return fmt.Errorf("%w: %w", ErrInterrupted, err)
		}
		if strings.TrimSuffix(string(first), "\n") == endLine {
			return nil
		}
	}
}

// AwaitReady reads the first line of a stream and returns once sentinel has accepted the request.
// The events that follow stay in r.
func AwaitReady(r io.Reader) error {
	line := make([]byte, 0, len(readyLine)+1)
	char := make([]byte, 1)
	for len(line) <= len(readyLine) {
		if _, err := io.ReadFull(r, char); err != nil {
			return err
		}
		if char[0] == '\n' {
			break
		}
		line = append(line, char[0])
	}
	if string(line) != readyLine {
		return errors.New("sentinel sent an unexpected reply")
	}
	return nil
}

// ShareSocket also lets the members of a group connect. A missing group leaves the socket private.
func ShareSocket(socket, group string) error {
	found, err := user.LookupGroup(group)
	if _, missing := errors.AsType[user.UnknownGroupError](err); missing {
		return nil
	}
	if err != nil {
		return fmt.Errorf("look up group %q: %w", group, err)
	}
	gid, err := strconv.Atoi(found.Gid)
	if err != nil {
		return fmt.Errorf("look up group %q: %w", group, err)
	}
	if err := errors.Join(os.Chown(socket, -1, gid), os.Chmod(socket, 0o660)); err != nil { //nolint:gosec // Sharing with the group is the purpose.
		return fmt.Errorf("share socket: %w", err)
	}
	return nil
}

// Listen opens a Unix socket that only the current user can reach, replacing one left by an earlier run.
func Listen(ctx context.Context, network, socket string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		return nil, fmt.Errorf("create socket dir: %w", err)
	}
	info, err := os.Lstat(socket)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("check socket: %w", err)
	case info.Mode().Type() != fs.ModeSocket:
		return nil, fmt.Errorf("%q exists and is not a socket", socket)
	default:
		if conn, err := (&net.Dialer{}).DialContext(ctx, network, socket); err == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("another sentinel already listens on %q", socket)
		}
		if err := os.Remove(socket); err != nil {
			return nil, fmt.Errorf("remove old socket: %w", err)
		}
	}

	listener, err := (&net.ListenConfig{}).Listen(ctx, network, socket)
	if err != nil {
		return nil, fmt.Errorf("listen on %q: %w", socket, err)
	}
	if err := os.Chmod(socket, 0o600); err != nil {
		return nil, errors.Join(fmt.Errorf("restrict socket: %w", err), listener.Close())
	}
	return listener, nil
}
