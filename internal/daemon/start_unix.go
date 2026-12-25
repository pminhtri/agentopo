//go:build !windows

package daemon

import (
	"os"
	"syscall"
)

// detached gives the background process a session of its own, so closing the terminal does not end it.
func detached() []*syscall.SysProcAttr {
	return []*syscall.SysProcAttr{{Setsid: true}}
}

// Elevated reports whether this process runs as root.
func Elevated() bool {
	return os.Geteuid() == 0
}
