package sandbox_test

import (
	"errors"
	"testing"

	"agentopo/internal/config"
	"agentopo/internal/sandbox"
)

func TestSelectBackend(t *testing.T) {
	t.Parallel()

	const gvisor, container = config.IsolationGVisor, config.IsolationContainer
	configured := func(isolation config.Isolation, runtime config.RuntimeBackend) func() (sandbox.Backend, error) {
		return func() (sandbox.Backend, error) {
			return sandbox.Backend{Isolation: isolation, Runtime: runtime}, nil
		}
	}
	broken := func() (sandbox.Backend, error) { return sandbox.Backend{}, errors.New("broken config") }

	tests := []struct {
		name       string
		explicit   sandbox.Backend
		env        string
		configured func() (sandbox.Backend, error)
		want       sandbox.Backend
		wantErr    bool
	}{
		{name: "configuration", configured: configured(container, "podman"), want: sandbox.Backend{Isolation: container, Runtime: "podman"}},
		{name: "environment beats configuration", env: "docker", configured: configured(container, "podman"), want: sandbox.Backend{Isolation: container, Runtime: "docker"}},
		{name: "flag beats environment", explicit: sandbox.Backend{Runtime: " Podman "}, env: "docker", configured: configured(container, "auto"), want: sandbox.Backend{Isolation: container, Runtime: "podman"}},
		{name: "isolation flag", explicit: sandbox.Backend{Isolation: "Container"}, configured: configured(gvisor, "auto"), want: sandbox.Backend{Isolation: container, Runtime: "auto"}},
		{name: "gvisor flag drops the configured container engine", explicit: sandbox.Backend{Isolation: gvisor}, configured: configured(container, "podman"), want: sandbox.Backend{Isolation: gvisor, Runtime: "auto"}},
		{name: "flags bypass broken config", explicit: sandbox.Backend{Isolation: container, Runtime: "docker"}, configured: broken, want: sandbox.Backend{Isolation: container, Runtime: "docker"}},
		{name: "runtime alone still needs the config", explicit: sandbox.Backend{Runtime: "docker"}, configured: broken, wantErr: true},
		{name: "gvisor cannot use podman", explicit: sandbox.Backend{Runtime: "podman"}, configured: configured(gvisor, "auto"), wantErr: true},
		{name: "gvisor cannot use podman from the environment", env: "podman", configured: configured(gvisor, "auto"), wantErr: true},
		{name: "unknown runtime", explicit: sandbox.Backend{Runtime: "virtualbox"}, configured: configured(container, "auto"), wantErr: true},
		{name: "unknown isolation", explicit: sandbox.Backend{Isolation: "none"}, configured: configured(container, "auto"), wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := sandbox.SelectBackend(tc.explicit, tc.env, tc.configured)
			if (err != nil) != tc.wantErr {
				t.Fatalf("SelectBackend() error = %v, wantErr %t", err, tc.wantErr)
			}
			if err == nil && got != tc.want {
				t.Errorf("SelectBackend() = %+v, want %+v", got, tc.want)
			}
		})
	}
}
