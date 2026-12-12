package ops

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/neoautomata/restic-ops/internal/tools"
)

const toolsLock = "tools"

func (s *Service) resticManagedByTools() bool {
	return s.cfg.Tools.Managed && s.cfg.Tools.IsManagedBinary("restic", s.cfg.Repository.ResticBinary)
}

func (s *Service) ensureManagedRestic(ctx context.Context, operation string, stdout, stderr io.Writer) error {
	if !s.resticManagedByTools() {
		return nil
	}
	return s.ensureManagedTools(ctx, operation, []string{"restic"}, s.cfg.Tools.EffectiveAutoUpdate(), false, stdout, stderr)
}

func (s *Service) ensureManagedMirrorTool(ctx context.Context, operation, mirrorType, binaryPath string, stdout, stderr io.Writer) error {
	if !s.cfg.Tools.Managed || !s.cfg.Tools.IsManagedBinary(mirrorType, binaryPath) {
		return nil
	}
	return s.ensureManagedTools(ctx, operation, []string{mirrorType}, s.cfg.Tools.EffectiveAutoUpdate(), false, stdout, stderr)
}

func (s *Service) ensureManagedTools(
	ctx context.Context,
	operation string,
	names []string,
	autoUpdate bool,
	forceUpdate bool,
	stdout, stderr io.Writer,
) (retErr error) {
	if s.tools == nil || len(names) == 0 {
		return nil
	}
	interval := s.cfg.Tools.UpdateInterval.Duration

	var pending []string
	for _, name := range names {
		if s.tools.NeedsWork(name, autoUpdate, interval, forceUpdate) {
			pending = append(pending, name)
		}
	}
	if len(pending) == 0 {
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

	var errs []error
	for _, name := range pending {
		if err := ctx.Err(); err != nil {
			return err
		}
		wasInstalled := s.tools.Status(name, interval).Installed
		res, err := s.tools.Ensure(ctx, name, autoUpdate, interval, forceUpdate)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if operation != "" {
				s.pushMetricBestEffort("restic_tool_update_status", 1, map[string]string{
					"operation": operation,
					"tool":      name,
				}, stderr)
			}
			if !wasInstalled {
				writeLogLine(stderr, "ERROR: install managed %s failed: %v\n", name, err)
				errs = append(errs, fmt.Errorf("install managed %s: %w", name, err))
				continue
			}
			writeLogLine(stderr, "ERROR: update managed %s failed: %v\n", name, err)
			if s.cfg.Tools.FailOnError || forceUpdate || errors.Is(err, tools.ErrUnsafePath) {
				errs = append(errs, fmt.Errorf("update managed %s: %w", name, err))
			}
			continue
		}

		if operation != "" {
			s.pushMetricBestEffort("restic_tool_update_status", 0, map[string]string{
				"operation": operation,
				"tool":      name,
			}, stderr)
		}

		switch res.Action {
		case tools.ActionInstalled:
			writeLogLine(stdout, "[restic-ops] installed managed %s %s to %s\n", res.Tool, res.Version, res.Path)
		case tools.ActionUpdated:
			writeLogLine(stdout, "[restic-ops] updated managed %s from %s to %s at %s\n", res.Tool, res.PreviousVersion, res.Version, res.Path)
		case tools.ActionUpToDate:
			if forceUpdate {
				writeLogLine(stdout, "[restic-ops] managed %s %s is up to date at %s\n", res.Tool, res.Version, res.Path)
			}
		}
	}
	return errors.Join(errs...)
}

// ToolsStatus returns the local installation and cooldown state for configured managed tools.
func (s *Service) ToolsStatus() []tools.StatusEntry {
	names := s.cfg.ManagedTools()
	if len(names) == 0 {
		names = []string{"restic", "rclone", "mc"}
	}
	interval := s.cfg.Tools.UpdateInterval.Duration
	entries := make([]tools.StatusEntry, 0, len(names))
	for _, name := range names {
		entries = append(entries, s.tools.Status(name, interval))
	}
	return entries
}

// SyncTools installs missing managed tools and optionally forces immediate updates.
func (s *Service) SyncTools(ctx context.Context, toolFilter string, forceUpdate bool) (int, error) {
	if !s.cfg.Tools.Managed {
		return 1, errors.New("set tools.managed = true in config.toml to manage binaries")
	}
	var targetTools []string
	if toolFilter != "" {
		switch toolFilter {
		case "restic", "rclone", "mc":
			targetTools = []string{toolFilter}
		default:
			return 1, fmt.Errorf("unsupported tool %q (expected restic, rclone, or mc)", toolFilter)
		}
	} else {
		targetTools = s.cfg.ManagedTools()
		if len(targetTools) == 0 {
			writeLogLine(s.consoleOut, "[restic-ops] no managed tools are configured.\n")
			return 0, nil
		}
	}

	opName := "tools-sync"
	if forceUpdate {
		opName = "tools-update"
	}
	return s.runWrapped(ctx, opName, false, func(ctx context.Context, stdout, stderr io.Writer) (int, error) {
		if err := s.ensureManagedTools(ctx, opName, targetTools, s.cfg.Tools.EffectiveAutoUpdate(), forceUpdate, stdout, stderr); err != nil {
			return 1, err
		}
		return 0, nil
	})
}
