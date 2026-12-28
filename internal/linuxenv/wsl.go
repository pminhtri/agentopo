package linuxenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// DistroName is the WSL distro that agentopo owns.
const DistroName = "agentopo"

// WSL keeps the environment in a dedicated WSL 2 distro.
type WSL struct {
	base
	files []file
	id    string
}

// NewWSL returns the WSL environment that stores its disk and downloads below stateDir.
func NewWSL(stateDir string, opts ...Option) (*WSL, error) {
	b, err := newBase(stateDir, opts)
	if err != nil {
		return nil, err
	}
	w := &WSL{base: b, files: []file{{path: sentinelPath, mode: 0o755, data: b.sentinel}}}
	for _, item := range []struct {
		name, target string
		mode         int64
	}{
		{"wsl/provision.sh", libDir + "/provision.sh", 0o755},
		{"wsl/start.sh", libDir + "/start.sh", 0o755},
		{"selftest.sh", selftestPath, 0o755},
		{"wsl/wsl.conf", "/etc/wsl.conf", 0o644},
		{"wsl/ubuntu.sources", "/etc/apt/sources.list.d/ubuntu.sources", 0o644},
		{"wsl/policy-rc.d", "/usr/sbin/policy-rc.d", 0o755},
	} {
		f, err := embedded(item.name, item.target, item.mode)
		if err != nil {
			return nil, err
		}
		w.files = append(w.files, f)
	}
	engine, err := addRuntime(nil)
	if err != nil {
		return nil, err
	}
	w.files = append(w.files, file{path: daemonFile, mode: 0o644, data: engine})
	w.id = fingerprint(b.pins, w.files)
	w.files = append(w.files, file{path: markerFile, mode: 0o644, data: []byte(marker(w.id))})
	return w, nil
}

// Setup creates the distro, or replaces one that another agentopo version made.
func (w *WSL) Setup(ctx context.Context, confirm ConfirmFunc) error {
	if _, err := w.runner.Run(ctx, "wsl.exe", "--version"); err != nil {
		return fmt.Errorf("WSL 2 is required; install it with `wsl --install --no-distribution`: %w", err)
	}

	limit, diskErr := w.engineDisk()
	err := w.verifyInstalled(ctx)
	changes := []string{
		"download Ubuntu " + ubuntuRelease + " and gVisor " + gvisorRelease + " (about 120 MB, checksums verified)",
		fmt.Sprintf("create the WSL distro %q in %s", w.distro, w.diskDir()),
		"install Docker inside that distro only; other distros are not touched",
		fmt.Sprintf("let images and sandboxes take at most %d GB of this disk", limit>>30),
	}
	switch {
	case err == nil:
		w.say("the environment is up to date")
		return w.Check(ctx)
	case errors.Is(err, ErrNotInstalled):
	case errors.Is(err, ErrOutdated):
		if err := w.ensureUnused(ctx); err != nil {
			return err
		}
		changes = slices.Insert(changes, 1, fmt.Sprintf("delete the outdated WSL distro %q, including its images and volumes", w.distro))
	default:
		return err
	}
	if diskErr != nil {
		return diskErr
	}
	if err := approve(confirm, changes); err != nil {
		return err
	}

	rootfs, cleanup, err := w.buildRootfs(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	if exists, err := w.exists(ctx); err != nil {
		return err
	} else if exists {
		if err := w.unregister(ctx); err != nil {
			return err
		}
	}
	return w.create(ctx, rootfs, limit)
}

// Check starts the engine if needed and runs a monitored test sandbox.
func (w *WSL) Check(ctx context.Context) error {
	if err := w.verifyInstalled(ctx); err != nil {
		return err
	}
	for _, script := range []string{libDir + "/start.sh", selftestPath} {
		if _, err := w.exec(ctx, "/bin/bash", script); err != nil {
			return fmt.Errorf("check the environment: %w", err)
		}
	}
	w.say("the environment works: a test sandbox ran under gVisor and sentinel recorded it")
	return nil
}

// Remove unregisters the distro after making sure that agentopo created it.
func (w *WSL) Remove(ctx context.Context, force bool) error {
	switch err := w.verifyInstalled(ctx); {
	case err == nil, errors.Is(err, ErrOutdated):
	default:
		return err
	}
	if !force {
		if err := w.ensureUnused(ctx); err != nil {
			return err
		}
	}
	if err := w.unregister(ctx); err != nil {
		return err
	}
	if err := os.RemoveAll(w.fetch.dir); err != nil {
		return fmt.Errorf("remove downloads: %w", err)
	}
	w.say("removed the WSL distro %q", w.distro)
	return nil
}

func (w *WSL) diskDir() string {
	return filepath.Join(w.dir, w.distro)
}

func (w *WSL) buildRootfs(ctx context.Context) (string, func(), error) {
	ubuntu, err := w.openArtifact(ctx, w.pins.ubuntu)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = ubuntu.Close() }()
	gvisor, err := w.openArtifact(ctx, w.pins.gvisor)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = gvisor.Close() }()

	out, err := os.CreateTemp(w.fetch.dir, "rootfs-*.tar")
	if err != nil {
		return "", nil, fmt.Errorf("create distro archive: %w", err)
	}
	cleanup := func() { _ = os.Remove(out.Name()) }
	w.say("building the distro")
	if err := errors.Join(writeRootfs(out, ubuntu, gvisor, w.files), out.Close()); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("build distro archive: %w", err)
	}
	return out.Name(), cleanup, nil
}

func (w *WSL) create(ctx context.Context, rootfs string, diskLimit uint64) error {
	if err := os.MkdirAll(w.diskDir(), 0o750); err != nil {
		return fmt.Errorf("create distro dir: %w", err)
	}
	// Nothing is undone when the import itself fails, because the distro might not be ours.
	if _, err := w.runner.Run(ctx, "wsl.exe", "--import", w.distro, w.diskDir(), rootfs, "--version", "2"); err != nil {
		return fmt.Errorf("import WSL distro: %w", err)
	}

	w.say("installing Docker in the distro")
	if _, err := w.exec(ctx, "/bin/bash", libDir+"/provision.sh", strconv.FormatUint(diskLimit, 10)); err != nil {
		return undo(ctx, fmt.Errorf("set up the distro: %w", err), w.unregister)
	}
	w.say("the environment is ready: a test sandbox ran under gVisor and sentinel recorded it")
	return nil
}

func (w *WSL) exec(ctx context.Context, command ...string) ([]byte, error) {
	return w.runner.Run(ctx, "wsl.exe", append(w.execArgs(), command...)...)
}

func (w *WSL) execArgs() []string {
	// The Windows working directory does not exist inside a distro without automount.
	return []string{"--distribution", w.distro, "--user", "root", "--cd", "/", "--exec"}
}

func (w *WSL) exists(ctx context.Context) (bool, error) {
	out, err := w.runner.Run(ctx, "wsl.exe", "--list", "--quiet")
	if err != nil {
		// wsl.exe also fails when no distro is installed at all, which --status does not.
		if _, statusErr := w.runner.Run(ctx, "wsl.exe", "--status"); statusErr == nil {
			return false, nil
		}
		return false, fmt.Errorf("list WSL distros: %w", err)
	}
	return slices.ContainsFunc(strings.Split(string(out), "\n"), func(line string) bool {
		// WSL treats distro names as case-insensitive.
		return strings.EqualFold(strings.TrimSpace(line), w.distro)
	}), nil
}

// verifyInstalled returns nil only for a complete distro made by this agentopo version.
func (w *WSL) verifyInstalled(ctx context.Context) error {
	exists, err := w.exists(ctx)
	if err != nil {
		return err
	}
	if !exists {
		return ErrNotInstalled
	}
	found, err := w.exec(ctx, "/bin/cat", markerFile)
	if err != nil {
		return fmt.Errorf("cannot tell who made the WSL distro %q, so it was left alone: %w", w.distro, err)
	}
	if !strings.HasPrefix(string(found), markerPrefix) {
		return fmt.Errorf("WSL distro %q: %w", w.distro, ErrNotOurs)
	}
	ready, err := w.readReady(ctx)
	if err != nil {
		return err
	}
	if ready != marker(w.id) {
		return ErrOutdated
	}
	return nil
}

// readReady returns an empty string only when the file is certainly missing, which means that setup never finished.
func (w *WSL) readReady(ctx context.Context) (string, error) {
	found, err := w.exec(ctx, "/usr/bin/find", etcDir, "-maxdepth", "1", "-name", path.Base(readyFile))
	if err != nil {
		return "", fmt.Errorf("check the environment: %w", err)
	}
	if strings.TrimSpace(string(found)) == "" {
		return "", nil
	}
	ready, err := w.exec(ctx, "/bin/cat", readyFile)
	if err != nil {
		return "", fmt.Errorf("check the environment: %w", err)
	}
	return string(ready), nil
}

// ensureUnused refuses to go on while sandboxes exist or their absence cannot be proven.
func (w *WSL) ensureUnused(ctx context.Context) error {
	ready, err := w.readReady(ctx)
	if err != nil {
		return err
	}
	if ready == "" {
		// No sandbox can have been created.
		return nil
	}
	if _, err := w.exec(ctx, "/bin/bash", libDir+"/start.sh"); err != nil {
		return fmt.Errorf("cannot check for sandboxes; `agentopo setup remove --force` deletes the environment anyway: %w", err)
	}
	sessions := map[string]bool{}
	// A stopped sandbox is only volumes, and deleting the distro would delete its work.
	for _, list := range [][]string{
		// What has no session counts as well, because deleting it could lose something too.
		{"docker", "container", "ls", "--all", "--format", `{{or (.Label "agentopo.session_id") (.Label "agentopo.proxy_for") .ID}}`},
		{"docker", "volume", "ls", "--format", `{{or (.Label "agentopo.session_id") .Name}}`},
	} {
		out, err := w.exec(ctx, append(list, "--filter", "label=agentopo.managed=true")...)
		if err != nil {
			return fmt.Errorf("check for sandboxes: %w", err)
		}
		for id := range strings.FieldsSeq(string(out)) {
			sessions[id] = true
		}
	}
	if len(sessions) > 0 {
		return fmt.Errorf("%w (%d); save what you need with `agentopo apply`, then delete them with `agentopo rm`, or use `agentopo setup remove --force`", ErrInUse, len(sessions))
	}
	return nil
}

func (w *WSL) unregister(ctx context.Context) error {
	if _, err := w.runner.Run(ctx, "wsl.exe", "--unregister", w.distro); err != nil {
		return fmt.Errorf("unregister WSL distro %q: %w", w.distro, err)
	}
	// WSL deletes the disk itself, so anything still here is unexpected and stays.
	_ = os.Remove(w.diskDir())
	return nil
}
