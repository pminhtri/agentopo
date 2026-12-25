package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"time"

	"agentopo/internal/agent"
	"agentopo/internal/catalog"
	"agentopo/internal/config"
	"agentopo/internal/runtime"
)

const hostVersionTimeout = 10 * time.Second

// AgentInfo tells the user how an agent that was started by its name is set up.
type AgentInfo struct {
	Name    string
	Version string
	// Matched means that the version is the one installed on the host.
	Matched bool
	// Brokered means that the agent uses an API key without seeing it. Otherwise it must log in inside the sandbox.
	Brokered bool
	Provider string
	// AddedHosts are allowed for this session only, because the agent needs them to log in.
	AddedHosts []string
	Settings   []agent.Copied
}

// namedAgent is an agent from the catalog, prepared for one session.
type namedAgent struct {
	agent.Agent
	info  AgentInfo
	fresh bool
}

// resolveAgent changes the request when its command starts with the name of a known agent.
func (m *Manager) resolveAgent(ctx context.Context, stateDir string, req *RunRequest) (*namedAgent, error) {
	agents, err := agent.Load(stateDir)
	if err != nil {
		return nil, err
	}
	name := req.Command[0]
	found, ok := agents[name]
	if !ok {
		if req.Update {
			return nil, fmt.Errorf("unknown agent %q (known: %s)", name, catalog.Names(agents))
		}
		return nil, nil
	}

	a := &namedAgent{Agent: found, fresh: req.Update}
	a.info = AgentInfo{Name: name, Version: agent.Latest, Provider: found.Provider}
	a.info.Brokered = found.Provider != "" && slices.Contains(req.Config.Credentials, found.Provider)
	if !req.Update {
		versionCtx, cancel := context.WithTimeout(ctx, hostVersionTimeout)
		defer cancel()
		a.info.Version = found.HostVersion(versionCtx, m.hostCommand)
		a.info.Matched = a.info.Version != agent.Latest
	}
	home, err := m.hostHome()
	if err != nil {
		return nil, fmt.Errorf("find home directory: %w", err)
	}
	if a.info.Settings, err = found.ReadSettings(home); err != nil {
		return nil, err
	}

	// The caller keeps its own configuration.
	req.Config.Env = maps.Clone(req.Config.Env)
	if req.Config.Env == nil {
		req.Config.Env = map[string]string{}
	}
	for variable, value := range found.Env {
		if _, set := req.Config.Env[variable]; !set {
			req.Config.Env[variable] = value
		}
	}
	if !a.info.Brokered && len(found.Hosts) > 0 {
		if req.Config.Network.Egress != config.NetworkEgressProxy {
			return nil, fmt.Errorf("agent %s needs network.egress %q to reach its provider", name, config.NetworkEgressProxy)
		}
		for _, host := range found.Hosts {
			if !req.Config.Network.AllowAll && !slices.Contains(req.Config.Network.AllowDomains, host) {
				a.info.AddedHosts = append(a.info.AddedHosts, host)
			}
		}
		req.Config.Network.AllowDomains = slices.Concat(req.Config.Network.AllowDomains, a.info.AddedHosts)
	}
	arguments := req.Command[1:]
	if len(arguments) > 0 && arguments[0] == "--" {
		arguments = arguments[1:]
	}
	req.Command = slices.Clone(found.Command)
	if req.Continue {
		req.Command = append(req.Command, found.Resume...)
	}
	req.Command = append(req.Command, arguments...)
	return a, nil
}

// runHostCommand runs the user's own program. It never takes one from the current directory.
func runHostCommand(ctx context.Context, command []string) ([]byte, error) {
	program, err := exec.LookPath(command[0])
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, program, command[1:]...)
	runtime.HideConsole(cmd)
	// A wrapper script's child keeps the output open after the script itself was ended.
	cmd.WaitDelay = time.Second
	return cmd.Output()
}

func (s *session) prepareAgent(ctx context.Context) error {
	if s.agent == nil {
		return nil
	}
	if s.req.OnAgent != nil {
		s.req.OnAgent(s.agent.info)
	}
	image, err := s.m.rt.PrepareAgent(ctx, runtime.AgentImage{
		Name: s.agent.info.Name, Version: s.agent.info.Version, Base: s.req.Config.Image,
		Builder: s.agent.Builder, Install: s.agent.InstallScript(s.agent.info.Version), Fresh: s.agent.fresh,
	})
	s.image = image
	return err
}

// copyAgentFiles puts the agent's settings into the home directory before the sandbox starts.
func (s *session) copyAgentFiles(ctx context.Context) error {
	if s.agent == nil {
		return nil
	}
	files := map[string]string{}
	// Later, the agent has its own settings. Files for a brokered key still change, because they name its address.
	if !s.resumed {
		for _, copied := range s.agent.info.Settings {
			files[copied.File] = copied.Content
		}
	}
	if s.agent.info.Brokered {
		for _, c := range s.credentials {
			if c.name != s.agent.Provider {
				continue
			}
			for file, content := range s.agent.BrokeredFiles {
				files[file] = c.provider.Fill(content, s.brokerURL(c))
			}
		}
	}
	if len(files) == 0 {
		return nil
	}
	if !s.owner.HasHome() {
		return fmt.Errorf("the image's user has no usable home directory: %q", s.owner.Home)
	}
	archive, err := homeArchive(files, s.owner)
	if err != nil {
		return err
	}
	return s.m.rt.CopyTo(ctx, s.id, s.owner.Home, archive)
}

func homeArchive(files map[string]string, owner runtime.Owner) (*bytes.Buffer, error) {
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	made := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		segments := strings.Split(name, "/")
		for i := 1; i < len(segments); i++ {
			dir := strings.Join(segments[:i], "/")
			if made[dir] {
				continue
			}
			made[dir] = true
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: dir + "/", Mode: 0o700, Uid: owner.UID, Gid: owner.GID}); err != nil {
				return nil, fmt.Errorf("pack agent settings: %w", err)
			}
		}
		hdr := &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o600, Uid: owner.UID, Gid: owner.GID, Size: int64(len(files[name]))}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, fmt.Errorf("pack agent settings: %w", err)
		}
		if _, err := tw.Write([]byte(files[name])); err != nil {
			return nil, fmt.Errorf("pack agent settings: %w", err)
		}
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("pack agent settings: %w", err)
	}
	return &archive, nil
}
