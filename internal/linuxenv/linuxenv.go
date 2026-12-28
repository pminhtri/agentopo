// Package linuxenv installs the Linux environment that runs gVisor sandboxes: Docker, runsc, and sentinel.
package linuxenv

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	agentruntime "agentopo/internal/runtime"
	"agentopo/internal/workspace"
)

const (
	downloadTimeout = 30 * time.Minute
	undoTimeout     = time.Minute
	maxErrorOutput  = 2 << 10
)

var (
	// ErrNotInstalled means that setup has not completed on this machine.
	ErrNotInstalled = errors.New("the agentopo environment is not installed; run `agentopo setup`")
	// ErrOutdated means that another agentopo version installed the environment.
	ErrOutdated = errors.New("the agentopo environment does not match this version; run `agentopo setup`")
	// ErrNotOurs means that something else already uses a name that agentopo needs.
	ErrNotOurs = errors.New("not created by agentopo")
	// ErrInUse means that sandboxes still depend on the environment.
	ErrInUse = errors.New("sandboxes still exist in the environment")
	// ErrDeclined means that the user did not approve the changes.
	ErrDeclined = errors.New("setup was not confirmed")
)

// ConfirmFunc shows planned changes and reports whether the user approves them.
type ConfirmFunc func(changes []string) (bool, error)

// Environment is the place where sandboxes run on this kind of host.
type Environment interface {
	// Setup installs or updates the environment, and only verifies it when it is current.
	Setup(ctx context.Context, confirm ConfirmFunc) error
	// Check starts the environment and proves that a monitored sandbox works.
	Check(ctx context.Context) error
	// Remove deletes the environment; force also gives up sandboxes inside it.
	Remove(ctx context.Context, force bool) error
	// Connect makes the engine and sentinel usable for sandboxes.
	Connect(ctx context.Context) (*Connection, error)
}

// Runner executes a host program and returns its standard output.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// Open returns the environment for this host and reports progress to the given writer.
func Open(progress io.Writer) (Environment, error) {
	stateDir, err := workspace.DefaultStateDir()
	if err != nil {
		return nil, err
	}
	switch runtime.GOOS {
	case "windows":
		return NewWSL(stateDir, WithProgress(progress))
	case "linux":
		return NewHost(stateDir, WithProgress(progress))
	default:
		return nil, fmt.Errorf("agentopo setup does not support %s yet", runtime.GOOS)
	}
}

// Option configures an Environment.
type Option func(*base)

// WithProgress sets where setup reports what it is doing.
func WithProgress(w io.Writer) Option {
	return func(b *base) { b.progress = w }
}

// WithRunner overrides how host programs are executed.
func WithRunner(r Runner) Option {
	return func(b *base) { b.runner = r }
}

// WithDistroName overrides the WSL distro name.
func WithDistroName(name string) Option {
	return func(b *base) { b.distro = name }
}

// WithRoot installs below another directory instead of the root of the Linux host.
func WithRoot(dir string) Option {
	return func(b *base) { b.root = dir }
}

// base holds what both kinds of environment share.
type base struct {
	progress io.Writer
	runner   Runner
	// free returns the space that is left on the disk of a folder.
	free   func(dir string) (uint64, error)
	distro string
	root   string

	dir      string
	fetch    fetcher
	pins     pins
	sentinel []byte
}

func newBase(stateDir string, opts []Option) (base, error) {
	p, err := pinsFor(runtime.GOARCH)
	if err != nil {
		return base{}, err
	}
	dir := filepath.Join(stateDir, "environment")
	b := base{
		progress: io.Discard,
		runner:   execRunner{},
		free:     freeSpace,
		distro:   DistroName,
		root:     "/",
		dir:      dir,
		fetch:    fetcher{client: &http.Client{Timeout: downloadTimeout}, dir: filepath.Join(dir, "downloads")},
		pins:     p,
	}
	for _, opt := range opts {
		opt(&b)
	}
	if b.sentinel == nil {
		b.sentinel, err = readSentinel(runtime.GOARCH)
	}
	return b, err
}

func (b *base) say(format string, args ...any) {
	_, _ = fmt.Fprintf(b.progress, "[agentopo] "+format+"\n", args...)
}

// openArtifact downloads a pinned file when it is not cached yet.
func (b *base) openArtifact(ctx context.Context, a artifact) (*os.File, error) {
	b.say("getting %s", a.name)
	path, err := b.fetch.get(ctx, a)
	if err != nil {
		return nil, err
	}
	return os.Open(filepath.Clean(path))
}

func approve(confirm ConfirmFunc, changes []string) error {
	ok, err := confirm(changes)
	if err != nil {
		return err
	}
	if !ok {
		return ErrDeclined
	}
	return nil
}

// undo runs a cleanup that survives cancellation and keeps the original error.
func undo(ctx context.Context, cause error, cleanup func(context.Context) error) error {
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoTimeout)
	defer cancel()
	if err := cleanup(cleanCtx); err != nil {
		return errors.Join(cause, fmt.Errorf("clean up after failure: %w", err))
	}
	return cause
}

func sortedByDepth(dirs map[string]bool) []string {
	return slices.SortedFunc(maps.Keys(dirs), func(a, b string) int {
		return cmp.Or(cmp.Compare(strings.Count(a, "/"), strings.Count(b, "/")), strings.Compare(a, b))
	})
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	agentruntime.HideConsole(cmd)
	// Without this, wsl.exe prints UTF-16.
	cmd.Env = append(os.Environ(), "WSL_UTF8=1")
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// wsl.exe reports its own errors on standard output.
		output := strings.TrimSpace(stdout.String() + "\n" + stderr.String())
		return nil, fmt.Errorf("%s: %w: %s", name, err, output[max(0, len(output)-maxErrorOutput):])
	}
	return stdout.Bytes(), nil
}
