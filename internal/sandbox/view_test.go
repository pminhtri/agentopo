package sandbox_test

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agentopo/internal/runtime"
	"agentopo/internal/sandbox"
	"agentopo/internal/workspace"
)

// viewRuntime has one sandbox whose files the test changes while it runs.
type viewRuntime struct {
	*fakeRuntime
	mu      sync.Mutex
	id      string
	content map[string]string
	copyErr error
}

func (v *viewRuntime) set(id string, content map[string]string, copyErr error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.id, v.content, v.copyErr = id, content, copyErr
}

func (v *viewRuntime) List(context.Context, bool) ([]runtime.SandboxInfo, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.id == "" {
		return nil, nil
	}
	return []runtime.SandboxInfo{{SessionID: v.id}}, nil
}

func (v *viewRuntime) CopyOut(_ context.Context, _ string, w io.Writer) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.copyErr != nil {
		return v.copyErr
	}
	tw := tar.NewWriter(w)
	for _, name := range slices.Sorted(maps.Keys(v.content)) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(v.content[name]))}); err != nil {
			return err
		}
		if _, err := io.WriteString(tw, v.content[name]); err != nil {
			return err
		}
	}
	return tw.Close()
}

// whileRunning calls test while an agent is running, and returns the session.
func whileRunning(t *testing.T, r *runFixture, test func(id string)) string {
	t.Helper()
	r.rt.run = func(context.Context) {
		sessions, err := sandbox.SavedSessions(r.stateDir)
		if err != nil || len(sessions) != 1 {
			t.Errorf("SavedSessions() = %+v, %v", sessions, err)
			return
		}
		test(sessions[0].SessionID)
	}
	res, err := r.run(t.Context(), t)
	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	return res.SessionID
}

func viewDir(r *runFixture, id string) string { return filepath.Join(r.stateDir, "views", id) }

func TestViewFollowsARunningSandbox(t *testing.T) {
	t.Parallel()

	r := newRun(t, &fakeRuntime{}, healthyMonitor(t))
	r.keep = true
	rt := &viewRuntime{fakeRuntime: r.rt}
	mgr := sandbox.NewManager(rt, sandbox.WithStateDir(r.stateDir), sandbox.WithViewPause(time.Millisecond))
	id := whileRunning(t, r, func(id string) {
		rt.set(id, map[string]string{"main.go": "one"}, nil)
		var folder string
		var updates []workspace.ViewUpdate
		err := mgr.View(t.Context(), sandbox.ViewRequest{
			SessionID: id,
			OnReady: func(dir string, first workspace.ViewUpdate) {
				folder = dir
				if got, err := os.ReadFile(filepath.Join(dir, "main.go")); err != nil || string(got) != "one" || first.Files != 1 {
					t.Errorf("first view = %q, %v, %+v", got, err, first)
				}
				if err := mgr.View(t.Context(), sandbox.ViewRequest{SessionID: id}); !errors.Is(err, sandbox.ErrViewed) {
					t.Errorf("second View() = %v, want ErrViewed", err)
				}
				rt.set(id, map[string]string{"main.go": "two"}, nil)
			},
			OnUpdate: func(update workspace.ViewUpdate) {
				updates = append(updates, update)
				// The sandbox ends.
				rt.set("", map[string]string{"main.go": "two"}, nil)
			},
		})
		if err != nil || len(updates) != 1 || !slices.Equal(updates[0].Changed, []string{"main.go"}) {
			t.Errorf("View() = %v with updates %+v, want one", err, updates)
		}
		if got, err := os.ReadFile(filepath.Join(folder, "main.go")); err != nil || string(got) != "two" || filepath.Dir(folder) != viewDir(r, id) {
			t.Errorf("view in %s = %q, %v", folder, got, err)
		}
	})

	if err := mgr.View(t.Context(), sandbox.ViewRequest{SessionID: id}); !errors.Is(err, runtime.ErrNotRunning) || !strings.Contains(err.Error(), "agentopo diff "+id) {
		t.Errorf("View() of a stopped sandbox = %v, want ErrNotRunning", err)
	}
	if err := mgr.Remove(t.Context(), id, false); err != nil {
		t.Errorf("Remove() error: %v", err)
	}
	if _, err := os.Stat(viewDir(r, id)); err == nil {
		t.Error("the view outlives its session")
	}
}

func TestViewGivesUpWhenCopyingKeepsFailing(t *testing.T) {
	t.Parallel()

	r := newRun(t, &fakeRuntime{}, healthyMonitor(t))
	rt := &viewRuntime{fakeRuntime: r.rt}
	mgr := sandbox.NewManager(rt, sandbox.WithStateDir(r.stateDir), sandbox.WithViewPause(time.Millisecond))
	// Without Keep, the session is deleted at its end, and its view with it.
	id := whileRunning(t, r, func(id string) {
		rt.set(id, nil, errors.New("engine is gone"))
		if err := mgr.View(t.Context(), sandbox.ViewRequest{SessionID: id}); err == nil || !strings.Contains(err.Error(), "engine is gone") {
			t.Errorf("View() = %v, want the reason", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		rt.set(id, map[string]string{"main.go": "one"}, nil)
		err := mgr.View(ctx, sandbox.ViewRequest{SessionID: id, OnReady: func(string, workspace.ViewUpdate) { cancel() }})
		if err != nil {
			t.Errorf("View() after Ctrl+C = %v, want nil", err)
		}
	})
	if _, err := os.Stat(viewDir(r, id)); err == nil {
		t.Error("the view outlives its session")
	}
}
