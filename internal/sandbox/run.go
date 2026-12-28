package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"agentopo/internal/config"
	"agentopo/internal/egress"
	"agentopo/internal/hostgroup"
	"agentopo/internal/runtime"
	"agentopo/internal/workspace"
)

const (
	stopTimeout    = 15 * time.Second
	drainTimeout   = 10 * time.Second
	collectTimeout = 10 * time.Minute
	killInterval   = 250 * time.Millisecond
	startGrace     = 2 * time.Second
)

// ErrSandboxDied means the sandbox itself ended, not the agent in it.
var ErrSandboxDied = errors.New("the sandbox stopped unexpectedly")

// RunRequest describes a foreground sandbox execution request.
type RunRequest struct {
	Config  config.Config
	Command []string
	Streams runtime.IOStreams
	TTY     bool
	// Keep leaves the sandbox's files in place, so that Resume can continue with them.
	Keep      bool
	OnCreated func(info runtime.SandboxInfo)

	// Continue lets an agent that was started by its name take up its last conversation.
	Continue bool
	// ByName lets Command start with the name of a known agent, which is then installed.
	ByName bool
	// Update installs the newest version of that agent.
	Update  bool
	OnAgent func(info AgentInfo)
}

// RunResult reports the outcome of a sandbox session; it stays meaningful when Run returns an error.
type RunResult struct {
	SessionID string
	ExitCode  int
	// Changes holds what the agent changed; its Dir is empty when nothing changed.
	Changes workspace.Result
	// Withheld lists workspace files that the sandbox did not receive.
	Withheld []string
	// Skipped lists workspace entries that cannot be copied, such as sockets.
	Skipped []string
	// Resumable tells whether Resume can continue the session.
	Resumable bool
	// Home is the home directory that is kept with it, or "" when the image has none worth keeping.
	Home string
	// Recorded tells whether the session has an event log.
	Recorded bool
	// CleanupErr is separate from Run's error so a failed cleanup never hides the agent's exit code.
	CleanupErr error
}

// session is one sandbox run in progress.
type session struct {
	outcome
	req      RunRequest
	info     runtime.SandboxInfo
	source   *workspace.Source
	owner    runtime.Owner
	recorder *recorder
	proxy    *proxyLink
	// agent is nil unless the command named one, and image is empty until an image with it exists.
	agent *namedAgent
	image string
	// access is nil unless SSH clients may enter the sandbox.
	access *access
	// credentials hold real keys. They go to the egress proxy and nowhere else.
	credentials []credential
	// networkReady means that the proxy's network is waiting for the sandbox.
	networkReady bool
	// dismiss calls off the guard of a sandbox that sentinel does not watch.
	dismiss func() error
}

// Run executes an agent command inside a new sandbox, collects its changes, and cleans up.
func (m *Manager) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	if len(req.Command) == 0 {
		return RunResult{}, errors.New("missing agent command (example: agentopo run -- bash)")
	}
	return m.start(ctx, req, nil, nil)
}

// start runs a new session, or continues an earlier one, whose lock the caller holds.
func (m *Manager) start(ctx context.Context, req RunRequest, entry *access, earlier *savedSession) (RunResult, error) {
	s, plan, err := m.prepare(ctx, req, entry)
	if err != nil {
		return RunResult{}, err
	}
	if entry != nil {
		if err := entry.listen(ctx, s.stateDir, s.source.Dir()); err != nil {
			return RunResult{}, err
		}
		defer func() { _ = entry.listener.Close() }()
	}
	if earlier != nil {
		s.saved, s.id, s.resumed = earlier, earlier.id, true
		if s.baseline, err = earlier.baseline(); err != nil {
			return RunResult{}, err
		}
	} else {
		if s.id, err = runtime.NewSessionID(); err != nil {
			return RunResult{}, err
		}
		if s.saved, err = newSavedSession(s.stateDir, s.id, plan); err != nil {
			return RunResult{}, err
		}
		defer func() { _ = s.saved.close() }()
	}
	exitCode, err := s.execute(ctx)
	s.result.ExitCode = exitCode
	s.result.CleanupErr = s.finish(ctx, err)
	return s.result, err
}

// prepare finds problems before anything slow or visible happens. It also returns what a new session has to remember.
func (m *Manager) prepare(ctx context.Context, req RunRequest, entry *access) (*session, record, error) {
	if err := req.Config.Validate(); err != nil {
		return nil, record{}, err
	}
	if req.Update && !req.ByName {
		return nil, record{}, errors.New("--update needs the name of an agent, not a command")
	}
	stateDir, err := m.resolveStateDir()
	if err != nil {
		return nil, record{}, err
	}
	// The agent's own additions are looked up again every time.
	plan := record{Config: req.Config, Runtime: m.rt.Name(), Command: req.Command, Access: entry != nil}
	if err := expandGroups(stateDir, &req.Config.Network); err != nil {
		return nil, record{}, err
	}
	var named *namedAgent
	if req.ByName {
		if named, err = m.resolveAgent(ctx, stateDir, &req); err != nil {
			return nil, record{}, err
		}
	}
	source, err := workspace.Open(req.Config.Workspace.Host, stateDir, req.Config.FS.DenyRead)
	if err != nil {
		return nil, record{}, err
	}
	plan.Config.Workspace.Host, plan.ByName = source.Dir(), named != nil
	if _, err := egress.NewPolicy(req.Config.Network.AllowDomains); err != nil {
		return nil, record{}, fmt.Errorf("network.allow_domains: %w", err)
	}
	credentials, err := m.readCredentials(stateDir, req.Config.Credentials, req.Config.Env)
	if err != nil {
		return nil, record{}, err
	}

	return &session{
		m: m, stateDir: stateDir, keep: req.Keep, started: time.Now(),
		req: req, source: source, credentials: credentials, access: entry, agent: named, image: req.Config.Image,
	}, plan, nil
}

// expandGroups looks the hosts up again for every run, so a session follows changes to the user's own groups.
func expandGroups(stateDir string, network *config.NetworkConfig) error {
	if len(network.AllowGroups) == 0 {
		return nil
	}
	groups, err := hostgroup.Load(stateDir)
	if err != nil {
		return err
	}
	hosts, err := groups.Hosts(network.AllowGroups)
	if err != nil {
		return fmt.Errorf("network.allow_groups: %w", err)
	}
	network.AllowDomains = slices.Concat(network.AllowDomains, hosts)
	return nil
}

func (s *session) spec() runtime.SandboxSpec {
	spec := s.saved.spec()
	spec.Image, spec.Command, spec.Env, spec.TTY = s.image, s.req.Command, s.environment(), s.req.TTY
	spec.NetworkReady, spec.Resume = s.networkReady, s.resumed
	return spec
}

func (s *session) execute(ctx context.Context) (int, error) {
	if s.req.Config.FS.Audit {
		if err := s.openLog(); err != nil {
			return 1, err
		}
	}
	if err := s.prepareAgent(ctx); err != nil {
		return 1, err
	}
	if s.needsProxy() {
		if err := s.startProxy(ctx); err != nil {
			return 1, err
		}
	}
	info, err := s.m.rt.Create(ctx, s.spec())
	if err != nil {
		return 1, err
	}
	s.info, s.result.SessionID = info, s.id
	owner, err := s.m.rt.Owner(ctx, s.id)
	if err != nil {
		return 1, fmt.Errorf("find the image's user: %w", err)
	}
	s.owner = owner
	if !s.resumed {
		s.saved.Home = info.Home
		if err := errors.Join(s.copyIn(ctx), ctx.Err()); err != nil {
			return 1, err
		}
		if err := s.saved.saveBaseline(s.baseline); err != nil {
			return 1, err
		}
	}
	s.result.Home = s.saved.Home
	if err := s.copyAgentFiles(ctx); err != nil {
		return 1, err
	}
	if s.req.Config.FS.Audit {
		if err := s.startRecording(ctx); err != nil {
			return 1, err
		}
	}
	if s.recorder == nil && s.m.guard != nil {
		if s.dismiss, err = s.m.guard(s.id); err != nil {
			return 1, err
		}
	}
	// From here on, a crash of agentopo must not lose the work.
	s.saved.Unsaved = true
	if err := s.saved.save(); err != nil {
		return 1, err
	}
	if s.req.OnCreated != nil {
		s.req.OnCreated(s.info)
	}
	return s.attach(ctx)
}

func (s *session) copyIn(ctx context.Context) error {
	type snapshot struct {
		base *workspace.Baseline
		err  error
	}
	in, out := io.Pipe()
	done := make(chan snapshot, 1)
	go func() {
		base, err := s.source.Snapshot(ctx, out, s.owner)
		out.CloseWithError(err)
		done <- snapshot{base, err}
	}()
	copyErr := s.m.rt.CopyIn(ctx, s.id, s.owner, in)
	_ = in.CloseWithError(errors.New("the engine stopped reading"))
	taken := <-done
	if copyErr != nil && strings.Contains(copyErr.Error(), "no space left on device") {
		copyErr = fmt.Errorf("%w; is the project larger than resources.disk (%s)?", copyErr, s.spec().Disk)
	}
	if copyErr != nil || taken.err != nil {
		return errors.Join(taken.err, copyErr)
	}
	s.baseline, s.result.Withheld, s.result.Skipped = taken.base, taken.base.Withheld, taken.base.Skipped
	return nil
}

// attach runs the agent and stops it early when the user cancels or monitoring is lost.
func (s *session) attach(ctx context.Context) (int, error) {
	s.attached, s.began = true, time.Now()
	runCtx := context.WithoutCancel(ctx)
	finished := make(chan struct{})
	guard := make(chan error, 1)
	go func() { guard <- s.guard(ctx, finished) }()
	served := make(chan error, 1)
	go func() {
		if s.access == nil {
			served <- nil
			return
		}
		served <- s.serveAccess(ctx, finished)
	}()

	exitCode, err := s.m.rt.Attach(runCtx, s.id, s.req.Streams)
	close(finished)
	if stopErr := errors.Join(<-guard, <-served); stopErr != nil {
		return 1, stopErr
	}
	if err != nil {
		return exitCode, err
	}
	return exitCode, s.drain(runCtx)
}

// guard returns an error only when it had to end the sandbox because monitoring was lost.
func (s *session) guard(ctx context.Context, finished <-chan struct{}) error {
	var (
		lost    <-chan error
		overdue <-chan time.Time
	)
	if s.recorder != nil {
		lost = s.recorder.done
	}
	for {
		select {
		case <-finished:
			return nil
		case <-ctx.Done():
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
			err := s.m.rt.Stop(stopCtx, s.id)
			cancel()
			if err == nil {
				select {
				case <-finished:
					return nil
				case <-time.After(startGrace):
					// Stopping a sandbox that was just about to start does nothing.
				}
			}
			s.killUntil(context.WithoutCancel(ctx), finished)
			return nil
		case cause := <-lost:
			// Leave the outcome for drain, which also looks at how the stream ended.
			s.recorder.done <- cause
			lost = nil
			if cause != nil {
				s.killUntil(context.WithoutCancel(ctx), finished)
				return fmt.Errorf("%w: %w", ErrMonitoringLost, cause)
			}
			// A complete stream means the sandbox is ending. If it does not, nobody is watching it anymore.
			overdue = time.After(monitorRecovery)
		case <-overdue:
			s.killUntil(context.WithoutCancel(ctx), finished)
			return fmt.Errorf("%w: the event stream ended before the sandbox", ErrMonitoringLost)
		}
	}
}

// killUntil repeats, because monitoring can be lost just before the container starts.
func (s *session) killUntil(ctx context.Context, finished <-chan struct{}) {
	for {
		killCtx, cancel := context.WithTimeout(ctx, stopTimeout)
		_ = s.m.rt.Kill(killCtx, s.id)
		cancel()
		select {
		case <-finished:
			return
		case <-time.After(killInterval):
		}
	}
}

// drain waits for the last events after the sandbox has ended.
func (s *session) drain(ctx context.Context) error {
	if s.recorder == nil {
		return nil
	}
	stopCtx, cancel := context.WithTimeout(ctx, stopTimeout)
	defer cancel()
	// Detaching leaves the container running, and the stream would never end.
	_ = s.m.rt.Stop(stopCtx, s.id)

	select {
	case err := <-s.recorder.done:
		if err != nil {
			return fmt.Errorf("%w: %w", ErrMonitoringLost, err)
		}
		if s.recorder.died {
			limits := s.req.Config.Resources
			return fmt.Errorf("%w; it most likely reached resources.memory (%s) or resources.pids_limit (%d)", ErrSandboxDied, limits.Memory, limits.PIDsLimit)
		}
		return nil
	case <-time.After(drainTimeout):
		return fmt.Errorf("%w: the last events did not arrive", ErrMonitoringLost)
	}
}

// finish stops the sandbox, saves its changes, completes the log, and removes what is no longer needed.
func (s *session) finish(ctx context.Context, runErr error) error {
	ctx = context.WithoutCancel(ctx)
	if s.recorder != nil {
		s.recorder.stop()
	}
	collectErr := s.collect(ctx)
	// The sandbox has stopped by now, so this only ends the proxy, whose last decisions belong into the log.
	errs := []error{s.stopProxy(), s.closeLog(runErr), s.settle(ctx, collectErr)}
	if s.dismiss != nil {
		errs = append(errs, s.dismiss())
	}
	return errors.Join(errs...)
}
