// Package provider describes model providers as data, so that no agent or vendor is built into the code.
package provider

import (
	"embed"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"agentopo/internal/catalog"
	"agentopo/internal/config"
	"agentopo/internal/egress"
)

const (
	// UserFolder holds the user's own providers in the state directory. A project cannot supply it,
	// because whoever pairs a key with a host decides where the key goes.
	UserFolder = "providers"

	// placeholder is what an agent sees instead of a key. It opens nothing.
	placeholder = "held-by-agentopo"

	baseURLMark     = "{{base_url}}"
	placeholderMark = "{{placeholder}}"
)

// builtIn holds one file for each provider, in the same format as UserFolder.
//
//go:embed catalog/*.yaml
var builtIn embed.FS

// Provider tells where a key comes from, which server may receive it, and how agents find the broker.
type Provider struct {
	// KeyEnv is the variable on the host that holds the real key.
	KeyEnv          string `yaml:"key_env"`
	egress.Upstream `yaml:",inline"`
	// RefuseKeys maps key prefixes to the reason why such a key must not be used.
	RefuseKeys map[string]string `yaml:"refuse_keys"`
	// Env holds variables for the sandbox. The marks {{base_url}} and {{placeholder}} are filled in.
	Env map[string]string `yaml:"env"`
	// EnvDefaults is like Env, but the user's own settings win.
	EnvDefaults map[string]string `yaml:"env_defaults"`
}

// Catalog holds providers by name.
type Catalog map[string]Provider

// Load returns the built-in providers together with those from UserFolder in stateDir, which win.
func Load(stateDir string) (Catalog, error) {
	providers, err := catalog.Load[Provider](builtIn, "catalog")
	if err != nil {
		return nil, fmt.Errorf("built-in providers: %w", err)
	}
	own, err := catalog.Load[Provider](os.DirFS(stateDir), UserFolder)
	if err != nil {
		return nil, fmt.Errorf("providers in %s: %w", filepath.Join(stateDir, UserFolder), err)
	}
	maps.Copy(providers, own)
	return providers, nil
}

// Find returns a provider, or an error that lists the known ones.
func (c Catalog) Find(name string) (Provider, error) {
	p, ok := c[name]
	if !ok {
		return Provider{}, fmt.Errorf("unknown provider %q (known: %s; add others to the folder %s in the agentopo state directory)",
			name, catalog.Names(c), UserFolder)
	}
	return p, nil
}

// Check reports settings that are missing or unsafe.
func (p Provider) Check() error {
	if err := p.Validate(); err != nil {
		return err
	}
	if !config.ValidEnvName(p.KeyEnv) {
		return fmt.Errorf("key_env must name an environment variable, got %q", p.KeyEnv)
	}
	usesBroker := false
	for _, env := range []map[string]string{p.Env, p.EnvDefaults} {
		for name, value := range env {
			if !config.ValidEnvName(name) {
				return fmt.Errorf("invalid env variable name %q", name)
			}
			usesBroker = usesBroker || strings.Contains(value, baseURLMark)
		}
	}
	if !usesBroker {
		return fmt.Errorf("no env variable contains %s, so agents cannot find the broker", baseURLMark)
	}
	return nil
}

// CheckKey rejects keys that this provider must not receive. Its errors never contain the key.
func (p Provider) CheckKey(key string) error {
	if err := egress.CheckKey(key); err != nil {
		return err
	}
	for _, prefix := range slices.Sorted(maps.Keys(p.RefuseKeys)) {
		if strings.HasPrefix(key, prefix) {
			return fmt.Errorf("the key was refused: %s", p.RefuseKeys[prefix])
		}
	}
	return nil
}

// CheckEnv rejects user settings that would show the agent a real key or lead it around the broker.
func (p Provider) CheckEnv(env map[string]string) error {
	for _, name := range append(slices.Sorted(maps.Keys(p.Env)), p.KeyEnv) {
		if _, ok := env[name]; ok {
			return fmt.Errorf("remove %s from env: credentials sets up access without showing the key to the agent", name)
		}
	}
	return nil
}

// Configure adds the variables that lead agents to the broker at baseURL.
func (p Provider) Configure(env map[string]string, baseURL string) {
	for name, value := range p.EnvDefaults {
		if _, set := env[name]; !set {
			env[name] = p.Fill(value, baseURL)
		}
	}
	for name, value := range p.Env {
		env[name] = p.Fill(value, baseURL)
	}
}

// Fill replaces the marks for the broker's address and the placeholder in a setting.
func (Provider) Fill(text, baseURL string) string {
	return strings.NewReplacer(baseURLMark, baseURL, placeholderMark, placeholder).Replace(text)
}
