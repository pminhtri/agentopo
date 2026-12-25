package runtime_test

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"

	"agentopo/internal/runtime"
)

const consoleHelper = "AGENTOPO_TEST_CONSOLE_HELPER"

// TestHelpersDoNotShareTheConsole asks a helper process whether it sees the console window of this one.
func TestHelpersDoNotShareTheConsole(t *testing.T) {
	t.Parallel()

	if os.Getenv(consoleHelper) != "" {
		processes := make([]uint32, 8)
		get := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleProcessList")
		if n, _, _ := get.Call(uintptr(unsafe.Pointer(&processes[0])), uintptr(len(processes))); n > 1 {
			t.Errorf("the helper shares its console with %d other processes", n-1)
		}
		return
	}
	for name, prepare := range map[string]func(*exec.Cmd){"background": runtime.IgnoreTerminalSignals, "hidden": runtime.HideConsole} {
		cmd := exec.CommandContext(context.WithoutCancel(t.Context()), os.Args[0], "-test.run=^TestHelpersDoNotShareTheConsole$")
		cmd.Env = append(os.Environ(), consoleHelper+"=1")
		prepare(cmd)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: %v: %s", name, err, out)
		}
	}
}
