package daemon_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agentopo/internal/daemon"
)

const environmentFile = "environment"

// TestMain plays agentopo, because Start runs the current program a second time.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == daemon.Command && os.Args[2] == daemon.ServeCommand {
		os.Exit(serveForTest())
	}
	if len(os.Args) == 4 && os.Args[1] == leaveCommand {
		if err := openAndLeave(os.Args[2], os.Args[3]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func serveForTest() int {
	folder, err := os.Getwd()
	if err != nil {
		return 1
	}
	if err := os.WriteFile(environmentFile, []byte(strings.Join(os.Environ(), "\n")), 0o600); err != nil {
		return 1
	}
	stateDir := filepath.Dir(folder)
	open, limit, idle := (&fakeEngine{}).open(stateDir), time.Minute, 5*time.Second
	if _, err := os.Stat(liveMarker); err == nil {
		open, limit, idle = openLive(stateDir), livePatience, livePatience
	}
	// A test that fails to end it leaves it behind for a short time only.
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	if err := daemon.Run(ctx, daemon.Options{StateDir: stateDir, Version: testVersion, Open: open, Idle: idle}); err != nil {
		return 1
	}
	return 0
}

func TestStart(t *testing.T) {
	t.Setenv("EXAMPLE_SECRET", "value-of-the-terminal")
	stateDir := t.TempDir()
	client := daemon.NewClient(stateDir, testVersion, daemon.Start)
	f := &fixture{stateDir: stateDir, client: client}

	// Several terminals at the same time share one background process.
	var (
		starting sync.WaitGroup
		pids     [4]int
	)
	for i := range pids {
		cfg := newConfig(t)
		starting.Go(func() {
			own := daemon.NewClient(stateDir, testVersion, daemon.Start)
			if access, closed, err := own.Open(t.Context(), daemon.OpenRequest{Config: cfg, Keep: true}, daemon.Observer{}); err != nil || access == nil {
				t.Errorf("Open() = %+v, %+v, %v", access, closed, err)
			}
			status, err := own.Status(t.Context())
			if err != nil {
				t.Errorf("Status() error: %v", err)
			}
			pids[i] = status.PID
		})
	}
	starting.Wait()
	status, err := client.Status(t.Context())
	if err != nil || len(status.Sessions) != len(pids) || status.PID == os.Getpid() {
		t.Fatalf("Status() = %+v, %v; want %d sandboxes in another process", status, err, len(pids))
	}
	for _, pid := range pids {
		if pid != status.PID {
			t.Errorf("processes = %v, want only %d", pids, status.PID)
		}
	}
	environment, err := os.ReadFile(filepath.Join(stateDir, "daemon", environmentFile))
	if err != nil || strings.Contains(string(environment), "EXAMPLE_SECRET") || !strings.Contains(string(environment), "PATH=") {
		t.Errorf("environment of the background process: %v\n%s", err, environment)
	}

	process, err := os.FindProcess(status.PID)
	if err != nil {
		t.Fatalf("find process: %v", err)
	}
	if err := process.Kill(); err != nil {
		t.Fatalf("kill: %v", err)
	}
	eventually(t, "the killed process is gone", func() bool {
		now, err := client.Status(t.Context())
		return err != nil || now.PID != status.PID
	})
	// Its socket is still there and must not keep the next one from starting.
	f.mustOpen(t, newConfig(t))
	again, err := client.Status(t.Context())
	if err != nil || again.PID == status.PID || len(again.Sessions) != 1 {
		t.Fatalf("Status() = %+v, %v; want a new process", again, err)
	}
	last, err := os.FindProcess(again.PID)
	if err != nil {
		t.Fatalf("find process: %v", err)
	}
	if _, err := client.Shutdown(t.Context(), true); err != nil {
		t.Errorf("Shutdown() error: %v", err)
	}
	// Windows deletes the folder of the test only after the process has left it.
	if _, err := last.Wait(); err != nil {
		t.Errorf("wait for the process: %v", err)
	}
}
