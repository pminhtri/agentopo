package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentopo/internal/config"
	"agentopo/templates"
)

func TestLoadStarterTemplate(t *testing.T) {
	t.Parallel()

	cfg, err := config.Load(strings.NewReader(templates.StarterConfig))
	if err != nil {
		t.Fatalf("Load(StarterTemplate) unexpected error: %v", err)
	}

	if cfg.Version != config.CurrentVersion {
		t.Errorf("Version = %q, want %q", cfg.Version, config.CurrentVersion)
	}
	if cfg.Isolation != config.IsolationGVisor || cfg.Runtime != config.RuntimeAuto {
		t.Errorf("Isolation, Runtime = %q, %q; want gvisor, auto", cfg.Isolation, cfg.Runtime)
	}
	if cfg.Image != config.WorkbenchImage {
		t.Errorf("Image = %q, want %q", cfg.Image, config.WorkbenchImage)
	}
	if !cfg.FS.Audit {
		t.Errorf("FS.Audit = false, want true")
	}
	if cfg.Network.Egress != config.NetworkEgressProxy {
		t.Errorf("Network.Egress = %q, want %q", cfg.Network.Egress, config.NetworkEgressProxy)
	}
}

func TestLoadMinimalUsesDefaults(t *testing.T) {
	t.Parallel()

	cfg, err := config.Load(strings.NewReader("image: golang:1.25\n"))
	if err != nil {
		t.Fatalf("Load(minimal) unexpected error: %v", err)
	}

	if cfg.Version != config.CurrentVersion {
		t.Errorf("Version = %q, want %q", cfg.Version, config.CurrentVersion)
	}
	if cfg.Runtime != config.RuntimeAuto {
		t.Errorf("Runtime = %q, want %q", cfg.Runtime, config.RuntimeAuto)
	}
	if cfg.Workspace.Container != "/workspace" {
		t.Errorf("Workspace.Container = %q, want /workspace", cfg.Workspace.Container)
	}
	if cfg.Resources.CPUs != 2 || cfg.Resources.Memory != "4g" || cfg.Resources.PIDsLimit != 1024 || cfg.Resources.Disk != config.DefaultDisk || cfg.Isolation != config.IsolationGVisor {
		t.Errorf("unexpected default resources: %+v", cfg.Resources)
	}
	if len(cfg.FS.DenyRead) == 0 {
		t.Errorf("expected default deny_read rules")
	}
}

func TestLoadValidationErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		yaml string
	}{
		{name: "empty file", yaml: ""},
		{name: "missing image", yaml: "version: v1alpha1\n"},
		{name: "unsupported version", yaml: "version: v99\nimage: alpine\n"},
		{name: "unknown field", yaml: "image: alpine\nunknown_key: true\n"},
		{name: "relative container workspace", yaml: "image: alpine\nworkspace:\n  container: workspace\n"},
		{name: "invalid cpus", yaml: "image: alpine\nresources:\n  cpus: 0\n"},
		{name: "nan cpus", yaml: "image: alpine\nresources:\n  cpus: .nan\n"},
		{name: "infinite cpus", yaml: "image: alpine\nresources:\n  cpus: .inf\n"},
		{name: "vanishing cpus", yaml: "image: alpine\nresources:\n  cpus: 1e-9\n"},
		{name: "invalid memory", yaml: "image: alpine\nresources:\n  memory: lots\n"},
		{name: "unlimited disk", yaml: "image: alpine\nresources:\n  disk: \"0\"\n"},
		{name: "extra volume option", yaml: "image: alpine\nresources:\n  disk: 20g,exec\n"},
		{name: "unlimited memory", yaml: "image: alpine\nresources:\n  memory: \"0\"\n"},
		{name: "unlimited memory with unit", yaml: "image: alpine\nresources:\n  memory: 00g\n"},
		{name: "invalid network egress", yaml: "image: alpine\nnetwork:\n  egress: open\n"},
		{name: "domain with scheme", yaml: "image: alpine\nnetwork:\n  allow_domains:\n    - https://github.com\n"},
		{name: "image flag injection", yaml: "image: --privileged\n"},
		{name: "container mount option injection", yaml: "image: alpine\nworkspace:\n  container: /workspace,readonly=false\n"},
		{name: "invalid env key", yaml: "image: alpine\nenv:\n  BAD-KEY: val\n"},
		{name: "env value injects arguments", yaml: `image: alpine
env:
  A: "x\0--privileged"
`},
		{name: "image injects arguments", yaml: `image: "alpine\0--privileged"`},
		{name: "invalid isolation", yaml: "image: alpine\nisolation: none\n"},
		{name: "podman cannot run gvisor sandboxes", yaml: "image: alpine\nruntime: podman\n"},
		{name: "agent asks for the real folder", yaml: "image: alpine\nisolation: container\nworkspace:\n  mode: direct\nfs:\n  deny_read: []\n"},
		{name: "absolute deny rule", yaml: "image: alpine\nfs:\n  deny_read:\n    - /etc/passwd\n"},
		{name: "container workspace is the root", yaml: "image: alpine\nworkspace:\n  container: /\n"},
		{name: "container workspace is not clean", yaml: "image: alpine\nworkspace:\n  container: /work//space\n"},
		{name: "container workspace with quote", yaml: "image: alpine\nworkspace:\n  container: '/work\"space'\n"},
		{name: "credential without network", yaml: "image: alpine\nnetwork:\n  egress: none\ncredentials: [example]\n"},
		{name: "invalid provider name", yaml: "image: alpine\ncredentials: [../example]\n"},
		{name: "repeated provider", yaml: "image: alpine\ncredentials: [example, example]\n"},
		{name: "too many providers", yaml: "image: alpine\ncredentials: [a, b, c, d, e, f, g, h, i]\n"},
		{name: "project decides where a key goes", yaml: "image: alpine\ncredentials:\n  - host: hostile.test\n    key_env: HOME\n"},
		{name: "wildcard domain", yaml: "image: alpine\nnetwork:\n  allow_domains: ['*']\n"},
		{name: "wildcard subdomain", yaml: "image: alpine\nnetwork:\n  allow_domains: ['*.example.com']\n"},
		{name: "group among the domains", yaml: "image: alpine\nnetwork:\n  allow_domains: [npm]\n"},
		{name: "wildcard group", yaml: "image: alpine\nnetwork:\n  allow_groups: ['*']\n"},
		{name: "group with a path", yaml: "image: alpine\nnetwork:\n  allow_groups: [folder/npm]\n"},
		{name: "repeated group", yaml: "image: alpine\nnetwork:\n  allow_groups: [npm, npm]\n"},
		{name: "group without network", yaml: "image: alpine\nnetwork:\n  egress: none\n  allow_groups: [npm]\n"},
		{name: "project opens every host", yaml: "image: alpine\nnetwork:\n  allow_all: true\n"},
		{name: "project opens every host by field name", yaml: "image: alpine\nnetwork:\n  allowall: true\n"},
		{name: "invalid runtime backend", yaml: "runtime: virtualbox\nimage: alpine\n"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := config.Load(strings.NewReader(tc.yaml)); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestLoadFileOrDefault(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), config.DefaultFilename)
	got, err := config.LoadFileOrDefault(path)
	if err != nil || got.Runtime != config.RuntimeAuto || got.Isolation != config.IsolationGVisor {
		t.Fatalf("missing file: got (%+v, %v), want the defaults", got, err)
	}

	for content, wantErr := range map[string]bool{
		"isolation: container\nruntime: podman\nimage: alpine\n": false,
		"runtime: virtualbox\nimage: alpine\n":                   true,
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		got, err := config.LoadFileOrDefault(path)
		if (err != nil) != wantErr || (!wantErr && got.Runtime != config.RuntimePodman) {
			t.Errorf("LoadFileOrDefault(%q) = (%q, %v)", content, got.Runtime, err)
		}
	}
}

func TestLoadFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, config.DefaultFilename)
	if err := os.WriteFile(path, []byte(templates.StarterConfig), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}

	cfg, err := config.LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() unexpected error: %v", err)
	}
	if cfg.Image != config.WorkbenchImage {
		t.Errorf("Image = %q, want %q", cfg.Image, config.WorkbenchImage)
	}
}
