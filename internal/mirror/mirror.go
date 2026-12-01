package mirror

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/runner"
)

// SleepFunc waits for d or returns ctx.Err when the context cancels.
type SleepFunc func(ctx context.Context, d time.Duration) error

// DefaultSleep pauses for d and stops early when ctx cancels.
func DefaultSleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// BuildRcloneSyncArgs constructs arguments for rclone sync.
func BuildRcloneSyncArgs(m config.MirrorConfig) []string {
	args := []string{"sync", "-v"}
	if cfgFile := strings.TrimSpace(m.ConfigFile); cfgFile != "" {
		args = append(args, "--config="+cfgFile)
	}
	if caCert := strings.TrimSpace(m.CACertFile); caCert != "" {
		args = append(args, "--ca-cert="+caCert)
	}
	if m.InsecureTLS {
		args = append(args, "--no-check-certificate")
	}
	if m.DeleteDuring {
		args = append(args, "--delete-during")
	}
	if m.FastList {
		args = append(args, "--fast-list")
	}
	if m.Transfers > 0 {
		args = append(args, "--transfers", strconv.Itoa(m.Transfers))
	}
	args = append(args, "--", m.Source, m.Destination)
	return args
}

// BuildRcloneCleanupArgs constructs arguments for rclone cleanup.
func BuildRcloneCleanupArgs(m config.MirrorConfig) []string {
	args := []string{"cleanup", "-v"}
	if cfgFile := strings.TrimSpace(m.ConfigFile); cfgFile != "" {
		args = append(args, "--config="+cfgFile)
	}
	if caCert := strings.TrimSpace(m.CACertFile); caCert != "" {
		args = append(args, "--ca-cert="+caCert)
	}
	if m.InsecureTLS {
		args = append(args, "--no-check-certificate")
	}
	if m.FastList {
		args = append(args, "--fast-list")
	}
	args = append(args, "--", m.Destination)
	return args
}

// BuildMCMirrorArgs constructs arguments for mc mirror.
func BuildMCMirrorArgs(m config.MirrorConfig) []string {
	args := []string{"mirror"}
	if m.InsecureTLS {
		args = append(args, "--insecure")
	}
	if m.Remove {
		args = append(args, "--remove")
	}
	if m.Overwrite {
		args = append(args, "--overwrite")
	}
	args = append(args, "--", m.Source, m.Destination)
	return args
}

// Run executes one configured rclone or mc mirror.
func Run(ctx context.Context, r runner.Runner, m config.MirrorConfig, sleep SleepFunc, stdout, stderr io.Writer) (int, error) {
	if r == nil {
		return 1, errors.New("mirror runner is nil")
	}
	if strings.TrimSpace(m.Binary) == "" {
		return 1, errors.New("mirror binary is empty")
	}
	if strings.TrimSpace(m.Source) == "" {
		return 1, errors.New("mirror source is empty")
	}
	if strings.TrimSpace(m.Destination) == "" {
		return 1, errors.New("mirror destination is empty")
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if sleep == nil {
		sleep = DefaultSleep
	}
	switch m.Type {
	case "rclone":
		return runRclone(ctx, r, m, stdout, stderr)
	case "mc":
		return runMC(ctx, r, m, sleep, stdout, stderr)
	default:
		return 1, fmt.Errorf("unsupported mirror type %q", m.Type)
	}
}

// writeLine writes one diagnostic status line to w.
func writeLine(w io.Writer, format string, args ...any) {
	// Ignore diagnostic write errors so they do not mask the mirror command result.
	_, _ = fmt.Fprintf(w, format, args...)
}

func normalizeRunResult(op string, code int, err error) (int, error) {
	if err != nil {
		if code == 0 {
			code = 1
		}
		return code, err
	}
	if code != 0 {
		return code, fmt.Errorf("%s exited with code %d", op, code)
	}
	return 0, nil
}

func runRclone(ctx context.Context, r runner.Runner, m config.MirrorConfig, stdout, stderr io.Writer) (int, error) {
	if strings.TrimSpace(m.CACertFile) != "" && m.InsecureTLS {
		return 1, errors.New("rclone mirror cannot set both ca_cert_file and insecure_tls")
	}
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	syncCode, syncErr := r.Run(ctx, runner.CommandSpec{
		Name:   m.Binary,
		Args:   BuildRcloneSyncArgs(m),
		Stdout: stdout,
		Stderr: stderr,
	})
	syncCode, syncErr = normalizeRunResult("rclone sync", syncCode, syncErr)
	if syncErr != nil {
		return syncCode, syncErr
	}

	if m.Cleanup {
		if err := ctx.Err(); err != nil {
			return 1, err
		}
		cleanCode, cleanErr := r.Run(ctx, runner.CommandSpec{
			Name:   m.Binary,
			Args:   BuildRcloneCleanupArgs(m),
			Stdout: stdout,
			Stderr: stderr,
		})
		cleanCode, cleanErr = normalizeRunResult("rclone cleanup", cleanCode, cleanErr)
		if cleanErr != nil {
			writeLine(stderr, "[mirror:rclone] cleanup failed (exit %d): %v\n", cleanCode, cleanErr)
			return cleanCode, fmt.Errorf("rclone cleanup failed: %w", cleanErr)
		}
	}

	return 0, nil
}

func runMC(ctx context.Context, r runner.Runner, m config.MirrorConfig, sleep SleepFunc, stdout, stderr io.Writer) (int, error) {
	if strings.TrimSpace(m.CACertFile) != "" {
		return 1, errors.New("mc mirror does not support ca_cert_file")
	}
	if strings.TrimSpace(m.ConfigFile) != "" {
		return 1, errors.New("mc mirror does not support config_file")
	}

	maxAttempts := m.MaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	args := BuildMCMirrorArgs(m)
	var lastCode int
	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			if lastCode == 0 {
				lastCode = 1
			}
			return lastCode, err
		}
		writeLine(stdout, "[mirror:mc] attempt %d of %d\n", attempt, maxAttempts)
		code, err := r.Run(ctx, runner.CommandSpec{
			Name:   m.Binary,
			Args:   args,
			Stdout: stdout,
			Stderr: stderr,
		})
		code, err = normalizeRunResult("mc mirror", code, err)
		writeLine(stdout, "[mirror:mc] attempt %d exit code %d\n", attempt, code)
		if err == nil {
			return 0, nil
		}
		lastCode = code
		lastErr = err

		if attempt < maxAttempts {
			if sErr := sleep(ctx, m.RetryDelay.Duration); sErr != nil {
				return lastCode, sErr
			}
		}
	}

	return lastCode, lastErr
}
