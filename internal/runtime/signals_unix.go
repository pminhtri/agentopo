//go:build !windows

package runtime

import (
	"os/exec"
	"syscall"
)

// IgnoreTerminalSignals keeps Ctrl+C for the agent from ending a helper that must outlive it.
func IgnoreTerminalSignals(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// HideConsole matters on Windows only. Here, a helper such as sudo may need the terminal.
func HideConsole(*exec.Cmd) {}
