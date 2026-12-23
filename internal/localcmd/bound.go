package localcmd

import (
	"os/exec"
	"time"
)

// waitDelay bounds how long a command is waited for while a child of it,
// such as the ssh that rsync and git spawn, still holds the output pipe.
const waitDelay = 5 * time.Second

func bound(cmd *exec.Cmd) {
	cmd.WaitDelay = waitDelay
}
