package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"agentopo/internal/pathrule"
)

const (
	// DefaultFilename is the default configuration file name in a project root.
	DefaultFilename = "agentopo.yaml"
	// CurrentVersion is the supported schema version.
	CurrentVersion = "v1alpha1"
	// DefaultDisk also applies to sessions that were saved without a limit.
	DefaultDisk = "20g"
	// WorkbenchImage stands for the image that agentopo builds itself, with common tools and an SSH server.
	WorkbenchImage = "agentopo-workbench"

	// Engines silently drop the CPU limit for non-finite or vanishingly small values.
	minCPUs = 0.01

	maxCredentials = 8
)

// RuntimeBackend selects which container runtime executes sandboxes.
type RuntimeBackend string

const (
	RuntimeAuto   RuntimeBackend = "auto"
	RuntimeDocker RuntimeBackend = "docker"
	RuntimePodman RuntimeBackend = "podman"
)

// Isolation selects the boundary between a sandbox and the machine it runs on.
type Isolation string

const (
	// IsolationGVisor runs sandboxes on gVisor's own kernel in the environment that `agentopo setup` installs.
	IsolationGVisor Isolation = "gvisor"
	// IsolationContainer uses a plain container, which shares the host kernel and cannot be monitored.
	IsolationContainer Isolation = "container"
)

// NetworkEgress controls outbound network access from the sandbox.
type NetworkEgress string

const (
	NetworkEgressProxy NetworkEgress = "proxy"
	NetworkEgressNone  NetworkEgress = "none"
)

// Config represents the declarative agentopo.yaml specification.
type Config struct {
	Version   string            `yaml:"version"`
	Isolation Isolation         `yaml:"isolation"`
	Runtime   RuntimeBackend    `yaml:"runtime"`
	Image     string            `yaml:"image"`
	Workspace WorkspaceConfig   `yaml:"workspace"`
	Resources ResourcesConfig   `yaml:"resources"`
	FS        FSConfig          `yaml:"fs"`
	Network   NetworkConfig     `yaml:"network"`
	Env       map[string]string `yaml:"env"`

	// Credentials names the providers whose API keys stay on the host. A project cannot say where a key goes.
	Credentials []string `yaml:"credentials"`
}

// WorkspaceConfig names the project folder and where a sandbox gets its copy.
type WorkspaceConfig struct {
	Host      string `yaml:"host"`
	Container string `yaml:"container"`
}

// ResourcesConfig defines hard container resource quotas.
type ResourcesConfig struct {
	CPUs      float64 `yaml:"cpus"`
	Memory    string  `yaml:"memory"`
	PIDsLimit int64   `yaml:"pids_limit"`
	// Disk limits the project copy and the home directory, each on its own. Not every engine can enforce it.
	Disk string `yaml:"disk"`
}

// FSConfig defines file activity recording and the files that never enter a sandbox.
type FSConfig struct {
	Audit    bool     `yaml:"audit"`
	DenyRead []string `yaml:"deny_read"`
}

// NetworkConfig defines which hosts a sandbox may reach through its egress proxy.
type NetworkConfig struct {
	Egress       NetworkEgress `yaml:"egress"`
	AllowDomains []string      `yaml:"allow_domains"`
	// AllowGroups names lists of hosts for common tasks, such as "npm".
	AllowGroups []string `yaml:"allow_groups"`
	// AllowAll opens every public host. Only the user may set it for one run, so no file can.
	AllowAll bool `yaml:"-"`
}

var (
	// Zero is rejected because container engines treat it as unlimited.
	sizePattern          = regexp.MustCompile(`(?i)^0*[1-9]\d*(b|k|kb|m|mb|g|gb)?$`)
	envKeyPattern        = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	catalogNamePattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	containerPathPattern = regexp.MustCompile(`^(/[A-Za-z0-9._-]+)+$`)
)

// Default returns a Config populated with safe default values.
func Default() Config {
	return Config{
		Version:   CurrentVersion,
		Isolation: IsolationGVisor,
		Runtime:   RuntimeAuto,
		Workspace: WorkspaceConfig{
			Host:      ".",
			Container: "/workspace",
		},
		Resources: ResourcesConfig{
			CPUs:   2,
			Memory: "4g",
			// gVisor needs about two host threads per process, and the sandbox dies at the limit.
			PIDsLimit: 1024,
			Disk:      DefaultDisk,
		},
		FS: FSConfig{
			Audit: true,
			DenyRead: []string{
				"**/.env", "**/.env.*",
				"**/*.pem", "**/*.key", "**/*.p12", "**/*.pfx", "**/*.ppk", "**/*.jks", "**/*.keystore", "**/*.kdbx",
				"**/id_rsa", "**/id_ecdsa", "**/id_ed25519", "**/.ssh/**",
				// Git keeps the addresses of its servers here, which can contain a password.
				"**/.git/config", "**/.git/config.worktree", "**/.git/modules/**/config", "**/.git-credentials",
				"**/.netrc", "**/_netrc", "**/.npmrc", "**/.pypirc",
				"**/.aws/credentials", "**/.docker/config.json", "**/.kube/config", "**/credentials.json",
				"**/*.tfstate", "**/*.tfstate.*", "**/*.tfvars",
			},
		},
		Network: NetworkConfig{
			Egress: NetworkEgressProxy,
		},
		Env: map[string]string{},
	}
}

// LoadFile reads, parses, and validates a configuration file from disk.
func LoadFile(path string) (Config, error) {
	cleanPath := filepath.Clean(path)
	f, err := os.Open(cleanPath)
	if err != nil {
		return Config{}, fmt.Errorf("open config %q: %w", cleanPath, err)
	}
	defer func() {
		_ = f.Close()
	}()

	cfg, err := Load(f)
	if err != nil {
		return Config{}, fmt.Errorf("parse config %q: %w", cleanPath, err)
	}

	return cfg, nil
}

// LoadFileOrDefault is LoadFile, but returns the defaults without an image when the file does not exist.
func LoadFileOrDefault(path string) (Config, error) {
	cfg, err := LoadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Default(), nil
	}
	return cfg, err
}

// Load parses and validates a Config from an io.Reader.
func Load(r io.Reader) (Config, error) {
	cfg := Default()

	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)

	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return Config{}, errors.New("config file is empty")
		}
		return Config{}, fmt.Errorf("decode yaml: %w", err)
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

// Validate checks all configuration fields for correctness.
func (c Config) Validate() error {
	if c.Version != CurrentVersion {
		return fmt.Errorf("unsupported version %q (expected %q)", c.Version, CurrentVersion)
	}

	if err := ValidateIsolation(c.Isolation); err != nil {
		return err
	}
	if err := ValidateRuntimeBackend(c.Runtime); err != nil {
		return err
	}
	if err := CheckRuntime(c.Isolation, c.Runtime); err != nil {
		return err
	}

	img := strings.TrimSpace(c.Image)
	if img == "" {
		return errors.New("image is required")
	}
	if strings.HasPrefix(img, "-") || strings.ContainsAny(img, " \t\r\n\x00") {
		return fmt.Errorf("invalid image %q", c.Image)
	}

	if err := c.Workspace.validate(); err != nil {
		return err
	}
	if _, err := pathrule.Compile(c.FS.DenyRead); err != nil {
		return fmt.Errorf("fs.deny_read: %w", err)
	}

	if err := c.Resources.validate(); err != nil {
		return err
	}

	if err := c.validateEnv(); err != nil {
		return err
	}

	if err := c.validateCredentials(); err != nil {
		return err
	}
	return c.Network.validate()
}

func (c Config) validateCredentials() error {
	if len(c.Credentials) == 0 {
		return nil
	}
	if c.Network.Egress != NetworkEgressProxy {
		return fmt.Errorf("credentials need network.egress %q", NetworkEgressProxy)
	}
	if len(c.Credentials) > maxCredentials {
		return fmt.Errorf("credentials lists %d providers (at most %d)", len(c.Credentials), maxCredentials)
	}
	for i, name := range c.Credentials {
		if !catalogNamePattern.MatchString(name) {
			return fmt.Errorf("invalid provider name %q in credentials", name)
		}
		if slices.Contains(c.Credentials[:i], name) {
			return fmt.Errorf("credentials lists %q twice", name)
		}
	}
	return nil
}

// ValidEnvName reports whether a variable name is safe in an engine's arguments.
func ValidEnvName(name string) bool {
	return envKeyPattern.MatchString(name)
}

func (c Config) validateEnv() error {
	for k, v := range c.Env {
		if strings.ContainsRune(v, 0) {
			return fmt.Errorf("env variable %s contains a NUL character", k)
		}
		if !ValidEnvName(k) {
			return fmt.Errorf("invalid env variable name %q", k)
		}
	}
	return nil
}

// RuntimeBackends returns every accepted runtime value, including RuntimeAuto.
func RuntimeBackends() []RuntimeBackend {
	return []RuntimeBackend{RuntimeAuto, RuntimeDocker, RuntimePodman}
}

// ValidateRuntimeBackend verifies that a runtime backend name is supported.
func ValidateRuntimeBackend(backend RuntimeBackend) error {
	if !slices.Contains(RuntimeBackends(), backend) {
		return fmt.Errorf("invalid runtime %q (allowed: %q)", backend, RuntimeBackends())
	}
	return nil
}

// ValidateIsolation verifies that an isolation name is supported.
func ValidateIsolation(isolation Isolation) error {
	switch isolation {
	case IsolationGVisor, IsolationContainer:
		return nil
	default:
		return fmt.Errorf("invalid isolation %q (allowed: %q, %q)", isolation, IsolationGVisor, IsolationContainer)
	}
}

// CheckRuntime rejects a runtime that the chosen isolation cannot use, instead of silently ignoring it.
func CheckRuntime(isolation Isolation, backend RuntimeBackend) error {
	if isolation == IsolationGVisor && backend == RuntimePodman {
		return fmt.Errorf("runtime %q needs isolation %q; gVisor sandboxes use the Docker engine from `agentopo setup`", backend, IsolationContainer)
	}
	return nil
}

func (w WorkspaceConfig) validate() error {
	if strings.TrimSpace(w.Host) == "" {
		return errors.New("workspace.host is required")
	}
	if !containerPathPattern.MatchString(w.Container) || path.Clean(w.Container) != w.Container {
		return fmt.Errorf("workspace.container must be a clean absolute path of letters, digits, and ._- such as /workspace, got %q", w.Container)
	}
	return nil
}

func (r ResourcesConfig) validate() error {
	if math.IsNaN(r.CPUs) || math.IsInf(r.CPUs, 0) || r.CPUs < minCPUs {
		return fmt.Errorf("resources.cpus must be a finite number >= %v, got %v", minCPUs, r.CPUs)
	}
	if !sizePattern.MatchString(strings.TrimSpace(r.Memory)) {
		return fmt.Errorf("invalid resources.memory %q (must be > 0, examples: 512m, 4g)", r.Memory)
	}
	if r.Disk != "" && !sizePattern.MatchString(r.Disk) {
		return fmt.Errorf("invalid resources.disk %q (must be > 0, examples: 500m, 20g)", r.Disk)
	}
	if r.PIDsLimit <= 0 {
		return fmt.Errorf("resources.pids_limit must be > 0, got %d", r.PIDsLimit)
	}
	return nil
}

func (n NetworkConfig) validate() error {
	switch n.Egress {
	case NetworkEgressProxy, NetworkEgressNone:
	default:
		return fmt.Errorf("invalid network.egress %q (allowed: %q, %q)", n.Egress, NetworkEgressProxy, NetworkEgressNone)
	}

	for _, domain := range n.AllowDomains {
		d := strings.TrimSpace(domain)
		if strings.Contains(d, "*") {
			return fmt.Errorf("network.allow_domains cannot hold %q; name each host, use network.allow_groups, or open every host for one run with --allow-all-domains", domain)
		}
		if d == "" || strings.Contains(d, "://") || strings.ContainsAny(d, " \t/") {
			return fmt.Errorf("invalid domain in network.allow_domains: %q (use bare hostname like github.com)", domain)
		}
		if !strings.Contains(d, ".") {
			return fmt.Errorf("invalid domain in network.allow_domains: %q (groups such as npm belong in network.allow_groups)", domain)
		}
	}
	for i, name := range n.AllowGroups {
		if !catalogNamePattern.MatchString(name) {
			return fmt.Errorf("invalid group name %q in network.allow_groups", name)
		}
		if slices.Contains(n.AllowGroups[:i], name) {
			return fmt.Errorf("network.allow_groups lists %q twice", name)
		}
	}
	if n.Egress == NetworkEgressNone && (n.AllowAll || len(n.AllowGroups) > 0) {
		return fmt.Errorf("network.allow_groups and --allow-all-domains need network.egress %q", NetworkEgressProxy)
	}
	return nil
}
