package runtime

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
	"time"

	"agentopo/internal/config"
)

// ContainerPrefix is prepended to session IDs when naming containers.
const ContainerPrefix = "agentopo-"

var (
	// ErrInvalidSessionID indicates a malformed session identifier.
	ErrInvalidSessionID = errors.New("invalid session id")
	// ErrNotFound indicates the requested sandbox session does not exist.
	ErrNotFound = errors.New("sandbox session not found")
	// ErrNotRunning indicates the sandbox exists but is not running.
	ErrNotRunning = errors.New("sandbox is not running")
	// ErrFilesGone indicates that the files of a stopped sandbox no longer exist in the engine.
	ErrFilesGone = errors.New("the files of this sandbox no longer exist")
	// ErrNotManaged indicates the target container was not created by agentopo.
	ErrNotManaged = errors.New("container is not managed by agentopo")
)

var (
	sessionIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`)
	homePattern      = regexp.MustCompile(`^(/[A-Za-z0-9._-]+)+$`)
)

// SandboxState represents the lifecycle state of a sandbox container.
type SandboxState string

const (
	StateCreated SandboxState = "created"
	StateRunning SandboxState = "running"
	StateExited  SandboxState = "exited"
	StateUnknown SandboxState = "unknown"
)

// SandboxSpec describes a new isolated sandbox container to create.
type SandboxSpec struct {
	SessionID          string
	Image              string
	Command            []string
	WorkspaceHost      string
	WorkspaceContainer string
	CPUs               float64
	Memory             string
	PIDsLimit          int64
	// Disk limits each volume, on engines that can do so.
	Disk          string
	NetworkEgress config.NetworkEgress
	// Resume uses the files that an earlier sandbox of this session left behind, and never creates empty ones.
	Resume bool
	// Home is the home directory that those files include, or "" when the image has none worth keeping.
	Home string
	// NetworkReady means that preparing the egress proxy already created the network.
	NetworkReady bool
	Env          map[string]string
	TTY          bool
}

// AgentDir is where an agent and everything it needs is installed in an image.
const AgentDir = "/opt/agentopo"

// AgentImage describes an image that adds an agent to another image.
type AgentImage struct {
	Name    string
	Version string
	Base    string
	// Builder is the image in which Install runs, with the variable PREFIX set to AgentDir.
	Builder string
	Install string
	// Fresh rebuilds an image that already exists, to get a newer version.
	Fresh bool
}

// Owner is the user that an image runs as.
type Owner struct {
	// Name is empty when the image only gives a number.
	Name string
	UID  int
	GID  int
	Home string
}

// HasHome reports whether the home directory is a plain path that an engine can take in its arguments.
func (o Owner) HasHome() bool {
	return homePattern.MatchString(o.Home) && path.Clean(o.Home) == o.Home
}

// SandboxInfo summarizes an existing sandbox container.
type SandboxInfo struct {
	SessionID          string
	ContainerID        string
	ContainerName      string
	Image              string
	State              SandboxState
	Status             string
	ExitCode           int
	WorkspaceHost      string
	WorkspaceContainer string
	NetworkEgress      string
	Network            string
	CreatedAt          time.Time
	// Home is a directory that is kept with the session. Only Create reports it.
	Home string
}

// SandboxStats holds a point-in-time resource usage snapshot for a running sandbox.
type SandboxStats struct {
	SessionID        string
	CPUPercent       float64
	MemoryUsageBytes uint64
	MemoryLimitBytes uint64
	MemoryPercent    float64
	PIDs             uint64
}

// IOStreams wires standard streams when attaching to an interactive or foreground sandbox.
type IOStreams struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Background keeps Ctrl+C in the terminal from reaching the process.
	Background bool
	// DetachStdin ends the call with the process, even while Stdin stays open.
	DetachStdin bool
}

// ParseSessionID validates a session ID or container name and returns the bare session ID.
func ParseSessionID(raw string) (string, error) {
	id := strings.TrimPrefix(strings.TrimSpace(raw), ContainerPrefix)
	if !sessionIDPattern.MatchString(id) {
		return "", fmt.Errorf("%w: %q", ErrInvalidSessionID, raw)
	}
	return id, nil
}

// NewSessionID returns a random 8-character lowercase hex identifier.
func NewSessionID() (string, error) {
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate session id: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}
