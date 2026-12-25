package oci

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"

	"agentopo/internal/runtime"
)

// maxArguments stays below the 128 KiB that xargs puts into one command.
const maxArguments = 120_000

// Runner executes container CLI invocations. It can be replaced in unit tests.
type Runner interface {
	RunOutput(ctx context.Context, args ...string) ([]byte, error)
	RunAttached(ctx context.Context, streams runtime.IOStreams, args ...string) error
}

type execRunner struct {
	wrapper []string
	binary  string
}

// NewExecRunner returns a Runner backed by a local container CLI binary (e.g. "docker" or "podman").
func NewExecRunner(binary string) Runner {
	return NewWrappedRunner(nil, binary)
}

// NewWrappedRunner returns a Runner that reaches the CLI through another program, such as wsl.exe.
func NewWrappedRunner(wrapper []string, binary string) Runner {
	return &execRunner{wrapper: wrapper, binary: binary}
}

func (r *execRunner) RunOutput(ctx context.Context, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer

	cmd, err := r.command(ctx, nil, args)
	if err != nil {
		return nil, err
	}
	// These calls also clean up, which a second Ctrl+C must not interrupt. Canceling ctx still ends them.
	runtime.IgnoreTerminalSignals(cmd)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return nil, fmt.Errorf("%s %s: %w: %s", r.binary, firstSubcommand(args), err, msg)
		}
		return nil, fmt.Errorf("%s %s: %w", r.binary, firstSubcommand(args), err)
	}

	return stdout.Bytes(), nil
}

func (r *execRunner) RunAttached(ctx context.Context, streams runtime.IOStreams, args ...string) error {
	cmd, err := r.command(ctx, streams.Stdin, args)
	if err != nil {
		return err
	}
	if streams.Background || !usesTerminal(streams) {
		runtime.IgnoreTerminalSignals(cmd)
	}
	cmd.Stdout = streams.Stdout
	cmd.Stderr = streams.Stderr

	if err := r.runAttached(cmd, streams); err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return exitErr
		}
		return fmt.Errorf("%s %s: %w", r.binary, firstSubcommand(args), err)
	}

	return nil
}

// usesTerminal is true for the user's own input and output, which need the terminal.
func usesTerminal(streams runtime.IOStreams) bool {
	for _, stream := range []any{streams.Stdin, streams.Stdout, streams.Stderr} {
		if _, ok := stream.(*os.File); ok {
			return true
		}
	}
	return false
}

func (r *execRunner) runAttached(cmd *exec.Cmd, streams runtime.IOStreams) error {
	if !streams.DetachStdin {
		return cmd.Run()
	}
	// With cmd.Stdin, Wait would block on a reader that never ends, whatever WaitDelay says.
	cmd.Stdin = nil
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_, _ = io.Copy(input, streams.Stdin)
		_ = input.Close()
	}()
	return cmd.Wait()
}

func (r *execRunner) command(ctx context.Context, stdin io.Reader, args []string) (*exec.Cmd, error) {
	size := 0
	for _, arg := range args {
		// xargs would take what follows for a further argument, such as --privileged.
		if strings.ContainsRune(arg, 0) {
			return nil, fmt.Errorf("%s %s: an argument contains a NUL character", r.binary, firstSubcommand(args))
		}
		size += len(arg) + 1
	}
	if size > maxArguments {
		// xargs would split it into several commands.
		return nil, fmt.Errorf("%s %s: the command and its settings are longer than %d bytes", r.binary, firstSubcommand(args), maxArguments)
	}
	if len(r.wrapper) == 0 {
		cmd := exec.CommandContext(ctx, r.binary, args...)
		cmd.Stdin = stdin
		return cmd, nil
	}

	full := slices.Concat(r.wrapper[1:], []string{r.binary}, args)
	if stdin == nil {
		// wsl.exe does not reliably preserve quotes in arguments, and these can hold the user's own command.
		// Sending them as data avoids its command line entirely.
		full = slices.Concat(r.wrapper[1:], []string{"xargs", "-0", r.binary})
		stdin = strings.NewReader(strings.Join(args, "\x00") + "\x00")
	}
	cmd := exec.CommandContext(ctx, r.wrapper[0], full...)
	cmd.Stdin = stdin
	// Without this, wsl.exe prints its own errors as UTF-16.
	cmd.Env = append(os.Environ(), "WSL_UTF8=1")
	return cmd, nil
}

func firstSubcommand(args []string) string {
	if len(args) == 0 {
		return ""
	}
	if len(args) >= 2 && (args[0] == "container" || args[0] == "network" || args[0] == "image" || args[0] == "volume") {
		return args[0] + " " + args[1]
	}
	return args[0]
}
