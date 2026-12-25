package sentinel

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"agentopo/internal/audit"
	"agentopo/internal/pathrule"
)

// Linux values, spelled out so the package also builds and tests on other systems.
const (
	atFDCWD = -100

	oAccMode = 0x3
	oCreat   = 0x40
	oTrunc   = 0x200

	ePerm   = 1
	eNoEnt  = 2
	eAccess = 13
)

// Request asks for the events of one container, and tells sentinel how to classify its paths.
type Request struct {
	Container string   `json:"container"`
	Workspace string   `json:"workspace"`
	Home      string   `json:"home"`
	DenyRead  []string `json:"deny_read,omitempty"`
	// After is the last src_seq the host already has.
	After uint64 `json:"after,omitempty"`
	// Resume marks a reconnect. A restarted sentinel must refuse it, because it no longer sees the sandbox.
	Resume bool `json:"resume,omitempty"`
}

type translator struct {
	workspace string
	home      string
	rules     pathrule.Rules
	untyped   map[uint64]audit.Op
	opened    *descriptors
}

func newTranslator(req Request, arch string) (translator, error) {
	if req.Container == "" {
		return translator{}, errors.New("container is required")
	}
	for name, dir := range map[string]string{"workspace": req.Workspace, "home": req.Home} {
		if !path.IsAbs(dir) || path.Clean(dir) != dir || dir == "/" {
			return translator{}, fmt.Errorf("%s must be a clean absolute path, got %q", name, dir)
		}
	}
	rules, err := pathrule.Compile(req.DenyRead)
	if err != nil {
		return translator{}, fmt.Errorf("deny_read: %w", err)
	}
	untyped, err := untypedCalls(arch)
	if err != nil {
		return translator{}, err
	}
	return translator{workspace: req.Workspace, home: req.Home, rules: rules, untyped: untyped, opened: &descriptors{}}, nil
}

// event converts a trace record, or returns false when the record carries nothing to report.
func (t translator) event(r record) (audit.Event, bool) {
	switch r.msgType {
	case msgSentryExec:
		return audit.Event{Time: r.time, Kind: audit.KindProcessExec, PID: r.pid, PPID: r.ppid, Exe: shorten(r.path)}, r.path != ""
	case msgSyscallOpen:
		e := newAccess(r, openOp(r.flags))
		resolved, rest, known := t.opened.follow(r, absolute(r))
		e.SetPath(resolved)
		if known {
			t.classify(&e)
		} else if !e.PathUnknown {
			e.Zone = audit.ZoneUnknown
			e.Rule, e.Sensitive = t.rules.Match(rest)
		}
		if r.errno == 0 {
			t.opened.forget(r.pid, r.result)
			if known && resolved != "" {
				t.opened.remember(r.pid, r.result, resolved)
			}
		}
		return e, true
	case msgSyscallRaw:
		op, ok := t.untyped[r.sysno]
		if !ok {
			return audit.Event{}, false
		}
		if op == audit.OpOpen && r.errno == 0 {
			t.opened.forget(r.pid, r.result)
		}
		e := newAccess(r, op)
		e.SetPath("")
		return e, true
	default:
		return audit.Event{}, false
	}
}

func newAccess(r record, op audit.Op) audit.Event {
	return audit.Event{
		Time: r.time, LastTime: r.time, Kind: audit.KindFileAccess, Op: op, Outcome: outcome(r.errno),
		PID: r.pid, Process: shorten(r.process), Count: 1,
	}
}

func openOp(flags uint64) audit.Op {
	if flags&oAccMode != 0 || flags&(oCreat|oTrunc) != 0 {
		return audit.OpWrite
	}
	return audit.OpRead
}

func outcome(errno uint64) audit.Outcome {
	switch errno {
	case 0:
		return audit.OutcomeOK
	case eNoEnt:
		return audit.OutcomeNotFound
	case ePerm, eAccess:
		return audit.OutcomeDenied
	default:
		return audit.OutcomeError
	}
}

// absolute adds the folder that a relative path starts from. It returns "" when that folder is unknown.
func absolute(r record) string {
	if r.path == "" || path.IsAbs(r.path) {
		return r.path
	}
	base := r.cwd
	if r.dirFD != atFDCWD && r.dirPath != "" {
		base = r.dirPath
	}
	if !path.IsAbs(base) {
		return ""
	}
	return base + "/" + r.path
}

func cleanNonEmpty(p string) string {
	if p == "" {
		return ""
	}
	return path.Clean(p)
}

// classify sets the zone and checks deny rules, which apply below the workspace and home only.
func (t translator) classify(e *audit.Event) {
	if e.PathUnknown {
		return
	}
	full := e.Path
	if e.PathRaw != nil {
		full = string(e.PathRaw)
	}
	rel, inside := below(full, t.workspace)
	switch {
	case inside:
		e.Zone = audit.ZoneWorkspace
	default:
		if rel, inside = below(full, t.home); inside {
			e.Zone = audit.ZoneHome
			break
		}
		e.Zone = audit.ZoneSystem
		for _, dir := range []string{"/tmp", "/var/tmp", "/dev/shm"} {
			if _, ok := below(full, dir); ok {
				e.Zone = audit.ZoneTemp
			}
		}
		return
	}
	e.Rule, e.Sensitive = t.rules.Match(rel)
}

func below(full, dir string) (string, bool) {
	if full == dir {
		return ".", true
	}
	return strings.CutPrefix(full, dir+"/")
}

// shorten keeps names from the sandbox within the event format's limit.
func shorten(s string) string {
	const limit = audit.MaxText / 4
	return s[:min(len(s), limit)]
}
