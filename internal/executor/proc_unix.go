//go:build unix

package executor

import (
	"os/exec"
	"syscall"
	"time"
)

// configureProcess puts the command in its own process group and, on timeout
// or cancellation, kills the whole group so helpers the CLI spawned (e.g.
// kubectl exec credential plugins) don't outlive it.
func configureProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
}
