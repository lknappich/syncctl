//go:build !windows

package localcmd

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// cancelSudo makes cancellation reach the command behind sudo and what that
// command started. SIGKILL would end sudo alone and leave its root child
// running. sudo forwards SIGTERM to its command only, but rsync does not take
// its ssh along, and that would keep the output open and the primary busy. So
// the whole process group is signalled.
//
// The group is a session of its own: sudo ignores signals from its own group,
// and with a terminal it could move the command to a new pty, out of the group.
func cancelSudo(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 10 * time.Second
}
