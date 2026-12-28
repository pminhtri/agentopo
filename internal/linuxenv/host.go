package linuxenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	unitName     = "agentopo-sentinel.service"
	unitFile     = "/etc/systemd/system/" + unitName
	daemonFile   = "/etc/docker/daemon.json"
	daemonBackup = daemonFile + ".agentopo-backup"
)

// Host adds gVisor and sentinel to the Docker engine of a Linux machine.
type Host struct {
	base
	files []file
	id    string
}

// NewHost returns the environment on this Linux machine and keeps downloads below stateDir.
func NewHost(stateDir string, opts ...Option) (*Host, error) {
	b, err := newBase(stateDir, opts)
	if err != nil {
		return nil, err
	}
	selftest, err := embedded("selftest.sh", selftestPath, 0o755)
	if err != nil {
		return nil, err
	}
	unit, err := embedded("host/"+unitName, unitFile, 0o644)
	if err != nil {
		return nil, err
	}
	h := &Host{base: b, files: []file{{path: sentinelPath, mode: 0o755, data: b.sentinel}, selftest, unit}}
	entry, err := addRuntime(nil)
	if err != nil {
		return nil, err
	}
	h.id = fingerprint(b.pins, append(slices.Clone(h.files), file{path: daemonFile, data: entry}))
	return h, nil
}

// Setup installs gVisor and sentinel, and registers one extra runtime with Docker.
func (h *Host) Setup(ctx context.Context, confirm ConfirmFunc) error {
	if err := h.preflight(ctx); err != nil {
		return err
	}
	switch err := h.verifyInstalled(); {
	case err == nil:
		h.say("the environment is up to date")
		return h.Check(ctx)
	case errors.Is(err, ErrNotInstalled):
	case errors.Is(err, ErrOutdated):
		// The update restarts sentinel, and a sandbox does not survive the loss of its monitor.
		if err := h.ensureUnused(ctx); err != nil {
			return err
		}
	default:
		return err
	}

	original, err := h.readDaemonConfig()
	if err != nil {
		return err
	}
	updated, err := addRuntime(original)
	if err != nil {
		return err
	}
	changes := []string{
		"download gVisor " + gvisorRelease + " (about 90 MB, checksum verified)",
		"install files in " + libDir + " and " + etcDir,
		"install and start the systemd service " + unitName,
	}
	if !bytes.Equal(original, updated) {
		changes = append(changes, fmt.Sprintf("add the runtime %q to %s, keep a backup in %s, and reload Docker", RuntimeName, daemonFile, daemonBackup))
	}
	if err := approve(confirm, changes); err != nil {
		return err
	}

	if err := h.installFiles(ctx); err != nil {
		return err
	}
	if original != nil && !bytes.Equal(original, updated) {
		if err := h.write(daemonBackup, 0o600, original); err != nil {
			return err
		}
	}
	if err := h.registerRuntime(ctx, original, updated); err != nil {
		return err
	}
	if err := h.selftest(ctx); err != nil {
		return fmt.Errorf("%w\nRun `agentopo setup` again after fixing this, or `agentopo setup remove` to undo the changes", err)
	}
	return h.write(readyFile, 0o644, []byte(marker(h.id)))
}

// Check runs a monitored test sandbox.
func (h *Host) Check(ctx context.Context) error {
	if err := h.preflight(ctx); err != nil {
		return err
	}
	if err := h.verifyInstalled(); err != nil {
		return err
	}
	return h.selftest(ctx)
}

// Remove deletes what Setup installed and leaves Docker and its other settings in place.
func (h *Host) Remove(ctx context.Context, force bool) error {
	if err := h.preflight(ctx); err != nil {
		return err
	}
	if err := h.verifyInstalled(); err != nil && !errors.Is(err, ErrOutdated) {
		return err
	}
	if !force {
		if err := h.ensureUnused(ctx); err != nil {
			return err
		}
	}

	original, err := h.readDaemonConfig()
	if err != nil {
		return err
	}
	updated, err := removeRuntime(original)
	if err != nil {
		return err
	}
	if err := h.registerRuntime(ctx, original, updated); err != nil {
		return err
	}
	if _, err := os.Stat(h.at(unitFile)); err == nil {
		if _, err := h.runner.Run(ctx, "systemctl", "disable", "--now", unitName); err != nil {
			return fmt.Errorf("stop sentinel: %w", err)
		}
	}
	// The directory with the marker goes last, so an interrupted removal can be repeated.
	for _, path := range []string{h.at(daemonBackup), h.at(unitFile), h.at(libDir), h.fetch.dir, h.at(etcDir)} {
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("remove %q: %w", path, err)
		}
	}
	if _, err := h.runner.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("reload systemd: %w", err)
	}
	h.say("removed gVisor, sentinel, and the Docker runtime %q", RuntimeName)
	return nil
}

func (h *Host) preflight(ctx context.Context) error {
	if h.root == "/" && os.Geteuid() != 0 {
		return errors.New("this changes the system's Docker, so it needs root; run it with sudo")
	}
	if _, err := h.runner.Run(ctx, "docker", "version", "--format", "{{.Server.Version}}"); err != nil {
		return fmt.Errorf("Docker Engine must be installed and running: %w", err) //nolint:staticcheck // Docker is a proper noun.
	}
	if _, err := h.runner.Run(ctx, "systemctl", "--version"); err != nil {
		return fmt.Errorf("systemd is required: %w", err)
	}
	return nil
}

func (h *Host) at(path string) string {
	return filepath.Join(h.root, path)
}

func (h *Host) verifyInstalled() error {
	found, err := os.ReadFile(h.at(markerFile))
	if errors.Is(err, fs.ErrNotExist) {
		for _, dir := range []string{libDir, etcDir, unitFile} {
			if _, err := os.Lstat(h.at(dir)); err == nil {
				return fmt.Errorf("%s: %w", dir, ErrNotOurs)
			}
		}
		return ErrNotInstalled
	}
	if err != nil {
		return fmt.Errorf("read marker: %w", err)
	}
	if !strings.HasPrefix(string(found), markerPrefix) {
		return fmt.Errorf("%s: %w", markerFile, ErrNotOurs)
	}
	ready, err := os.ReadFile(h.at(readyFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("check the environment: %w", err)
	}
	if string(ready) != marker(h.id) {
		return ErrOutdated
	}
	return nil
}

func (h *Host) installFiles(ctx context.Context) error {
	gvisor, err := h.openArtifact(ctx, h.pins.gvisor)
	if err != nil {
		return err
	}
	defer func() { _ = gvisor.Close() }()

	h.say("installing gVisor and sentinel")
	if err := h.write(markerFile, 0o644, []byte(marker(h.id))); err != nil {
		return err
	}
	if err := os.Remove(h.at(readyFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove ready file: %w", err)
	}
	err = eachGVisorFile(gvisor, func(name string, mode, _ int64, body io.Reader) error {
		return h.writeFrom(filepath.ToSlash(filepath.Join(filepath.Dir(runscPath), name)), fs.FileMode(mode), body) //nolint:gosec // The mode is a constant.
	})
	if err != nil {
		return err
	}
	for _, f := range h.files {
		if err := h.write(f.path, fs.FileMode(f.mode), f.data); err != nil { //nolint:gosec // The mode is a constant.
			return err
		}
	}

	trace, err := h.runner.Run(ctx, h.at(sentinelPath), "trace-config")
	if err != nil {
		return fmt.Errorf("create trace config: %w", err)
	}
	if err := h.write(traceFile, 0o644, trace); err != nil {
		return err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", unitName}, {"restart", unitName}} {
		if _, err := h.runner.Run(ctx, "systemctl", args...); err != nil {
			return fmt.Errorf("start sentinel: %w", err)
		}
	}
	return nil
}

func (h *Host) readDaemonConfig() ([]byte, error) {
	info, err := os.Lstat(h.at(daemonFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("check Docker config: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is managed by something else; add the runtime %q by hand", daemonFile, RuntimeName)
	}
	return os.ReadFile(h.at(daemonFile))
}

// registerRuntime replaces daemon.json and puts the original back when Docker rejects the change.
func (h *Host) registerRuntime(ctx context.Context, original, updated []byte) error {
	if bytes.Equal(original, updated) {
		return nil
	}
	if err := h.replaceDaemonConfig(updated); err != nil {
		return err
	}
	if _, err := h.runner.Run(ctx, "systemctl", "reload", "docker"); err != nil {
		return undo(ctx, fmt.Errorf("reload Docker: %w", err), func(context.Context) error {
			return h.replaceDaemonConfig(original)
		})
	}
	return nil
}

func (h *Host) replaceDaemonConfig(data []byte) error {
	if data == nil {
		return os.Remove(h.at(daemonFile))
	}
	mode := fs.FileMode(0o644)
	if info, err := os.Stat(h.at(daemonFile)); err == nil {
		mode = info.Mode().Perm()
	}
	return h.write(daemonFile, mode, data)
}

func (h *Host) selftest(ctx context.Context) error {
	if _, err := h.runner.Run(ctx, "/bin/bash", h.at(selftestPath)); err != nil {
		return fmt.Errorf("check the environment: %w", err)
	}
	h.say("the environment works: a test sandbox ran under gVisor and sentinel recorded it")
	return nil
}

// ensureUnused looks only for sandboxes that need gVisor; others keep working without it.
func (h *Host) ensureUnused(ctx context.Context) error {
	out, err := h.runner.Run(ctx, "docker", "container", "ls", "--all", "--quiet", "--filter", "label=agentopo.managed=true")
	if err != nil {
		return fmt.Errorf("check for sandboxes: %w", err)
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil
	}
	out, err = h.runner.Run(ctx, "docker", append([]string{"container", "inspect", "--format", "{{.HostConfig.Runtime}}"}, ids...)...)
	if err != nil {
		return fmt.Errorf("check for sandboxes: %w", err)
	}
	if count := strings.Count(string(out), RuntimeName); count > 0 {
		return fmt.Errorf("%w (%d); remove them first or use `agentopo setup remove --force`", ErrInUse, count)
	}
	return nil
}

func (h *Host) write(path string, mode fs.FileMode, data []byte) error {
	return h.writeFrom(path, mode, bytes.NewReader(data))
}

// writeFrom replaces a file in one step, so neither Docker nor a running sentinel sees half of it.
func (h *Host) writeFrom(path string, mode fs.FileMode, body io.Reader) (err error) {
	target := h.at(path)
	//nolint:gosec // Like other system programs, these files hold no secrets and gVisor reads them after dropping privileges.
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("create directory for %q: %w", path, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".agentopo-*")
	if err != nil {
		return fmt.Errorf("create %q: %w", path, err)
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err := io.Copy(tmp, body); err != nil {
		return fmt.Errorf("write %q: %w", path, err)
	}
	if err := errors.Join(tmp.Chmod(mode), tmp.Close()); err != nil {
		return fmt.Errorf("write %q: %w", path, err)
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		return fmt.Errorf("replace %q: %w", path, err)
	}
	return nil
}
