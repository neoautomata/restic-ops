package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"time"

	"github.com/neoautomata/restic-ops/internal/selfupdate"
)

const defaultSelfUpdateInterval = 24 * time.Hour

// SelfUpdateRunner abstracts selfupdate.Updater.Run for deterministic testing.
type SelfUpdateRunner func(ctx context.Context, meta *selfupdate.Metadata, opts selfupdate.Options, stdout, stderr io.Writer) (selfupdate.Result, error)

func (s *Service) ensureSelfUpdate(ctx context.Context, operation string, stdout, stderr io.Writer) (retErr error) {
	if runtime.GOOS == "windows" || strings.TrimSpace(s.configPath) == "" {
		return nil
	}
	if !s.cfg.Tools.EffectiveAutoUpdate() {
		return nil
	}

	metaPath := selfupdate.MetadataPath(s.configPath)
	meta, err := selfupdate.LoadMetadata(metaPath)
	if err != nil {
		if errors.Is(err, selfupdate.ErrNotConfigured) {
			return nil
		}
		if operation != "" {
			s.pushMetricBestEffort("restic_tool_update_status", 1, map[string]string{
				"operation": operation,
				"tool":      "restic-ops",
			}, stderr)
		}
		writeLogLine(stderr, "ERROR: auto-update restic-ops failed: %v\n", err)
		if s.cfg.Tools.FailOnError {
			return fmt.Errorf("auto-update restic-ops: %w", err)
		}
		return nil
	}

	interval := s.cfg.Tools.UpdateInterval.Duration
	if interval <= 0 {
		interval = defaultSelfUpdateInterval
	}

	statePath := selfupdate.StatePath(s.cfg.Runtime.LogDir)
	st, stErr := selfupdate.LoadState(statePath)
	if stErr != nil {
		writeLogLine(stderr, "ERROR: auto-update restic-ops state failed: %v\n", stErr)
		if s.cfg.Tools.FailOnError {
			return fmt.Errorf("auto-update restic-ops state: %w", stErr)
		}
		return nil
	}
	if !selfupdate.NeedsCheck(st, s.now(), interval, false) {
		return nil
	}

	release, err := s.locker.Acquire(ctx, toolsLock, s.cfg.Runtime.LockTimeout.Duration)
	if err != nil {
		return fmt.Errorf("acquire tools lock: %w", err)
	}
	defer func() {
		if rErr := release(); rErr != nil {
			writeLogLine(stderr, "ERROR: release tools lock failed: %v\n", rErr)
			retErr = errors.Join(retErr, fmt.Errorf("release tools lock: %w", rErr))
		}
	}()

	// Re-check cooldown after acquiring lock in case a concurrent run just completed.
	st, stErr = selfupdate.LoadState(statePath)
	if stErr != nil {
		writeLogLine(stderr, "ERROR: auto-update restic-ops state failed: %v\n", stErr)
		if s.cfg.Tools.FailOnError {
			return fmt.Errorf("auto-update restic-ops state: %w", stErr)
		}
		return nil
	}
	if !selfupdate.NeedsCheck(st, s.now(), interval, false) {
		return nil
	}

	runFn := s.selfUpdateRun
	if runFn == nil {
		runFn = func(ctx context.Context, meta *selfupdate.Metadata, opts selfupdate.Options, out, errOut io.Writer) (selfupdate.Result, error) {
			u := &selfupdate.Updater{
				Runner: s.runner,
				Stdout: out,
				Stderr: errOut,
			}
			return u.Run(ctx, meta, opts)
		}
	}

	res, err := runFn(ctx, meta, selfupdate.Options{Force: false}, stdout, stderr)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if operation != "" {
			s.pushMetricBestEffort("restic_tool_update_status", 1, map[string]string{
				"operation": operation,
				"tool":      "restic-ops",
			}, stderr)
		}
		writeLogLine(stderr, "ERROR: auto-update restic-ops failed: %v\n", err)
		if s.cfg.Tools.FailOnError {
			return fmt.Errorf("auto-update restic-ops: %w", err)
		}
		return nil
	}

	now := s.now().UTC()
	nextState := selfupdate.State{
		VCS:       res.VCS,
		Revision:  res.AfterRev,
		CheckedAt: now,
		UpdatedAt: st.UpdatedAt,
	}
	if res.Reinstalled {
		nextState.UpdatedAt = now
	}
	if saveErr := selfupdate.SaveState(statePath, nextState); saveErr != nil {
		writeLogLine(stderr, "WARNING: save restic-ops self-update state failed: %v\n", saveErr)
	}

	if operation != "" {
		s.pushMetricBestEffort("restic_tool_update_status", 0, map[string]string{
			"operation": operation,
			"tool":      "restic-ops",
		}, stderr)
	}

	if res.Reinstalled {
		writeLogLine(stdout, "[restic-ops] updated restic-ops from %s to %s via %s\n", res.BeforeRev, res.AfterRev, res.VCS)
	}
	return nil
}
