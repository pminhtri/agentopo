package sandbox

import (
	"context"
	"errors"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"agentopo/internal/audit"
	"agentopo/internal/config"
	"agentopo/internal/runtime"
	"agentopo/internal/sentinel"
)

var agentNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

func (s *session) openLog() error {
	if s.resumed {
		if err := s.continueLog(); err != nil {
			return err
		}
	} else {
		log, err := audit.NewStore(s.stateDir).Create(s.id)
		if err != nil {
			return err
		}
		s.log, s.result.Recorded = log, true
	}

	coverage := audit.CoverageFull
	if s.m.monitor == nil {
		if s.req.Config.Isolation == config.IsolationGVisor {
			return errors.New("fs.audit is on, but nothing can monitor the sandbox")
		}
		coverage = audit.CoverageReduced
	}
	agent := agentName(s.req.Command)
	if s.access != nil {
		agent = "ssh"
	}
	return s.log.Append(audit.Event{
		Time: time.Now().UTC(), Kind: audit.KindSessionStart, Agent: agent,
		Image: s.req.Config.Image, Isolation: string(s.req.Config.Isolation), Coverage: coverage,
	})
}

// startRecording returns only when the sandbox can no longer do anything unrecorded.
func (s *session) startRecording(ctx context.Context) error {
	if s.m.monitor == nil {
		return nil
	}

	// Ctrl+C must not end the recording before the sandbox itself.
	s.recorder = startRecorder(context.WithoutCancel(ctx), s.m.monitor, s.log, sentinel.Request{
		Container: s.info.ContainerID, Workspace: s.req.Config.Workspace.Container,
		Home: sandboxHome(s.owner), DenyRead: s.req.Config.FS.DenyRead,
	})
	return s.recorder.awaitReady(ctx)
}

// agentName takes any agent's name from its command, but only when it is safe to use as a metric label.
func agentName(command []string) string {
	name := strings.TrimSuffix(path.Base(strings.ReplaceAll(command[0], `\`, "/")), ".exe")
	switch {
	case slices.Contains([]string{"sh", "bash", "zsh", "fish"}, name):
		return "shell"
	case agentNamePattern.MatchString(name):
		return name
	default:
		return "other"
	}
}

// sandboxHome returns a directory that sentinel can use to tell personal files from system files.
func sandboxHome(owner runtime.Owner) string {
	home := path.Clean(owner.Home)
	switch {
	case path.IsAbs(home) && home != "/":
		return home
	case owner.UID == 0:
		return "/root"
	default:
		return "/home"
	}
}
