// Package daemon keeps sandboxes open in a background process and lets the user's own programs control it.
package daemon

import (
	"errors"
	"time"

	"agentopo/internal/config"
	"agentopo/internal/runtime"
	"agentopo/internal/sandbox"
)

var (
	// ErrNotRunning means that no background process listens.
	ErrNotRunning = errors.New("the background process is not running")
	// ErrNotOpen means that the background process does not have a session.
	ErrNotOpen = errors.New("the background process has no such session")
	// ErrSessionsOpen means that ending the background process would close sandboxes.
	ErrSessionsOpen = errors.New("sandboxes are still open")

	errClosing = errors.New("the background process is ending")
	// errLost means that the background process ended before it looked at a request.
	errLost = errors.New("the background process closed the connection")
)

// OpenRequest opens a new sandbox for SSH clients.
type OpenRequest struct {
	Config config.Config `json:"config"`
	Keep   bool          `json:"keep"`
	// Keys holds API keys by environment variable, because the background process has no keys of its own.
	Keys map[string]string `json:"keys,omitempty"`
}

// ResumeRequest continues an earlier session of SSH clients.
type ResumeRequest struct {
	// Config replaces the session's own configuration when it is set.
	Config *config.Config    `json:"config,omitempty"`
	Keep   bool              `json:"keep"`
	Keys   map[string]string `json:"keys,omitempty"`
}

// Created describes a sandbox that exists but that nobody can enter yet.
type Created struct {
	Runtime string              `json:"runtime"`
	Info    runtime.SandboxInfo `json:"info"`
}

// Status describes the background process.
type Status struct {
	Version  string    `json:"version"`
	PID      int       `json:"pid"`
	Closing  bool      `json:"closing"`
	Sessions []Session `json:"sessions"`
	// Ended lists sandboxes that failed without anybody watching.
	Ended []Ended `json:"ended"`
}

// Session is a sandbox that the background process has open.
type Session struct {
	// ID is empty until the sandbox exists.
	ID        string    `json:"id"`
	Runtime   string    `json:"runtime"`
	Workspace string    `json:"workspace"`
	StartedAt time.Time `json:"started_at"`
	Closing   bool      `json:"closing"`
	// Access is nil until SSH clients can connect.
	Access *sandbox.AccessInfo `json:"access,omitempty"`
}

// Ended tells why a sandbox closed although nobody asked for it.
type Ended struct {
	ID        string    `json:"id"`
	Workspace string    `json:"workspace"`
	EndedAt   time.Time `json:"ended_at"`
	Reason    string    `json:"reason"`
}

// Closed is how a session ended.
type Closed struct {
	Result sandbox.RunResult
	Err    error
}

type shutdownRequest struct {
	Close bool `json:"close"`
}

type shutdownReply struct {
	Closed []outcome `json:"closed"`
}

type errorReply struct {
	Error string `json:"error"`
}

// reply is one line of the answer to a request that opens a sandbox. Exactly one field is set.
type reply struct {
	Progress []byte              `json:"progress,omitempty"`
	Created  *Created            `json:"created,omitempty"`
	Ready    *sandbox.AccessInfo `json:"ready,omitempty"`
	Ended    *outcome            `json:"ended,omitempty"`
}

// outcome is Closed for the socket, which cannot carry errors.
type outcome struct {
	Result  sandbox.RunResult `json:"result"`
	Err     *failure          `json:"error,omitempty"`
	Cleanup *failure          `json:"cleanup_error,omitempty"`
}

type failure struct {
	Text    string `json:"text"`
	Unsaved bool   `json:"unsaved,omitempty"`
}

func newOutcome(res sandbox.RunResult, err error) outcome {
	out := outcome{Result: res, Err: describe(err), Cleanup: describe(res.CleanupErr)}
	out.Result.CleanupErr = nil
	return out
}

func describe(err error) *failure {
	if err == nil {
		return nil
	}
	return &failure{Text: err.Error(), Unsaved: errors.Is(err, sandbox.ErrUnsaved)}
}

func (o outcome) closed() Closed {
	o.Result.CleanupErr = o.Cleanup.restore()
	return Closed{Result: o.Result, Err: o.Err.restore()}
}

func (f *failure) restore() error {
	switch {
	case f == nil:
		return nil
	case f.Unsaved:
		return &remoteError{text: f.Text, cause: sandbox.ErrUnsaved}
	default:
		return &remoteError{text: f.Text}
	}
}

// remoteError keeps the exact text, which already contains the text of its cause.
type remoteError struct {
	text  string
	cause error
}

func (e *remoteError) Error() string { return e.text }

func (e *remoteError) Unwrap() error { return e.cause }
