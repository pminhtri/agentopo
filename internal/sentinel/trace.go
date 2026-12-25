// Package sentinel collects gVisor trace events outside the sandbox and streams them to the host.
package sentinel

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"agentopo/internal/audit"
)

// untypedCalls returns the system calls that gVisor reports without a path, by number.
func untypedCalls(arch string) (map[uint64]audit.Op, error) {
	switch arch {
	case "amd64":
		return map[uint64]audit.Op{
			76:  audit.OpWrite,  // truncate
			82:  audit.OpRename, // rename
			84:  audit.OpDelete, // rmdir
			87:  audit.OpDelete, // unlink
			263: audit.OpDelete, // unlinkat
			264: audit.OpRename, // renameat
			316: audit.OpRename, // renameat2
			437: audit.OpOpen,   // openat2
		}, nil
	case "arm64":
		return map[uint64]audit.Op{
			35:  audit.OpDelete, // unlinkat
			38:  audit.OpRename, // renameat
			45:  audit.OpWrite,  // truncate
			276: audit.OpRename, // renameat2
			437: audit.OpOpen,   // openat2
		}, nil
	default:
		return nil, fmt.Errorf("unsupported architecture %q", arch)
	}
}

type tracePoint struct {
	Name           string   `json:"name"`
	OptionalFields []string `json:"optional_fields,omitempty"`
	ContextFields  []string `json:"context_fields"`
}

type traceSink struct {
	Name   string         `json:"name"`
	Config map[string]any `json:"config"`
}

type traceSession struct {
	Name   string       `json:"name"`
	Points []tracePoint `json:"points"`
	Sinks  []traceSink  `json:"sinks"`
}

// TraceConfig returns the runsc --pod-init-config content that matches what this version of sentinel reads.
// Setup errors stay fatal, so a sandbox never starts without sentinel.
func TraceConfig(arch, socket string) ([]byte, error) {
	untyped, err := untypedCalls(arch)
	if err != nil {
		return nil, err
	}

	file := []string{"time", "container_id", "group_id", "process_name", "cwd"}
	points := []tracePoint{
		{Name: "container/start", ContextFields: []string{"time", "container_id"}},
		{Name: "sentry/execve", ContextFields: []string{"time", "container_id", "group_id", "parent_thread_group_id"}},
		{Name: "sentry/task_exit", ContextFields: []string{"container_id", "thread_id", "group_id"}},
		{Name: "syscall/openat/exit", OptionalFields: []string{"fd_path"}, ContextFields: file},
	}
	if arch == "amd64" {
		points = append(points,
			tracePoint{Name: "syscall/open/exit", ContextFields: file},
			tracePoint{Name: "syscall/creat/exit", ContextFields: file},
		)
	}
	for _, sysno := range slices.Sorted(maps.Keys(untyped)) {
		points = append(points, tracePoint{Name: fmt.Sprintf("syscall/sysno/%d/exit", sysno), ContextFields: file[:4]})
	}

	config := map[string]traceSession{"trace_session": {
		Name:   "Default",
		Points: points,
		Sinks:  []traceSink{{Name: "remote", Config: map[string]any{"endpoint": socket, "retries": 3}}},
	}}
	out, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode trace config: %w", err)
	}
	return append(out, '\n'), nil
}
