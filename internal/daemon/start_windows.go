package daemon

import (
	"syscall"

	"golang.org/x/sys/windows"
)

// detached lists how to start the background process, the best way first.
// Some editors end all processes of a terminal through a job, and not every job lets a process leave.
func detached() []*syscall.SysProcAttr {
	const flags = windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP
	return []*syscall.SysProcAttr{
		{CreationFlags: flags | windows.CREATE_BREAKAWAY_FROM_JOB},
		{CreationFlags: flags},
	}
}

// Elevated reports whether this process has administrator rights.
func Elevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}
