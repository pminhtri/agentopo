package daemon

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const (
	// Command and ServeCommand are the arguments with which agentopo becomes the background process.
	Command      = "daemon"
	ServeCommand = "serve"
)

// ErrElevated means that the background process would have more rights than it needs.
var ErrElevated = errors.New("sandboxes do not stay open in the background with administrator rights; use a normal terminal, or --foreground")

// inherited names the variables that the background process needs to find programs and the user's folders.
var inherited = []string{
	"HOME", "LANG", "LC_ALL", "LOGNAME", "PATH", "TMPDIR", "TZ", "USER", "XDG_RUNTIME_DIR",
	"APPDATA", "COMSPEC", "HOMEDRIVE", "HOMEPATH", "LOCALAPPDATA", "NUMBER_OF_PROCESSORS", "OS", "PATHEXT",
	"PROCESSOR_ARCHITECTURE", "PROGRAMDATA", "PROGRAMFILES", "SYSTEMDRIVE", "SYSTEMROOT", "TEMP", "TMP",
	"USERDOMAIN", "USERNAME", "USERPROFILE", "WINDIR",
}

// Start runs this program a second time as the background process, which outlives the terminal.
func Start(stateDir string) error {
	program, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find agentopo: %w", err)
	}
	dir, err := prepareFolder(stateDir)
	if err != nil {
		return err
	}
	var errs []error
	for _, attributes := range detached() {
		//nolint:noctx // The background process must outlive every context of this one.
		cmd := exec.Command(program, Command, ServeCommand)
		// Windows does not delete a folder that is a program's working directory, so it must not be the user's.
		cmd.Dir, cmd.Env, cmd.SysProcAttr = dir, environment(os.Environ()), attributes
		if err = cmd.Start(); err == nil {
			return cmd.Process.Release()
		}
		errs = append(errs, err)
	}
	return fmt.Errorf("start background process: %w", errors.Join(errs...))
}

// environment drops everything that belongs to the terminal, such as API keys.
// The background process would keep it for sessions of other projects.
func environment(environ []string) []string {
	var out []string
	for _, entry := range environ {
		name, value, _ := strings.Cut(entry, "=")
		if runtime.GOOS == "windows" {
			name = strings.ToUpper(name)
		}
		if !slices.Contains(inherited, name) {
			continue
		}
		if name == "PATH" {
			// A relative entry would mean another folder there.
			value = strings.Join(slices.DeleteFunc(filepath.SplitList(value), func(dir string) bool { return !filepath.IsAbs(dir) }), string(filepath.ListSeparator))
		}
		out = append(out, name+"="+value)
	}
	return out
}
