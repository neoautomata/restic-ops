//go:build windows

package runner

import (
	"context"
	"os/exec"
	"time"
)

func runCommand(ctx context.Context, spec CommandSpec, waitDelay time.Duration) error {
	// ExecRunner invokes binaries directly without a shell after callers validate inputs.
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command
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
