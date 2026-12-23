//go:build !windows

package localcmd

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// kill is a variable so that tests can refuse the signal.
var kill = syscall.Kill

// cancelSudo makes cancellation reach the command behind sudo and what that
// command started. SIGKILL would end sudo alone and leave its root child
// running. sudo forwards SIGTERM to its command only, but rsync does not take
// its ssh along, and that would keep the output open and the primary busy. So
// the whole process group is signalled.
//
// The group is a session of its own: sudo ignores signals from its own group,
// and with a terminal it could move the command to a new pty, out of the group.
//
// Cancel is called only once, and EPERM means that nothing in the group could
// be signalled. That can pass: a sudo that gave up the caller's uid is out of
// reach, but the ssh it is about to start is not.
func cancelSudo(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error {
		for {
			err := kill(-cmd.Process.Pid, syscall.SIGTERM)
			ended := errors.Is(cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone)
			switch {
			case errors.Is(err, syscall.ESRCH), errors.Is(err, syscall.EPERM) && ended:
				return os.ErrProcessDone
			case !errors.Is(err, syscall.EPERM):
				return err
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	cmd.WaitDelay = 10 * time.Second
}
