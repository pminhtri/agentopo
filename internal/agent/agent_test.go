package agent_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentopo/internal/agent"
	"agentopo/internal/provider"
)

const ownAgent = `command: [example, run]
version_command: [example, --version]
builder: registry.test/builder:1
install: |
  fetch example@{{version}}

  place "$PREFIX/bin/example"
env: {EXAMPLE_MODE: quiet}
provider: first
hosts: [login.example.test]
brokered_files: {.example/config: "url={{base_url}}"}
settings:
  - file: .example/settings.json
    keep: [theme, count, enabled, nested, list, long]
`

func load(t *testing.T, content string) (agent.Catalog, error) {
	t.Helper()
	dir := t.TempDir()
	folder := filepath.Join(dir, agent.UserFolder)
	if err := errors.Join(os.Mkdir(folder, 0o750), os.WriteFile(filepath.Join(folder, "example.yaml"), []byte(content), 0o600)); err != nil {
		t.Fatalf("write agents: %v", err)
	}
	return agent.Load(dir)
}

func example(t *testing.T) agent.Agent {
	t.Helper()
	catalog, err := load(t, ownAgent)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	return catalog["example"]
}

func TestBuiltInAgentsAreComplete(t *testing.T) {
	t.Parallel()

	catalog, err := agent.Load(t.TempDir())
	if err != nil || len(catalog) < 2 {
		t.Fatalf("Load() = %d agents, %v", len(catalog), err)
	}
	providers, err := provider.Load(t.TempDir())
	if err != nil {
		t.Fatalf("load providers: %v", err)
	}
	for name, a := range catalog {
		if _, err := providers.Find(a.Provider); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if !strings.Contains(a.Builder, "@sha256:") {
			t.Errorf("%s: builder %s is not pinned", name, a.Builder)
		}
		if script := a.InstallScript("1.2.3"); !strings.Contains(script, "1.2.3") || strings.Contains(script, "{{") {
			t.Errorf("%s: install script = %q", name, script)
		}
	}
}

func TestInstallScript(t *testing.T) {
	t.Parallel()

	if got, want := example(t).InstallScript("1.2.3"), `fetch example@1.2.3; place "$PREFIX/bin/example"`; got != want {
		t.Errorf("InstallScript() = %q, want %q", got, want)
	}
}

func TestLoadRejectsUnsafeAgents(t *testing.T) {
	t.Parallel()

	for name, change := range map[string][2]string{
		"no command":             {"[example, run]", "[]"},
		"option as command":      {"[example, run]", "[--privileged]"},
		"builder injects lines":  {"registry.test/builder:1", `"builder\nRUN x"`},
		"file outside home":      {".example/config:", `"../config":`},
		"absolute settings file": {"file: .example/settings.json", "file: /etc/passwd"},
		"all settings":           {"keep: [theme, count, enabled, nested, list, long]", "keep: []"},
		"file listed twice":      {".example/config:", ".example/settings.json:"},
		"invalid variable":       {"EXAMPLE_MODE", "EXAMPLE-MODE"},
		"unknown field":          {"hosts:", "host:"},
	} {
		if !strings.Contains(ownAgent, change[0]) {
			t.Fatalf("%s: %q is not part of the example", name, change[0])
		}
		if _, err := load(t, strings.Replace(ownAgent, change[0], change[1], 1)); err == nil {
			t.Errorf("%s: Load() = nil, want error", name)
		}
	}
}

func TestHostVersion(t *testing.T) {
	t.Parallel()

	for output, want := range map[string]string{
		"2.1.358 (Example)\n":      "2.1.358",
		"example-cli 0.180.0":      "0.180.0",
		"v1.2.3-beta.4+build":      "1.2.3-beta.4+build",
		"no version":               agent.Latest,
		"1.2.3; rm -rf /":          "1.2.3",
		"1.2.3-$(reboot) and more": "1.2.3",
	} {
		got := example(t).HostVersion(t.Context(), func(_ context.Context, command []string) ([]byte, error) {
			if command[0] != "example" {
				t.Errorf("command = %q", command)
			}
			return []byte(output), nil
		})
		if got != want {
			t.Errorf("HostVersion() for %q = %q, want %q", output, got, want)
		}
	}
	missing := func(context.Context, []string) ([]byte, error) { return nil, errors.New("not installed") }
	if got := example(t).HostVersion(t.Context(), missing); got != agent.Latest {
		t.Errorf("HostVersion() without the agent = %q, want the newest", got)
	}
}

func TestReadSettingsKeepsOnlyListedPlainValues(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	if copied, err := example(t).ReadSettings(home); err != nil || len(copied) != 0 {
		t.Errorf("ReadSettings() without a file = %+v, %v", copied, err)
	}
	write := func(content string) {
		if err := os.MkdirAll(filepath.Join(home, ".example"), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(home, ".example", "settings.json"), []byte(content), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	write(`{"theme":"dark","count":3,"enabled":true,"nested":{"key":"SECRET"},"list":["SECRET"],"long":"` + strings.Repeat("SECRET", 50) + `","token":"SECRET"}`)
	copied, err := example(t).ReadSettings(home)
	if err != nil || len(copied) != 1 {
		t.Fatalf("ReadSettings() = %+v, %v", copied, err)
	}
	if got := strings.Join(copied[0].Keys, " "); got != "theme count enabled" || strings.Contains(copied[0].Content, "SECRET") || !strings.Contains(copied[0].Content, `"theme": "dark"`) {
		t.Errorf("copied %q:\n%s", got, copied[0].Content)
	}

	write(`{"token":"SECRET"`)
	if _, err := example(t).ReadSettings(home); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("ReadSettings() of a damaged file error = %v, want one without its content", err)
	}
}
