//go:build !windows

package tool

import (
	"os/exec"
	"syscall"
	"time"
)

// configureShellProcess 将命令置于独立进程组，便于取消或超时时清理整个子进程树。
func configureShellProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
