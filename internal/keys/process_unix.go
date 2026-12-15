//go:build !windows

package keys

import (
	"os/exec"
	"syscall"
)

// The verb runs in its own process group, killed whole on timeout or
// overflow and again after it exits, as the login-PATH capture does.
func setup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}

func finish(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
