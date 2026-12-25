package sandbox

import (
	"fmt"
	"net"
	"slices"
	"strconv"

	"agentopo/internal/provider"
	"agentopo/internal/sentinel"
)

const firstBrokerPort = 3129

type credential struct {
	name     string
	provider provider.Provider
	key      string
	port     string
}

// readCredentials reads keys at the last moment and never writes them anywhere.
func (m *Manager) readCredentials(stateDir string, names []string, env map[string]string) ([]credential, error) {
	if len(names) == 0 {
		return nil, nil
	}
	providers, err := provider.Load(stateDir)
	if err != nil {
		return nil, err
	}
	credentials := make([]credential, 0, len(names))
	claimed := make(map[string]string)
	for i, name := range names {
		p, err := providers.Find(name)
		if err != nil {
			return nil, fmt.Errorf("credentials: %w", err)
		}
		if err := p.CheckEnv(env); err != nil {
			return nil, err
		}
		for variable := range p.Env {
			if other, ok := claimed[variable]; ok {
				return nil, fmt.Errorf("credentials %s and %s both set %s; use one of them", other, name, variable)
			}
			claimed[variable] = name
		}
		key, err := readKey(p, name, m.lookupEnv)
		if err != nil {
			return nil, err
		}
		credentials = append(credentials, credential{name: name, provider: p, key: key, port: strconv.Itoa(firstBrokerPort + i)})
	}
	return credentials, nil
}

// ReadKeys returns the API keys of the named providers by environment variable. They are for another process of the
// same user that runs the session, and must never be written anywhere.
func ReadKeys(stateDir string, names []string, lookup func(string) (string, bool)) (map[string]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	providers, err := provider.Load(stateDir)
	if err != nil {
		return nil, err
	}
	keys := make(map[string]string, len(names))
	for _, name := range names {
		p, err := providers.Find(name)
		if err != nil {
			return nil, fmt.Errorf("credentials: %w", err)
		}
		if keys[p.KeyEnv], err = readKey(p, name, lookup); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

func readKey(p provider.Provider, name string, lookup func(string) (string, bool)) (string, error) {
	key, _ := lookup(p.KeyEnv)
	if err := p.CheckKey(key); err != nil {
		return "", fmt.Errorf("read the %s key from the environment variable %s: %w", name, p.KeyEnv, err)
	}
	return key, nil
}

// brokerURL is known once the proxy runs.
func (s *session) brokerURL(c credential) string {
	return "http://" + net.JoinHostPort(s.proxy.ip, c.port)
}

func (s *session) proxyConfig(ip, address string) sentinel.ProxyConfig {
	network := s.req.Config.Network
	cfg := sentinel.ProxyConfig{Listen: address, AllowDomains: slices.Clone(network.AllowDomains), AllowAll: network.AllowAll}
	for _, c := range s.credentials {
		// A direct connection would let the agent use a key of its own and send data to someone else's account.
		cfg.AllowDomains = slices.DeleteFunc(cfg.AllowDomains, c.provider.Serves)
		cfg.Brokers = append(cfg.Brokers, sentinel.BrokerConfig{Listen: net.JoinHostPort(ip, c.port), Upstream: c.provider.Upstream, Key: c.key})
	}
	return cfg
}
