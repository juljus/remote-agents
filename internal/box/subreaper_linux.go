package box

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func becomeSubreaper() error { return unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) }

// helperProcAttr gives a process of the launcher's own a session of its own,
// so that keys such as Ctrl+C never reach it and the reaper, which spares
// such daemons, does not take it for the agent's work. It ends with the launcher.
func helperProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}
}

// setPipeSize bounds what a pipe holds.
func setPipeSize(f *os.File, bytes int) error {
	_, err := unix.FcntlInt(f.Fd(), unix.F_SETPIPE_SZ, bytes)
	return err
}
