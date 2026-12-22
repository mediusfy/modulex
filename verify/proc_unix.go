//go:build unix

package verify

import (
	"os/exec"
	"syscall"
)

// killProcessTreeOnCancel starts cmd in its own process group and makes
// context cancellation kill the whole group, so grandchildren die with it.
func killProcessTreeOnCancel(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		// A negative pid signals every process in the group.
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
