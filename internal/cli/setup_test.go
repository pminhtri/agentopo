package cli_test

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"agentopo/internal/cli"
	"agentopo/internal/linuxenv"
)

type fakeEnvironment struct {
	calls    []string
	approved bool
}

func (f *fakeEnvironment) Setup(_ context.Context, confirm linuxenv.ConfirmFunc) error {
	f.calls = append(f.calls, "setup")
	ok, err := confirm([]string{"change one", "change two"})
	f.approved = ok
	if err == nil && !ok {
		return linuxenv.ErrDeclined
	}
	return err
}

func (f *fakeEnvironment) Connect(context.Context) (*linuxenv.Connection, error) {
	return &linuxenv.Connection{}, nil
}

func (f *fakeEnvironment) Check(context.Context) error {
	f.calls = append(f.calls, "check")
	return nil
}

func (f *fakeEnvironment) Remove(_ context.Context, force bool) error {
	if force {
		f.calls = append(f.calls, "force")
	}
	f.calls = append(f.calls, "remove")
	return nil
}

func TestSetupCommands(t *testing.T) {
	t.Parallel()

	tests := []struct {
		args         string
		input        string
		wantCalls    []string
		wantApproved bool
		wantErr      bool
	}{
		{args: "setup", input: "y\n", wantCalls: []string{"setup"}, wantApproved: true},
		{args: "setup", input: "YES", wantCalls: []string{"setup"}, wantApproved: true},
		{args: "setup", input: "\n", wantCalls: []string{"setup"}, wantErr: true},
		{args: "setup", input: "", wantCalls: []string{"setup"}, wantErr: true},
		{args: "setup --yes", input: "", wantCalls: []string{"setup"}, wantApproved: true},
		{args: "setup check", wantCalls: []string{"check"}},
		{args: "setup remove", wantCalls: []string{"remove"}},
		{args: "setup remove --force", wantCalls: []string{"force", "remove"}},
		{args: "setup remvoe", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.args+"/"+strings.TrimSpace(tc.input), func(t *testing.T) {
			t.Parallel()

			env := &fakeEnvironment{}
			var stderr bytes.Buffer
			root := cli.NewRootCmd("dev", cli.Dependencies{
				OpenEnvironment: func(io.Writer) (linuxenv.Environment, error) { return env, nil },
			})
			root.SetArgs(strings.Fields(tc.args))
			root.SetIn(strings.NewReader(tc.input))
			root.SetOut(io.Discard)
			root.SetErr(&stderr)

			if err := root.ExecuteContext(t.Context()); (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want error = %t", err, tc.wantErr)
			}
			if !slices.Equal(env.calls, tc.wantCalls) || env.approved != tc.wantApproved {
				t.Errorf("calls = %q, approved = %t; want %q, %t", env.calls, env.approved, tc.wantCalls, tc.wantApproved)
			}
			if slices.Contains(tc.wantCalls, "setup") && !strings.Contains(stderr.String(), "- change two") {
				t.Errorf("changes were not shown before asking:\n%s", stderr.String())
			}
		})
	}
}
