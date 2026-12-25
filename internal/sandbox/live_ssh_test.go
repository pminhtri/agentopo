package sandbox_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"agentopo/internal/audit"
	"agentopo/internal/config"
	"agentopo/internal/sandbox"
)

// safeSaveScript writes like agents that name a file through its open folder, and looks for a secret by a detour.
const safeSaveScript = `
import os
folder = os.open("/workspace", os.O_RDONLY | os.O_DIRECTORY)
with open(f"/proc/self/fd/{folder}/saved.tmp", "w") as f: f.write("content")
os.rename(f"/proc/self/fd/{folder}/saved.tmp", f"/proc/self/fd/{folder}/saved.txt")
try: open("/proc/self/root/workspace/detour/.env")
except OSError: pass
print("saved")
`

// liveOpen enters a sandbox with this machine's own SSH client, as desktop apps and editors do.
func (l liveEnv) liveOpen(t *testing.T) {
	t.Helper()
	cfg := liveConfig(t, map[string]string{"notes.txt": "original", ".env": "SECRET", "save.py": safeSaveScript, ".git/HEAD": "ref: refs/heads/main\n", ".git/objects/info/keep": "", ".git/refs/heads/keep": ""})
	cfg.Image = config.WorkbenchImage
	cfg.Env = map[string]string{"QUOTED": `a "b" \c`}
	cfg.Network.AllowDomains = []string{"api.anthropic.com", "claude.ai", "downloads.claude.ai"}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()

	res, err := l.mgr.OpenAccess(ctx, sandbox.OpenRequest{Config: cfg, OnReady: func(info sandbox.AccessInfo) {
		go func() {
			defer cancel()
			l.useSSH(ctx, t, info)
		}()
	}})
	if err != nil || res.CleanupErr != nil {
		t.Fatalf("OpenAccess() = %+v, %v", res, err)
	}
	var changes []string
	for _, c := range res.Changes.Changes {
		changes = append(changes, string(c.Kind)+" "+c.Path)
	}
	if want := []string{"modified notes.txt", "created saved.txt", "created upload.txt"}; !slices.Equal(changes, want) {
		t.Errorf("changes = %q, want %q", changes, want)
	}
	events := l.events(t, res.SessionID)
	for name, seen := range map[string]func(audit.Event) bool{
		"write through SSH": func(e audit.Event) bool { return e.Path == "/workspace/notes.txt" && e.Op == audit.OpWrite },
		"upload":            func(e audit.Event) bool { return e.Path == "/workspace/upload.txt" && e.Op == audit.OpWrite },
		"withheld file":     func(e audit.Event) bool { return e.Path == "/workspace/.env" && e.Sensitive },
		"safe save":         func(e audit.Event) bool { return e.Path == "/workspace/saved.tmp" && e.Op == audit.OpWrite },
		"secret by detour":  func(e audit.Event) bool { return e.Path == "/workspace/detour/.env" && e.Sensitive },
		"refused host":      func(e audit.Event) bool { return e.Host == "example.com" && e.Outcome == audit.OutcomeDenied },
	} {
		if !slices.ContainsFunc(events, seen) {
			t.Errorf("not recorded: %s", name)
		}
	}
}

func (l liveEnv) useSSH(ctx context.Context, t *testing.T, info sandbox.AccessInfo) {
	t.Helper()
	dir := t.TempDir()
	known, upload := filepath.Join(dir, "known_hosts"), filepath.Join(dir, "upload.txt")
	if err := os.WriteFile(upload, []byte("uploaded"), 0o600); err != nil {
		t.Errorf("write: %v", err)
	}
	options := []string{"-i", info.KeyFile, "-F", "none", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new", "-o", "UserKnownHostsFile=" + known}
	port, target := strconv.Itoa(info.Port), info.User+"@"+info.Host
	try := func(want, program string, args ...string) {
		start := time.Now()
		out, err := exec.CommandContext(ctx, program, args...).CombinedOutput()
		t.Logf("%s (%s, %v): %s", program, time.Since(start).Round(time.Millisecond), err, out)
		if !strings.Contains(string(out), want) {
			t.Errorf("output is missing %q", want)
		}
	}
	ssh := func(want, script string) {
		try(want, "ssh", slices.Concat(options, []string{"-p", port, target, script})...)
	}
	ssh("agent gvisor", "id -un | tr '\\n' ' '; uname -r | grep -o gvisor")
	try(info.Fingerprint, "ssh-keygen", "-l", "-f", known)
	ssh("root", "sudo id -un")
	ssh("a \"b\" \\c", "echo \"$QUOTED\"")
	ssh("No commits yet", "cd "+info.Folder+" && git status")
	ssh("changed", "cd "+info.Folder+" && echo changed >notes.txt; cat .env; cat notes.txt")
	ssh("saved", "python3 "+info.Folder+"/save.py")
	try("", "scp", slices.Concat(options, []string{"-P", port, upload, target + ":" + info.Folder + "/upload.txt"})...)
	ssh("uploaded", "cat "+info.Folder+"/upload.txt")
	ssh("started", "setsid sleep 300 >/dev/null 2>&1 & echo started")
	ssh("still running", "pgrep -f 'sleep 300' >/dev/null && echo still running")
	ssh("refused", "curl -sS --max-time 10 https://example.com >/dev/null 2>&1 || echo refused")
	ssh("(Claude Code)", "curl -fsSL https://claude.ai/install.sh | bash >/dev/null 2>&1; ~/.local/bin/claude --version")

	stranger := filepath.Join(dir, "stranger")
	try("", "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", stranger)
	try("Permission denied", "ssh", "-i", stranger, "-F", "none", "-o", "BatchMode=yes", "-o", "IdentitiesOnly=yes", "-o", "UserKnownHostsFile="+known, "-p", port, target, "true")
}

// liveTerminal checks what an interactive program needs: window size, resizing, Ctrl+C, and the exit code.
func (l liveEnv) liveTerminal(t *testing.T) {
	t.Helper()
	cfg := liveConfig(t, nil)
	cfg.Image, cfg.Network.Egress = config.WorkbenchImage, config.NetworkEgressNone
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	res, err := l.mgr.OpenAccess(ctx, sandbox.OpenRequest{Config: cfg, OnReady: func(info sandbox.AccessInfo) {
		go func() {
			defer cancel()
			if err := useTerminal(info); err != nil {
				t.Error(err)
			}
		}()
	}})
	if err != nil || res.CleanupErr != nil {
		t.Fatalf("OpenAccess() = %+v, %v", res, err)
	}
}

func dialSSH(info sandbox.AccessInfo) (*ssh.Client, error) {
	key, err := os.ReadFile(info.KeyFile)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		return nil, err
	}
	return ssh.Dial("tcp", net.JoinHostPort(info.Host, strconv.Itoa(info.Port)), &ssh.ClientConfig{
		User: info.User, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, Timeout: 20 * time.Second,
		HostKeyCallback: func(_ string, _ net.Addr, host ssh.PublicKey) error {
			if got := ssh.FingerprintSHA256(host); got != info.Fingerprint {
				return fmt.Errorf("fingerprint %s, want %s", got, info.Fingerprint)
			}
			return nil
		},
	})
}

func useTerminal(info sandbox.AccessInfo) error {
	client, err := dialSSH(info)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = client.Close() }()
	session, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("open session: %w", err)
	}
	input, inErr := session.StdinPipe()
	output, outErr := session.StdoutPipe()
	if err := errors.Join(inErr, outErr, session.RequestPty("xterm", 40, 120, ssh.TerminalModes{})); err != nil {
		return fmt.Errorf("request terminal: %w", err)
	}
	script := `trap "echo INTERRUPTED; exit 7" INT; trap "echo RESIZED \$(stty size)" WINCH; echo READY $(stty size); while :; do sleep 0.1; done`
	if err := session.Start("bash -c '" + script + "'"); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	expect := func(want string) error {
		seen, buf := "", make([]byte, 4096)
		for !strings.Contains(seen, want) {
			n, err := output.Read(buf)
			seen += string(buf[:n])
			if err != nil {
				return fmt.Errorf("terminal shows %q, want %q: %w", seen, want, err)
			}
		}
		return nil
	}
	if err := expect("READY 40 120"); err != nil {
		return err
	}
	if err := errors.Join(session.WindowChange(50, 130), expect("RESIZED 50 130")); err != nil {
		return err
	}
	_, err = io.WriteString(input, "\x03")
	if err := errors.Join(err, expect("INTERRUPTED")); err != nil {
		return err
	}
	err = session.Wait()
	if exit, ok := errors.AsType[*ssh.ExitError](err); !ok || exit.ExitStatus() != 7 {
		return fmt.Errorf("the program did not end with status 7: %w", err)
	}
	return nil
}
