package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"agentopo/internal/config"
	"agentopo/internal/runtime"
)

// ResumeRequest continues an earlier session with its files, login, and conversations.
type ResumeRequest struct {
	SessionID string
	// Args go to the agent. A session without a named agent runs them as its command instead.
	Args []string
	// NewChat starts a new conversation instead of continuing the last one.
	NewChat bool
	// Config replaces the session's own configuration from now on, except for its workspace.
	Config    *config.Config
	Keep      bool
	TTY       bool
	Streams   runtime.IOStreams
	OnCreated func(info runtime.SandboxInfo)
	OnAgent   func(info AgentInfo)
	// OnReady is for sessions that SSH clients use.
	OnReady func(info AccessInfo)
}

// Resume builds a new container around the files of an earlier session, so limits and monitoring start afresh.
func (m *Manager) Resume(ctx context.Context, req ResumeRequest) (RunResult, error) {
	id, stateDir, err := m.locate(req.SessionID)
	if err != nil {
		return RunResult{}, err
	}
	saved, err := openSavedSession(stateDir, id)
	if err != nil {
		return RunResult{}, err
	}
	defer func() { _ = saved.close() }()
	if err := saved.reconfigure(req.Config); err != nil {
		return RunResult{}, err
	}

	run := RunRequest{
		Config: saved.Config, Command: saved.Command, ByName: saved.ByName, Continue: !req.NewChat,
		Streams: req.Streams, TTY: req.TTY, Keep: req.Keep, OnCreated: req.OnCreated, OnAgent: req.OnAgent,
	}
	var entry *access
	switch {
	case saved.Access:
		if len(req.Args) > 0 {
			return RunResult{}, errors.New("a session for SSH clients takes no command")
		}
		entry = &access{onReady: req.OnReady}
		run.TTY, run.Streams = false, runtime.IOStreams{Stdout: io.Discard, Stderr: io.Discard, Background: true}
	case saved.ByName:
		// The first request was part of the conversation, so only the agent's name is left of it.
		run.Command = slices.Concat(saved.Command[:1], req.Args)
	case len(req.Args) > 0:
		run.Command = req.Args
	default:
	}

	// A container is still there when agentopo ended early.
	if err := m.rt.Release(ctx, id); err != nil {
		return RunResult{}, err
	}
	return m.start(ctx, run, entry, saved)
}

func (s *savedSession) reconfigure(cfg *config.Config) error {
	if cfg == nil {
		return nil
	}
	if cfg.Isolation != s.Config.Isolation {
		return fmt.Errorf("session %s needs isolation %q, not %q", s.id, s.Config.Isolation, cfg.Isolation)
	}
	project := s.Config.Workspace
	s.Config = *cfg
	s.Config.Workspace = project
	return nil
}
