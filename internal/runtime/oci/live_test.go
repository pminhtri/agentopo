package oci_test

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"agentopo/internal/config"
	"agentopo/internal/runtime"
	"agentopo/internal/runtime/oci"
)

// TestLiveIsolation runs against a real engine: AGENTOPO_TEST_ENGINE=podman go test -run Live ./internal/runtime/oci
func TestLiveIsolation(t *testing.T) {
	t.Parallel()

	backend := os.Getenv("AGENTOPO_TEST_ENGINE")
	if backend == "" {
		t.Skip("set AGENTOPO_TEST_ENGINE to docker or podman")
	}
	engine, err := oci.NewResolver().Resolve(t.Context(), config.RuntimeBackend(backend), nil)
	if err != nil {
		t.Fatalf("Resolve() error: %v", err)
	}

	id, err := runtime.NewSessionID()
	if err != nil {
		t.Fatalf("NewSessionID() error: %v", err)
	}
	image := "docker.io/library/alpine:3.22"
	if custom := os.Getenv("AGENTOPO_TEST_IMAGE"); custom != "" {
		image = custom
	}
	dir := t.TempDir()
	info, err := engine.Create(t.Context(), runtime.SandboxSpec{
		SessionID: id,
		Image:     image,
		Command: []string{"sh", "-c", `echo "routes=$(grep -c eth0 /proc/net/route) default=$(awk '$2 == "00000000"' /proc/net/route | wc -l) v6=$(grep -c eth0 /proc/net/if_inet6)"
			echo "memory=$(cat /sys/fs/cgroup/memory.max) swap=$(cat /sys/fs/cgroup/memory.swap.max) pids=$(cat /sys/fs/cgroup/pids.max)"; exit 7`},
		WorkspaceHost:      dir,
		WorkspaceContainer: "/workspace",
		CPUs:               1,
		Memory:             "128m",
		PIDsLimit:          64,
		NetworkEgress:      config.NetworkEgressProxy,
	})
	if err != nil {
		t.Fatalf("Create() error: %v", err)
	}
	if info.Network != "agentopo-"+id {
		t.Errorf("Network = %q, want the session's own network", info.Network)
	}

	var out bytes.Buffer
	code, err := engine.Attach(t.Context(), id, runtime.IOStreams{Stdout: &out, Stderr: &out})
	if err != nil || code != 7 {
		t.Errorf("Attach() = (%d, %v), want (7, nil); output: %s", code, err, out.String())
	}
	for _, want := range []string{"default=0 v6=0", "memory=134217728 swap=0 pids=64"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("sandbox output missing %q in:\n%s", want, out.String())
		}
	}

	if err := engine.Remove(t.Context(), id, true); err != nil {
		t.Fatalf("Remove() error: %v", err)
	}
	left, err := oci.NewExecRunner(backend).RunOutput(t.Context(), "volume", "ls", "--quiet", "--filter", "label=agentopo.session_id="+id)
	if err != nil || len(bytes.TrimSpace(left)) != 0 {
		t.Errorf("volume left behind: %q, %v", left, err)
	}
}
