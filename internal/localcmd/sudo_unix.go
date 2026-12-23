//go:build !windows

package localcmd

import (
	"os/exec"
	"syscall"
	"time"
)

// cancelSudo makes cancellation reach the command behind sudo. The default
// SIGKILL would end sudo alone and leave its root child running. sudo forwards
// SIGTERM, but not from a sender in its own process group.
func cancelSudo(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
}
