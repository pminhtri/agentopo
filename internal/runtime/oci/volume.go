package oci

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"agentopo/internal/runtime"
)

const maxPasswdSize = 1 << 20

var errTooLarge = errors.New("file is too large")

// homeVolume keeps an agent's login and conversations. Everything else outside the workspace ends with the container.
func homeVolume(sessionID string) string {
	return resourceName(sessionID) + "-home"
}

// keepsHome refuses system folders, and a home inside the workspace, which is kept anyway and would hide there.
func keepsHome(owner runtime.Owner, workspace string) bool {
	home := owner.Home
	if !owner.HasHome() || strings.HasPrefix(home+"/", workspace+"/") {
		return false
	}
	return home == "/root" || strings.HasPrefix(home, "/home/") || strings.HasPrefix(home, "/var/lib/") ||
		strings.HasPrefix(home, "/opt/") || strings.HasPrefix(home, "/srv/")
}

// checkVolumes matters because engines silently create a missing volume, and an empty workspace would look like deleted files.
func (e *Engine) checkVolumes(ctx context.Context, spec runtime.SandboxSpec) error {
	names := []string{resourceName(spec.SessionID)}
	if spec.Home != "" {
		names = append(names, homeVolume(spec.SessionID))
	}
	for _, name := range names {
		out, err := e.runner.RunOutput(ctx, "volume", "inspect", name)
		if err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "no such volume") {
				return fmt.Errorf("%w: %s", runtime.ErrFilesGone, spec.SessionID)
			}
			return fmt.Errorf("inspect volume %q: %w", name, err)
		}
		volumes, err := decodeObjects[struct {
			Labels map[string]string `json:"Labels"`
		}](out)
		if err != nil {
			return fmt.Errorf("parse volume %q: %w", name, err)
		}
		if len(volumes) != 1 || volumes[0].Labels[LabelManaged] != "true" || volumes[0].Labels[LabelSessionID] != spec.SessionID {
			return fmt.Errorf("volume %q: %w", name, runtime.ErrNotManaged)
		}
	}
	return nil
}

// createVolume holds files of a sandbox, so no host folder is ever mounted.
func (e *Engine) createVolume(ctx context.Context, spec runtime.SandboxSpec, name string) error {
	args := []string{
		"volume", "create",
		"--label", LabelManaged + "=true",
		"--label", LabelSessionID + "=" + spec.SessionID,
	}
	limited := args
	if e.dialect.VolumeSize != "" && spec.Disk != "" {
		limited = slices.Concat(args, []string{"--opt", e.dialect.VolumeSize + "=" + spec.Disk})
	}
	_, err := e.runner.RunOutput(ctx, append(limited, name)...)
	// Most Linux machines keep Docker's files on a file system that cannot do this.
	if err != nil && !e.requireDiskLimit && strings.Contains(err.Error(), "no quota support") {
		_, err = e.runner.RunOutput(ctx, append(args, name)...)
	}
	if err != nil {
		return fmt.Errorf("create volume %q: %w", name, err)
	}
	return nil
}

// removeOwned deletes a session's networks or volumes and reports whether there were any.
// It finds them by label, so it never touches others.
func (e *Engine) removeOwned(ctx context.Context, kind, sessionID string) (bool, error) {
	out, err := e.runner.RunOutput(ctx, kind, "ls", "--quiet",
		"--filter", "label="+LabelManaged+"=true",
		"--filter", "label="+LabelSessionID+"="+sessionID)
	if err != nil {
		return false, fmt.Errorf("list %ss of sandbox %q: %w", kind, sessionID, err)
	}
	ids := nonEmptyLines(out)
	if len(ids) == 0 {
		return false, nil
	}
	if _, err := e.runner.RunOutput(ctx, append([]string{kind, "rm"}, ids...)...); err != nil {
		return false, fmt.Errorf("remove %s of sandbox %q: %w", kind, sessionID, err)
	}
	return true, nil
}

func (e *Engine) removeConnections(ctx context.Context, sessionID string) error {
	// A network cannot be removed while the proxy is connected to it.
	proxyErr := e.removeProxy(ctx, sessionID)
	_, networkErr := e.removeOwned(ctx, "network", sessionID)
	return errors.Join(proxyErr, networkErr)
}

// removeResources reports whether the session still had files.
func (e *Engine) removeResources(ctx context.Context, sessionID string) (bool, error) {
	connectionsErr := e.removeConnections(ctx, sessionID)
	found, volumesErr := e.removeOwned(ctx, "volume", sessionID)
	return found, errors.Join(connectionsErr, volumesErr)
}

// CopyIn unpacks a tar archive into the workspace of a sandbox that has not started, owned by the given user.
func (e *Engine) CopyIn(ctx context.Context, sessionID string, owner runtime.Owner, archive io.Reader) error {
	ins, err := e.inspectManaged(ctx, sessionID)
	if err != nil {
		return err
	}
	target := ins.Config.Labels[LabelWorkspaceContainer]

	// Engines ignore the owner of the archive's root, so the workspace itself is set through its parent first.
	var root bytes.Buffer
	tw := tar.NewWriter(&root)
	hdr := &tar.Header{Typeflag: tar.TypeDir, Name: path.Base(target) + "/", Mode: 0o755, Uid: owner.UID, Gid: owner.GID}
	if err := errors.Join(tw.WriteHeader(hdr), tw.Close()); err != nil {
		return fmt.Errorf("prepare workspace: %w", err)
	}
	for _, step := range []struct {
		archive io.Reader
		target  string
	}{{&root, path.Dir(target)}, {archive, target}} {
		args := append([]string{"container", "cp"}, e.dialect.CopyInArgs...)
		if err := e.stream(ctx, step.archive, io.Discard, append(args, "-", ins.cleanName()+":"+step.target)...); err != nil {
			return fmt.Errorf("copy workspace into sandbox %q: %w", sessionID, err)
		}
	}
	return nil
}

// CopyTo unpacks a tar archive into a folder of a sandbox that has not started. The archive says who owns the files.
func (e *Engine) CopyTo(ctx context.Context, sessionID, folder string, archive io.Reader) error {
	ins, err := e.inspectManaged(ctx, sessionID)
	if err != nil {
		return err
	}
	args := append([]string{"container", "cp"}, e.dialect.CopyInArgs...)
	if err := e.stream(ctx, archive, io.Discard, append(args, "-", ins.cleanName()+":"+folder)...); err != nil {
		return fmt.Errorf("copy files into sandbox %q: %w", sessionID, err)
	}
	return nil
}

// CopyOut writes the workspace of a stopped sandbox as a tar archive. The sandbox controls its content.
func (e *Engine) CopyOut(ctx context.Context, sessionID string, w io.Writer) error {
	ins, err := e.inspectManaged(ctx, sessionID)
	if err != nil {
		return err
	}
	args := []string{"container", "cp", ins.cleanName() + ":" + ins.Config.Labels[LabelWorkspaceContainer] + "/.", "-"}
	if e.dialect.ExportVolume {
		args = []string{"volume", "export", resourceName(ins.sessionID())}
	}
	if err := e.stream(ctx, nil, w, args...); err != nil {
		return fmt.Errorf("copy workspace out of sandbox %q: %w", sessionID, err)
	}
	return nil
}

// Owner returns the user that the sandbox's image runs as.
func (e *Engine) Owner(ctx context.Context, sessionID string) (runtime.Owner, error) {
	ins, err := e.inspectManaged(ctx, sessionID)
	if err != nil {
		return runtime.Owner{}, err
	}
	passwd, err := e.readFile(ctx, ins.cleanName(), "/etc/passwd")
	if err != nil {
		return runtime.Owner{}, err
	}
	name, groupName, hasGroup := strings.Cut(ins.Config.User, ":")
	owner, err := findUser(passwd, name)
	if err != nil || !hasGroup {
		return owner, err
	}
	if owner.GID, err = strconv.Atoi(groupName); err == nil {
		return owner, nil
	}
	group, err := e.readFile(ctx, ins.cleanName(), "/etc/group")
	if err != nil {
		return runtime.Owner{}, err
	}
	for line := range strings.SplitSeq(string(group), "\n") {
		if fields := strings.Split(line, ":"); len(fields) >= 3 && fields[0] == groupName {
			owner.GID, err = strconv.Atoi(fields[2])
			return owner, err
		}
	}
	return runtime.Owner{}, fmt.Errorf("image group %q does not exist", groupName)
}

func findUser(passwd []byte, name string) (runtime.Owner, error) {
	if name == "" {
		name = "0"
	}
	for line := range strings.SplitSeq(string(passwd), "\n") {
		fields := strings.Split(strings.TrimSpace(line), ":")
		if len(fields) < 6 || (fields[0] != name && fields[2] != name) {
			continue
		}
		uid, uidErr := strconv.Atoi(fields[2])
		gid, gidErr := strconv.Atoi(fields[3])
		if err := errors.Join(uidErr, gidErr); err != nil {
			return runtime.Owner{}, fmt.Errorf("read image user %q: %w", name, err)
		}
		return runtime.Owner{Name: fields[0], UID: uid, GID: gid, Home: fields[5]}, nil
	}
	// Images without a matching entry still run when the user is a number.
	uid, err := strconv.Atoi(name)
	if err != nil {
		return runtime.Owner{}, fmt.Errorf("image user %q does not exist", name)
	}
	return runtime.Owner{UID: uid}, nil
}

// readFile returns a small file from a container, or nothing when the image does not have it.
func (e *Engine) readFile(ctx context.Context, container, name string) ([]byte, error) {
	if !e.dialect.CopyOutToFile {
		var archive limitedBuffer
		if err := e.stream(ctx, nil, &archive, "container", "cp", container+":"+name, "-"); err != nil {
			if isMissingPath(err) {
				return nil, nil
			}
			return nil, err
		}
		tr := tar.NewReader(&archive)
		if hdr, err := tr.Next(); err != nil || hdr.Typeflag != tar.TypeReg {
			return nil, err
		}
		return io.ReadAll(tr)
	}

	dir, err := os.MkdirTemp("", "agentopo-*")
	if err != nil {
		return nil, fmt.Errorf("create temporary dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	target := filepath.Join(dir, path.Base(name))
	if _, err := e.runner.RunOutput(ctx, "container", "cp", container+":"+name, target); err != nil {
		if isMissingPath(err) {
			return nil, nil
		}
		return nil, err
	}
	// The image decides what this is, so a link must not lead to a file of the host.
	info, err := os.Lstat(target)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxPasswdSize {
		return nil, err
	}
	return os.ReadFile(filepath.Clean(target))
}

func isMissingPath(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "could not find the file") || strings.Contains(msg, "could not be found")
}

// stream runs a command with binary input or output and puts its error text into the returned error.
func (e *Engine) stream(ctx context.Context, stdin io.Reader, stdout io.Writer, args ...string) error {
	var stderr bytes.Buffer
	err := e.runner.RunAttached(ctx, runtime.IOStreams{Stdin: stdin, Stdout: stdout, Stderr: &stderr}, args...)
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", e.dialect.DefaultBinary, firstSubcommand(args), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

type limitedBuffer struct{ bytes.Buffer }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > maxPasswdSize {
		return 0, errTooLarge
	}
	return b.Buffer.Write(p)
}
