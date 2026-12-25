package sandbox_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"agentopo/internal/audit"
	"agentopo/internal/config"
	agentruntime "agentopo/internal/runtime"
	"agentopo/internal/sandbox"
)

const keyScript = `
import json, os, glob, urllib.request
def attempt(name, url, data=None):
    try: print(name, urllib.request.urlopen(urllib.request.Request(url, data=data, headers={"content-type": "application/json", "anthropic-version": "2023-06-01"}), timeout=20).status)
    except urllib.error.HTTPError as e: print(name, e.code, e.read()[:120])
    except Exception as e: print(name, "FAILED", type(e).__name__)
attempt("anthropic", os.environ["ANTHROPIC_BASE_URL"] + "/v1/messages", b"{}")
attempt("openai", os.environ["OPENAI_BASE_URL"] + "/responses", b"{}")
attempt("google", os.environ["GOOGLE_GEMINI_BASE_URL"] + "/v1beta/models/gemini-3.5-flash-lite:generateContent?key=own", b"{}")
attempt("files", os.environ["OPENAI_BASE_URL"] + "/files")
attempt("direct", "https://api.openai.com/v1/models")
found = []
for path in glob.glob("/proc/[0-9]*/environ") + glob.glob("/proc/[0-9]*/cmdline") + [os.path.join(d, f) for top in ("/etc", "/root", "/home", "/tmp", "/run", "/workspace") for d, _, files in os.walk(top) for f in files if f != "key.py"]:
    try:
        if b"not-a-" + b"real-key" in open(path, "rb").read(): found.append(path)
    except OSError: pass
print("found", found)
`

// liveKey is invalid: a provider's refusal proves that it arrived, and nothing is billed.
const liveKey = "agentopo-test-not-a-real-key"

func (l liveEnv) liveKeys(t *testing.T) {
	t.Helper()
	cfg := liveConfig(t, map[string]string{"key.py": keyScript})
	cfg.Image = "docker.io/library/python:3.12-slim"
	cfg.Network.AllowDomains = []string{"api.openai.com"}
	cfg.Credentials = []string{"anthropic", "openai", "google"}
	sandbox.WithLookupEnv(func(string) (string, bool) { return liveKey, true })(l.mgr)

	inspected := make(chan string, 1)
	go func() {
		time.Sleep(8 * time.Second)
		full := slices.Concat(l.wrapper, []string{"sh", "-c", "docker inspect $(docker ps --quiet); ps -ef; docker image inspect $(docker image ls --quiet)"})
		out, _ := exec.CommandContext(t.Context(), full[0], full[1:]...).CombinedOutput()
		inspected <- string(out)
	}()
	res, out, err := l.execute(t.Context(), t, cfg, "python3 key.py; sleep 8")
	if err != nil || res.CleanupErr != nil {
		t.Fatalf("Run() = %+v, %v", res, err)
	}
	for _, want := range []string{"anthropic 401", "openai 401", "google 400", "files 403", "direct FAILED", "found []"} {
		if !strings.Contains(out, want) {
			t.Errorf("output is missing %q", want)
		}
	}
	if details := <-inspected; !strings.Contains(details, "agentopo.proxy_for") || strings.Contains(details, liveKey) {
		t.Errorf("container settings or processes were not checked, or contain the key (%d bytes)", len(details))
	}
	log, err := os.ReadFile(filepath.Join(l.stateDir, "audit", res.SessionID, "events.jsonl"))
	if err != nil || bytes.Contains(log, []byte(liveKey)) || !bytes.Contains(log, []byte("with the brokered key")) {
		t.Errorf("event log is wrong: %v\n%s", err, log)
	}
}

type agentCase struct {
	provider, image string
	isolation       config.Isolation
	command         []string
	// refusal is how the agent words the provider's answer to an invalid key.
	refusal string
	// resume is the option that continues a conversation, as the agent's own help names it.
	resume string
}

// liveAgents lists the built-in agents. Each one is installed by its name.
func liveAgents() []agentCase {
	const prompt = "Reply with OK"
	return []agentCase{
		// This image has no Node, no SSH server, and no user of its own.
		{provider: "anthropic", image: "docker.io/library/debian:bookworm-slim", command: []string{"claude", "-p", prompt}, refusal: "Not logged in", resume: "--continue"},
		{provider: "openai", image: config.WorkbenchImage, command: []string{"codex", "exec", "--skip-git-repo-check", prompt}, refusal: "401 Unauthorized", resume: "--last"},
		{provider: "google", image: config.WorkbenchImage, command: []string{"gemini", "-p", prompt}, refusal: "API key not valid", resume: "--resume"},
		{provider: "openai", image: config.WorkbenchImage, command: []string{"aider", "--no-git", "--yes-always", "--analytics-disable", "--model", "openai/gpt-5", "--message", prompt}, refusal: "AuthenticationError", resume: "--restore-chat-history"},
	}
}

// liveAgent proves that an agent starts by its name, and accepts the local address and the placeholder.
func (l liveEnv) liveAgent(t *testing.T, agent agentCase) {
	t.Helper()
	cfg := liveConfig(t, map[string]string{"README.md": "# Sample project\n"})
	cfg.Image, cfg.Credentials = agent.image, []string{agent.provider}
	if agent.isolation != "" {
		cfg.Isolation = agent.isolation
	}
	home := t.TempDir()
	sandbox.WithLookupEnv(func(string) (string, bool) { return liveKey, true })(l.mgr)
	sandbox.WithHost(func() (string, error) { return home, nil }, func(context.Context, []string) ([]byte, error) { return nil, errors.New("not installed") })(l.mgr)

	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	var out bytes.Buffer
	start := time.Now()
	res, err := l.mgr.Run(ctx, sandbox.RunRequest{
		Config: cfg, Command: agent.command, ByName: true, Keep: true, Streams: agentruntime.IOStreams{Stdout: &out, Stderr: &out},
		OnCreated: func(agentruntime.SandboxInfo) {
			t.Logf("ready after %s", time.Since(start).Round(time.Millisecond))
			start = time.Now()
		},
	})
	text := out.String()
	t.Logf("ran for %s: exit %d, error %v, cleanup %v\n%s", time.Since(start).Round(time.Millisecond), res.ExitCode, err, res.CleanupErr, text[max(0, len(text)-1500):])
	if err != nil || res.CleanupErr != nil {
		t.Fatalf("Run() = %+v, %v", res, err)
	}
	if !strings.Contains(text, agent.refusal) {
		t.Errorf("the output does not show the provider's refusal %q", agent.refusal)
	}
	events := l.events(t, res.SessionID)
	if events[0].Agent != agent.command[0] {
		t.Errorf("agent = %q, want %q", events[0].Agent, agent.command[0])
	}
	if !slices.ContainsFunc(events, func(e audit.Event) bool { return e.Kind == audit.KindNetConnect && e.Outcome == audit.OutcomeOK }) {
		t.Error("no request went through the broker")
	}

	out.Reset()
	resumed, err := l.mgr.Resume(ctx, sandbox.ResumeRequest{
		SessionID: res.SessionID, Args: []string{"--help"}, Streams: agentruntime.IOStreams{Stdout: &out, Stderr: &out},
	})
	if err != nil || resumed.CleanupErr != nil || resumed.ExitCode != 0 || !strings.Contains(out.String(), agent.resume) {
		t.Errorf("Resume() = %+v, %v; want a version that knows %s\n%s", resumed, err, agent.resume, out.String())
	}
}
