package provider_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentopo/internal/provider"
)

const ownProvider = `key_env: EXAMPLE_KEY
host: api.example.com
header: X-Goog-Api-Key
allow: ["POST /v1beta/models/*:generateContent"]
refuse_keys: {root-: it is a root key}
env: {EXAMPLE_URL: "{{base_url}}/v1beta", EXAMPLE_KEY: "{{placeholder}}"}
env_defaults: {EXAMPLE_TELEMETRY: "off"}
`

func load(t *testing.T, name, content string) (provider.Catalog, error) {
	t.Helper()
	dir := t.TempDir()
	folder := filepath.Join(dir, provider.UserFolder)
	if err := errors.Join(os.Mkdir(folder, 0o750), os.WriteFile(filepath.Join(folder, name+".yaml"), []byte(content), 0o600)); err != nil {
		t.Fatalf("write providers: %v", err)
	}
	return provider.Load(dir)
}

func TestLoadBuiltInProviders(t *testing.T) {
	t.Parallel()

	catalog, err := provider.Load(t.TempDir())
	if err != nil || len(catalog) < 2 {
		t.Fatalf("Load() = %d providers, %v", len(catalog), err)
	}
	for name, p := range catalog {
		env := map[string]string{}
		p.Configure(env, "http://172.18.0.2:3129")
		for variable, value := range env {
			if strings.Contains(value, "{{") {
				t.Errorf("%s: %s = %q was not filled in", name, variable, value)
			}
		}
		if err := p.CheckEnv(map[string]string{p.KeyEnv: "x"}); err == nil {
			t.Errorf("%s: a visible key next to the brokered one was accepted", name)
		}
		for prefix := range p.RefuseKeys {
			if err := p.CheckKey(prefix + "SECRET"); err == nil || strings.Contains(err.Error(), "SECRET") {
				t.Errorf("%s: CheckKey() error = %v, want one without the key", name, err)
			}
		}
	}
}

func TestLoadAddsOwnProviders(t *testing.T) {
	t.Parallel()

	catalog, err := load(t, "example", ownProvider)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	p, err := catalog.Find("example")
	if err != nil {
		t.Fatalf("Find() error: %v", err)
	}
	env := map[string]string{"EXAMPLE_TELEMETRY": "on"}
	if err := p.CheckEnv(env); err != nil {
		t.Errorf("CheckEnv() error: %v", err)
	}
	p.Configure(env, "http://broker:1")
	if env["EXAMPLE_URL"] != "http://broker:1/v1beta" || env["EXAMPLE_TELEMETRY"] != "on" || env["EXAMPLE_KEY"] == "" {
		t.Errorf("environment = %v", env)
	}
	if p.CheckKey("ordinary") != nil || p.CheckKey("root-key") == nil {
		t.Error("refuse_keys was not applied")
	}

	for name := range catalog {
		replaced, err := load(t, name, ownProvider)
		if err != nil || replaced[name].Host != "api.example.com" {
			t.Errorf("own definition did not replace %s: %+v, %v", name, replaced[name], err)
		}
	}
	if _, err := catalog.Find("absent"); err == nil || !strings.Contains(err.Error(), "example") {
		t.Errorf("Find(absent) error = %v, want the known names", err)
	}
}

func TestLoadRejectsUnsafeProviders(t *testing.T) {
	t.Parallel()

	for name, change := range map[string][2]string{
		"key instead of variable": {"key_env: EXAMPLE_KEY", "key_env: sk-value"},
		"url as host":             {"host: api.example.com", "host: http://api.example.com"},
		"wildcard host":           {"host: api.example.com", `host: "*.example.com"`},
		"address as host":         {"host: api.example.com", "host: 10.0.0.1"},
		"header injection":        {"header: X-Goog-Api-Key", `header: "X-Api-Key: a\r\nX"`},
		"header without a key":    {"header: X-Goog-Api-Key", "header: Host"},
		"any path":                {"/v1beta/models/*:generateContent", "/"},
		"parent path":             {"/v1beta/models/*:generateContent", "/v1/../admin"},
		"destructive method":      {"POST /v1beta", "DELETE /v1beta"},
		"no requests":             {`["POST /v1beta/models/*:generateContent"]`, "[]"},
		"broker never mentioned":  {"{{base_url}}", "http://api.example.com"},
		"invalid variable":        {"EXAMPLE_URL", "EXAMPLE-URL"},
		"unknown field":           {"refuse_keys", "refused_keys"},
	} {
		if !strings.Contains(ownProvider, change[0]) {
			t.Fatalf("%s: %q is not part of the example", name, change[0])
		}
		if _, err := load(t, "example", strings.Replace(ownProvider, change[0], change[1], 1)); err == nil {
			t.Errorf("%s: Load() = nil, want error", name)
		}
	}
}
