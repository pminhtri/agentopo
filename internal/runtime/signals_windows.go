package runtime

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// IgnoreTerminalSignals keeps Ctrl+C for the agent from ending a helper that must outlive it.
func IgnoreTerminalSignals(cmd *exec.Cmd) {
	HideConsole(cmd)
}

// HideConsole gives a helper without terminal input a console of its own.
// wsl.exe changes the line endings of the console it shares, which garbles everything printed there.
func HideConsole(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}
