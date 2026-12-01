//go:build windows

package runner

import (
	"context"
	"os/exec"
	"time"
)

func runCommand(ctx context.Context, spec CommandSpec, waitDelay time.Duration) error {
	cmd := exec.CommandContext(ctx, spec.Name, spec.Args...)
	applyCommandSpec(cmd, spec)
	cmd.WaitDelay = waitDelay
	return cmd.Run()
}

func exitCodeFromError(exitErr *exec.ExitError) int {
	code := exitErr.ExitCode()
	if code > 0 {
		return code
	}
	return 1
}
