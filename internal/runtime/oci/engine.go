package oci

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"agentopo/internal/config"
	"agentopo/internal/runtime"
)

const (
	// LabelManaged marks resources created and owned by agentopo.
	LabelManaged = "agentopo.managed"
	// LabelSessionID stores the agentopo session identifier.
	LabelSessionID = "agentopo.session_id"
	// LabelWorkspaceHost stores the original host workspace path.
	LabelWorkspaceHost = "agentopo.workspace_host"
	// LabelWorkspaceContainer stores the mounted container workspace path.
	LabelWorkspaceContainer = "agentopo.workspace_container"
	// LabelNetworkEgress stores the configured egress mode ("proxy" or "none").
	LabelNetworkEgress = "agentopo.network_egress"
	// LabelCreatedAt stores the RFC3339 session creation timestamp.
	LabelCreatedAt = "agentopo.created_at"
)

const (
	cleanupTimeout = 10 * time.Second
	listAttempts   = 3
)

// Dialect captures the minor CLI differences between OCI container engines (Docker vs Podman).
type Dialect struct {
	Backend       config.RuntimeBackend
	DefaultBinary string
	PingArgs      []string
	PingHint      string
	StatsFormat   string
	// UplinkNetwork is the engine's own network with a way out, which only egress proxies join.
	UplinkNetwork string
	// NetworkArgs make an --internal network unable to reach the engine's own machine.
	NetworkArgs []string
	// SandboxArgs are extra arguments for every sandbox container.
	SandboxArgs []string
	// CopyInArgs make the engine keep the owners recorded in an archive.
	CopyInArgs []string
	// CommitArgs make the engine save an image without ONBUILD instructions.
	CommitArgs []string
	// VolumeSize names the volume option that limits its size, or is empty when the engine has none that works everywhere.
	VolumeSize string
	// ExportVolume and CopyOutToFile work around clients that cannot copy from a container to standard output.
	ExportVolume  bool
	CopyOutToFile bool
}

// Option configures an Engine instance.
type Option func(*Engine)

// WithRunner overrides the command Runner (primarily for unit tests).
func WithRunner(r Runner) Option {
	return func(e *Engine) {
		if r != nil {
			e.runner = r
		}
	}
}

// WithProgressWriter sets an optional writer for image pull progress output.
func WithProgressWriter(w io.Writer) Option {
	return func(e *Engine) {
		e.progress = w
	}
}

// WithSandboxRuntime makes the engine start sandboxes with a runtime that has its own kernel, such as gVisor.
func WithSandboxRuntime(name string) Option {
	return func(e *Engine) {
		e.sandboxRuntime = name
	}
}

// WithDiskLimit tells that the engine's storage can limit volumes, so a missing limit is an error.
func WithDiskLimit(required bool) Option {
	return func(e *Engine) {
		e.requireDiskLimit = required
	}
}

// Engine manages sandboxes through OCI-compatible container CLIs (Docker and Podman).
type Engine struct {
	dialect  Dialect
	runner   Runner
	progress io.Writer
	now      func() time.Time
	// sandboxRuntime is empty for the engine's default runtime, which shares the host kernel.
	sandboxRuntime string
	// requireDiskLimit refuses to work without a limit for each volume.
	requireDiskLimit bool
}

// NewEngine constructs an OCI Engine for the given Dialect.
func NewEngine(dialect Dialect, opts ...Option) *Engine {
	e := &Engine{
		dialect: dialect,
		runner:  NewExecRunner(dialect.DefaultBinary),
		now:     time.Now,
	}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// Dialects returns the supported engines in auto-detection order.
func Dialects() []Dialect {
	return []Dialect{dockerDialect(), podmanDialect()}
}

func dockerDialect() Dialect {
	return Dialect{
		Backend:       config.RuntimeDocker,
		DefaultBinary: "docker",
		PingArgs:      []string{"info", "--format", "{{.ServerVersion}}"},
		PingHint:      "is Docker running?",
		StatsFormat:   "{{json .}}",
		UplinkNetwork: "bridge",
		VolumeSize:    "size",
		NetworkArgs: []string{
			"--opt", "com.docker.network.bridge.gateway_mode_ipv4=isolated",
			"--opt", "com.docker.network.bridge.gateway_mode_ipv6=isolated",
		},
	}
}

func podmanDialect() Dialect {
	return Dialect{
		Backend:       config.RuntimePodman,
		DefaultBinary: "podman",
		CopyInArgs:    []string{"--archive=false"},
		CommitArgs:    []string{"--format", "oci"},
		ExportVolume:  true,
		CopyOutToFile: true,
		PingArgs:      []string{"info", "--format", "json"},
		PingHint:      "is Podman installed and `podman machine start` running?",
		StatsFormat:   "json",
		UplinkNetwork: "podman",
		// Without DNS, Podman gives an internal network no gateway address.
		NetworkArgs: []string{"--disable-dns", "--opt", "isolate=strict"},
		// Podman keeps an IPv6 link-local address on the bridge, which would reach the engine's machine.
		SandboxArgs: []string{
			"--sysctl", "net.ipv6.conf.all.disable_ipv6=1",
			"--sysctl", "net.ipv6.conf.default.disable_ipv6=1",
		},
	}
}

// NewDocker constructs a Docker runtime engine.
func NewDocker(opts ...Option) *Engine {
	return NewEngine(dockerDialect(), opts...)
}

// NewPodman constructs a Podman runtime engine.
func NewPodman(opts ...Option) *Engine {
	return NewEngine(podmanDialect(), opts...)
}

// Name returns the runtime backend identifier (e.g. "docker" or "podman").
func (e *Engine) Name() string {
	return string(e.dialect.Backend)
}

// Ping verifies that the container runtime CLI and engine are reachable.
func (e *Engine) Ping(ctx context.Context) error {
	if _, err := e.runner.RunOutput(ctx, e.dialect.PingArgs...); err != nil {
		return fmt.Errorf("%s runtime is not reachable (%s): %w", e.dialect.Backend, e.dialect.PingHint, err)
	}
	return nil
}

// Create prepares a new isolated container without starting it.
func (e *Engine) Create(ctx context.Context, spec runtime.SandboxSpec) (runtime.SandboxInfo, error) {
	sessionID, err := runtime.ParseSessionID(spec.SessionID)
	if err != nil {
		return runtime.SandboxInfo{}, err
	}
	spec.SessionID = sessionID
	if len(spec.Command) == 0 {
		return runtime.SandboxInfo{}, errors.New("sandbox command is required")
	}

	if spec.Image, err = e.ensureImage(ctx, spec.Image); err != nil {
		return runtime.SandboxInfo{}, err
	}

	info, err := e.createResources(ctx, spec)
	if err != nil {
		return runtime.SandboxInfo{}, e.undo(ctx, err, func(ctx context.Context) error {
			if spec.Resume {
				return e.removeConnections(ctx, sessionID)
			}
			_, err := e.removeResources(ctx, sessionID)
			return err
		})
	}
	return info, nil
}

func (e *Engine) createResources(ctx context.Context, spec runtime.SandboxSpec) (runtime.SandboxInfo, error) {
	netName := resourceName(spec.SessionID)
	if !spec.NetworkReady {
		var err error
		if netName, err = e.prepareNetwork(ctx, spec.SessionID, spec.NetworkEgress); err != nil {
			return runtime.SandboxInfo{}, err
		}
	}
	if spec.Resume {
		if err := e.checkVolumes(ctx, spec); err != nil {
			return runtime.SandboxInfo{}, err
		}
		return e.createContainer(ctx, spec, netName)
	}
	if err := e.createVolume(ctx, spec, resourceName(spec.SessionID)); err != nil {
		return runtime.SandboxInfo{}, err
	}
	spec.Home = ""
	info, err := e.createContainer(ctx, spec, netName)
	if err != nil {
		return runtime.SandboxInfo{}, err
	}
	// Only a container tells which home directory its image has, and mounts cannot be added later.
	owner, err := e.Owner(ctx, spec.SessionID)
	if err == nil && !keepsHome(owner, spec.WorkspaceContainer) {
		return info, nil
	}
	if err := errors.Join(err, e.removeContainer(ctx, info.ContainerName)); err != nil {
		return runtime.SandboxInfo{}, err
	}
	if err := e.createVolume(ctx, spec, homeVolume(spec.SessionID)); err != nil {
		return runtime.SandboxInfo{}, err
	}
	spec.Home = owner.Home
	return e.createContainer(ctx, spec, netName)
}

func (e *Engine) createContainer(ctx context.Context, spec runtime.SandboxSpec, netName string) (runtime.SandboxInfo, error) {
	createdAt := e.now().UTC()
	containerName := runtime.ContainerPrefix + spec.SessionID
	out, err := e.runner.RunOutput(ctx, buildCreateArgs(spec, containerName, netName, createdAt, e.isolationArgs())...)
	if err != nil {
		return runtime.SandboxInfo{}, fmt.Errorf("create sandbox container: %w", err)
	}

	if err := e.verifyContainer(ctx, spec, netName); err != nil {
		return runtime.SandboxInfo{}, e.undo(ctx, err, func(ctx context.Context) error {
			return e.removeContainer(ctx, containerName)
		})
	}

	containerID := strings.TrimSpace(string(out))
	return runtime.SandboxInfo{
		SessionID:          spec.SessionID,
		ContainerID:        containerID,
		ContainerName:      containerName,
		Image:              spec.Image,
		State:              runtime.StateCreated,
		Status:             "Created",
		WorkspaceHost:      spec.WorkspaceHost,
		WorkspaceContainer: spec.WorkspaceContainer,
		NetworkEgress:      string(spec.NetworkEgress),
		Network:            netName,
		CreatedAt:          createdAt,
		Home:               spec.Home,
	}, nil
}

func (e *Engine) isolationArgs() []string {
	if e.sandboxRuntime == "" {
		return slices.Concat([]string{
			"--security-opt", "no-new-privileges:true",
			// Raw sockets could forge packets to the engine's machine, although the network has no way out.
			"--cap-drop", "NET_RAW", "--cap-drop", "MKNOD", "--cap-drop", "AUDIT_WRITE",
		}, e.dialect.SandboxArgs)
	}
	// The runtime's own kernel is the boundary, so sudo may work inside.
	return append([]string{"--runtime", e.sandboxRuntime}, e.dialect.SandboxArgs...)
}

// verifyContainer reads the settings back, because an engine may drop one with only a warning
// or add others from its own configuration files.
func (e *Engine) verifyContainer(ctx context.Context, spec runtime.SandboxSpec, netName string) error {
	ins, err := e.inspectManaged(ctx, spec.SessionID)
	if err != nil {
		return fmt.Errorf("verify sandbox: %w", err)
	}
	if e.sandboxRuntime != "" && ins.HostConfig.Runtime != e.sandboxRuntime {
		return fmt.Errorf("%s used the runtime %q instead of %q; refusing to run", e.dialect.Backend, ins.HostConfig.Runtime, e.sandboxRuntime)
	}
	if err := ins.HostConfig.checkLimits(spec.PIDsLimit); err != nil {
		return fmt.Errorf("%s did not apply every resource limit; refusing to run: %w", e.dialect.Backend, err)
	}
	if err := ins.checkIsolation(netName); err != nil {
		return fmt.Errorf("%s connects the sandbox to this machine; check its configuration: %w", e.dialect.Backend, err)
	}
	return nil
}

// undo runs a cleanup that survives cancellation and keeps the original error.
func (e *Engine) undo(ctx context.Context, cause error, cleanup func(context.Context) error) error {
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := cleanup(cleanCtx); err != nil {
		return errors.Join(cause, fmt.Errorf("clean up after failure: %w", err))
	}
	return cause
}

// Attach connects IOStreams to a sandbox. If the container is in "created" or Podman's
// "configured" state, it starts and attaches atomically so short-lived commands never drop output.
func (e *Engine) Attach(ctx context.Context, sessionID string, streams runtime.IOStreams) (int, error) {
	ins, err := e.inspectManaged(ctx, sessionID)
	if err != nil {
		return 1, err
	}

	var attachArgs []string
	switch mapContainerState(ins.State.Status) {
	case runtime.StateCreated:
		attachArgs = []string{"container", "start", "--attach", "--interactive", ins.cleanName()}
	case runtime.StateRunning:
		attachArgs = []string{"container", "attach", ins.cleanName()}
	case runtime.StateExited:
		return ins.State.ExitCode, nil
	default:
		return 1, fmt.Errorf("cannot attach to sandbox %q in state %q", sessionID, ins.State.Status)
	}

	runErr := e.runner.RunAttached(ctx, streams, attachArgs...)
	if runErr == nil {
		return 0, nil
	}

	return e.resolveAttachExit(ctx, sessionID, runErr)
}

// Exec runs a command as root in a running sandbox and returns runtime.ErrNotRunning when it is not running.
func (e *Engine) Exec(ctx context.Context, sessionID string, streams runtime.IOStreams, command ...string) error {
	ins, err := e.inspectManaged(ctx, sessionID)
	if err != nil {
		return err
	}
	if mapContainerState(ins.State.Status) != runtime.StateRunning {
		return fmt.Errorf("%w: %s", runtime.ErrNotRunning, sessionID)
	}
	args := []string{"container", "exec", "--interactive", "--user", "0:0", ins.cleanName()}
	return e.runner.RunAttached(ctx, streams, append(args, command...)...)
}

// List returns sandboxes created by agentopo.
func (e *Engine) List(ctx context.Context, all bool) ([]runtime.SandboxInfo, error) {
	lsArgs := []string{"container", "ls", "--quiet", "--no-trunc", "--filter", "label=" + LabelManaged + "=true"}
	if all {
		lsArgs = append(lsArgs, "--all")
	}

	var rawInspect []byte
	for attempt := 1; ; attempt++ {
		out, err := e.runner.RunOutput(ctx, lsArgs...)
		if err != nil {
			return nil, fmt.Errorf("list sandboxes: %w", err)
		}
		ids := nonEmptyLines(out)
		if len(ids) == 0 {
			return nil, nil
		}
		rawInspect, err = e.runner.RunOutput(ctx, append([]string{"container", "inspect"}, ids...)...)
		if err == nil {
			break
		}
		// Another session may have ended since the list was made.
		if !isNoSuchContainer(err) || attempt == listAttempts {
			return nil, fmt.Errorf("inspect sandboxes: %w", err)
		}
	}

	containers, err := parseContainerInspects(rawInspect)
	if err != nil {
		return nil, err
	}

	now := e.now()
	result := make([]runtime.SandboxInfo, 0, len(containers))
	for _, item := range containers {
		if item.Config.Labels[LabelManaged] != "true" || item.Config.Labels[LabelProxyFor] != "" {
			continue
		}
		result = append(result, item.toSandboxInfo(now))
	}

	return result, nil
}

// Stats returns a point-in-time resource usage snapshot for a sandbox.
func (e *Engine) Stats(ctx context.Context, sessionID string) (runtime.SandboxStats, error) {
	ins, err := e.inspectManaged(ctx, sessionID)
	if err != nil {
		return runtime.SandboxStats{}, err
	}

	out, err := e.runner.RunOutput(ctx, "container", "stats", "--no-stream", "--format", e.dialect.StatsFormat, ins.cleanName())
	if err != nil {
		return runtime.SandboxStats{}, e.explainStatsError(ctx, sessionID, err)
	}

	stats, err := parseStatsJSON(out)
	if err != nil {
		return runtime.SandboxStats{}, err
	}
	stats.SessionID = ins.sessionID()
	return stats, nil
}

func (e *Engine) explainStatsError(ctx context.Context, sessionID string, statsErr error) error {
	// The sandbox may have exited between the first inspect and the stats call.
	after, err := e.inspectManaged(ctx, sessionID)
	if errors.Is(err, runtime.ErrNotFound) {
		return err
	}
	if err == nil && mapContainerState(after.State.Status) != runtime.StateRunning {
		return fmt.Errorf("%w: %s", runtime.ErrNotRunning, sessionID)
	}
	return fmt.Errorf("stats for sandbox %q: %w", sessionID, statsErr)
}

// Stop gracefully stops a running sandbox container.
func (e *Engine) Stop(ctx context.Context, sessionID string) error {
	ins, err := e.inspectManaged(ctx, sessionID)
	if err != nil {
		return err
	}
	if _, err := e.runner.RunOutput(ctx, "container", "stop", "--time", "10", ins.cleanName()); err != nil {
		return fmt.Errorf("stop sandbox %q: %w", sessionID, err)
	}
	return nil
}

// Kill stops a sandbox at once. A sandbox that is not running is an error.
func (e *Engine) Kill(ctx context.Context, sessionID string) error {
	ins, err := e.inspectManaged(ctx, sessionID)
	if err != nil {
		return err
	}
	if _, err := e.runner.RunOutput(ctx, "container", "kill", ins.cleanName()); err != nil {
		return fmt.Errorf("kill sandbox %q: %w", sessionID, err)
	}
	return nil
}

// Release deletes a sandbox's container and network. Its files stay, so that another container can continue with them.
func (e *Engine) Release(ctx context.Context, sessionID string) error {
	ins, err := e.inspectManaged(ctx, sessionID)
	switch {
	case errors.Is(err, runtime.ErrNotFound):
	case err != nil:
		return err
	default:
		if err := e.removeContainer(ctx, ins.cleanName()); err != nil {
			return fmt.Errorf("remove the container of sandbox %q: %w", sessionID, err)
		}
	}
	id, err := runtime.ParseSessionID(sessionID)
	if err != nil {
		return err
	}
	return e.removeConnections(ctx, id)
}

// removeContainer also deletes the unnamed volumes that some images declare, and never a session's own ones.
func (e *Engine) removeContainer(ctx context.Context, name string) error {
	_, err := e.runner.RunOutput(ctx, "container", "rm", "--force", "--volumes", name)
	return err
}

// Remove deletes a sandbox's container, network, and files. It returns runtime.ErrNotFound when it finds none of them.
func (e *Engine) Remove(ctx context.Context, sessionID string, force bool) error {
	id, err := runtime.ParseSessionID(sessionID)
	if err != nil {
		return err
	}
	ins, err := e.inspectManaged(ctx, id)
	if errors.Is(err, runtime.ErrNotFound) {
		// A stopped sandbox has no container, only files.
		found, removeErr := e.removeResources(ctx, id)
		if removeErr != nil || found {
			return removeErr
		}
		return err
	}
	if err != nil {
		return err
	}

	args := []string{"container", "rm", "--volumes"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, ins.cleanName())

	if _, err := e.runner.RunOutput(ctx, args...); err != nil {
		return fmt.Errorf("remove sandbox %q: %w", sessionID, err)
	}
	_, err = e.removeResources(ctx, id)
	return err
}

func (e *Engine) resolveAttachExit(ctx context.Context, sessionID string, runErr error) (int, error) {
	inspectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	after, err := e.inspectManaged(inspectCtx, sessionID)
	if err == nil {
		switch mapContainerState(after.State.Status) {
		case runtime.StateExited:
			return after.State.ExitCode, nil
		case runtime.StateCreated:
			if after.State.Error != "" {
				return 1, fmt.Errorf("start sandbox %q: %s", sessionID, after.State.Error)
			}
		default:
		}
	}

	if exitErr, ok := errors.AsType[*exec.ExitError](runErr); ok {
		return exitErr.ExitCode(), nil
	}

	return 1, fmt.Errorf("attach sandbox %q: %w", sessionID, runErr)
}

// ensureImage returns the name under which the engine has the image.
func (e *Engine) ensureImage(ctx context.Context, image string) (string, error) {
	if image == config.WorkbenchImage {
		return e.ensureWorkbench(ctx)
	}
	return image, e.ensurePulled(ctx, image)
}

func (e *Engine) ensurePulled(ctx context.Context, image string) error {
	if _, err := e.runner.RunOutput(ctx, "image", "inspect", image); err == nil {
		return nil
	}

	if e.progress != nil {
		_, _ = fmt.Fprintf(e.progress, "[agentopo] (%s) pulling image %s...\n", e.dialect.Backend, image)
		err := e.runner.RunAttached(ctx, runtime.IOStreams{
			Stdout: e.progress,
			Stderr: e.progress,
		}, "image", "pull", image)
		if err != nil {
			return fmt.Errorf("pull image %q: %w", image, err)
		}
		return nil
	}

	if _, err := e.runner.RunOutput(ctx, "image", "pull", image); err != nil {
		return fmt.Errorf("pull image %q: %w", image, err)
	}
	return nil
}

func (e *Engine) inspectManaged(ctx context.Context, sessionOrName string) (inspectedContainer, error) {
	sessionID, err := runtime.ParseSessionID(sessionOrName)
	if err != nil {
		return inspectedContainer{}, err
	}

	out, err := e.runner.RunOutput(ctx, "container", "inspect", runtime.ContainerPrefix+sessionID)
	if err != nil {
		if isNoSuchContainer(err) {
			return inspectedContainer{}, fmt.Errorf("%w: %s", runtime.ErrNotFound, sessionID)
		}
		return inspectedContainer{}, fmt.Errorf("inspect sandbox %q: %w", sessionID, err)
	}

	items, err := parseContainerInspects(out)
	if err != nil {
		return inspectedContainer{}, fmt.Errorf("parse container inspect for %q: %w", sessionID, err)
	}
	if len(items) == 0 {
		return inspectedContainer{}, fmt.Errorf("empty container inspect output for %q", sessionID)
	}

	ins := items[0]
	if ins.Config.Labels[LabelManaged] != "true" {
		return inspectedContainer{}, fmt.Errorf("%w: %s", runtime.ErrNotManaged, sessionOrName)
	}

	return ins, nil
}

// Docker and Podman exit 1 for every inspect failure, so only the message identifies a missing container.
func isNoSuchContainer(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "no such container")
}

func buildCreateArgs(spec runtime.SandboxSpec, containerName, netName string, createdAt time.Time, extra []string) []string {
	args := []string{
		"container", "create",
		"--name", containerName,
		"--interactive",
	}
	if spec.TTY {
		args = append(args, "--tty")
	}

	args = append(args,
		"--network", netName,
		"--cpus", strconv.FormatFloat(spec.CPUs, 'f', -1, 64),
		"--memory", spec.Memory,
		"--memory-swap", spec.Memory,
		"--pids-limit", strconv.FormatInt(spec.PIDsLimit, 10),
		// The host reads the output directly, and a second copy without a limit could fill the disk.
		"--log-driver", "none",
		"--workdir", spec.WorkspaceContainer,
		"--label", LabelManaged+"=true",
		"--label", LabelSessionID+"="+spec.SessionID,
		"--label", LabelWorkspaceHost+"="+spec.WorkspaceHost,
		"--label", LabelWorkspaceContainer+"="+spec.WorkspaceContainer,
		"--label", LabelNetworkEgress+"="+string(spec.NetworkEgress),
		"--label", LabelCreatedAt+"="+createdAt.Format(time.RFC3339),
		// Without nocopy, engines fill an empty volume with whatever the image has at this path.
		"--volume", resourceName(spec.SessionID)+":"+spec.WorkspaceContainer+":nocopy",
	)
	if spec.Home != "" {
		// Here the image's own files are wanted. Engines copy them into the empty volume.
		args = append(args, "--volume", homeVolume(spec.SessionID)+":"+spec.Home)
	}
	args = append(args, extra...)
	env := withoutHostProxy(spec.Env)
	for _, k := range slices.Sorted(maps.Keys(env)) {
		args = append(args, "--env", k+"="+env[k])
	}

	args = append(args, spec.Image)
	return append(args, spec.Command...)
}

// withoutHostProxy names every proxy variable. Engines otherwise fill in those of the host, whose addresses can hold a password.
func withoutHostProxy(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "FTP_PROXY", "ALL_PROXY", "NO_PROXY"} {
		out[name], out[strings.ToLower(name)] = "", ""
	}
	maps.Copy(out, env)
	return out
}
