package cli_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentopo/internal/runtime"
)

// viewedRuntime reports one running sandbox until its files were copied twice.
type viewedRuntime struct {
	*openRuntime
	id     string
	copies int
}

func (v *viewedRuntime) List(context.Context, bool) ([]runtime.SandboxInfo, error) {
	if v.copies > 1 {
		return nil, nil
	}
	return []runtime.SandboxInfo{{SessionID: v.id}}, nil
}

func (v *viewedRuntime) CopyOut(ctx context.Context, id string, w io.Writer) error {
	v.copies++
	return v.openRuntime.CopyOut(ctx, id, w)
}

func TestViewShowsTheRunningSandbox(t *testing.T) {
	b := newBackground(t)
	if res := b.execute(t, "", "view"); res.err == nil || !strings.Contains(res.err.Error(), "agentopo diff") {
		t.Errorf("view without a sandbox = %v, want a hint", res.err)
	}
	id := sessionOf(t, b.execute(t, "", "open"))

	b.view = &viewedRuntime{openRuntime: b.rt, id: id}
	res := b.execute(t, "", "view")
	folder := strings.TrimSpace(res.stdout)
	if res.err != nil || filepath.Dir(folder) != filepath.Join(b.stateDir, "views", id) {
		t.Fatalf("view = %v, stdout %q:\n%s", res.err, res.stdout, res.stderr)
	}
	if _, err := os.Stat(filepath.Join(folder, "made.txt")); err != nil {
		t.Errorf("the view lacks a file: %v", err)
	}
	for _, want := range []string{"all 1 files", "do NOT mark it as trusted", "agentopo diff " + id} {
		if !strings.Contains(res.stderr, want) {
			t.Errorf("stderr missing %q:\n%s", want, res.stderr)
		}
	}
	if res := b.execute(t, "", "view", "cafebabe"); res.err == nil {
		t.Error("view of an unknown session = nil, want an error")
	}
}
