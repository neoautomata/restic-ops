//go:build unix

package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"time"
)

func runCommand(ctx context.Context, spec CommandSpec, waitDelay time.Duration) error {
	cmd := exec.Command(spec.Name, spec.Args...)
	applyCommandSpec(cmd, spec)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = waitDelay

	if err := cmd.Start(); err != nil {
		return err
	}

	pid := cmd.Process.Pid
	waitDone := make(chan struct{})
	watchDone := make(chan struct{})
	var canceled atomic.Bool

	go func() {
		defer close(watchDone)
		select {
		case <-waitDone:
			return
		case <-ctx.Done():
		}
		if pid <= 0 {
			return
		}
		if err := signalProcessGroup(cmd, pid, syscall.SIGTERM); errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
			return
		}
		canceled.Store(true)

		timer := time.NewTimer(waitDelay)
		defer timer.Stop()
		select {
		case <-waitDone:
			return
		case <-timer.C:
		}
		// Recheck waitDone so a simultaneous process exit skips SIGKILL.
		select {
		case <-waitDone:
			return
		default:
		}
		// Send SIGKILL to the process group if cmd.Wait() does not finish within waitDelay.
		// Ignore errors because the process group may exit before SIGKILL arrives.
		_ = signalProcessGroup(cmd, pid, syscall.SIGKILL)
	}()

	err := cmd.Wait()
	close(waitDone)
	<-watchDone

	if err == nil && canceled.Load() {
		return ctx.Err()
	}
	if errors.Is(err, exec.ErrWaitDelay) && pid > 0 {
		// Kill remaining children that kept I/O pipes open after the leader exited.
		// Ignore errors because children may exit when pipes close.
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	return err
}

func signalProcessGroup(cmd *exec.Cmd, pid int, sig syscall.Signal) error {
	err := syscall.Kill(-pid, sig)
	if err == nil || errors.Is(err, syscall.ESRCH) {
		return err
	}
	// Fall back to signaling the leader directly if process-group signaling fails.
	return cmd.Process.Signal(sig)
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
