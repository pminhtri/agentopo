package oci_test

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agentopo/internal/runtime"
	"agentopo/internal/runtime/oci"
)

const passwd = "root:x:0:0:root:/root:/bin/sh\nagent:x:1001:1002:,,,:/home/agent:/bin/bash\n"

func inspectWithUser(user string) []byte {
	return []byte(`[{"Name":"/agentopo-4f8c2a1b","State":{"Status":"created"},"Config":{"User":"` + user +
		`","Labels":{"agentopo.managed":"true","agentopo.session_id":"4f8c2a1b","agentopo.workspace_container":"/work/space"}}}]`)
}

func tarFile(t *testing.T, name, data string, typ byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: typ, Linkname: "elsewhere", Size: int64(len(data))}); err != nil {
		t.Fatalf("write header: %v", err)
	}
	if _, err := io.WriteString(tw, data); err != nil {
		t.Fatalf("write body: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return buf.Bytes()
}

func TestOwner(t *testing.T) {
	t.Parallel()

	agent := runtime.Owner{Name: "agent", UID: 1001, GID: 1002, Home: "/home/agent"}
	tests := []struct {
		user    string
		passwd  string
		want    runtime.Owner
		wantErr bool
	}{
		{user: "", passwd: passwd, want: runtime.Owner{Name: "root", Home: "/root"}},
		{user: "agent", passwd: passwd, want: agent},
		{user: "1001", passwd: passwd, want: agent},
		{user: "agent:50", passwd: passwd, want: runtime.Owner{Name: "agent", UID: 1001, GID: 50, Home: "/home/agent"}},
		{user: "agent:staff", passwd: passwd, want: runtime.Owner{Name: "agent", UID: 1001, GID: 77, Home: "/home/agent"}},
		{user: "agent:nobody", passwd: passwd, wantErr: true},
		{user: "4242", passwd: passwd, want: runtime.Owner{UID: 4242}},
		{user: "missing", passwd: passwd, wantErr: true},
		{user: "", want: runtime.Owner{}},
	}
	for _, tc := range tests {
		t.Run(tc.user, func(t *testing.T) {
			t.Parallel()
			files := map[string]string{"passwd": tc.passwd, "group": "root:x:0:\nstaff:x:77:agent\n"}
			runner := &fakeRunner{
				onOutput: func(args []string) ([]byte, error) {
					if args[1] == "inspect" {
						return inspectWithUser(tc.user), nil
					}
					// Podman copies to a file instead of standard output.
					data := files[filepath.Base(args[len(args)-1])]
					if data == "" {
						return nil, errors.New(`"/etc/passwd" could not be found on container`)
					}
					return nil, os.WriteFile(args[len(args)-1], []byte(data), 0o600)
				},
				onAttach: func(args []string, streams runtime.IOStreams) error {
					name := filepath.Base(args[2])
					if files[name] == "" {
						_, _ = io.WriteString(streams.Stderr, "Could not find the file /etc/passwd in container")
						return errors.New("exit status 1")
					}
					_, err := streams.Stdout.Write(tarFile(t, name, files[name], tar.TypeReg))
					return err
				},
			}
			for name, engine := range map[string]*oci.Engine{"docker": oci.NewDocker(oci.WithRunner(runner)), "podman": oci.NewPodman(oci.WithRunner(runner))} {
				got, err := engine.Owner(t.Context(), "4f8c2a1b")
				if (err != nil) != tc.wantErr || (err == nil && got != tc.want) {
					t.Errorf("%s: Owner(%q) = %+v, %v; want %+v", name, tc.user, got, err, tc.want)
				}
			}
		})
	}
}

func TestOwnerIgnoresUnusualPasswd(t *testing.T) {
	t.Parallel()

	for name, data := range map[string][]byte{
		"link":  tarFile(t, "passwd", "", tar.TypeSymlink),
		"large": tarFile(t, "passwd", strings.Repeat("x", 2<<20), tar.TypeReg),
	} {
		runner := &fakeRunner{
			onOutput: func([]string) ([]byte, error) { return inspectWithUser("agent"), nil },
			onAttach: func(_ []string, streams runtime.IOStreams) error {
				_, err := streams.Stdout.Write(data)
				return err
			},
		}
		if owner, err := oci.NewDocker(oci.WithRunner(runner)).Owner(t.Context(), "4f8c2a1b"); err == nil {
			t.Errorf("%s: Owner() = %+v, want error", name, owner)
		}
	}
}

func TestCopyInSetsOwnerThenContent(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		newEngine func(...oci.Option) *oci.Engine
		extra     string
	}{"docker": {oci.NewDocker, ""}, "podman": {oci.NewPodman, "--archive=false "}} {
		var inputs [][]byte
		runner := &fakeRunner{
			onOutput: func([]string) ([]byte, error) { return inspectWithUser(""), nil },
			onAttach: func(_ []string, streams runtime.IOStreams) error {
				data, err := io.ReadAll(streams.Stdin)
				inputs = append(inputs, data)
				return err
			},
		}
		err := tc.newEngine(oci.WithRunner(runner)).CopyIn(t.Context(), "4f8c2a1b", runtime.Owner{UID: 5, GID: 6}, strings.NewReader("content"))
		if err != nil {
			t.Fatalf("%s: CopyIn() error: %v", name, err)
		}
		commands := runner.commands()
		want := []string{"container cp " + tc.extra + "- agentopo-4f8c2a1b:/work", "container cp " + tc.extra + "- agentopo-4f8c2a1b:/work/space"}
		if !slices.Equal(commands[1:], want) {
			t.Errorf("%s: commands = %q, want %q", name, commands[1:], want)
		}
		hdr, err := tar.NewReader(bytes.NewReader(inputs[0])).Next()
		if err != nil || hdr.Name != "space/" || hdr.Uid != 5 || hdr.Gid != 6 || string(inputs[1]) != "content" {
			t.Errorf("%s: root entry = %+v, %v; content = %q", name, hdr, err, inputs[1])
		}
	}
}

func TestCopyOutUsesWhatTheClientSupports(t *testing.T) {
	t.Parallel()

	for want, newEngine := range map[string]func(...oci.Option) *oci.Engine{
		"container cp agentopo-4f8c2a1b:/work/space/. -": oci.NewDocker,
		"volume export agentopo-4f8c2a1b":                oci.NewPodman,
	} {
		runner := &fakeRunner{
			onOutput: func([]string) ([]byte, error) { return inspectWithUser(""), nil },
			onAttach: func(_ []string, streams runtime.IOStreams) error {
				_, _ = io.WriteString(streams.Stderr, "disk full")
				return errors.New("exit status 1")
			},
		}
		err := newEngine(oci.WithRunner(runner)).CopyOut(t.Context(), "4f8c2a1b", io.Discard)
		if err == nil || !strings.Contains(err.Error(), "disk full") {
			t.Errorf("CopyOut() error = %v, want the engine's message", err)
		}
		if commands := runner.commands(); commands[len(commands)-1] != want {
			t.Errorf("command = %q, want %q", commands[len(commands)-1], want)
		}
	}
}

func TestVolumesAreLimited(t *testing.T) {
	t.Parallel()

	noQuota := errors.New("Error response from daemon: create agentopo-4f8c2a1b: quota size requested but no quota support")
	for name, tc := range map[string]struct {
		opts      []oci.Option
		createErr error
		wantPlain bool
		wantErr   bool
	}{
		"limited":                  {},
		"not possible here":        {createErr: noQuota, wantPlain: true},
		"required but missing":     {createErr: noQuota, opts: []oci.Option{oci.WithDiskLimit(true)}, wantErr: true},
		"failed for other reasons": {createErr: errors.New("daemon down"), wantErr: true},
	} {
		runner := fakeEngine{network: dockerIsolated, limits: limitsApplied}.runner()
		answer := runner.onOutput
		runner.onOutput = func(args []string) ([]byte, error) {
			if args[0] == "volume" && args[1] == "create" && slices.Contains(args, "size=5g") {
				return nil, tc.createErr
			}
			return answer(args)
		}
		spec := testSpec()
		spec.Disk = "5g"
		_, err := oci.NewDocker(append(tc.opts, oci.WithRunner(runner))...).Create(t.Context(), spec)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: Create() error = %v, want an error: %t", name, err, tc.wantErr)
		}
		commands := runner.commands()
		if first := findCommand(t, commands, "volume create"); !strings.Contains(first, "--opt size=5g") {
			t.Errorf("%s: the first attempt has no limit: %s", name, first)
		}
		plain := slices.ContainsFunc(commands, func(c string) bool {
			return strings.HasPrefix(c, "volume create") && !strings.Contains(c, "size=")
		})
		if plain != tc.wantPlain {
			t.Errorf("%s: volume without a limit = %t, want %t", name, plain, tc.wantPlain)
		}
	}
}
