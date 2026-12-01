//go:build unix

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/neoautomata/restic-ops/internal/lock"
)

type customSignal string

func (s customSignal) String() string { return string(s) }
func (s customSignal) Signal()        {}

func TestSignalExitCodeUnix(t *testing.T) {
	tests := []struct {
		name   string
		sig    os.Signal
		want   int
		wantOK bool
	}{
		{name: "SIGHUP", sig: syscall.SIGHUP, want: 129, wantOK: true},
		{name: "SIGINT", sig: os.Interrupt, want: 130, wantOK: true},
		{name: "SIGTERM", sig: syscall.SIGTERM, want: 143, wantOK: true},
		{name: "zero signal", sig: syscall.Signal(0), want: 0, wantOK: false},
		{name: "out of range signal", sig: syscall.Signal(128), want: 0, wantOK: false},
		{name: "custom non-syscall signal", sig: customSignal("custom"), want: 0, wantOK: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := signalExitCode(tc.sig)
			if got != tc.want || ok != tc.wantOK {
				t.Fatalf("signalExitCode(%v) = (%d, %v), want (%d, %v)", tc.sig, got, ok, tc.want, tc.wantOK)
			}
		})
	}

	var errBuf bytes.Buffer
	if code := finish(1, context.Canceled, os.Interrupt, &errBuf); code != 130 {
		t.Fatalf("finish with SIGINT = %d, want 130", code)
	}
	if code := finish(0, nil, syscall.SIGTERM, &errBuf); code != 143 {
		t.Fatalf("finish(0) with SIGTERM = %d, want 143", code)
	}
	if code := finish(6, errors.New("timeout"), syscall.SIGTERM, &errBuf); code != 6 {
		t.Fatalf("finish(6) with SIGTERM = %d, want 6", code)
	}
}

func waitForFile(t *testing.T, path string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil && len(bytes.TrimSpace(data)) > 0 {
			return strings.TrimSpace(string(data))
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for non-empty file %q", path)
	return ""
}

func waitForLockHeld(t *testing.T, lockFile string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		f, err := os.OpenFile(lockFile, os.O_RDWR, 0o600)
		if err == nil {
			err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
				if cErr := f.Close(); cErr != nil {
					t.Errorf("close lock file %q: %v", lockFile, cErr)
				}
				return
			}
			if err == nil {
				if uErr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); uErr != nil {
					t.Errorf("unlock %q: %v", lockFile, uErr)
				}
			}
			if cErr := f.Close(); cErr != nil {
				t.Errorf("close lock file %q: %v", lockFile, cErr)
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for child process to hold lock %q", lockFile)
}

func TestCompiledBinarySignalsUnix(t *testing.T) {
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "restic-ops")
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	t.Run("SIGTERM during slow restic returns 143 and terminates child", func(t *testing.T) {
		dir := t.TempDir()
		pidFile := filepath.Join(dir, "child.pid")
		slowRestic := writeExecutableScript(t, dir, "slow-restic", `
if [ "$1" = "version" ]; then
  echo "restic 0.17.3"
  exit 0
fi
echo "$$" > "`+pidFile+`"
exec sleep 30
`)
		cfgPath, _, _, _ := writeBasicCLIConfig(t, dir, slowRestic)

		cmd := exec.Command(binPath, "--config", cfgPath, "backup")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("start restic-ops: %v", err)
		}

		childPIDStr := waitForFile(t, pidFile, 10*time.Second)
		childPID, err := strconv.Atoi(childPIDStr)
		if err != nil {
			t.Fatalf("parse child PID %q: %v", childPIDStr, err)
		}

		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("send SIGTERM: %v", err)
		}

		waitErr := cmd.Wait()
		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) {
			t.Fatalf("expected ExitError after SIGTERM, got %v (stderr=%q)", waitErr, stderr.String())
		}
		if exitErr.ExitCode() != 143 {
			t.Fatalf("exit code = %d, want 143 (stderr=%q)", exitErr.ExitCode(), stderr.String())
		}

		// Verify child process exited cleanly after restic-ops terminated its process group.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if err := syscall.Kill(childPID, 0); errors.Is(err, syscall.ESRCH) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		// Best-effort cleanup before failing the test because the child ignored SIGTERM.
		_ = syscall.Kill(childPID, syscall.SIGKILL)
		t.Fatalf("child restic process %d remained alive after SIGTERM", childPID)
	})

	t.Run("signals while waiting on held flock return 128+sig", func(t *testing.T) {
		sigCases := []struct {
			name     string
			sig      syscall.Signal
			wantCode int
		}{
			{name: "SIGINT", sig: syscall.SIGINT, wantCode: 130},
			{name: "SIGTERM", sig: syscall.SIGTERM, wantCode: 143},
			{name: "SIGHUP", sig: syscall.SIGHUP, wantCode: 129},
		}

		for _, tc := range sigCases {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				fakeRestic := writeExecutableScript(t, dir, "fake-restic", "exit 0\n")
				cfgPath, _, _, lockDir := writeBasicCLIConfig(t, dir, fakeRestic)

				// Hold repo_maintenance exclusively. Backup acquires backup.lock first,
				// then blocks on repo_maintenance.lock after notifyShutdownContext is active.
				locker := lock.NewFileLocker(lockDir)
				release, err := locker.Acquire(context.Background(), "repo_maintenance", time.Second)
				if err != nil {
					t.Fatalf("acquire repo_maintenance lock: %v", err)
				}
				defer func() {
					if rErr := release(); rErr != nil {
						t.Errorf("release lock: %v", rErr)
					}
				}()

				// Reset SIGHUP disposition before exec so SIGHUP is never ignored by the child.
				cmd := exec.Command("bash", "-c", `trap - HUP; exec "$@"`, "_", binPath, "--config", cfgPath, "backup")
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				if err := cmd.Start(); err != nil {
					t.Fatalf("start restic-ops: %v", err)
				}

				waitForLockHeld(t, filepath.Join(lockDir, "backup.lock"), 10*time.Second)

				if err := cmd.Process.Signal(tc.sig); err != nil {
					t.Fatalf("send %s: %v", tc.name, err)
				}

				waitErr := cmd.Wait()
				var exitErr *exec.ExitError
				if !errors.As(waitErr, &exitErr) {
					t.Fatalf("expected ExitError after %s, got %v (stderr=%q)", tc.name, waitErr, stderr.String())
				}
				if exitErr.ExitCode() != tc.wantCode {
					t.Fatalf("exit code = %d, want %d (stderr=%q)", exitErr.ExitCode(), tc.wantCode, stderr.String())
				}
			})
		}
	})

	t.Run("second signal kills immediately during post-hook cleanup", func(t *testing.T) {
		dir := t.TempDir()
		resticStarted := filepath.Join(dir, "restic.started")
		postStarted := filepath.Join(dir, "post.started")
		passFile := filepath.Join(dir, "pass")
		if err := os.WriteFile(passFile, []byte("secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		slowRestic := writeExecutableScript(t, dir, "slow-restic", `
if [ "$1" = "version" ]; then
  echo "restic 0.17.3"
  exit 0
fi
echo started > "`+resticStarted+`"
exec sleep 30
`)
		preHook := writeExecutableScript(t, dir, "pre-hook", "exit 0\n")
		postHook := writeExecutableScript(t, dir, "post-hook", `
echo post-started > "`+postStarted+`"
exec sleep 30
`)
		cfgPath := filepath.Join(dir, "config.toml")
		cfgBody := `
[repository]
restic_binary = "` + filepath.ToSlash(slowRestic) + `"
uri = "local:/tmp/repo"
password_file = "` + filepath.ToSlash(passFile) + `"

[runtime]
log_dir = "` + filepath.ToSlash(filepath.Join(dir, "logs")) + `"
lock_dir = "` + filepath.ToSlash(filepath.Join(dir, "locks")) + `"

[backup]
targets = ["` + filepath.ToSlash(dir) + `"]

[[hooks.pre]]
name = "prep"
command = "` + filepath.ToSlash(preHook) + `"

[[hooks.post]]
name = "cleanup"
command = "` + filepath.ToSlash(postHook) + `"
`
		if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}

		cmd := exec.Command(binPath, "--config", cfgPath, "backup")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("start restic-ops: %v", err)
		}
		defer func() {
			if cmd.Process != nil {
				// Ignore kill error because the post-hook process group may have exited already.
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
		}()

		waitForFile(t, resticStarted, 10*time.Second)

		// First SIGTERM cancels restic and triggers post-hook cleanup.
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("send first SIGTERM: %v", err)
		}

		waitForFile(t, postStarted, 10*time.Second)

		// Second SIGTERM must terminate restic-ops immediately via the OS default handler.
		start := time.Now()
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("send second SIGTERM: %v", err)
		}

		waitErr := cmd.Wait()
		elapsed := time.Since(start)
		if elapsed > 5*time.Second {
			t.Fatalf("second SIGTERM took %s, expected immediate termination", elapsed)
		}
		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) {
			t.Fatalf("expected ExitError after second SIGTERM, got %v", waitErr)
		}
		ws, ok := exitErr.Sys().(syscall.WaitStatus)
		if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
			t.Fatalf("expected immediate SIGTERM termination, got status=%v (code=%d stderr=%q)", ws, exitErr.ExitCode(), stderr.String())
		}
	})
}
