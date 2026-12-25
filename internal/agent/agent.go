// Package agent describes agents as data, so that agentopo can install one by its name.
package agent

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"agentopo/internal/catalog"
	"agentopo/internal/config"
	"agentopo/internal/pathrule"
)

const (
	// UserFolder holds the user's own agents in the state directory. A project cannot supply it,
	// because install commands run outside any sandbox.
	UserFolder = "agents"
	// Latest asks for the newest version.
	Latest = "latest"

	versionMark = "{{version}}"
)

// builtIn holds one file for each agent, in the same format as UserFolder.
//
//go:embed catalog/*.yaml
var builtIn embed.FS

var (
	imagePattern   = regexp.MustCompile(`^[a-z0-9][A-Za-z0-9._/:@-]*$`)
	filePattern    = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)
	versionPattern = regexp.MustCompile(`(?:^|[^0-9A-Za-z.]|\bv)([0-9]+\.[0-9]+\.[0-9]+(?:[.+-][0-9A-Za-z.+-]{0,40}[0-9A-Za-z])?)`)
)

// Agent tells how to install and start one agent.
type Agent struct {
	// Command is what runs in the sandbox. The user's own arguments follow.
	Command []string `yaml:"command"`
	// Resume holds arguments that continue the last conversation. They come right after Command.
	Resume []string `yaml:"resume"`
	// VersionCommand prints the version on the host, so that the sandbox gets the same one.
	VersionCommand []string `yaml:"version_command"`
	// Builder is the image in which Install runs, outside any sandbox.
	Builder string `yaml:"builder"`
	// Install holds shell commands that put the agent below $PREFIX, with programs in $PREFIX/bin.
	// The mark {{version}} is the version on the host, or Latest.
	Install string `yaml:"install"`
	// Env holds variables for the sandbox. The user's own settings win.
	Env map[string]string `yaml:"env"`
	// Provider names the entry in the provider catalog whose key the agent uses.
	Provider string `yaml:"provider"`
	// Hosts are needed only when the agent logs in by itself.
	Hosts []string `yaml:"hosts"`
	// BrokeredFiles are files in the home directory for use with a brokered key. The mark {{base_url}} is filled in.
	BrokeredFiles map[string]string `yaml:"brokered_files"`
	Settings      []SettingsFile    `yaml:"settings"`
	// Instructions are patterns for project files that the agent obeys, as in fs.deny_read.
	Instructions []string `yaml:"instructions"`
}

// Catalog holds agents by name.
type Catalog map[string]Agent

// Load returns the built-in agents together with those from UserFolder in stateDir, which win.
func Load(stateDir string) (Catalog, error) {
	agents, err := catalog.Load[Agent](builtIn, "catalog")
	if err != nil {
		return nil, fmt.Errorf("built-in agents: %w", err)
	}
	own, err := catalog.Load[Agent](os.DirFS(stateDir), UserFolder)
	if err != nil {
		return nil, fmt.Errorf("agents in %s: %w", filepath.Join(stateDir, UserFolder), err)
	}
	maps.Copy(agents, own)
	return agents, nil
}

// Check reports settings that are missing or unsafe.
func (a Agent) Check() error {
	switch {
	case len(a.Command) == 0 || strings.TrimSpace(a.Command[0]) == "" || strings.HasPrefix(a.Command[0], "-"):
		return errors.New("command must start with a program")
	case !imagePattern.MatchString(a.Builder):
		return fmt.Errorf("invalid builder image %q", a.Builder)
	case len(a.installLines()) == 0:
		return errors.New("install is required")
	}
	for name := range a.Env {
		if !config.ValidEnvName(name) {
			return fmt.Errorf("invalid env variable name %q", name)
		}
	}
	if _, err := pathrule.Compile(a.Instructions); err != nil {
		return fmt.Errorf("instructions: %w", err)
	}
	files := slices.Collect(maps.Keys(a.BrokeredFiles))
	for _, s := range a.Settings {
		if slices.Contains(files, s.File) {
			return fmt.Errorf("%s is listed twice", s.File)
		}
		if len(s.Keep) == 0 {
			return fmt.Errorf("settings of %s must list the keys to keep", s.File)
		}
		files = append(files, s.File)
	}
	for _, file := range files {
		if !filePattern.MatchString(file) || path.Clean(file) != file || !filepath.IsLocal(file) {
			return fmt.Errorf("file %q must be a plain path inside the home directory", file)
		}
	}
	return nil
}

func (a Agent) installLines() []string {
	var lines []string
	for line := range strings.Lines(a.Install) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// InstallScript returns the commands that install the given version.
func (a Agent) InstallScript(version string) string {
	return strings.ReplaceAll(strings.Join(a.installLines(), "; "), versionMark, version)
}

// HostVersion asks the agent on the host for its version. It returns Latest when there is none to match.
func (a Agent) HostVersion(ctx context.Context, run func(ctx context.Context, command []string) ([]byte, error)) string {
	if len(a.VersionCommand) == 0 {
		return Latest
	}
	out, err := run(ctx, a.VersionCommand)
	if err != nil {
		return Latest
	}
	if version := versionPattern.FindSubmatch(out); version != nil {
		return string(version[1])
	}
	return Latest
}
