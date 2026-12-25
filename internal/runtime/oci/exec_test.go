package oci_test

import (
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"agentopo/internal/config"
	"agentopo/internal/runtime"
	"agentopo/internal/runtime/oci"
)

func TestExecNeedsRunningSandbox(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		status, managed string
		want            error
	}{
		{status: "running", managed: "true"},
		{status: "created", managed: "true", want: runtime.ErrNotRunning},
		{status: "running", managed: "false", want: runtime.ErrNotManaged},
	} {
		runner := &fakeRunner{onOutput: func([]string) ([]byte, error) {
			return []byte(`[{"Name":"/agentopo-4f8c2a1b","State":{"Status":"` + tc.status + `"},"Config":{"Labels":{"agentopo.managed":"` + tc.managed + `"}}}]`), nil
		}}
		err := oci.NewDocker(oci.WithRunner(runner)).Exec(t.Context(), "4f8c2a1b", runtime.IOStreams{}, "sh")
		if !errors.Is(err, tc.want) {
			t.Errorf("%s, managed %s: Exec() error = %v, want %v", tc.status, tc.managed, err, tc.want)
		}
		if executed := slices.Contains(runner.commands(), "container exec --interactive --user 0:0 agentopo-4f8c2a1b sh"); executed != (tc.want == nil) {
			t.Errorf("%s, managed %s: commands = %q", tc.status, tc.managed, runner.commands())
		}
	}
}

func TestCreateBuildsWorkbenchOnce(t *testing.T) {
	t.Parallel()

	for _, present := range []bool{false, true} {
		var recipe string
		runner := fakeEngine{network: dockerIsolated, limits: limitsApplied}.runner()
		answer := runner.onOutput
		runner.onOutput = func(args []string) ([]byte, error) {
			if args[0] == "image" && !present {
				return nil, errors.New("no such image")
			}
			return answer(args)
		}
		copyPasswd := runner.onAttach
		runner.onAttach = func(args []string, streams runtime.IOStreams) error {
			if args[1] == "cp" {
				return copyPasswd(args, streams)
			}
			data, err := io.ReadAll(streams.Stdin)
			recipe = string(data)
			return err
		}
		spec := testSpec()
		spec.Image = config.WorkbenchImage
		if _, err := oci.NewDocker(oci.WithRunner(runner)).Create(t.Context(), spec); err != nil {
			t.Fatalf("Create() error: %v", err)
		}
		if built := strings.Contains(recipe, "openssh-server"); built == present {
			t.Errorf("image present: %t, built: %t", present, built)
		}
		if create := findCommand(t, runner.commands(), "container create"); !strings.Contains(create, " agentopo-workbench:") {
			t.Errorf("the sandbox does not use the built image: %s", create)
		}
	}
}

func TestRunnerDoesNotWaitForOpenInput(t *testing.T) {
	t.Parallel()

	input, holder := io.Pipe()
	defer func() { _ = holder.Close() }()
	done := make(chan error, 1)
	go func() {
		streams := runtime.IOStreams{Stdin: input, Stdout: io.Discard, Stderr: io.Discard, DetachStdin: true}
		// The test program itself is a process that ends at once and never reads its input.
		done <- oci.NewExecRunner(os.Args[0]).RunAttached(t.Context(), streams, "-test.run=^$")
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("RunAttached() error: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("RunAttached() still waits for input after the process has ended")
	}
}

func TestPrepareAgentKeepsBaseImageOutOfTheBuild(t *testing.T) {
	t.Parallel()

	agent := runtime.AgentImage{Name: "example", Version: "1.2.3", Base: "project:latest", Builder: "builder:1", Install: "fetch example"}
	names := map[string]bool{}
	for _, tc := range []struct {
		baseID         string
		present, fresh bool
		wantBuild      bool
	}{
		{baseID: "sha256:a", wantBuild: true},
		{baseID: "sha256:b", wantBuild: true},
		{baseID: "sha256:a", present: true},
		{baseID: "sha256:a", present: true, fresh: true, wantBuild: true},
	} {
		var recipe string
		runner := &fakeRunner{
			onOutput: func(args []string) ([]byte, error) {
				switch {
				case args[1] == "create":
					return []byte("container-id\n"), nil
				case slices.Contains(args, "--format"):
					return []byte(tc.baseID + "\n"), nil
				case args[1] == "inspect" && strings.HasPrefix(args[len(args)-1], "agentopo-agent-") && !tc.present:
					return nil, errors.New("no such image")
				default:
					return nil, nil
				}
			},
			onAttach: func(_ []string, streams runtime.IOStreams) error {
				data, err := io.ReadAll(streams.Stdin)
				recipe = string(data)
				return err
			},
		}
		agent.Fresh = tc.fresh
		name, err := oci.NewDocker(oci.WithRunner(runner)).PrepareAgent(t.Context(), agent)
		if err != nil {
			t.Fatalf("PrepareAgent() error: %v", err)
		}
		names[name] = true
		if (recipe != "") != tc.wantBuild {
			t.Errorf("%+v: built = %t", tc, recipe != "")
			continue
		}
		if !tc.wantBuild {
			continue
		}
		_, final, _ := strings.Cut(recipe, "fetch example\nFROM agentopo-agent-base:")
		if strings.Contains(recipe, "FROM project") || final == "" || strings.Contains(final, "RUN") {
			t.Errorf("recipe can run commands of the project's image:\n%s", recipe)
		}
		// A copy made from a container has no ONBUILD instructions.
		commands := runner.commands()
		created := slices.Index(commands, "container create --network none project:latest true")
		if committed := slices.Index(commands, findCommand(t, commands, "container commit ")); created < 0 || committed < created || !slices.Contains(commands, "container rm container-id") {
			t.Errorf("the image was not copied without its instructions:\n%s", strings.Join(commands, "\n"))
		}
		if noCache := strings.Contains(findCommand(t, runner.commands(), "image build"), "--no-cache"); noCache != tc.fresh {
			t.Errorf("%+v: --no-cache = %t", tc, noCache)
		}
	}
	if len(names) != 2 {
		t.Errorf("names = %v, want one for each base image", names)
	}
}
