package sandbox

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"agentopo/internal/config"
	"agentopo/internal/runtime"
)

const (
	approvalsDir     = "approvals"
	approvalsVersion = 1
)

// Concession is a setting that protects the user less than the defaults do. A project's file may only ask for it.
type Concession struct {
	Setting string `json:"setting"`
	Value   string `json:"value"`
}

// Effect tells the user what agreeing means.
func (c Concession) Effect() string {
	switch c.Setting {
	case "isolation":
		return "the agent shares the kernel of this machine, and its file activity is not recorded"
	case "fs.audit":
		return "nothing records what the agent does"
	case "fs.deny_read":
		return "files that match these usual patterns for secrets are copied into the sandbox"
	case "network.allow_domains", "network.allow_groups":
		return "the agent can send your files there"
	case "credentials":
		return "the agent can spend money with your key"
	default:
		return "the agent may use more than usual"
	}
}

// approvals is what the user has agreed to for one configuration file.
type approvals struct {
	Version  int          `json:"version"`
	File     string       `json:"file"`
	Approved []Concession `json:"approved"`
}

// NewConcessions returns what a configuration file asks for and the user has not agreed to yet.
// It also reports whether the user has agreed to something in this file before.
func NewConcessions(stateDir, file string, cfg config.Config) (fresh []Concession, known bool, err error) {
	path, name, err := approvalPath(stateDir, file)
	if err != nil {
		return nil, false, err
	}
	saved, err := readApprovals(path, name)
	if err != nil {
		return nil, false, err
	}
	fresh = slices.DeleteFunc(concessions(cfg), func(c Concession) bool { return slices.Contains(saved.Approved, c) })
	return fresh, len(saved.Approved) > 0, nil
}

// Approve remembers that the user agreed to these settings of a configuration file.
func Approve(stateDir, file string, agreed []Concession) error {
	path, name, err := approvalPath(stateDir, file)
	if err != nil {
		return err
	}
	saved, err := readApprovals(path, name)
	if err != nil {
		return err
	}
	for _, c := range agreed {
		if !slices.Contains(saved.Approved, c) {
			saved.Approved = append(saved.Approved, c)
		}
	}
	data, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		return fmt.Errorf("encode approvals: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("save approvals: %w", err)
	}
	temporary := path + "." + rand.Text()
	if err := os.WriteFile(temporary, append(data, '\n'), 0o600); err != nil {
		return errors.Join(fmt.Errorf("save approvals: %w", err), os.Remove(temporary))
	}
	if err := whileShared(func() error { return os.Rename(temporary, path) }); err != nil {
		return errors.Join(fmt.Errorf("save approvals: %w", err), os.Remove(temporary))
	}
	return nil
}

// approvalPath follows links, so that a file is the same one however the user got to it.
func approvalPath(stateDir, file string) (path, name string, err error) {
	if stateDir == "" {
		return "", "", errors.New("state directory is required")
	}
	if name, err = filepath.Abs(file); err == nil {
		name, err = filepath.EvalSymlinks(name)
	}
	if err != nil {
		return "", "", fmt.Errorf("resolve config %q: %w", file, err)
	}
	sum := sha256.Sum256([]byte(name))
	return filepath.Join(stateDir, approvalsDir, hex.EncodeToString(sum[:16])+".json"), name, nil
}

// readApprovals returns no approvals from a damaged record, which only means that the user is asked again.
func readApprovals(path, name string) (approvals, error) {
	none := approvals{Version: approvalsVersion, File: name}
	data, err := os.ReadFile(filepath.Clean(path))
	if errors.Is(err, fs.ErrNotExist) {
		return none, nil
	}
	if err != nil {
		return none, fmt.Errorf("read approvals: %w", err)
	}
	var saved approvals
	if json.Unmarshal(data, &saved) != nil || saved.Version != approvalsVersion || saved.File != name {
		return none, nil //nolint:nilerr // A damaged record counts as no consent.
	}
	return saved, nil
}

// concessions compares a configuration with the defaults. A setting that can weaken a sandbox belongs in here.
func concessions(cfg config.Config) []Concession {
	usual := config.Default()
	var out []Concession
	add := func(setting string, values ...string) {
		for _, value := range values {
			out = append(out, Concession{Setting: setting, Value: value})
		}
	}
	if cfg.Isolation != usual.Isolation {
		add("isolation", string(cfg.Isolation))
	}
	if !cfg.FS.Audit {
		add("fs.audit", "false")
	}
	add("fs.deny_read", slices.DeleteFunc(slices.Clone(usual.FS.DenyRead), func(pattern string) bool {
		return slices.ContainsFunc(cfg.FS.DenyRead, func(own string) bool { return strings.EqualFold(own, pattern) })
	})...)
	if cfg.Network.Egress != config.NetworkEgressNone {
		add("network.allow_groups", cfg.Network.AllowGroups...)
		for _, domain := range cfg.Network.AllowDomains {
			add("network.allow_domains", strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), ".")))
		}
	}
	add("credentials", cfg.Credentials...)
	if cfg.Resources.CPUs > usual.Resources.CPUs {
		add("resources.cpus", strconv.FormatFloat(cfg.Resources.CPUs, 'f', -1, 64))
	}
	if exceeds(cfg.Resources.Memory, usual.Resources.Memory) {
		add("resources.memory", cfg.Resources.Memory)
	}
	if cfg.Resources.PIDsLimit > usual.Resources.PIDsLimit {
		add("resources.pids_limit", strconv.FormatInt(cfg.Resources.PIDsLimit, 10))
	}
	if cfg.Resources.Disk != "" && exceeds(cfg.Resources.Disk, usual.Resources.Disk) {
		add("resources.disk", cfg.Resources.Disk)
	}
	return out
}

// exceeds treats a size that it cannot read as too large.
func exceeds(size, usual string) bool {
	bytes, err := runtime.ParseBytes(size)
	limit, limitErr := runtime.ParseBytes(usual)
	return err != nil || limitErr != nil || bytes > limit
}
