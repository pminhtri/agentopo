package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"agentopo/internal/audit"
	"agentopo/internal/sentinel"
)

const (
	// monitorStart is how long sentinel may take to accept a sandbox before the run is given up.
	monitorStart = 20 * time.Second
	// monitorRecovery is how long an agent may keep running while a lost event stream is reopened.
	monitorRecovery = 5 * time.Second
	monitorRetry    = 250 * time.Millisecond
)

var (
	// ErrMonitoringLost means the sandbox was stopped because its activity could no longer be recorded.
	ErrMonitoringLost = errors.New("monitoring was lost, so the sandbox was stopped")
	errUnrecordable   = errors.New("cannot record events")
	errNoAnswer       = errors.New("sentinel did not answer")
)

// recorder copies the events of one sandbox from the monitor into the session's log.
type recorder struct {
	monitor Monitor
	log     *audit.Writer
	request sentinel.Request

	ready chan struct{}
	// done receives nil after a complete stream, or the reason why monitoring ended early.
	done chan error
	// stop ends recording and returns when nothing writes to the log anymore.
	stop func()
	// died is set before done when the sandbox vanished without its first process ending.
	died bool
}

func startRecorder(ctx context.Context, monitor Monitor, log *audit.Writer, req sentinel.Request) *recorder {
	ctx, cancel := context.WithCancel(ctx)
	r := &recorder{monitor: monitor, log: log, request: req, ready: make(chan struct{}), done: make(chan error, 1)}
	ended := make(chan struct{})
	r.stop = func() {
		cancel()
		<-ended
	}
	go func() {
		defer close(ended)
		r.done <- r.run(ctx)
	}()
	return r
}

// awaitReady returns once every action of the sandbox will be recorded.
func (r *recorder) awaitReady(ctx context.Context) error {
	timeout := time.NewTimer(monitorStart)
	defer timeout.Stop()
	select {
	case <-r.ready:
		return nil
	case err := <-r.done:
		select {
		case <-r.ready:
			// Both happened at once. Whoever guards the sandbox decides what the end of the stream means.
			r.done <- err
			return nil
		default:
			return fmt.Errorf("start monitoring: %w", err)
		}
	case <-timeout.C:
		return fmt.Errorf("start monitoring: %w", errNoAnswer)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *recorder) run(ctx context.Context) error {
	var lostAt time.Time
	for started := false; ; {
		limit := monitorStart
		if started {
			limit = monitorRecovery - time.Since(lostAt)
		}
		connected, err := r.stream(ctx, started, limit)
		started = started || connected
		if err == nil || ctx.Err() != nil || !started || errors.Is(err, errUnrecordable) {
			return err
		}
		if connected || lostAt.IsZero() {
			lostAt = time.Now()
		}
		if time.Since(lostAt) >= monitorRecovery {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(monitorRetry):
		}
	}
}

// stream follows one connection to the monitor and reports whether it was accepted within the limit.
func (r *recorder) stream(ctx context.Context, resumed bool, limit time.Duration) (connected bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	req := r.request
	req.After, req.Resume = r.log.LastSourceSeq(), resumed
	in, out := io.Pipe()
	go func() { out.CloseWithError(r.monitor.Watch(ctx, req, out)) }()
	// Ends Watch when the events cannot be used.
	defer func() { _ = in.CloseWithError(errUnrecordable) }()

	// Without a limit, a monitor that hangs would leave the agent running unrecorded.
	overdue := time.AfterFunc(limit, func() { _ = in.CloseWithError(errNoAnswer) })
	err = sentinel.AwaitReady(in)
	if !overdue.Stop() {
		return false, errNoAnswer
	}
	if err != nil {
		return false, err
	}
	if !resumed {
		close(r.ready)
	}
	dec := audit.NewSourceDecoder(in)
	for {
		e, err := dec.Next()
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		if errors.Is(err, audit.ErrMalformed) {
			return true, fmt.Errorf("%w: %w", errUnrecordable, err)
		}
		if err != nil {
			return true, err
		}
		if e.Reason == audit.GapSandboxDied {
			r.died = true
		}
		if err := r.log.Append(e); err != nil {
			return true, fmt.Errorf("%w: %w", errUnrecordable, err)
		}
	}
}
