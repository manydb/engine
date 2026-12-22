//go:build !windows

package share

import (
	"os/exec"
	"syscall"
)

// detach gives git a session of its own: without a terminal neither it nor ssh can stop to ask something there, and
// a timeout takes ssh and hooks down with it.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
