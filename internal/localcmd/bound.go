package localcmd

import (
	"os/exec"
	"syscall"
	"time"
)

// waitDelay bounds how long a command is waited for while a child of it,
// such as the ssh that rsync and git spawn, still holds the output pipe.
const waitDelay = 5 * time.Second

func bound(cmd *exec.Cmd) {
	// SIGTERM lets rsync stop its receiver and git remove its lock files;
	// WaitDelay still kills a command that does not react.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = waitDelay
}
