package oci

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"agentopo/internal/runtime"
)

// inspectedNetwork covers Docker (`Internal`, `IPAM.Config`) and Podman (`internal`, `subnets`).
type inspectedNetwork struct {
	Internal bool `json:"Internal"`
	IPAM     struct {
		Config []inspectedSubnet `json:"Config"`
	} `json:"IPAM"`
	Subnets []inspectedSubnet `json:"subnets"`
}

type inspectedSubnet struct {
	Gateway string `json:"Gateway"`
}

// withoutGateway is false when no subnet is reported, because that proves nothing.
func (n inspectedNetwork) withoutGateway() bool {
	subnets := slices.Concat(n.IPAM.Config, n.Subnets)
	return len(subnets) > 0 && !slices.ContainsFunc(subnets, func(s inspectedSubnet) bool { return s.Gateway != "" })
}

type inspectedContainer struct {
	ID      string          `json:"Id"`
	Name    string          `json:"Name"`
	Created string          `json:"Created"`
	State   inspectedState  `json:"State"`
	Config  inspectedConfig `json:"Config"`

	HostConfig inspectedHostConfig `json:"HostConfig"`
	Mounts     []struct {
		Type        string `json:"Type"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
	} `json:"Mounts"`

	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress string `json:"IPAddress"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

type inspectedHostConfig struct {
	Runtime    string `json:"Runtime"`
	Memory     int64  `json:"Memory"`
	MemorySwap int64  `json:"MemorySwap"`
	NanoCPUs   int64  `json:"NanoCpus"`
	PIDsLimit  *int64 `json:"PidsLimit"`

	Privileged bool              `json:"Privileged"`
	CapAdd     []string          `json:"CapAdd"`
	Devices    []json.RawMessage `json:"Devices"`
	PidMode    string            `json:"PidMode"`
	IpcMode    string            `json:"IpcMode"`
	UTSMode    string            `json:"UTSMode"`
}

// checkIsolation finds what nobody asked for. An engine's own configuration can add it to every container.
func (c inspectedContainer) checkIsolation(network string) error {
	host := c.HostConfig
	switch {
	case host.Privileged:
		return errors.New("the container is privileged")
	case len(host.CapAdd) > 0:
		return fmt.Errorf("the container has extra capabilities: %q", host.CapAdd)
	case len(host.Devices) > 0:
		return errors.New("the container has devices of the host")
	default:
	}
	for _, mode := range []string{host.PidMode, host.IpcMode, host.UTSMode} {
		if mode == "host" || strings.HasPrefix(mode, "container:") {
			return fmt.Errorf("the container shares a namespace (%q)", mode)
		}
	}
	for _, mount := range c.Mounts {
		if mount.Type != "volume" {
			return fmt.Errorf("%q is mounted at %q", mount.Source, mount.Destination)
		}
	}
	for name := range c.NetworkSettings.Networks {
		if name != network {
			return fmt.Errorf("the container is also connected to the network %q", name)
		}
	}
	return nil
}

func (l inspectedHostConfig) checkLimits(wantPIDs int64) error {
	switch {
	case l.Memory <= 0:
		return errors.New("memory is unlimited")
	case l.MemorySwap != l.Memory:
		// Docker reports -1 when its cgroup lacks swap accounting.
		return errors.New("swap is not limited, so the sandbox could exceed its memory limit")
	case l.NanoCPUs <= 0:
		return errors.New("CPU is unlimited")
	case l.PIDsLimit == nil || *l.PIDsLimit != wantPIDs:
		return errors.New("process count is not limited as requested")
	default:
		return nil
	}
}

type inspectedState struct {
	Status    string `json:"Status"`
	ExitCode  int    `json:"ExitCode"`
	Error     string `json:"Error"`
	StartedAt string `json:"StartedAt"`
}

type inspectedConfig struct {
	Image  string            `json:"Image"`
	User   string            `json:"User"`
	Labels map[string]string `json:"Labels"`
}

// statsPayload supports both Docker (`CPUPerc`, `MemUsage`, `MemPerc`, `PIDs`)
// and Podman (`cpu_percent`, `mem_usage`, `mem_percent`, `pids`) JSON outputs.
type statsPayload struct {
	CPUPerc    flexString `json:"CPUPerc"`
	CPUPercent flexString `json:"cpu_percent"`
	MemUsage   flexString `json:"MemUsage"`
	MemUsagePM flexString `json:"mem_usage"`
	MemPerc    flexString `json:"MemPerc"`
	MemPercPM  flexString `json:"mem_percent"`
	PIDs       flexString `json:"PIDs"`
	PIDsPM     flexString `json:"pids"`
}

// flexString unmarshals either a JSON string ("5") or a JSON number (5) into a string.
type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		*f = flexString(s)
		return nil
	}
	*f = flexString(trimmed)
	return nil
}

func (c inspectedContainer) cleanName() string {
	return strings.TrimPrefix(c.Name, "/")
}

func (c inspectedContainer) sessionID() string {
	if id := c.Config.Labels[LabelSessionID]; id != "" {
		return id
	}
	name := c.cleanName()
	if after, ok := strings.CutPrefix(name, runtime.ContainerPrefix); ok {
		return after
	}
	return shortID(c.ID)
}

func (c inspectedContainer) toSandboxInfo(now time.Time) runtime.SandboxInfo {
	labels := c.Config.Labels
	createdAt := parseTimestamp(labels[LabelCreatedAt])
	if createdAt.IsZero() {
		createdAt = parseTimestamp(c.Created)
	}

	return runtime.SandboxInfo{
		SessionID:          c.sessionID(),
		ContainerID:        c.ID,
		ContainerName:      c.cleanName(),
		Image:              c.Config.Image,
		State:              mapContainerState(c.State.Status),
		Status:             formatHumanStatus(c.State, now),
		ExitCode:           c.State.ExitCode,
		WorkspaceHost:      labels[LabelWorkspaceHost],
		WorkspaceContainer: labels[LabelWorkspaceContainer],
		NetworkEgress:      labels[LabelNetworkEgress],
		CreatedAt:          createdAt,
	}
}

// decodeObjects accepts both a JSON array and a stream of JSON objects, since engines and versions differ.
func decodeObjects[T any](raw []byte) ([]T, error) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.HasPrefix(trimmed, []byte("[")) {
		var items []T
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, err
		}
		return items, nil
	}

	var items []T
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	for {
		var item T
		if err := dec.Decode(&item); err != nil {
			if errors.Is(err, io.EOF) {
				return items, nil
			}
			return nil, err
		}
		items = append(items, item)
	}
}

func parseNetworkInspect(raw []byte) (inspectedNetwork, error) {
	items, err := decodeObjects[inspectedNetwork](raw)
	if err != nil {
		return inspectedNetwork{}, fmt.Errorf("decode network inspect: %w", err)
	}
	if len(items) == 0 {
		return inspectedNetwork{}, errors.New("no network returned by inspect")
	}
	return items[0], nil
}

func parseContainerInspects(raw []byte) ([]inspectedContainer, error) {
	items, err := decodeObjects[inspectedContainer](raw)
	if err != nil {
		return nil, fmt.Errorf("decode container inspect: %w", err)
	}
	return items, nil
}

func parseStatsJSON(raw []byte) (runtime.SandboxStats, error) {
	items, err := decodeObjects[statsPayload](raw)
	if err != nil {
		return runtime.SandboxStats{}, fmt.Errorf("decode stats: %w", err)
	}
	if len(items) == 0 {
		return runtime.SandboxStats{}, errors.New("empty stats output")
	}
	payload := items[0]

	cpuRaw := firstNonEmpty(string(payload.CPUPerc), string(payload.CPUPercent))
	memUsageRaw := firstNonEmpty(string(payload.MemUsage), string(payload.MemUsagePM))
	memPercRaw := firstNonEmpty(string(payload.MemPerc), string(payload.MemPercPM))
	pidsRaw := firstNonEmpty(string(payload.PIDs), string(payload.PIDsPM))

	memUsed, memLimit := parseMemUsagePair(memUsageRaw)
	return runtime.SandboxStats{
		CPUPercent:       parsePercent(cpuRaw),
		MemoryUsageBytes: memUsed,
		MemoryLimitBytes: memLimit,
		MemoryPercent:    parsePercent(memPercRaw),
		PIDs:             parseUint(pidsRaw),
	}, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func parsePercent(s string) float64 {
	cleaned := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "%"))
	if cleaned == "" || cleaned == "--" {
		return 0
	}
	v, err := strconv.ParseFloat(cleaned, 64)
	if err != nil {
		return 0
	}
	return v
}

func parseMemUsagePair(s string) (uint64, uint64) {
	usedStr, limitStr, ok := strings.Cut(s, "/")
	if !ok {
		return 0, 0
	}
	used, err1 := runtime.ParseBytes(usedStr)
	limit, err2 := runtime.ParseBytes(limitStr)
	if err1 != nil {
		used = 0
	}
	if err2 != nil {
		limit = 0
	}
	return used, limit
}

func parseUint(s string) uint64 {
	cleaned := strings.TrimSpace(s)
	if cleaned == "" || cleaned == "--" {
		return 0
	}
	v, err := strconv.ParseUint(cleaned, 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// mapContainerState normalizes engine states; Podman reports "configured" where Docker reports "created".
func mapContainerState(status string) runtime.SandboxState {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "created", "configured":
		return runtime.StateCreated
	case "running":
		return runtime.StateRunning
	case "exited", "dead":
		return runtime.StateExited
	default:
		return runtime.StateUnknown
	}
}

func formatHumanStatus(st inspectedState, now time.Time) string {
	switch mapContainerState(st.Status) {
	case runtime.StateRunning:
		if started := parseTimestamp(st.StartedAt); !started.IsZero() && now.After(started) {
			return "Up " + compactDuration(now.Sub(started))
		}
		return "Up"
	case runtime.StateExited:
		return fmt.Sprintf("Exited (%d)", st.ExitCode)
	case runtime.StateCreated:
		return "Created"
	default:
		if st.Status == "" {
			return "Unknown"
		}
		return st.Status
	}
}

func compactDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", max(int(d.Seconds()), 0))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
}

func parseTimestamp(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "0001-01-01") {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	return time.Time{}
}

func nonEmptyLines(raw []byte) []string {
	var out []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
