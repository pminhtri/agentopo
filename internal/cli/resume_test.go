package cli_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentopo/internal/cli"
	"agentopo/internal/config"
)

func TestResume(t *testing.T) {
	writeConfig(t, "isolation: container\nruntime: podman\nimage: alpine\n")
	stateDir := t.TempDir()
	res := executeIn(t, stateDir, &fakeRuntime{}, "run", "--", "bash")
	if res.err != nil || !strings.Contains(res.stderr, "continue later with: agentopo resume") {
		t.Fatalf("run = %v:\n%s", res.err, res.stderr)
	}
	entries, err := os.ReadDir(filepath.Join(stateDir, "sessions"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("sessions = %v, %v", entries, err)
	}
	id := entries[0].Name()

	if res := executeIn(t, stateDir, &fakeRuntime{}, "run", "--rm", "--", "bash"); res.err != nil || strings.Contains(res.stderr, "resume") {
		t.Errorf("run --rm = %v:\n%s", res.err, res.stderr)
	}

	// The session knows its own backend, and needs no configuration file.
	if err := os.Remove(config.DefaultFilename); err != nil {
		t.Fatalf("remove config: %v", err)
	}
	res = executeIn(t, stateDir, &fakeRuntime{exitCode: 5}, "resume", id)
	if res.err == nil || res.err.Error() != "exit status 5" || !strings.Contains(res.stdout, "agent output") || !strings.Contains(res.stderr, "continuing session "+id) {
		t.Errorf("resume = %v:\n%s\n%s", res.err, res.stdout, res.stderr)
	}
	if res.backend.Isolation != config.IsolationContainer {
		t.Errorf("backend = %+v, want the one of the session", res.backend)
	}
	if res := executeIn(t, stateDir, &fakeRuntime{}, "resume", "--quiet"); res.err != nil || strings.Count(res.stderr, "\n") != 1 || !strings.Contains(res.stderr, "shares the host's kernel") {
		t.Errorf("resume without an ID = %v:\n%s", res.err, res.stderr)
	}
	if res := executeIn(t, stateDir, &fakeRuntime{}, "rm", id); res.err != nil || res.backend.Isolation != config.IsolationContainer {
		t.Errorf("rm = %v with %+v", res.err, res.backend)
	}
	if res := executeIn(t, stateDir, &fakeRuntime{}, "resume", id); res.err == nil {
		t.Error("resume of a deleted session = nil, want an error")
	}
}

// newSessions leaves two sessions of the current folder behind and returns their IDs, the last one first.
func newSessions(t *testing.T, stateDir string) (last, first string) {
	t.Helper()
	writeConfig(t, "isolation: container\nruntime: podman\nimage: alpine\n")
	var ids []string
	for range 2 {
		res := executeIn(t, stateDir, &fakeRuntime{}, "run", "--", "bash")
		_, rest, found := strings.Cut(res.stderr, "session=")
		if res.err != nil || !found {
			t.Fatalf("run = %v:\n%s", res.err, res.stderr)
		}
		id, _, _ := strings.Cut(rest, " ")
		// Some file systems keep times only roughly.
		at := time.Now().Add(time.Duration(len(ids)-5) * time.Minute)
		if err := os.Chtimes(filepath.Join(stateDir, "sessions", id, "session.yaml"), at, at); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
		ids = append(ids, id)
	}
	return ids[1], ids[0]
}

func TestResumeAsksWhichSession(t *testing.T) {
	stateDir := t.TempDir()
	last, first := newSessions(t, stateDir)
	for _, tc := range []struct {
		input, want string
		args        []string
	}{
		{input: "2\n", want: first},
		{input: first + "\n", want: first},
		{input: "7\nx\n1\n", want: last},
		{input: "\n", want: last},
		{input: "2\n", args: []string{"--no-tty"}, want: last},
		{input: "", want: last},
	} {
		// The order must not depend on the case before.
		for i, id := range []string{first, last} {
			at := time.Now().Add(time.Duration(i-5) * time.Minute)
			if err := os.Chtimes(filepath.Join(stateDir, "sessions", id, "session.yaml"), at, at); err != nil {
				t.Fatalf("chtimes: %v", err)
			}
		}
		res := executeWithInput(t, tc.input, stateDir, &fakeRuntime{}, append([]string{"resume"}, tc.args...)...)
		if res.err != nil || !strings.Contains(res.stderr, "continuing session "+tc.want) {
			t.Errorf("resume %q with %q = %v, want session %s:\n%s", tc.args, tc.input, res.err, tc.want, res.stderr)
		}
	}
	for _, input := range []string{"x\nx\nx\n1\n", "x"} {
		if res := executeWithInput(t, input, stateDir, &fakeRuntime{}, "resume"); res.err == nil || strings.Contains(res.stderr, "continuing") {
			t.Errorf("resume with %q = %v:\n%s", input, res.err, res.stderr)
		}
	}
}

func TestRunOffersEarlierSessions(t *testing.T) {
	stateDir := t.TempDir()
	_, first := newSessions(t, stateDir)
	for _, tc := range []struct {
		input string
		args  []string
		want  string
	}{
		{input: "2\n", args: []string{"--", "bash"}, want: "continuing session " + first},
		{input: "\n", args: []string{"--", "bash"}, want: "session="},
		{input: "1\n", args: []string{"--", "bash", "-c", "make"}, want: "session="},
		{input: "1\n", args: []string{"--", "python3"}, want: "session="},
		{input: "1\n", args: []string{"--rm", "--", "bash"}, want: "session="},
		{input: "", args: []string{"--", "bash"}, want: "session="},
	} {
		res := executeWithInput(t, tc.input, stateDir, &fakeRuntime{}, append([]string{"run"}, tc.args...)...)
		if res.err != nil || !strings.Contains(res.stderr, tc.want) {
			t.Errorf("run %q with %q = %v, want %q:\n%s", tc.args, tc.input, res.err, tc.want, res.stderr)
		}
	}
	if res := executeWithInput(t, "x", stateDir, &fakeRuntime{}, "run", "--", "bash"); res.err == nil {
		t.Errorf("run with an unclear answer = nil, want an error:\n%s", res.stderr)
	}
}

func TestResumeExplainsMissingConversation(t *testing.T) {
	writeConfig(t, "isolation: container\nruntime: podman\nimage: alpine\n")
	stateDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stateDir, "agents"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	definition := "command: [example]\nresume: [--continue]\nbuilder: registry.test/builder:1\ninstall: fetch example\n"
	if err := os.WriteFile(filepath.Join(stateDir, "agents", "example.yaml"), []byte(definition), 0o600); err != nil {
		t.Fatalf("write agent: %v", err)
	}
	if res := executeIn(t, stateDir, &fakeRuntime{agentImage: "image"}, "run", "example"); res.err != nil {
		t.Fatalf("run = %v:\n%s", res.err, res.stderr)
	}
	res := executeIn(t, stateDir, &fakeRuntime{agentImage: "image", exitCode: 1}, "resume")
	if res.err == nil || !strings.Contains(res.stderr, "--new-chat") {
		t.Errorf("resume = %v:\n%s", res.err, res.stderr)
	}
	res = executeIn(t, stateDir, &fakeRuntime{agentImage: "image"}, "resume", "--new-chat")
	if res.err != nil || strings.Contains(res.stderr, "--new-chat") {
		t.Errorf("resume --new-chat = %v:\n%s", res.err, res.stderr)
	}
}

func TestAllowAllDomainsIsAskedForEveryTime(t *testing.T) {
	writeConfig(t, "isolation: container\nruntime: podman\nimage: alpine\n")
	stateDir := t.TempDir()
	const warning = "every public host is allowed"
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{args: []string{"run", "--", "bash"}},
		{args: []string{"resume", "--allow-all-domains"}, want: true},
		{args: []string{"resume"}},
	} {
		// The fake engine has no proxy, so a run that needs one stops there.
		res := executeIn(t, stateDir, &fakeRuntime{}, tc.args...)
		if got := strings.Contains(res.stderr, warning); got != tc.want || (res.err != nil) != tc.want {
			t.Errorf("%q: warned %t with error %v, want %t:\n%s", tc.args, got, res.err, tc.want, res.stderr)
		}
	}
	if res := executeIn(t, stateDir, &fakeRuntime{}, "run", "--quiet", "--allow-all-domains", "--", "bash"); !strings.Contains(res.stderr, warning) {
		t.Errorf("run --quiet hides the warning:\n%s", res.stderr)
	}
}

func TestUnsavedChangesFailTheCommand(t *testing.T) {
	stateDir := t.TempDir()
	last, _ := newSessions(t, stateDir)
	res := executeIn(t, stateDir, &fakeRuntime{copyOutErr: errors.New("disk full")}, "resume", last)
	if exitErr, ok := errors.AsType[cli.ExitError](res.err); !ok || exitErr.Code != 1 || !strings.Contains(res.stderr, "disk full") {
		t.Errorf("resume = %v, want exit code 1:\n%s", res.err, res.stderr)
	}
	res = executeIn(t, stateDir, &fakeRuntime{copyOutErr: errors.New("disk full"), exitCode: 7}, "resume", last)
	if exitErr, ok := errors.AsType[cli.ExitError](res.err); !ok || exitErr.Code != 7 {
		t.Errorf("resume = %v, want the agent's own exit code", res.err)
	}
}

func TestPsShowsReadableSessions(t *testing.T) {
	stateDir := t.TempDir()
	last, first := newSessions(t, stateDir)
	if err := os.WriteFile(filepath.Join(stateDir, "sessions", first, "session.yaml"), []byte("damaged: ["), 0o600); err != nil {
		t.Fatalf("damage record: %v", err)
	}
	res := executeIn(t, stateDir, &fakeRuntime{}, "ps", "--all")
	if res.err != nil || !strings.Contains(res.stdout, last) || !strings.Contains(res.stderr, first) {
		t.Errorf("ps --all = %v:\n%s\n%s", res.err, res.stdout, res.stderr)
	}
}

func TestGuardEndsOnlyAfterAKill(t *testing.T) {
	t.Parallel()

	for input, want := range map[string]bool{"done\n": false, "": true} {
		rt := &fakeRuntime{killed: make(chan struct{})}
		res := executeWithInput(t, input, t.TempDir(), rt, "guard-session", "container", "podman", "deadbeef")
		killed := false
		select {
		case <-rt.killed:
			killed = true
		default:
		}
		if res.err != nil || killed != want || (want && res.backend.Runtime != config.RuntimePodman) {
			t.Errorf("guard with %q = %v, killed %t with %+v; want %t", input, res.err, killed, res.backend, want)
		}
	}
}

func TestResumeRejectsWrongArguments(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{{"deadbeef", "bash"}, {""}, {".."}, {"cafebabe"}} {
		if res := execute(t, &fakeRuntime{}, append([]string{"resume"}, args...)...); res.err == nil {
			t.Errorf("resume %q = nil, want an error", args)
		}
	}
}
