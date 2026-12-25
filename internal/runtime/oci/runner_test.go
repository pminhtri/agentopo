package oci_test

import (
	"errors"
	"strings"
	"testing"

	"agentopo/internal/runtime"
	"agentopo/internal/runtime/oci"
)

// The wrapped runner separates arguments with NUL characters, so one inside an argument would add flags.
func TestRunnerRefusesArgumentsItCannotPassOn(t *testing.T) {
	t.Parallel()

	for name, arg := range map[string]string{"NUL character": "A=x\x00--privileged", "longer than": strings.Repeat("x", 200_000)} {
		for _, runner := range []oci.Runner{oci.NewWrappedRunner([]string{"no-such-wrapper"}, "docker"), oci.NewExecRunner("no-such-engine")} {
			_, err := runner.RunOutput(t.Context(), "container", "create", "--env", arg)
			attachErr := runner.RunAttached(t.Context(), runtime.IOStreams{}, "container", "create", "--env", arg)
			if err == nil || attachErr == nil || !strings.Contains(err.Error(), name) || !strings.Contains(attachErr.Error(), name) {
				t.Errorf("errors = %v, %v; want both to mention %q", err, attachErr, name)
			}
		}
	}
}

func TestListSurvivesEndingSessions(t *testing.T) {
	t.Parallel()

	inspected := 0
	engine := oci.NewDocker(oci.WithRunner(&fakeRunner{onOutput: func(args []string) ([]byte, error) {
		if args[1] == "ls" {
			return []byte("a\n"), nil
		}
		if inspected++; inspected == 1 {
			return nil, errors.New("Error: No such container: a")
		}
		return []byte(`[{"Name":"/agentopo-aaaa","Config":{"Labels":{"agentopo.managed":"true","agentopo.session_id":"aaaa"}}}]`), nil
	}}))
	if got, err := engine.List(t.Context(), true); err != nil || len(got) != 1 {
		t.Errorf("List() = %+v, %v; want a second look", got, err)
	}
}
