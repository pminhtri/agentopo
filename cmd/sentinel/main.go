// Command sentinel runs beside gVisor sandboxes and streams their activity to the host.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"runtime"
	"syscall"

	// The egress proxy runs in an image without certificate files.
	_ "golang.org/x/crypto/x509roots/fallback"

	"agentopo/internal/sentinel"
)

const (
	defaultTraceSocket   = "/run/agentopo/trace.sock"
	defaultControlSocket = "/run/agentopo/control.sock"

	usage = `usage:
  sentinel serve [--trace-socket path] [--control-socket path] [--control-group name]
  sentinel stream [--control-socket path], with the request as JSON on an input that stays open
  sentinel proxy < config.json
  sentinel trace-config [--trace-socket path]`
)

var containerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "sentinel:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	flags := flag.NewFlagSet("sentinel "+args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	traceSocket := flags.String("trace-socket", defaultTraceSocket, "socket that gVisor connects to")
	controlSocket := flags.String("control-socket", defaultControlSocket, "socket that the host connects to")
	controlGroup := flags.String("control-group", "", "group that may also use the control socket")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q\n%s", flags.Arg(0), usage)
	}

	switch args[0] {
	case "serve":
		return serve(ctx, *traceSocket, *controlSocket, *controlGroup, slog.New(slog.NewJSONHandler(stderr, nil)))
	case "stream":
		return stream(ctx, *controlSocket, stdin, stdout)
	case "proxy":
		return sentinel.RunProxy(ctx, stdin, stdout)
	case "trace-config":
		config, err := sentinel.TraceConfig(runtime.GOARCH, *traceSocket)
		if err != nil {
			return err
		}
		_, err = stdout.Write(config)
		return err
	default:
		return fmt.Errorf("unknown command %q\n%s", args[0], usage)
	}
}

func serve(ctx context.Context, traceSocket, controlSocket, controlGroup string, logger *slog.Logger) error {
	// The control socket comes first, because probing it for another sentinel has no side effects.
	control, err := sentinel.Listen(ctx, "unix", controlSocket)
	if err != nil {
		return err
	}
	if controlGroup != "" {
		if err := sentinel.ShareSocket(controlSocket, controlGroup); err != nil {
			return errors.Join(err, control.Close())
		}
	}
	trace, err := sentinel.Listen(ctx, "unixpacket", traceSocket)
	if err != nil {
		return errors.Join(err, control.Close())
	}
	return sentinel.NewServer(runtime.GOARCH, logger, sentinel.WithKill(killContainer)).Serve(ctx, trace, control)
}

// killContainer accepts only a full ID, because the name in a request must never become an option.
func killContainer(ctx context.Context, container string) error {
	if !containerID.MatchString(container) {
		return fmt.Errorf("invalid container ID %.80q", container)
	}
	if out, err := exec.CommandContext(ctx, "docker", "container", "kill", container).CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %.200q", err, out)
	}
	return nil
}

// stream reads the request from stdin, so its paths and rules never show up in a process list.
// It ends when stdin closes. Otherwise it would outlive a killed agentopo, and the sandbox would seem to be recorded.
func stream(ctx context.Context, controlSocket string, stdin io.Reader, stdout io.Writer) error {
	var req sentinel.Request
	dec := json.NewDecoder(stdin)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return fmt.Errorf("decode request: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, stdin)
		cancel()
	}()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", controlSocket)
	if err != nil {
		return fmt.Errorf("connect to sentinel: %w", err)
	}
	defer func() { _ = conn.Close() }()
	return sentinel.Stream(ctx, conn, req, stdout)
}
