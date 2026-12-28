package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"time"

	"agentopo/internal/audit"
	"agentopo/internal/config"
	"agentopo/internal/runtime"
	"agentopo/internal/workspace"
)

var (
	// ErrUnsaved means that the agent's changes are still only in the sandbox.
	ErrUnsaved = errors.New("the changes were not saved")
	// ErrAbandoned means that agentopo ended before it could close a sandbox.
	ErrAbandoned = errors.New("agentopo ended without closing the sandbox")
)

// outcome is what a run leaves behind: changes, a log, and files that can continue.
// It needs no running agent, so it also completes a session whose agentopo process was killed.
// The caller holds the session's lock and releases it.
type outcome struct {
	m        *Manager
	stateDir string
	id       string
	saved    *savedSession
	// resumed means that the files come from an earlier run.
	resumed bool
	// keep leaves the files in place, so that Resume can continue with them.
	keep bool
	// attached is true once the agent may have run.
	attached bool
	// began is when the agent started, or zero when this process did not start it.
	began   time.Time
	started time.Time
	// baseline is nil until the sandbox has the workspace.
	baseline *workspace.Baseline
	// log is nil when nothing is recorded.
	log    *audit.Writer
	result RunResult
}

// salvage saves the changes of a session that agentopo could not close, and leaves it ready to continue.
func (m *Manager) salvage(ctx context.Context, stateDir string, saved *savedSession) error {
	base, err := saved.baseline()
	if err != nil {
		return err
	}
	o := &outcome{
		m: m, stateDir: stateDir, id: saved.id, saved: saved, baseline: base,
		resumed: true, keep: true, attached: true, started: time.Now(), result: RunResult{SessionID: saved.id, ExitCode: 1},
	}
	err = m.rt.Stop(ctx, saved.id)
	if errors.Is(err, runtime.ErrNotFound) {
		// Files can only be read through a container, which never starts here.
		spec := saved.spec()
		spec.Command, spec.NetworkEgress, spec.Resume = []string{"true"}, config.NetworkEgressNone, true
		_, err = m.rt.Create(ctx, spec)
	}
	if err != nil {
		return err
	}
	if saved.Config.FS.Audit {
		if err := o.continueLog(); err != nil {
			return err
		}
	}
	collectErr := o.collect(ctx)
	return errors.Join(o.closeLog(ErrAbandoned), o.settle(ctx, collectErr))
}

// collect stops the sandbox and saves its changes. It does nothing when the agent never ran.
func (o *outcome) collect(ctx context.Context) error {
	if o.baseline == nil || !o.attached {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, collectTimeout)
	defer cancel()
	// The files must not change while they are read, and removal would follow anyway.
	if err := o.m.rt.Stop(ctx, o.id); err != nil {
		return err
	}
	dir, err := workspace.ResultDir(o.stateDir, o.id)
	if err != nil {
		return err
	}

	in, out := io.Pipe()
	copied := make(chan error, 1)
	go func() {
		err := o.m.rt.CopyOut(ctx, o.id, out)
		out.CloseWithError(err)
		copied <- err
	}()
	changes, err := workspace.Collect(ctx, in, o.baseline, o.saved.Config.Workspace.Host, dir, workspace.DefaultLimits())
	if err == nil {
		// Engines pad the archive after its end marker.
		_, err = io.Copy(io.Discard, in)
	}
	_ = in.CloseWithError(errors.New("collecting stopped"))
	if copyErr := <-copied; err == nil {
		err = copyErr
	}
	if err == nil {
		o.result.Changes = changes
	}
	return err
}

// continueLog continues the log of an earlier run, or starts one when the user has deleted it.
func (o *outcome) continueLog() error {
	store := audit.NewStore(o.stateDir)
	log, err := store.Reopen(o.id)
	if errors.Is(err, fs.ErrNotExist) {
		log, err = store.Create(o.id)
	}
	if err != nil {
		return err
	}
	o.log, o.result.Recorded = log, true
	return nil
}

// closeLog records the changes and how the run ended.
func (o *outcome) closeLog(runErr error) error {
	if o.log == nil {
		return nil
	}
	if o.result.SessionID == "" && !o.resumed {
		// The sandbox never existed, so there is nothing worth keeping.
		o.result.Recorded = false
		return errors.Join(o.log.Close(), audit.NewStore(o.stateDir).Delete(o.id))
	}
	errs := []error{o.recordChanges()}
	if errors.Is(runErr, ErrMonitoringLost) {
		errs = append(errs, o.log.Append(audit.Event{Time: time.Now().UTC(), Kind: audit.KindGap, Reason: audit.GapMonitorLost}))
	}
	end := audit.ResultSuccess
	switch {
	case runErr != nil:
		end = audit.ResultError
	case o.result.ExitCode != 0:
		end = audit.ResultFailure
	default:
	}
	duration := time.Since(o.started).Milliseconds()
	errs = append(errs, o.log.Append(audit.Event{
		Time: time.Now().UTC(), Kind: audit.KindSessionEnd, ExitCode: &o.result.ExitCode, DurationMS: &duration, Result: end,
	}), o.log.Close())
	return errors.Join(errs...)
}

func (o *outcome) recordChanges() error {
	for _, change := range o.result.Changes.Changes {
		e := audit.Event{
			Time: time.Now().UTC(), Kind: audit.KindFileChange, Change: audit.Change(change.Kind),
			SizeBefore: change.SizeBefore, SizeAfter: change.SizeAfter,
		}
		e.SetPath(path.Join(o.saved.Config.Workspace.Container, change.Path))
		if e.PathUnknown {
			continue
		}
		if err := o.log.Append(e); err != nil {
			return fmt.Errorf("record changes: %w", err)
		}
	}
	return nil
}

// settle keeps the sandbox's files or deletes them. It never deletes work that was not saved.
func (o *outcome) settle(ctx context.Context, collectErr error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
	defer cancel()
	if collectErr != nil {
		return fmt.Errorf("%w, so sandbox %s was kept; try `agentopo stop %s` later: %w", ErrUnsaved, o.id, o.id, collectErr)
	}
	// Work of an earlier run must survive a failed start.
	if (o.attached && o.keep) || (!o.attached && o.resumed) {
		if o.attached {
			o.saved.Unsaved = false
			if !o.began.IsZero() {
				o.saved.LastRun = time.Since(o.began)
			}
			if err := o.saved.save(); err != nil {
				return err
			}
		}
		o.result.Resumable = true
		if err := o.m.rt.Release(ctx, o.id); err != nil {
			return fmt.Errorf("sandbox %s was not cleaned up: %w", o.id, err)
		}
		return nil
	}
	if err := o.m.rt.Remove(ctx, o.id, true); err != nil && !errors.Is(err, runtime.ErrNotFound) {
		return fmt.Errorf("sandbox %s was not removed: %w", o.id, err)
	}
	return errors.Join(o.saved.delete(), discardView(o.stateDir, o.id))
}
