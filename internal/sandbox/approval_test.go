package sandbox_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"agentopo/internal/config"
	"agentopo/internal/sandbox"
)

func newConfigFile(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), config.DefaultFilename)
	if err := os.WriteFile(file, []byte("image: alpine\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return file
}

func concessionsOf(t *testing.T, stateDir, file string, cfg config.Config) []sandbox.Concession {
	t.Helper()
	fresh, _, err := sandbox.NewConcessions(stateDir, file, cfg)
	if err != nil {
		t.Fatalf("NewConcessions() error: %v", err)
	}
	return fresh
}

func TestConcessions(t *testing.T) {
	t.Parallel()

	stateDir, file := t.TempDir(), newConfigFile(t)
	tests := []struct {
		name   string
		change func(*config.Config)
		want   []sandbox.Concession
	}{
		{name: "defaults", change: func(*config.Config) {}},
		{
			name: "stricter than the defaults",
			change: func(c *config.Config) {
				c.FS.DenyRead = append(c.FS.DenyRead, "**/private/**")
				c.Resources = config.ResourcesConfig{CPUs: 1, Memory: "512m", PIDsLimit: 256, Disk: "500m"}
				c.Network.Egress, c.Network.AllowDomains = config.NetworkEgressNone, []string{"example.com"}
			},
		},
		{name: "session without a disk limit", change: func(c *config.Config) { c.Resources.Disk = "" }},
		{name: "patterns in other letter case", change: func(c *config.Config) { c.FS.DenyRead[0] = "**/.ENV" }},
		{name: "plain container", change: func(c *config.Config) { c.Isolation = config.IsolationContainer }, want: []sandbox.Concession{{"isolation", "container"}}},
		{name: "no log", change: func(c *config.Config) { c.FS.Audit = false }, want: []sandbox.Concession{{"fs.audit", "false"}}},
		{
			name: "fewer hidden files", want: []sandbox.Concession{{"fs.deny_read", "**/.env"}},
			change: func(c *config.Config) { c.FS.DenyRead = c.FS.DenyRead[1:] },
		},
		{
			name: "ways out", want: []sandbox.Concession{{"network.allow_groups", "npm"}, {"network.allow_domains", "docs.example.com"}, {"credentials", "openai"}},
			change: func(c *config.Config) {
				c.Network.AllowGroups, c.Network.AllowDomains, c.Credentials = []string{"npm"}, []string{" Docs.Example.com."}, []string{"openai"}
			},
		},
		{
			name: "more resources", want: []sandbox.Concession{{"resources.cpus", "8"}, {"resources.memory", "8g"}, {"resources.pids_limit", "4096"}, {"resources.disk", "200g"}},
			change: func(c *config.Config) {
				c.Resources = config.ResourcesConfig{CPUs: 8, Memory: "8g", PIDsLimit: 4096, Disk: "200g"}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			tc.change(&cfg)
			got := concessionsOf(t, stateDir, file, cfg)
			if !slices.Equal(got, tc.want) {
				t.Errorf("NewConcessions() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestApprovalsBelongToOneFile(t *testing.T) {
	t.Parallel()

	stateDir, file, other := t.TempDir(), newConfigFile(t), newConfigFile(t)
	cfg := config.Default()
	cfg.Network.AllowDomains = []string{"docs.example.com"}
	if err := sandbox.Approve(stateDir, file, concessionsOf(t, stateDir, file, cfg)); err != nil {
		t.Fatalf("Approve() error: %v", err)
	}
	if got := concessionsOf(t, stateDir, file, cfg); len(got) != 0 {
		t.Errorf("asked again for %+v", got)
	}
	if got := concessionsOf(t, stateDir, other, cfg); len(got) != 1 {
		t.Errorf("another project profits from the approval: %+v", got)
	}

	cfg.Network.AllowDomains = append(cfg.Network.AllowDomains, "hostile.test")
	want := []sandbox.Concession{{"network.allow_domains", "hostile.test"}}
	got, known, err := sandbox.NewConcessions(stateDir, file, cfg)
	if err != nil || !known || !slices.Equal(got, want) {
		t.Errorf("NewConcessions() after a change = %+v, %t, %v; want only what is new", got, known, err)
	}
}

func TestDamagedApprovalsAskAgain(t *testing.T) {
	t.Parallel()

	for name, content := range map[string]string{
		"damaged":         "{",
		"another version": `{"version":99,"approved":[{"setting":"isolation","value":"container"}]}`,
		"another file":    `{"version":1,"file":"elsewhere","approved":[{"setting":"isolation","value":"container"}]}`,
	} {
		stateDir, file := t.TempDir(), newConfigFile(t)
		cfg := config.Default()
		cfg.Isolation = config.IsolationContainer
		agreed := concessionsOf(t, stateDir, file, cfg)
		if err := sandbox.Approve(stateDir, file, agreed); err != nil {
			t.Fatalf("Approve() error: %v", err)
		}
		records, err := filepath.Glob(filepath.Join(stateDir, "approvals", "*"))
		if err != nil || len(records) != 1 {
			t.Fatalf("records = %q, %v; want one", records, err)
		}
		if err := os.WriteFile(records[0], []byte(content), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		if got := concessionsOf(t, stateDir, file, cfg); len(got) != 1 {
			t.Errorf("%s: a record that cannot be trusted counts as an approval", name)
		}
		if err := sandbox.Approve(stateDir, file, agreed); err != nil || len(concessionsOf(t, stateDir, file, cfg)) != 0 {
			t.Errorf("%s: Approve() = %v, want the record replaced", name, err)
		}
	}
}
