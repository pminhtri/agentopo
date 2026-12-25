// Package audit defines session events and stores them on the host.
package audit

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// SchemaVersion is the event format written by this version of agentopo.
const SchemaVersion = 1

const (
	// MaxText is the longest accepted text field in bytes.
	MaxText = 8 << 10
	// MaxLine is the longest accepted encoded event in bytes; JSON escapes can grow text sixfold.
	MaxLine = 256 << 10

	// Replacing invalid bytes at most doubles a path, so the readable form still fits in MaxText.
	maxRawPath = MaxText / 2
)

// ErrMalformed marks input that is not a valid event.
var ErrMalformed = errors.New("malformed audit event")

// Kind names what an event describes.
type Kind string

const (
	KindSessionStart Kind = "session.start"
	KindProcessExec  Kind = "process.exec"
	KindFileAccess   Kind = "file.access"
	KindFileChange   Kind = "file.change"
	KindNetConnect   Kind = "net.connect"
	KindGap          Kind = "audit.gap"
	KindSessionEnd   Kind = "session.end"
)

// Op is the attempted file operation.
type Op string

const (
	// OpOpen is an open whose read or write mode is unknown.
	OpOpen   Op = "open"
	OpRead   Op = "read"
	OpWrite  Op = "write"
	OpDelete Op = "delete"
	OpRename Op = "rename"
)

// Zone is the broad location of a path inside the sandbox.
type Zone string

const (
	ZoneWorkspace Zone = "workspace"
	ZoneHome      Zone = "home"
	ZoneTemp      Zone = "temp"
	ZoneSystem    Zone = "system"
	// ZoneUnknown means that the path names a file through a link whose target was not seen.
	ZoneUnknown Zone = "unknown"
)

// Outcome is the result of a file operation.
type Outcome string

const (
	OutcomeOK       Outcome = "ok"
	OutcomeNotFound Outcome = "not_found"
	OutcomeDenied   Outcome = "denied"
	OutcomeError    Outcome = "error"
)

// Change is how a workspace file differs from its baseline.
type Change string

const (
	ChangeCreated  Change = "created"
	ChangeModified Change = "modified"
	ChangeDeleted  Change = "deleted"
)

// Coverage tells whether the agent could have stopped the collector.
type Coverage string

const (
	CoverageFull    Coverage = "full"
	CoverageReduced Coverage = "reduced"
)

// Result is how a session ended.
type Result string

const (
	ResultSuccess Result = "success"
	ResultFailure Result = "failure"
	ResultError   Result = "error"
)

// GapReason explains why events are missing.
type GapReason string

const (
	// GapBufferFull means sentinel discarded events that the host had not read.
	GapBufferFull GapReason = "buffer_full"
	// GapSourceDropped means gVisor discarded events before sentinel saw them.
	GapSourceDropped GapReason = "source_dropped"
	// GapSourceError means sentinel stopped reading because the source misbehaved.
	GapSourceError GapReason = "source_error"
	// GapSandboxDied means the sandbox vanished before its first process ended.
	GapSandboxDied GapReason = "sandbox_died"
	// GapMonitorLost means the host lost contact with sentinel and stopped the sandbox.
	GapMonitorLost GapReason = "monitor_lost"
	// GapProxyLost means the egress proxy stopped early, which also closed the sandbox's network.
	GapProxyLost GapReason = "proxy_lost"
	// GapSequence means the host noticed missing sequence numbers.
	GapSequence GapReason = "sequence"
	// GapSizeLimit means the session's log reached its size limit.
	GapSizeLimit GapReason = "size_limit"
)

// Event is one audit record. Paths and process names are reported by the sandbox and prove nothing on their own.
type Event struct {
	V       int       `json:"v"`
	Session string    `json:"session,omitempty"`
	Seq     uint64    `json:"seq,omitempty"`
	SrcSeq  uint64    `json:"src_seq,omitempty"`
	Time    time.Time `json:"time"`
	Kind    Kind      `json:"kind"`

	Agent     string   `json:"agent,omitempty"`
	Image     string   `json:"image,omitempty"`
	Isolation string   `json:"isolation,omitempty"`
	Coverage  Coverage `json:"coverage,omitempty"`

	PID     uint32 `json:"pid,omitempty"`
	PPID    uint32 `json:"ppid,omitempty"`
	Exe     string `json:"exe,omitempty"`
	Process string `json:"process,omitempty"`

	Op   Op     `json:"op,omitempty"`
	Path string `json:"path,omitempty"`
	// PathRaw holds the exact bytes when Path is not valid UTF-8.
	PathRaw []byte `json:"path_raw,omitempty"`
	// PathUnknown marks an operation whose path the source did not report.
	PathUnknown bool      `json:"path_unknown,omitempty"`
	Zone        Zone      `json:"zone,omitempty"`
	Outcome     Outcome   `json:"outcome,omitempty"`
	Count       uint64    `json:"count,omitempty"`
	LastTime    time.Time `json:"last_time,omitzero"`
	Sensitive   bool      `json:"sensitive,omitempty"`
	Rule        string    `json:"rule,omitempty"`

	// Host and Port are what the sandbox asked for; Detail explains a refusal.
	Host   string `json:"host,omitempty"`
	Port   string `json:"port,omitempty"`
	Detail string `json:"detail,omitempty"`

	Change     Change `json:"change,omitempty"`
	SizeBefore *int64 `json:"size_before,omitempty"`
	SizeAfter  *int64 `json:"size_after,omitempty"`

	Lost   uint64    `json:"lost,omitempty"`
	Reason GapReason `json:"reason,omitempty"`

	ExitCode   *int   `json:"exit_code,omitempty"`
	DurationMS *int64 `json:"duration_ms,omitempty"`
	Result     Result `json:"result,omitempty"`
}

// SetPath records a path, or marks it unknown when it is empty or too long to keep.
func (e *Event) SetPath(raw string) {
	e.Path, e.PathRaw, e.PathUnknown = "", nil, false
	switch {
	case raw == "" || len(raw) > maxRawPath:
		e.PathUnknown = true
	case utf8.ValidString(raw):
		e.Path = raw
	default:
		e.Path = strings.ToValidUTF8(raw, string(utf8.RuneError))
		e.PathRaw = []byte(raw)
	}
}

// EncodeSource validates an event that has not reached the host yet and returns it as one line.
func EncodeSource(e Event) ([]byte, error) {
	e.V = SchemaVersion
	return encode(e, Event.validateSource)
}

// EncodeProxy validates a decision of the egress proxy and returns it as one line.
func EncodeProxy(e Event) ([]byte, error) {
	e.V = SchemaVersion
	return encode(e, Event.validateProxy)
}

func encode(e Event, check func(Event) error) ([]byte, error) {
	if err := check(e); err != nil {
		return nil, err
	}
	line, err := json.Marshal(e)
	if err != nil {
		return nil, fmt.Errorf("encode audit event: %w", err)
	}
	if len(line) >= MaxLine {
		return nil, malformed("event is longer than %d bytes", MaxLine)
	}
	return append(line, '\n'), nil
}

func malformed(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrMalformed, fmt.Sprintf(format, args...))
}

// validateSource accepts only what sentinel may report; the host adds session and sequence itself.
func (e Event) validateSource() error {
	switch e.Kind {
	case KindProcessExec, KindFileAccess, KindGap:
	default:
		return malformed("kind %q cannot come from the sandbox", e.Kind)
	}
	if e.Session != "" || e.Seq != 0 {
		return malformed("session and seq are set by the host")
	}
	if e.SrcSeq == 0 {
		return malformed("src_seq is missing")
	}
	return e.validateContent()
}

// validateProxy accepts only what an egress proxy may report.
func (e Event) validateProxy() error {
	if e.Kind != KindNetConnect {
		return malformed("kind %q cannot come from the egress proxy", e.Kind)
	}
	if e.Session != "" || e.Seq != 0 || e.SrcSeq != 0 {
		return malformed("session and sequence numbers are set by the host")
	}
	return e.validateContent()
}

func (e Event) validateStored() error {
	if e.Session == "" || e.Seq == 0 {
		return malformed("session or seq is missing")
	}
	return e.validateContent()
}

func (e Event) validateContent() error {
	if e.V != SchemaVersion {
		return malformed("unsupported version %d", e.V)
	}
	if e.Time.IsZero() {
		return malformed("time is missing")
	}
	for _, text := range []string{
		e.Session, e.Agent, e.Image, e.Isolation, e.Exe, e.Process, e.Path, string(e.PathRaw), e.Rule, e.Host, e.Port, e.Detail,
	} {
		if len(text) > MaxText {
			return malformed("text is longer than %d bytes", MaxText)
		}
	}

	rest := e
	rest.V, rest.Session, rest.Seq, rest.SrcSeq, rest.Time, rest.Kind = 0, "", 0, 0, time.Time{}, ""
	if err := rest.takeFields(e.Kind); err != nil {
		return err
	}
	if !reflect.ValueOf(rest).IsZero() {
		return malformed("unexpected fields for kind %q", e.Kind)
	}
	return nil
}

// takeFields checks and clears the fields that belong to kind, so anything left over is unexpected.
func (e *Event) takeFields(kind Kind) error {
	switch kind {
	case KindSessionStart:
		if e.Agent == "" || !slices.Contains([]Coverage{CoverageFull, CoverageReduced}, e.Coverage) {
			return malformed("invalid session start")
		}
		e.Agent, e.Image, e.Isolation, e.Coverage = "", "", "", ""
	case KindProcessExec:
		if e.Exe == "" {
			return malformed("exe is missing")
		}
		e.PID, e.PPID, e.Exe = 0, 0, ""
	case KindFileAccess:
		return e.takeFileAccess()
	case KindNetConnect:
		if !slices.Contains([]Outcome{OutcomeOK, OutcomeDenied, OutcomeError}, e.Outcome) || e.Count == 0 || e.LastTime.IsZero() {
			return malformed("invalid connection")
		}
		e.Host, e.Port, e.Detail, e.Outcome, e.Count, e.LastTime = "", "", "", "", 0, time.Time{}
	case KindFileChange:
		if e.Path == "" || !slices.Contains([]Change{ChangeCreated, ChangeModified, ChangeDeleted}, e.Change) {
			return malformed("invalid file change")
		}
		e.Path, e.PathRaw, e.Change, e.SizeBefore, e.SizeAfter = "", nil, "", nil, nil
	case KindGap:
		counted := []GapReason{GapBufferFull, GapSourceDropped, GapSequence, GapSizeLimit}
		// Nobody knows how much is missing after these.
		uncounted := []GapReason{GapSourceError, GapSandboxDied, GapMonitorLost, GapProxyLost}
		if !slices.Contains(uncounted, e.Reason) && (!slices.Contains(counted, e.Reason) || e.Lost == 0) {
			return malformed("invalid gap")
		}
		e.Lost, e.Reason = 0, ""
	case KindSessionEnd:
		if !slices.Contains([]Result{ResultSuccess, ResultFailure, ResultError}, e.Result) {
			return malformed("invalid session end")
		}
		e.ExitCode, e.DurationMS, e.Result = nil, nil, ""
	default:
		return malformed("unknown kind %q", kind)
	}
	return nil
}

func (e *Event) takeFileAccess() error {
	switch {
	case !slices.Contains([]Op{OpOpen, OpRead, OpWrite, OpDelete, OpRename}, e.Op):
		return malformed("unknown op %q", e.Op)
	case !slices.Contains([]Outcome{OutcomeOK, OutcomeNotFound, OutcomeDenied, OutcomeError}, e.Outcome):
		return malformed("unknown outcome %q", e.Outcome)
	case e.PathUnknown && (e.Path != "" || e.PathRaw != nil || e.Zone != "" || e.Sensitive):
		return malformed("an unknown path cannot have a value")
	case !e.PathUnknown && e.Path == "":
		return malformed("path is missing but not marked unknown")
	case !e.PathUnknown && !slices.Contains([]Zone{ZoneWorkspace, ZoneHome, ZoneTemp, ZoneSystem, ZoneUnknown}, e.Zone):
		return malformed("unknown zone %q", e.Zone)
	case e.Sensitive != (e.Rule != ""):
		return malformed("sensitive and rule must be set together")
	case e.Count == 0 || e.LastTime.IsZero():
		return malformed("count or last_time is missing")
	}
	e.Op, e.Outcome, e.Path, e.PathRaw, e.PathUnknown, e.Zone = "", "", "", nil, false, ""
	e.PID, e.Process, e.Count, e.LastTime, e.Sensitive, e.Rule = 0, "", 0, time.Time{}, false, ""
	return nil
}
