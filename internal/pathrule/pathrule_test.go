package pathrule_test

import (
	"strings"
	"testing"

	"agentopo/internal/config"
	"agentopo/internal/pathrule"
)

func TestMatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		pattern string
		path    string
		want    bool
	}{
		{"**/.env", ".env", true},
		{"**/.env", "a/b/.env", true},
		{"**/.env", "a/.env/b", false},
		{"**/.env", ".environment", false},
		{"**/.env.*", "app/.env.local", true},
		{"**/*.pem", "certs/a.pem", true},
		{"**/.git/config", ".git/config", true},
		{"**/.git/config", "sub/.git/config", true},
		{"**/.git/config", ".git/hooks/config", false},
		{"secrets/**", "secrets/a/b", true},
		{"secrets/**", "other/secrets/a", false},
		{"a/**/b", "a/b", true},
		{"a/**/b", "a/x/y/b", true},
		{"*.key", "dir/a.key", false},
		{"**/.env", "app/.ENV", true},
		{"**/*.PEM", "Cert.pem", true},
	}
	for _, tc := range tests {
		rules, err := pathrule.Compile([]string{tc.pattern})
		if err != nil {
			t.Fatalf("Compile(%q) error: %v", tc.pattern, err)
		}
		if rule, got := rules.Match(tc.path); got != tc.want || (got && rule != tc.pattern) {
			t.Errorf("%q matches %q = (%q, %t), want %t", tc.pattern, tc.path, rule, got, tc.want)
		}
	}
}

func TestMatchStaysFastOnHostilePaths(t *testing.T) {
	t.Parallel()

	rules, err := pathrule.Compile([]string{strings.Repeat("**/a/", 20) + "b"})
	if err != nil {
		t.Fatalf("Compile() error: %v", err)
	}
	// Backtracking would never finish here.
	if _, ok := rules.Match(strings.Repeat("a/", 2000) + "c"); ok {
		t.Error("Match() = true, want false")
	}
}

func TestCompile(t *testing.T) {
	t.Parallel()

	if _, err := pathrule.Compile(config.Default().FS.DenyRead); err != nil {
		t.Errorf("default deny_read rules do not compile: %v", err)
	}
	for _, pattern := range []string{"", "/etc/passwd", "../x", "a//b", `a\b`, "[", "a**/b"} {
		if _, err := pathrule.Compile([]string{pattern}); err == nil {
			t.Errorf("Compile(%q) = nil, want error", pattern)
		}
	}
}
