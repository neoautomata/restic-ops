//go:build unix

package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

func runCommand(ctx context.Context, spec CommandSpec, waitDelay time.Duration) error {
	// ExecRunner invokes binaries directly without a shell after callers validate inputs.
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command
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

	var (
		mu       sync.Mutex
		reaped   bool
		canceled bool
	)

	signalGroup := func(sig syscall.Signal) error {
		mu.Lock()
		defer mu.Unlock()
		if reaped || pid <= 0 {
			return os.ErrProcessDone
		}
		// Probe the leader through os.Process before signaling -pid so an
		// already reaped process cannot race with PID reuse.
		if err := cmd.Process.Signal(syscall.Signal(0)); errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return signalProcessGroup(cmd, pid, sig)
	}

	killGroup := func() {
		mu.Lock()
		defer mu.Unlock()
		if reaped || pid <= 0 {
			return
		}
		// Send SIGKILL to the process group without probing the leader because
		// the leader may exit before grandchildren release I/O pipes.
		// Ignore errors because all group members may exit before SIGKILL arrives.
		_ = signalProcessGroup(cmd, pid, syscall.SIGKILL)
	}

	go func() {
		defer close(watchDone)
		select {
		case <-waitDone:
			return
		case <-ctx.Done():
		}
		if err := signalGroup(syscall.SIGTERM); errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
			return
		}
		canceled = true

		timer := time.NewTimer(waitDelay)
		defer timer.Stop()
		select {
		case <-waitDone:
			return
		case <-timer.C:
		}
		killGroup()
	}()

	waitStart := time.Now()
	err := cmd.Wait()
	waitElapsed := time.Since(waitStart)
	mu.Lock()
	reaped = true
	mu.Unlock()
	close(waitDone)
	<-watchDone

	if pid > 0 && (canceled || errors.Is(err, exec.ErrWaitDelay) || (err != nil && waitElapsed >= waitDelay)) {
		// Kill remaining children that kept I/O pipes open after the leader exited.
		// Ignore errors because children may exit when pipes close.
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	if err == nil && canceled {
		return ctx.Err()
	}
	return err
}

func signalProcessGroup(cmd *exec.Cmd, pid int, sig syscall.Signal) error {
	err := syscall.Kill(-pid, sig)
	if err == nil || errors.Is(err, syscall.ESRCH) {
		return err
	}
	// Signal the leader directly if process-group signaling fails.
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
