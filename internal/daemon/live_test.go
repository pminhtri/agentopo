package daemon_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"agentopo/internal/audit"
	"agentopo/internal/config"
	"agentopo/internal/daemon"
	"agentopo/internal/linuxenv"
	"agentopo/internal/sandbox"
	"agentopo/internal/workspace"
)

const (
	liveDistro = "agentopo-test-daemon"
	// liveMarker in the folder of the background process makes it use a real environment.
	liveMarker = "live"
	// leaveCommand opens a sandbox and exits, like a terminal that is closed afterwards.
	leaveCommand = "open-and-leave"
	livePatience = 15 * time.Minute
)

func liveEnvironment(stateDir string, progress io.Writer) (linuxenv.Environment, error) {
	if runtime.GOOS == "windows" {
		return linuxenv.NewWSL(stateDir, linuxenv.WithDistroName(liveDistro), linuxenv.WithProgress(progress))
	}
	return linuxenv.NewHost(stateDir, linuxenv.WithProgress(progress))
}

func openLive(stateDir string) sandbox.OpenFunc {
	return func(ctx context.Context, _ sandbox.Backend, progress io.Writer, opts ...sandbox.Option) (*sandbox.Manager, error) {
		env, err := liveEnvironment(stateDir, progress)
		if err != nil {
			return nil, err
		}
		return sandbox.OpenGVisor(ctx, env, progress, append([]sandbox.Option{sandbox.WithStateDir(stateDir)}, opts...)...)
	}
}

func openAndLeave(stateDir, project string) error {
	cfg := config.Default()
	cfg.Image, cfg.Workspace.Host, cfg.Network.Egress = config.WorkbenchImage, project, config.NetworkEgressNone
	ctx, cancel := context.WithTimeout(context.Background(), livePatience)
	defer cancel()
	access, closed, err := daemon.NewClient(stateDir, testVersion, daemon.Start).Open(ctx, daemon.OpenRequest{Config: cfg, Keep: true}, daemon.Observer{Progress: os.Stderr})
	if err != nil || access == nil {
		return fmt.Errorf("open: %+v: %w", closed, errors.Join(err, closed.Err))
	}
	return json.NewEncoder(os.Stdout).Encode(access)
}

func enter(t *testing.T, info sandbox.AccessInfo, command string) string {
	t.Helper()
	key, err := os.ReadFile(info.KeyFile)
	if err != nil {
		t.Fatalf("read key: %v", err)
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		t.Fatalf("parse key: %v", err)
	}
	client, err := ssh.Dial("tcp", net.JoinHostPort(info.Host, strconv.Itoa(info.Port)), &ssh.ClientConfig{
		User: info.User, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, Timeout: 20 * time.Second, HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatalf("enter the sandbox: %v", err)
	}
	defer func() { _ = client.Close() }()
	session, err := client.NewSession()
	if err != nil {
		t.Fatalf("open session: %v", err)
	}
	out, err := session.CombinedOutput(command)
	if err != nil {
		t.Fatalf("%s: %v: %s", command, err, out)
	}
	return strings.TrimSpace(string(out))
}

// liveDaemon is a background process with a real environment.
type liveDaemon struct {
	client   *daemon.Client
	stateDir string
	env      linuxenv.Environment
	// wrapper leads into the environment; it is empty on Linux.
	wrapper []string
}

// openLiveDaemon installs an environment that the background process will use, and removes it after the test.
// AGENTOPO_TEST_STATE keeps it in a folder with a short path for the next run.
func openLiveDaemon(t *testing.T) liveDaemon {
	t.Helper()
	stateDir, reuse := os.LookupEnv("AGENTOPO_TEST_STATE")
	if !reuse {
		stateDir = t.TempDir()
	}
	l := liveDaemon{stateDir: stateDir}
	switch {
	case runtime.GOOS == "windows" && os.Getenv("AGENTOPO_TEST_WSL") != "":
		l.wrapper = []string{"wsl.exe", "--distribution", liveDistro, "--cd", "/", "--exec"}
	case runtime.GOOS == "linux" && os.Getenv("AGENTOPO_TEST_HOST") != "":
	default:
		t.Skip("set AGENTOPO_TEST_WSL=1 (Windows) or AGENTOPO_TEST_HOST=1 (disposable Linux machine)")
	}
	var err error
	if l.env, err = liveEnvironment(l.stateDir, t.Output()); err != nil {
		t.Fatalf("open environment: %v", err)
	}
	if err := l.env.Setup(t.Context(), func([]string) (bool, error) { return true, nil }); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}
	l.client = daemon.NewClient(l.stateDir, testVersion, daemon.Start)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 2*time.Minute)
		defer cancel()
		if _, err := l.client.Shutdown(ctx, true); err != nil && !errors.Is(err, daemon.ErrNotRunning) {
			t.Errorf("Shutdown() error: %v", err)
		}
		if reuse {
			return
		}
		if err := l.env.Remove(ctx, true); err != nil {
			t.Errorf("Remove() error: %v", err)
		}
	})
	folder := filepath.Join(l.stateDir, "daemon")
	if err := errors.Join(os.MkdirAll(folder, 0o700), os.WriteFile(filepath.Join(folder, liveMarker), nil, 0o600)); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	return l
}

func (l liveDaemon) kill(t *testing.T) {
	t.Helper()
	status, err := l.client.Status(t.Context())
	if err != nil {
		t.Fatalf("Status() error: %v", err)
	}
	process, err := os.FindProcess(status.PID)
	if err != nil {
		t.Fatalf("find process: %v", err)
	}
	if err := process.Kill(); err != nil {
		t.Fatalf("kill: %v", err)
	}
}

func (l liveDaemon) running(ctx context.Context) (int, error) {
	list := slices.Concat(l.wrapper, []string{"docker", "ps", "--quiet"})
	out, err := exec.CommandContext(ctx, list[0], list[1:]...).Output()
	return len(strings.Fields(string(out))), err
}

// awaitStop returns when the engine no longer runs any sandbox.
func (l liveDaemon) awaitStop(t *testing.T) {
	t.Helper()
	for start := time.Now(); ; time.Sleep(time.Second) {
		count, err := l.running(t.Context())
		if err == nil && count == 0 {
			t.Logf("all sandboxes stopped after %s", time.Since(start).Round(time.Second))
			return
		}
		if time.Since(start) > time.Minute {
			t.Fatalf("sandboxes still run without a background process: %d, %v", count, err)
		}
	}
}

// liveSession is a sandbox that must survive every interruption.
type liveSession struct {
	id     string
	access sandbox.AccessInfo
	// lines is what notes.txt in the workspace and in the home directory must contain.
	lines []string
}

func (l liveDaemon) open(t *testing.T) *liveSession {
	t.Helper()
	opener := exec.CommandContext(t.Context(), os.Args[0], leaveCommand, l.stateDir, t.TempDir())
	opener.Stderr = t.Output()
	start := time.Now()
	out, err := opener.Output()
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	s := &liveSession{}
	if err := json.Unmarshal(out, &s.access); err != nil {
		t.Fatalf("address %q: %v", out, err)
	}
	status, err := l.client.Status(t.Context())
	if err != nil {
		t.Fatalf("Status() error: %v", err)
	}
	for _, open := range status.Sessions {
		if open.Access != nil && *open.Access == s.access {
			s.id = open.ID
		}
	}
	t.Logf("opened %s in %s, and the process that asked for it has ended", s.id, time.Since(start).Round(time.Second))
	return s
}

func (s *liveSession) write(t *testing.T, line string) {
	t.Helper()
	s.lines = append(s.lines, line)
	enter(t, s.access, "echo "+line+" >>/workspace/notes.txt; echo "+line+" >>~/notes.txt")
}

func (l liveDaemon) resume(t *testing.T, s *liveSession) {
	t.Helper()
	start := time.Now()
	access, closed, err := l.client.Resume(t.Context(), s.id, daemon.ResumeRequest{Keep: true}, daemon.Observer{})
	if err != nil || access == nil || *access != s.access {
		t.Errorf("Resume(%s) = %+v, %+v, %v; want the address %+v", s.id, access, closed, err, s.access)
		return
	}
	t.Logf("resumed %s in %s", s.id, time.Since(start).Round(time.Second))
}

func (s *liveSession) check(t *testing.T) {
	t.Helper()
	want := strings.Join(s.lines, "\n")
	if got := enter(t, s.access, "cat /workspace/notes.txt; echo --; cat ~/notes.txt"); got != want+"\n--\n"+want {
		t.Errorf("files of %s = %q, want %q in both places", s.id, got, want)
	}
}

// TestLiveDaemon needs AGENTOPO_TEST_WSL=1 on Windows or AGENTOPO_TEST_HOST=1 on a disposable Linux machine.
func TestLiveDaemon(t *testing.T) {
	l := openLiveDaemon(t)
	first, second := l.open(t), l.open(t)
	if got := enter(t, first.access, "uname -r | grep -o gvisor"); got != "gvisor" {
		t.Errorf("kernel = %q, want gVisor", got)
	}

	terminate := func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("only WSL ends the whole environment with the user's session")
		}
		if out, err := exec.CommandContext(t.Context(), "wsl.exe", "--terminate", liveDistro).CombinedOutput(); err != nil {
			t.Fatalf("terminate: %v: %s", err, out)
		}
	}
	for _, tc := range []struct {
		name      string
		interrupt func(t *testing.T)
	}{
		{"killed", func(t *testing.T) {
			l.kill(t)
			l.awaitStop(t)
		}},
		{"killed while closing", func(t *testing.T) {
			// Windows gives programs a few seconds at logoff and then ends them.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() { _, _ = l.client.Shutdown(ctx, true) }()
			time.Sleep(1500 * time.Millisecond)
			l.kill(t)
			l.awaitStop(t)
		}},
		{"restart", func(t *testing.T) {
			l.kill(t)
			terminate(t)
		}},
		{"environment lost", func(t *testing.T) {
			terminate(t)
			eventually(t, "the background process gives the sandboxes up", func() bool {
				status, err := l.client.Status(t.Context())
				return err == nil && len(status.Sessions) == 0
			})
			status, err := l.client.Status(t.Context())
			if err != nil || len(status.Ended) != 2 {
				t.Errorf("Status() = %+v, %v; want both failures reported", status, err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := strings.ReplaceAll(tc.name, " ", "-")
			first.write(t, line)
			second.write(t, line)
			tc.interrupt(t)
			var resuming sync.WaitGroup
			for _, s := range []*liveSession{first, second} {
				resuming.Go(func() { l.resume(t, s) })
			}
			resuming.Wait()
			if count, err := l.running(t.Context()); err != nil || count != 2 {
				t.Errorf("%d sandboxes run, %v; want only the two resumed ones", count, err)
			}
			first.check(t)
			second.check(t)
		})
	}
	l.finish(t, first, second)
}

// finish closes one session normally and saves the changes of the other after another kill, without resuming it.
func (l liveDaemon) finish(t *testing.T, closed, salvaged *liveSession) {
	t.Helper()
	got, err := l.client.Close(t.Context(), closed.id)
	if err != nil || got.Err != nil || got.Result.CleanupErr != nil || !onlyNotes(got.Result.Changes) {
		t.Errorf("Close() = %+v, %v", got, err)
	}
	l.kill(t)
	l.awaitStop(t)
	mgr, err := sandbox.OpenGVisor(t.Context(), l.env, t.Output(), sandbox.WithStateDir(l.stateDir))
	if err != nil {
		t.Fatalf("OpenGVisor() error: %v", err)
	}
	defer func() { _ = mgr.Close() }()
	if err := mgr.Stop(t.Context(), salvaged.id, false); err != nil {
		t.Errorf("Stop() error: %v", err)
	}
	for _, s := range []*liveSession{closed, salvaged} {
		want := strings.Join(s.lines, "\n") + "\n"
		notes, err := os.ReadFile(filepath.Join(l.stateDir, "results", s.id, "files", "notes.txt"))
		if err != nil || string(notes) != want {
			t.Errorf("saved notes of %s = %q, %v; want %q", s.id, notes, err, want)
		}
		if gaps := l.lostMonitoring(t, s.id); gaps == 0 {
			t.Errorf("the log of %s does not show the interruptions", s.id)
		}
	}
}

func onlyNotes(changes workspace.Result) bool {
	return len(changes.Changes) == 1 && changes.Changes[0].Path == "notes.txt" && changes.Changes[0].Kind == workspace.Created
}

func (l liveDaemon) lostMonitoring(t *testing.T, id string) int {
	t.Helper()
	log, err := audit.NewStore(l.stateDir).Open(id)
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	defer func() { _ = log.Close() }()
	gaps := 0
	for dec := audit.NewDecoder(log); ; {
		e, err := dec.Next()
		if errors.Is(err, io.EOF) {
			return gaps
		}
		if err != nil {
			t.Fatalf("read log: %v", err)
		}
		if e.Reason == audit.GapMonitorLost {
			gaps++
		}
	}
}
