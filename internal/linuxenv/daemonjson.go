package linuxenv

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// systemDisk limits what a sandbox can write outside its volumes, such as packages that it installs.
const systemDisk = "20g"

type dockerRuntime struct {
	Path        string   `json:"path"`
	RuntimeArgs []string `json:"runtimeArgs"`
}

// addRuntime registers the gVisor runtime in a Docker daemon.json and keeps every other setting.
func addRuntime(current []byte) ([]byte, error) {
	config, runtimes, err := parseDaemonConfig(current)
	if err != nil {
		return nil, err
	}
	if err := checkRuntimeOwner(runtimes); err != nil {
		return nil, err
	}
	entry, err := json.Marshal(dockerRuntime{
		Path:        runscPath,
		RuntimeArgs: []string{"--pod-init-config=" + traceFile, "--allow-suid", "--overlay2=root:self,size=" + systemDisk},
	})
	if err != nil {
		return nil, fmt.Errorf("encode runtime: %w", err)
	}
	runtimes[RuntimeName] = entry
	return encodeDaemonConfig(config, runtimes)
}

// removeRuntime reverses addRuntime. It returns nil when no setting is left.
func removeRuntime(current []byte) ([]byte, error) {
	config, runtimes, err := parseDaemonConfig(current)
	if err != nil {
		return nil, err
	}
	if err := checkRuntimeOwner(runtimes); err != nil {
		return nil, err
	}
	delete(runtimes, RuntimeName)
	if len(runtimes) == 0 {
		delete(config, "runtimes")
		if len(config) == 0 {
			return nil, nil
		}
	}
	return encodeDaemonConfig(config, runtimes)
}

func parseDaemonConfig(current []byte) (config, runtimes map[string]json.RawMessage, err error) {
	config, runtimes = map[string]json.RawMessage{}, map[string]json.RawMessage{}
	if len(bytes.TrimSpace(current)) == 0 {
		return config, runtimes, nil
	}
	if err := json.Unmarshal(current, &config); err != nil {
		return nil, nil, fmt.Errorf("read Docker daemon.json: %w", err)
	}
	if raw, ok := config["runtimes"]; ok {
		if err := json.Unmarshal(raw, &runtimes); err != nil {
			return nil, nil, fmt.Errorf("read runtimes in Docker daemon.json: %w", err)
		}
	}
	// JSON null decodes to a nil map.
	if config == nil {
		config = map[string]json.RawMessage{}
	}
	if runtimes == nil {
		runtimes = map[string]json.RawMessage{}
	}
	return config, runtimes, nil
}

func checkRuntimeOwner(runtimes map[string]json.RawMessage) error {
	raw, ok := runtimes[RuntimeName]
	if !ok {
		return nil
	}
	var existing dockerRuntime
	if err := json.Unmarshal(raw, &existing); err != nil || existing.Path != runscPath {
		return fmt.Errorf("docker runtime %q: %w", RuntimeName, ErrNotOurs)
	}
	return nil
}

func encodeDaemonConfig(config, runtimes map[string]json.RawMessage) ([]byte, error) {
	if len(runtimes) > 0 {
		raw, err := json.Marshal(runtimes)
		if err != nil {
			return nil, fmt.Errorf("encode runtimes: %w", err)
		}
		config["runtimes"] = raw
	}
	out, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode Docker daemon.json: %w", err)
	}
	return append(out, '\n'), nil
}
