package hostgroup_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agentopo/internal/hostgroup"
)

func writeGroup(t *testing.T, stateDir, name, content string) {
	t.Helper()
	folder := filepath.Join(stateDir, hostgroup.UserFolder)
	if err := os.MkdirAll(folder, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(folder, name), []byte(content), 0o600); err != nil {
		t.Fatalf("write group: %v", err)
	}
}

func TestBuiltInGroups(t *testing.T) {
	t.Parallel()

	groups, err := hostgroup.Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	for _, name := range []string{"npm", "python", "go", "rust", "java", "dotnet", "ruby", "github"} {
		if len(groups[name].Hosts) == 0 {
			t.Errorf("group %s is missing", name)
		}
	}
	// Anybody can rent a place on these hosts, so an agent could send files to its own account.
	shared := []string{"storage.googleapis.com", "s3.amazonaws.com", "blob.core.windows.net", "cloudfront.net", "github.io"}
	for name, group := range groups {
		for _, host := range group.Hosts {
			if slices.ContainsFunc(shared, func(s string) bool { return host == s || strings.HasSuffix(host, "."+s) }) {
				t.Errorf("group %s allows the shared storage %s", name, host)
			}
		}
	}
}

func TestHosts(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	writeGroup(t, stateDir, "first.yaml", "hosts: [b.example.com, a.example.com]\n")
	writeGroup(t, stateDir, "second.yaml", "hosts: [a.example.com]\n")
	writeGroup(t, stateDir, "npm.yaml", "hosts: [npm.example.com]\n")
	groups, err := hostgroup.Load(stateDir)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if got, err := groups.Hosts([]string{"first", "second", "npm"}); err != nil || !slices.Equal(got, []string{"a.example.com", "b.example.com", "npm.example.com"}) {
		t.Errorf("Hosts() = %q, %v", got, err)
	}
	if _, err := groups.Hosts([]string{"absent"}); err == nil || !strings.Contains(err.Error(), "python") {
		t.Errorf("Hosts(absent) = %v, want the known groups", err)
	}
}

func TestLoadRejectsUnsafeGroups(t *testing.T) {
	t.Parallel()

	for _, content := range []string{"", "hosts: []\n", "hosts: ['*']\n", "hosts: ['*.example.com']\n", "hosts: [127.0.0.1]\n", "hosts: [localhost]\n", "hosts: ['https://example.com']\n", "ports: [22]\n"} {
		stateDir := t.TempDir()
		writeGroup(t, stateDir, "own.yaml", content)
		if groups, err := hostgroup.Load(stateDir); err == nil {
			t.Errorf("Load() accepts %q: %+v", content, groups["own"])
		}
	}
}
