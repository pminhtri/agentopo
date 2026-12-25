package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"

	"agentopo/internal/config"
	"agentopo/internal/gateway"
	"agentopo/internal/runtime"
)

const (
	accessTimeout = 30 * time.Second
	accessPoll    = 200 * time.Millisecond

	sshServer = "/usr/sbin/sshd"
	accessDir = "/run/agentopo-ssh"

	// idleScript keeps a sandbox running until it is stopped, and lets it stop at once.
	idleScript = `trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done`
)

var userNamePattern = regexp.MustCompile(`^[a-z_][a-z0-9_.-]{0,31}$`)

// OpenRequest describes a sandbox that programs on this machine enter through SSH.
type OpenRequest struct {
	Config    config.Config
	Keep      bool
	OnCreated func(info runtime.SandboxInfo)
	// OnReady receives what a client needs, once it can connect.
	OnReady func(info AccessInfo)
}

// AccessInfo tells a client on this machine how to enter a sandbox.
type AccessInfo struct {
	User        string
	Host        string
	Port        int
	KeyFile     string
	Fingerprint string
	Folder      string
}

type access struct {
	onReady  func(AccessInfo)
	identity gateway.Identity
	listener net.Listener
	port     int
}

// OpenAccess runs a sandbox that stays open for SSH clients until ctx is canceled, then collects its changes.
func (m *Manager) OpenAccess(ctx context.Context, req OpenRequest) (RunResult, error) {
	return m.start(ctx, RunRequest{
		Config:  req.Config,
		Command: []string{"sh", "-c", idleScript},
		// Ctrl+C asks agentopo to close the sandbox, so it must not reach the engine's client.
		Streams:   runtime.IOStreams{Stdout: io.Discard, Stderr: io.Discard, Background: true},
		Keep:      req.Keep,
		OnCreated: req.OnCreated,
	}, &access{onReady: req.OnReady}, nil)
}

// listen reserves the project's port before anything is created, which also stops a second session early.
func (a *access) listen(ctx context.Context, stateDir, project string) error {
	identity, err := gateway.OpenIdentity(stateDir, project)
	if err != nil {
		return err
	}
	a.identity = identity
	a.listener, a.port, err = identity.Listen(ctx)
	return err
}

// serveAccess ends with the sandbox. If nobody could enter the sandbox, it ends the sandbox instead.
func (s *session) serveAccess(ctx context.Context, finished <-chan struct{}) error {
	serveCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-finished:
			cancel()
		case <-serveCtx.Done():
		}
	}()

	err := s.prepareAccess(serveCtx)
	if err == nil {
		if s.access.onReady != nil {
			s.access.onReady(AccessInfo{
				User: s.owner.Name, Host: gateway.Address(), Port: s.access.port, KeyFile: s.access.identity.KeyFile,
				Fingerprint: s.access.identity.Fingerprint, Folder: s.req.Config.Workspace.Container,
			})
		}
		err = gateway.Serve(serveCtx, s.access.listener, s.connect)
	}
	if err == nil || serveCtx.Err() != nil {
		return nil
	}
	s.killUntil(context.WithoutCancel(ctx), finished)
	return fmt.Errorf("open SSH access: %w", err)
}

// connect joins one client to an SSH server of its own inside the sandbox, so no port is open there.
func (s *session) connect(ctx context.Context, conn net.Conn) {
	// The client sees a failed connection, and the server's own messages belong to the sandbox.
	_ = s.m.rt.Exec(ctx, s.id, runtime.IOStreams{
		Stdin: conn, Stdout: conn, Stderr: io.Discard, Background: true, DetachStdin: true,
	}, sshServer, "-i", "-f", accessDir+"/config")
}

func (s *session) prepareAccess(ctx context.Context) error {
	script, err := accessScript(s.owner.Name, s.access.identity, s.environment())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, accessTimeout)
	defer cancel()
	for {
		var stderr bytes.Buffer
		err := s.m.rt.Exec(ctx, s.id, runtime.IOStreams{Stdin: strings.NewReader(script), Stdout: io.Discard, Stderr: &stderr, Background: true}, "sh")
		if err == nil {
			return nil
		}
		if !errors.Is(err, runtime.ErrNotRunning) {
			// The sandbox writes this text, so it is quoted before it reaches a terminal.
			return fmt.Errorf("prepare the SSH server: %w: %.300q", err, strings.TrimSpace(stderr.String()))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the sandbox did not start: %w", ctx.Err())
		case <-time.After(accessPoll):
		}
	}
}

// accessScript configures the SSH server for one user and one key. Of the client's key, it holds only the public half.
func accessScript(user string, identity gateway.Identity, env map[string]string) (string, error) {
	if !userNamePattern.MatchString(user) {
		return "", fmt.Errorf("SSH access needs an image whose user has an ordinary name, got %q", user)
	}
	settings := []string{
		"HostKey " + accessDir + "/host_key",
		"AuthorizedKeysFile " + accessDir + "/authorized_keys",
		"AllowUsers " + user,
		"PermitRootLogin prohibit-password",
		"PasswordAuthentication no",
		"KbdInteractiveAuthentication no",
		"UsePAM no",
		"PidFile none",
		"PrintMotd no",
		"X11Forwarding no",
		"AllowAgentForwarding no",
		"AllowTcpForwarding local",
		"ClientAliveInterval 60",
		"Subsystem sftp internal-sftp",
	}
	if len(env) > 0 {
		// The server reads only the first SetEnv line.
		line := []string{"SetEnv"}
		for _, name := range slices.Sorted(maps.Keys(env)) {
			if strings.ContainsFunc(env[name], func(r rune) bool { return r < ' ' || r == 0x7f }) {
				return "", fmt.Errorf("SSH access cannot pass the control characters in env variable %s", name)
			}
			line = append(line, name+`="`+strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(env[name])+`"`)
		}
		settings = append(settings, strings.Join(line, " "))
	}
	return strings.Join([]string{
		"set -eu",
		"[ -x " + sshServer + " ] || { echo 'the image has no SSH server; use `image: " + config.WorkbenchImage + "` or install openssh-server in yours' >&2; exit 3; }",
		"mkdir -p /run/sshd " + accessDir,
		"chmod 755 /run/sshd " + accessDir,
		"printf '%s\\n' " + shellQuote(identity.AuthorizedKey) + " >" + accessDir + "/authorized_keys",
		"printf '%s\\n' " + shellQuote(strings.Join(settings, "\n")) + " >" + accessDir + "/config",
		"(umask 077; printf '%s\\n' " + shellQuote(strings.TrimSpace(identity.HostKey)) + " >" + accessDir + "/host_key)",
		"chmod 644 " + accessDir + "/authorized_keys " + accessDir + "/config",
		// The server refuses users without a password as locked, even when they use a key.
		"[ ! -f /etc/shadow ] || sed -i 's/^" + strings.ReplaceAll(user, ".", `\.`) + ":!!*:/" + user + ":*:/' /etc/shadow",
		sshServer + " -t -f " + accessDir + "/config",
		"",
	}, "\n"), nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
