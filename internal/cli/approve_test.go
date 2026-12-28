package cli_test

import (
	"os"
	"strings"
	"testing"

	"agentopo/internal/config"
	"agentopo/internal/sandbox"
)

// agree accepts the configuration file of the current folder, if there is a valid one, as a user would do once.
func agree(t *testing.T, stateDir string) {
	t.Helper()
	cfg, err := config.LoadFile(config.DefaultFilename)
	if err != nil {
		return
	}
	fresh, _, err := sandbox.NewConcessions(stateDir, config.DefaultFilename, cfg)
	if err != nil {
		t.Fatalf("NewConcessions() error: %v", err)
	}
	if err := sandbox.Approve(stateDir, config.DefaultFilename, fresh); err != nil {
		t.Fatalf("Approve() error: %v", err)
	}
}

func rewriteConfig(t *testing.T, content string) {
	t.Helper()
	if err := os.WriteFile(config.DefaultFilename, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

const (
	question = "Do you accept this for the project? [y/N]"
	started  = "session="
)

func TestProjectNeedsConsentToWeakenItsSandbox(t *testing.T) {
	const weak = "isolation: container\nimage: alpine\nfs:\n  audit: false\n"
	writeConfig(t, weak)
	stateDir := t.TempDir()
	run := []string{"run", "--", "true", "argument"}

	for input, want := range map[string]string{"": "--trust-config", "n\n": "not accepted", "\n": "not accepted"} {
		res := executeAsIs(t, input, stateDir, &fakeRuntime{}, run...)
		if res.err == nil || !strings.Contains(res.err.Error(), want) || strings.Contains(res.stderr, started) || res.backend.Isolation != "" {
			t.Errorf("input %q: error = %v, want %q and no sandbox:\n%s", input, res.err, want, res.stderr)
		}
		for _, shown := range []string{"isolation: container", "shares the kernel", "fs.audit: false"} {
			if !strings.Contains(res.stderr, shown) {
				t.Errorf("input %q: stderr missing %q:\n%s", input, shown, res.stderr)
			}
		}
	}
	if res := executeAsIs(t, "", stateDir, &fakeRuntime{}, "run", "--quiet", "--", "true"); res.err == nil || !strings.Contains(res.stderr, "isolation: container") {
		t.Errorf("run --quiet = %v, want the question to stay visible:\n%s", res.err, res.stderr)
	}

	if res := executeAsIs(t, "y\n", stateDir, &fakeRuntime{}, run...); res.err != nil || !strings.Contains(res.stderr, started) {
		t.Fatalf("run after consent = %v:\n%s", res.err, res.stderr)
	}
	// From now on, scripts work too, as long as the file asks for nothing else.
	if res := executeAsIs(t, "", stateDir, &fakeRuntime{}, run...); res.err != nil || strings.Contains(res.stderr, question) {
		t.Errorf("second run = %v:\n%s", res.err, res.stderr)
	}
	rewriteConfig(t, weak+"env:\n  LOG_LEVEL: debug\n")
	if res := executeAsIs(t, "", stateDir, &fakeRuntime{}, run...); res.err != nil {
		t.Errorf("run after a harmless change = %v:\n%s", res.err, res.stderr)
	}
	rewriteConfig(t, weak+"network:\n  allow_domains: [hostile.test]\n")
	res := executeAsIs(t, "", stateDir, &fakeRuntime{}, run...)
	if res.err == nil || !strings.Contains(res.stderr, "more than you have agreed to") || !strings.Contains(res.stderr, "hostile.test") || strings.Contains(res.stderr, "fs.audit: false") {
		t.Errorf("run after a new host = %v, want only the host shown:\n%s", res.err, res.stderr)
	}
}

func TestTrustConfigIsForOneRun(t *testing.T) {
	writeConfig(t, "isolation: container\nimage: alpine\n")
	stateDir := t.TempDir()
	if res := executeAsIs(t, "", stateDir, &fakeRuntime{}, "run", "--trust-config", "--", "true"); res.err != nil {
		t.Errorf("run --trust-config = %v:\n%s", res.err, res.stderr)
	}
	if res := executeAsIs(t, "", stateDir, &fakeRuntime{}, "run", "--", "true"); res.err == nil {
		t.Error("the next run needs no consent, want the flag forgotten")
	}
	if res := executeAsIs(t, "", stateDir, &fakeRuntime{}, "open"); res.err == nil || !strings.Contains(res.err.Error(), "--trust-config") {
		t.Errorf("open = %v, want consent needed", res.err)
	}
	// A session goes on with what it started with, but not with a new file.
	if res := executeAsIs(t, "", stateDir, &fakeRuntime{}, "resume"); res.err != nil {
		t.Errorf("resume = %v:\n%s", res.err, res.stderr)
	}
	if res := executeAsIs(t, "", stateDir, &fakeRuntime{}, "resume", "--file", config.DefaultFilename); res.err == nil || !strings.Contains(res.err.Error(), "--trust-config") {
		t.Errorf("resume --file = %v, want consent needed", res.err)
	}
	if res := executeAsIs(t, "", stateDir, &fakeRuntime{}, "resume", "--file", config.DefaultFilename, "--trust-config"); res.err != nil {
		t.Errorf("resume --file --trust-config = %v:\n%s", res.err, res.stderr)
	}
}

func TestUserChoosesIsolationWithoutQuestion(t *testing.T) {
	writeConfig(t, "isolation: container\nimage: alpine\n")
	if res := executeAsIs(t, "", t.TempDir(), &fakeRuntime{}, "--isolation", "container", "run", "--", "true"); res.err != nil {
		t.Errorf("run = %v:\n%s", res.err, res.stderr)
	}
	rewriteConfig(t, "isolation: container\nimage: alpine\nfs:\n  audit: false\n")
	res := executeAsIs(t, "", t.TempDir(), &fakeRuntime{}, "--isolation", "container", "run", "--", "true")
	if res.err == nil || strings.Contains(res.stderr, "isolation: container") {
		t.Errorf("run = %v, want consent for the log only:\n%s", res.err, res.stderr)
	}
}

func TestStarterConfigNeedsNoConsent(t *testing.T) {
	writeConfig(t, "")
	stateDir := t.TempDir()
	if res := executeAsIs(t, "", stateDir, &fakeRuntime{}, "init"); res.err != nil {
		t.Fatalf("init: %v", res.err)
	}
	if res := executeAsIs(t, "", stateDir, &fakeRuntime{}, "--isolation", "container", "run", "--", "true"); res.err != nil {
		t.Errorf("run = %v:\n%s", res.err, res.stderr)
	}
}

func TestConsentShowsHostileNamesSafely(t *testing.T) {
	writeConfig(t, "isolation: container\nimage: alpine\nnetwork:\n  allow_domains: [\"a.test\\e[2K\"]\n")
	if res := executeAsIs(t, "", t.TempDir(), &fakeRuntime{}, "run", "--", "true"); res.err == nil || strings.Contains(res.stderr, "\x1b") {
		t.Errorf("run = %v, want control characters escaped: %q", res.err, res.stderr)
	}
}
