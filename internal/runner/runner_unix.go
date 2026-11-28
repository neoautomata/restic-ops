//go:build unix

package runner

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

func configureCommand(cmd *exec.Cmd, waitDelay time.Duration) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = waitDelay
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pid := cmd.Process.Pid
		if pid > 0 {
			if err := syscall.Kill(-pid, syscall.SIGTERM); err == nil {
				return nil
			}
		}
		return cmd.Process.Signal(syscall.SIGTERM)
	}
}

func cleanupAfterWaitDelay(cmd *exec.Cmd, err error) {
	if !errors.Is(err, exec.ErrWaitDelay) || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

func exitCodeFromError(exitErr *exec.ExitError) int {
	code := exitErr.ExitCode()
	if code > 0 {
		return code
	}
	if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		sig := int(ws.Signal())
		if sig > 0 && sig < 128 {
			return 128 + sig
		}
	}
	return 1
}
