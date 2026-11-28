//go:build windows

package runner

import (
	"os/exec"
	"time"
)

func configureCommand(cmd *exec.Cmd, waitDelay time.Duration) {
	cmd.WaitDelay = waitDelay
}

func cleanupAfterWaitDelay(_ *exec.Cmd, _ error) {}

func exitCodeFromError(exitErr *exec.ExitError) int {
	code := exitErr.ExitCode()
	if code > 0 {
		return code
	}
	return 1
}
