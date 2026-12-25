package sandbox_test

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agentopo/internal/audit"
	"agentopo/internal/config"
	"agentopo/internal/runtime"
	"agentopo/internal/sandbox"
	"agentopo/internal/workspace"
)

// newKept has a first run behind it, which made one file and left its sandbox in place.
func newKept(t *testing.T) (*runFixture, string) {
	t.Helper()
	r := newRun(t, &fakeRuntime{addFiles: map[string]string{"made.txt": "first"}}, healthyMonitor(t))
	r.keep = true
	res, err := r.run(t.Context(), t)
	if err != nil || res.CleanupErr != nil || !res.Resumable || res.Home != "/home/agent" {
		t.Fatalf("Run() = %+v, %v", res, err)
	}
	if !r.rt.called("release") || r.rt.called("remove") {
		t.Fatalf("calls = %q, want the files kept", r.rt.calls)
	}
	r.rt.calls = nil
	r.monitor.requests = nil
	return r, res.SessionID
}

func (r *runFixture) resume(t *testing.T, id string) (sandbox.RunResult, error) {
	t.Helper()
	return r.manager().Resume(t.Context(), sandbox.ResumeRequest{SessionID: id, Keep: true})
}

func (r *runFixture) review(t *testing.T, id string) (*workspace.StoredResult, []workspace.Item) {
	t.Helper()
	saved, err := sandbox.OpenChanges(r.stateDir, r.cfg.Workspace.Host, id)
	if err != nil {
		t.Fatalf("OpenChanges() error: %v", err)
	}
	items, err := saved.Review(saved.Changes)
	if err != nil {
		t.Fatalf("Review() error: %v", err)
	}
	return saved, items
}

func TestResumeContinuesWithTheSameFiles(t *testing.T) {
	t.Parallel()

	r, id := newKept(t)
	r.rt.addFiles = map[string]string{"made.txt": "second", "more.txt": "more"}
	res, err := r.resume(t, id)
	if err != nil || res.CleanupErr != nil || res.SessionID != id || !res.Resumable || len(res.Changes.Changes) != 2 {
		t.Fatalf("Resume() = %+v, %v", res, err)
	}
	if spec := r.rt.spec; !spec.Resume || spec.Home != "/home/agent" || spec.SessionID != id || spec.Command[0] != "/usr/bin/example-agent" || spec.PIDsLimit != r.cfg.Resources.PIDsLimit {
		t.Errorf("sandbox = %+v", spec)
	}
	if r.rt.called("copy in") || r.rt.called("remove") || r.rt.calls[0] != "release" {
		t.Errorf("calls = %q, want the old files and no leftover container", r.rt.calls)
	}
	if len(r.monitor.requests) != 1 || r.monitor.requests[0].Resume || r.monitor.requests[0].After != 0 {
		t.Errorf("sentinel requests = %+v, want a fresh recording", r.monitor.requests)
	}
	if got, err := os.ReadFile(filepath.Join(res.Changes.Dir, "files", "made.txt")); err != nil || string(got) != "second" {
		t.Errorf("made.txt = %q, %v", got, err)
	}
	if got, want := kinds(r.events(t, id)), "session.start file.access file.change session.end session.start file.access file.change file.change session.end"; got != want {
		t.Errorf("events = %s, want %s", got, want)
	}
}

func TestResumedWorkBuildsOnAppliedChanges(t *testing.T) {
	t.Parallel()

	r, id := newKept(t)
	saved, items := r.review(t, id)
	if _, err := sandbox.ApplyChanges(t.Context(), r.stateDir, saved, items, time.Now()); err != nil {
		t.Fatalf("ApplyChanges() error: %v", err)
	}

	if res, err := r.resume(t, id); err != nil || len(res.Changes.Changes) != 0 {
		t.Errorf("Resume() = %+v, %v; want nothing new", res, err)
	}
	r.rt.addFiles["made.txt"] = "second"
	if _, err := r.resume(t, id); err != nil {
		t.Fatalf("Resume() error: %v", err)
	}
	saved, items = r.review(t, id)
	if len(items) != 1 || items[0].Kind != workspace.Modified || items[0].Status != workspace.Pending {
		t.Fatalf("Review() = %+v, want one change without a conflict", items)
	}
	if _, err := sandbox.ApplyChanges(t.Context(), r.stateDir, saved, items, time.Now()); err != nil {
		t.Fatalf("ApplyChanges() error: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(r.cfg.Workspace.Host, "made.txt")); err != nil || string(got) != "second" {
		t.Errorf("made.txt = %q, %v", got, err)
	}
}

func TestResumeNamedAgent(t *testing.T) {
	t.Parallel()

	r := newNamedRun(t, "first")
	r.req.Keep = true
	res, err := r.start(t)
	if err != nil || !res.Resumable {
		t.Fatalf("Run() = %+v, %v", res, err)
	}
	for _, tc := range []struct {
		newChat bool
		args    []string
		want    []string
	}{
		{want: []string{"example", "start", "--continue"}},
		{args: []string{"-p", "text"}, want: []string{"example", "start", "--continue", "-p", "text"}},
		{newChat: true, want: []string{"example", "start"}},
	} {
		r.rt.files = nil
		mgr := r.manager()
		sandbox.WithHost(func() (string, error) { return t.TempDir(), nil }, func(context.Context, []string) ([]byte, error) { return []byte(r.version), nil })(mgr)
		if _, err := mgr.Resume(t.Context(), sandbox.ResumeRequest{SessionID: res.SessionID, NewChat: tc.newChat, Args: tc.args, Keep: true}); err != nil {
			t.Fatalf("Resume() error: %v", err)
		}
		if !slices.Equal(r.rt.spec.Command, tc.want) {
			t.Errorf("command = %q, want %q", r.rt.spec.Command, tc.want)
		}
		// The address of the broker may be another one, but the agent's own settings must survive.
		if want := map[string]string{".example/ 1000 700": "", ".example/config 1000 600": "url=http://172.18.0.2:3129/v1"}; !maps.Equal(r.rt.files, want) {
			t.Errorf("files = %q, want %q", r.rt.files, want)
		}
	}
}

func TestResumeRefusesWhatItCannotContinue(t *testing.T) {
	t.Parallel()

	r, id := newKept(t)
	other := config.Default()
	other.Image, other.Isolation = "agent:latest", config.IsolationContainer
	for name, req := range map[string]sandbox.ResumeRequest{
		"unknown":           {SessionID: "cafebabe"},
		"path":              {SessionID: "../" + id},
		"another isolation": {SessionID: id, Config: &other},
	} {
		if _, err := r.manager().Resume(t.Context(), req); err == nil {
			t.Errorf("%s: Resume() = nil, want an error", name)
		}
	}
	if len(r.rt.calls) != 0 {
		t.Errorf("calls = %q, want none", r.rt.calls)
	}
}

func TestFailedResumeKeepsEverything(t *testing.T) {
	t.Parallel()

	for name, breakIt := range map[string]func(r *runFixture){
		"create": func(r *runFixture) { r.rt.createErr = errors.New("engine failure") },
		"user":   func(r *runFixture) { r.rt.ownerErr = errors.New("engine failure") },
		"proxy": func(r *runFixture) {
			r.cfg.Network.AllowDomains = []string{"api.example.com"}
			r.rt.proxyErr = errors.New("engine failure")
		},
	} {
		r, id := newKept(t)
		breakIt(r)
		cfg := r.cfg
		if _, err := r.manager().Resume(t.Context(), sandbox.ResumeRequest{SessionID: id, Config: &cfg}); err == nil {
			t.Errorf("%s: Resume() = nil, want an error", name)
		}
		if r.rt.called("remove") {
			t.Errorf("%s: calls = %q, want the files kept", name, r.rt.calls)
		}
		r.rt.createErr, r.rt.ownerErr, r.rt.proxyErr = nil, nil, nil
		if res, err := r.resume(t, id); err != nil || !res.Resumable {
			t.Errorf("%s: a second Resume() = %+v, %v", name, res, err)
		}
	}
}

func TestSessionInUseIsLeftAlone(t *testing.T) {
	t.Parallel()

	r, id := newKept(t)
	saved, items := r.review(t, id)
	r.rt.run = func(context.Context) {
		mgr := r.manager()
		if _, err := mgr.Resume(t.Context(), sandbox.ResumeRequest{SessionID: id}); !errors.Is(err, sandbox.ErrBusy) {
			t.Errorf("Resume() = %v, want ErrBusy", err)
		}
		if err := mgr.Remove(t.Context(), id, false); !errors.Is(err, sandbox.ErrBusy) {
			t.Errorf("Remove() = %v, want ErrBusy", err)
		}
		if _, err := sandbox.ApplyChanges(t.Context(), r.stateDir, saved, items, time.Now()); !errors.Is(err, sandbox.ErrBusy) {
			t.Errorf("ApplyChanges() = %v, want ErrBusy", err)
		}
		if info, err := sandbox.FindSession(r.stateDir, "", id); err != nil || !info.Running || !info.Unsaved {
			t.Errorf("FindSession() = %+v, %v; want a running session", info, err)
		}
	}
	if _, err := r.resume(t, id); err != nil {
		t.Fatalf("Resume() error: %v", err)
	}
	if r.rt.called("remove") {
		t.Error("the files of a running session were deleted")
	}
}

func TestStopWorksJustBeforeTheStart(t *testing.T) {
	t.Parallel()

	r, id := newKept(t)
	r.rt.earlyStops = 2
	stopped := make(chan error, 1)
	r.rt.run = func(context.Context) {
		go func() { stopped <- r.manager().Stop(context.WithoutCancel(t.Context()), id, false) }()
		select {
		case <-r.rt.killed:
		case <-time.After(30 * time.Second):
			t.Error("the agent keeps running")
		}
	}
	if res, err := r.resume(t, id); err != nil || !res.Resumable {
		t.Errorf("Resume() = %+v, %v", res, err)
	}
	if err := <-stopped; err != nil {
		t.Errorf("Stop() error: %v", err)
	}
}

func TestUnsavedWorkIsSalvaged(t *testing.T) {
	t.Parallel()

	for name, end := range map[string]func(ctx context.Context, m *sandbox.Manager, id string) error{
		"stop":             func(ctx context.Context, m *sandbox.Manager, id string) error { return m.Stop(ctx, id, false) },
		"stop and remove":  func(ctx context.Context, m *sandbox.Manager, id string) error { return m.Stop(ctx, id, true) },
		"remove":           func(ctx context.Context, m *sandbox.Manager, id string) error { return m.Remove(ctx, id, false) },
		"container pruned": func(ctx context.Context, m *sandbox.Manager, id string) error { return m.Stop(ctx, id, false) },
	} {
		r, id := newKept(t)
		r.rt.addFiles["late.txt"] = "late"
		r.rt.copyOutErr = errors.New("agentopo was killed")
		if res, err := r.resume(t, id); err != nil || res.CleanupErr == nil || res.Resumable {
			t.Fatalf("%s: Resume() = %+v, %v; want unsaved changes", name, res, err)
		}
		if err := r.manager().Remove(t.Context(), id, false); err == nil || r.rt.called("remove") {
			t.Fatalf("%s: Remove() = %v, want it to refuse while nothing can be saved", name, err)
		}

		r.rt.copyOutErr, r.rt.calls = nil, nil
		if name == "container pruned" {
			r.rt.stopErr = runtime.ErrNotFound
			r.rt.run = func(context.Context) { t.Error("the agent ran again") }
		}
		err := end(t.Context(), r.manager(), id)
		if name == "container pruned" {
			// The fake keeps answering that there is no container, even after Create.
			if !r.rt.called("create") || !r.rt.spec.Resume {
				t.Errorf("%s: calls = %q, want a container to read the files", name, r.rt.calls)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: error %v", name, err)
		}
		if _, items := r.review(t, id); len(items) != 2 {
			t.Errorf("%s: changes = %+v, want the late one too", name, items)
		}
		if removed := r.rt.called("remove"); removed != strings.Contains(name, "remove") {
			t.Errorf("%s: removed = %t", name, removed)
		}
	}
}

func TestRemoveForgetsTheSession(t *testing.T) {
	t.Parallel()

	r, id := newKept(t)
	// The engine's environment may have been replaced in the meantime.
	r.rt.removeErr = runtime.ErrNotFound
	if err := r.manager().Remove(t.Context(), id, false); err != nil {
		t.Fatalf("Remove() error: %v", err)
	}
	if left, _ := os.ReadDir(filepath.Join(r.stateDir, "sessions")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if _, err := r.resume(t, id); !errors.Is(err, sandbox.ErrNotSaved) {
		t.Errorf("Resume() = %v, want ErrNotSaved", err)
	}
	if _, items := r.review(t, id); len(items) != 1 {
		t.Error("the saved changes were deleted")
	}
}

func TestListShowsSessionsThatCanContinue(t *testing.T) {
	t.Parallel()

	r, id := newKept(t)
	mgr := r.manager()
	sandbox.WithIsolation(config.IsolationGVisor)(mgr)
	if running, err := mgr.List(t.Context(), false); err != nil || len(running) != 0 {
		t.Errorf("List(running) = %+v, %v", running, err)
	}
	all, err := mgr.List(t.Context(), true)
	if err != nil || len(all) != 1 || all[0].SessionID != id || !strings.HasPrefix(all[0].Status, "Saved") {
		t.Errorf("List(all) = %+v, %v", all, err)
	}
	sandbox.WithIsolation(config.IsolationContainer)(mgr)
	if all, err := mgr.List(t.Context(), true); err != nil || len(all) != 0 {
		t.Errorf("List(all) of another backend = %+v, %v", all, err)
	}

	for _, folder := range []string{r.cfg.Workspace.Host, t.TempDir()} {
		info, err := sandbox.FindSession(r.stateDir, folder, "")
		if found := err == nil && info.SessionID == id; found != (folder == r.cfg.Workspace.Host) {
			t.Errorf("FindSession(%s) = %+v, %v", folder, info, err)
		}
	}
}

func TestRunWithoutKeepLeavesNoSession(t *testing.T) {
	t.Parallel()

	for name, rt := range map[string]*fakeRuntime{"finished": {}, "never created": {createErr: errors.New("engine failure")}} {
		r := newRun(t, rt, healthyMonitor(t))
		_, _ = r.run(t.Context(), t)
		if left, _ := os.ReadDir(filepath.Join(r.stateDir, "sessions")); len(left) != 0 {
			t.Errorf("%s: left behind: %v", name, left)
		}
	}
}

func TestGuardWatchesOnlyUnrecordedSandboxes(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		isolation config.Isolation
		audit     bool
		want      []string
	}{
		"plain container":      {isolation: config.IsolationContainer, audit: true, want: []string{"guard", "agent", "dismiss"}},
		"recorded gVisor":      {isolation: config.IsolationGVisor, audit: true, want: []string{"agent"}},
		"gVisor without a log": {isolation: config.IsolationGVisor, want: []string{"guard", "agent", "dismiss"}},
	} {
		monitor := healthyMonitor(t)
		if tc.isolation == config.IsolationContainer {
			monitor = nil
		}
		r := newRun(t, &fakeRuntime{}, monitor)
		r.cfg.Isolation, r.cfg.FS.Audit = tc.isolation, tc.audit
		var calls []string
		guarded := ""
		r.rt.run = func(context.Context) { calls = append(calls, "agent") }
		mgr := r.manager()
		sandbox.WithGuard(func(id string) (func() error, error) {
			guarded = id
			calls = append(calls, "guard")
			return func() error { calls = append(calls, "dismiss"); return nil }, nil
		})(mgr)
		res, err := mgr.Run(t.Context(), sandbox.RunRequest{Config: r.cfg, Command: []string{"example"}})
		if err != nil {
			t.Fatalf("%s: Run() error: %v", name, err)
		}
		if !slices.Equal(calls, tc.want) || (guarded != "" && guarded != res.SessionID) {
			t.Errorf("%s: calls = %q for %q, want %q", name, calls, guarded, tc.want)
		}
	}
}

func TestDismissed(t *testing.T) {
	t.Parallel()

	for input, want := range map[string]bool{"done\n": true, "": false, "done": false, "other\n": false} {
		if got := sandbox.Dismissed(strings.NewReader(input)); got != want {
			t.Errorf("Dismissed(%q) = %t, want %t", input, got, want)
		}
	}
}

func TestEndAbandonedStopsOnlyWhatNobodyUses(t *testing.T) {
	t.Parallel()

	r, id := newKept(t)
	if err := r.manager().EndAbandoned(t.Context(), id); err != nil || !r.rt.called("kill") {
		t.Errorf("EndAbandoned() = %v, calls %q", err, r.rt.calls)
	}
	r.rt.calls = nil
	r.rt.run = func(context.Context) {
		if err := r.manager().EndAbandoned(t.Context(), id); err != nil || r.rt.called("kill") {
			t.Errorf("EndAbandoned() of a resumed session = %v, calls %q", err, r.rt.calls)
		}
	}
	if _, err := r.resume(t, id); err != nil {
		t.Fatalf("Resume() error: %v", err)
	}
	if err := r.manager().EndAbandoned(t.Context(), "--all"); err == nil {
		t.Error("EndAbandoned(--all) = nil, want an error")
	}
}

// newCrashed has a session whose last run could not save its changes.
func newCrashed(t *testing.T) (*runFixture, string) {
	t.Helper()
	r, id := newKept(t)
	r.rt.addFiles["late.txt"] = "late"
	r.rt.copyOutErr = errors.New("agentopo was killed")
	if res, err := r.resume(t, id); err != nil || !errors.Is(res.CleanupErr, sandbox.ErrUnsaved) {
		t.Fatalf("Resume() = %+v, %v; want ErrUnsaved", res, err)
	}
	r.rt.copyOutErr, r.rt.calls = nil, nil
	return r, id
}

// hookedRuntime looks at the state of things while a sandbox is deleted.
type hookedRuntime struct {
	*fakeRuntime
	onRemove func()
}

func (h *hookedRuntime) Remove(ctx context.Context, id string, force bool) error {
	h.onRemove()
	return h.fakeRuntime.Remove(ctx, id, force)
}

func TestRemoveHoldsTheSessionUntilTheEnd(t *testing.T) {
	t.Parallel()

	r, id := newCrashed(t)
	deleted := false
	rt := &hookedRuntime{fakeRuntime: r.rt, onRemove: func() {
		deleted = true
		if _, err := r.resume(t, id); !errors.Is(err, sandbox.ErrBusy) {
			t.Errorf("Resume() while the files are deleted = %v, want ErrBusy", err)
		}
	}}
	mgr := sandbox.NewManager(rt, sandbox.WithStateDir(r.stateDir), sandbox.WithMonitor(r.monitor))
	if err := mgr.Remove(t.Context(), id, false); err != nil || !deleted {
		t.Errorf("Remove() = %v, deleted %t", err, deleted)
	}
}

func TestWorkIsSavedAfterTheProjectMoved(t *testing.T) {
	t.Parallel()

	r, id := newCrashed(t)
	if err := os.Rename(r.cfg.Workspace.Host, r.cfg.Workspace.Host+"-moved"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := r.manager().Stop(t.Context(), id, false); err != nil {
		t.Fatalf("Stop() error: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(r.stateDir, "results", id, "files", "late.txt")); err != nil || string(got) != "late" {
		t.Errorf("late.txt = %q, %v", got, err)
	}
}

func TestSessionStaysWithItsBackend(t *testing.T) {
	t.Parallel()

	r, id := newKept(t)
	// The host's own engine has the same name, but not these files.
	other := &fakeRuntime{removeErr: runtime.ErrNotFound, stopErr: runtime.ErrNotFound}
	mgr := sandbox.NewManager(other, sandbox.WithStateDir(r.stateDir), sandbox.WithIsolation(config.IsolationContainer))
	_, resumeErr := mgr.Resume(t.Context(), sandbox.ResumeRequest{SessionID: id})
	for name, err := range map[string]error{"Remove": mgr.Remove(t.Context(), id, true), "Stop": mgr.Stop(t.Context(), id, false), "Resume": resumeErr} {
		if err == nil || !strings.Contains(err.Error(), "belongs to isolation") {
			t.Errorf("%s() through another backend = %v, want it refused", name, err)
		}
	}
	if len(other.calls) != 0 {
		t.Errorf("calls = %q, want none", other.calls)
	}
	if _, err := sandbox.FindSession(r.stateDir, "", id); err != nil {
		t.Errorf("the session was forgotten: %v", err)
	}
}

func TestUnreadableRecordAffectsOnlyItself(t *testing.T) {
	t.Parallel()

	r, id := newKept(t)
	record := filepath.Join(r.stateDir, "sessions", "cafebabe", "session.yaml")
	if err := errors.Join(os.MkdirAll(filepath.Dir(record), 0o750), os.WriteFile(record, []byte("version: 99\n"), 0o600)); err != nil {
		t.Fatalf("write record: %v", err)
	}
	mgr := r.manager()
	if all, err := mgr.List(t.Context(), true); !errors.Is(err, sandbox.ErrUnreadable) || len(all) != 1 || all[0].SessionID != id {
		t.Errorf("List() = %+v, %v; want the readable session and ErrUnreadable", all, err)
	}
	if err := mgr.Remove(t.Context(), "cafebabe", false); !errors.Is(err, sandbox.ErrUnreadable) || r.rt.called("remove") {
		t.Errorf("Remove() = %v, want ErrUnreadable", err)
	}
	r.rt.removeErr = runtime.ErrNotFound
	if err := mgr.Remove(t.Context(), "cafebabe", true); !errors.Is(err, runtime.ErrNotFound) {
		t.Errorf("Remove(force) without files = %v, want ErrNotFound", err)
	}
	r.rt.removeErr = nil
	if err := mgr.Remove(t.Context(), "cafebabe", true); err != nil {
		t.Errorf("Remove(force) = %v", err)
	}
	if _, err := mgr.List(t.Context(), true); err != nil {
		t.Errorf("List() = %v after the record is gone", err)
	}
}

func TestStopReachesASessionThatIsStillStarting(t *testing.T) {
	t.Parallel()

	r := newRun(t, &fakeRuntime{earlyStops: 1}, healthyMonitor(t))
	r.keep = true
	stopped := make(chan error, 1)
	r.rt.onCopyIn = func(id string) {
		go func() { stopped <- r.manager().Stop(context.WithoutCancel(t.Context()), id, false) }()
		// The first attempt comes while the container is only created.
		for !r.rt.called("stop") {
			time.Sleep(time.Millisecond)
		}
	}
	r.rt.run = func(context.Context) {
		select {
		case <-r.rt.killed:
		case <-time.After(30 * time.Second):
			t.Error("the agent keeps running although it was stopped")
		}
	}
	if res, err := r.run(t.Context(), t); err != nil || !res.Resumable {
		t.Errorf("Run() = %+v, %v", res, err)
	}
	if err := <-stopped; err != nil {
		t.Errorf("Stop() error: %v", err)
	}
}

func TestSessionFolderIsDeletedWhileOthersLook(t *testing.T) {
	t.Parallel()

	r := newRun(t, &fakeRuntime{}, healthyMonitor(t))
	done := make(chan struct{})
	var looking sync.WaitGroup
	r.rt.run = func(context.Context) {
		entries, _ := os.ReadDir(filepath.Join(r.stateDir, "sessions"))
		for range 4 {
			looking.Go(func() {
				for {
					select {
					case <-done:
						return
					default:
						_, _ = sandbox.FindSession(r.stateDir, "", entries[0].Name())
					}
				}
			})
		}
	}
	res, err := r.run(t.Context(), t)
	close(done)
	looking.Wait()
	if err != nil || res.CleanupErr != nil {
		t.Errorf("Run() = %+v, %v", res, err)
	}
	if left, _ := os.ReadDir(filepath.Join(r.stateDir, "sessions")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestChangesCopiedByHandAreAccepted(t *testing.T) {
	t.Parallel()

	r, id := newKept(t)
	made := filepath.Join(r.cfg.Workspace.Host, "made.txt")
	if err := os.WriteFile(made, []byte("first"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	result, items := r.review(t, id)
	if _, err := sandbox.ApplyChanges(t.Context(), r.stateDir, result, items, time.Now()); err != nil {
		t.Fatalf("ApplyChanges() error: %v", err)
	}
	r.rt.addFiles["made.txt"] = "second"
	if _, err := r.resume(t, id); err != nil {
		t.Fatalf("Resume() error: %v", err)
	}
	if _, items := r.review(t, id); len(items) != 1 || items[0].Status != workspace.Pending {
		t.Errorf("Review() = %+v, want no conflict", items)
	}
}

func TestResumeAfterLostLog(t *testing.T) {
	t.Parallel()

	r, id := newKept(t)
	if err := audit.NewStore(r.stateDir).Delete(id); err != nil {
		t.Fatalf("delete log: %v", err)
	}
	if _, err := r.resume(t, id); err != nil {
		t.Fatalf("Resume() error: %v", err)
	}
	if got := kinds(r.events(t, id)); !strings.HasPrefix(got, "session.start") {
		t.Errorf("events = %s", got)
	}
}
