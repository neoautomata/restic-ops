package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/hooks"
	"github.com/neoautomata/restic-ops/internal/lock"
	"github.com/neoautomata/restic-ops/internal/mirror"
	"github.com/neoautomata/restic-ops/internal/restic"
	"github.com/neoautomata/restic-ops/internal/runner"
	"github.com/neoautomata/restic-ops/internal/telemetry"
	"github.com/neoautomata/restic-ops/internal/tools"
)

const (
	// ExitCodeLockTimeout is the exit status when acquiring a lock times out.
	ExitCodeLockTimeout = 6

	repoMaintenanceLock = "repo_maintenance"
	dailyLock           = "daily"

	minPostHookCleanupBudget     = 5 * time.Minute
	maxPostHookCleanupBudget     = 30 * time.Minute
	defaultCustomPostHookTimeout = 5 * time.Minute
	defaultModulePostHookTimeout = 60 * time.Second
	postHookCleanupSlack         = 1 * time.Minute

	maxExportSnapshotAgeDays = 36500
)

var errMaintenanceChown = errors.New("maintenance chown failed")

type lockSpec struct {
	name      string
	exclusive bool
}

// ChownFunc updates ownership under cfg.Path.
type ChownFunc func(ctx context.Context, cfg config.ChownConfig, out io.Writer) error

// StreamFactory opens operation log streams.
type StreamFactory func(logDir, operation string, ship telemetry.LogShipper, consoleOut, consoleErr io.Writer) (*runner.StreamOutputs, error)

// Service coordinates backup, maintenance, mirror, and telemetry operations.
type Service struct {
	cfg           *config.Config
	configPath    string
	version       string
	locker        lock.Locker
	metrics       telemetry.MetricsClient
	logs          telemetry.LogShipper
	runner        runner.Runner
	restic        *restic.Client
	hooks         *hooks.Manager
	tools         *tools.Manager
	selfUpdateRun SelfUpdateRunner
	now           func() time.Time
	sleep         mirror.SleepFunc
	networkProbe  NetworkProbeFunc
	chown         ChownFunc
	newStreams    StreamFactory
	consoleOut    io.Writer
	consoleErr    io.Writer
}

// Dependencies holds injectable dependencies for Service.
type Dependencies struct {
	Config        *config.Config
	ConfigPath    string
	Version       string
	Locker        lock.Locker
	Metrics       telemetry.MetricsClient
	Logs          telemetry.LogShipper
	Runner        runner.Runner
	Restic        *restic.Client
	Hooks         *hooks.Manager
	Tools         *tools.Manager
	SelfUpdateRun SelfUpdateRunner
	Now           func() time.Time
	Sleep         mirror.SleepFunc
	NetworkProbe  NetworkProbeFunc
	Chown         ChownFunc
	NewStreams    StreamFactory
	ConsoleOut    io.Writer
	ConsoleErr    io.Writer
}

// NewService constructs a Service and applies defaults for omitted dependencies.
func NewService(d Dependencies) *Service {
	cfg := d.Config
	if cfg == nil {
		cfg = &config.Config{}
	}
	now := d.Now
	if now == nil {
		now = time.Now
	}
	r := d.Runner
	if r == nil {
		r = runner.ExecRunner{}
	}
	rc := d.Restic
	if rc == nil {
		rc = restic.NewClient(cfg.Repository, r).WithCacheDir(cfg.Runtime.CacheDir)
	}
	hm := d.Hooks
	if hm == nil {
		hm = hooks.NewManager(r, now, !cfg.Repository.AllowInsecureSecretPerms, nil)
	}
	mc := d.Metrics
	if mc == nil {
		mc = telemetry.NopMetricsClient{}
	}
	ls := d.Logs
	if ls == nil {
		ls = telemetry.NopLogShipper{}
	}
	lk := d.Locker
	if lk == nil {
		lk = lock.NewFileLocker(cfg.Runtime.LockDir)
	}
	chownFn := d.Chown
	if chownFn == nil {
		chownFn = ChownRecursive
	}
	newStreams := d.NewStreams
	if newStreams == nil {
		newStreams = runner.NewStreamOutputs
	}
	probe := d.NetworkProbe
	if probe == nil {
		probe = defaultNetworkProbe
	}
	tm := d.Tools
	if tm == nil {
		tm = tools.NewManager(cfg.Tools.Dir, cfg.Tools.Timeout.Duration)
		tm.Now = now
	}
	return &Service{
		cfg:           cfg,
		configPath:    strings.TrimSpace(d.ConfigPath),
		version:       strings.TrimSpace(d.Version),
		locker:        lk,
		metrics:       mc,
		logs:          ls,
		runner:        r,
		restic:        rc,
		hooks:         hm,
		tools:         tm,
		selfUpdateRun: d.SelfUpdateRun,
		now:           now,
		sleep:         d.Sleep,
		networkProbe:  probe,
		chown:         chownFn,
		newStreams:    newStreams,
		consoleOut:    runner.NewSyncWriter(d.ConsoleOut),
		consoleErr:    runner.NewSyncWriter(d.ConsoleErr),
	}
}

func writeLogLine(w io.Writer, format string, args ...any) {
	if w == nil {
		return
	}
	// Diagnostic log writes are best-effort and must not abort operations.
	_, _ = fmt.Fprintf(w, format, args...)
}

func (s *Service) pushMetricBestEffort(name string, value float64, labels map[string]string, stderr io.Writer) {
	timeout := s.cfg.Telemetry.Metrics.Timeout.Duration
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := s.metrics.Push(ctx, name, value, labels); err != nil {
		writeLogLine(stderr, "[metrics] push %s failed: %v\n", name, err)
	}
}

func (s *Service) pushOpsVersionBestEffort(operation string, stderr io.Writer) {
	if s.version == "" {
		return
	}
	s.pushMetricBestEffort("restic_ops_version_info", 1, map[string]string{
		"operation": operation,
		"version":   s.version,
	}, stderr)
}

func (s *Service) acquireLocks(ctx context.Context, specs []lockSpec, timeout time.Duration) ([]lock.ReleaseFunc, error) {
	hasDeadline := timeout > 0
	var deadline time.Time
	if hasDeadline {
		deadline = s.now().Add(timeout)
	}

	releases := make([]lock.ReleaseFunc, 0, len(specs))
	rollback := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			// Ignore rollback release errors because the lock error takes precedence.
			_ = releases[i]()
		}
	}

	for i, spec := range specs {
		if err := ctx.Err(); err != nil {
			rollback()
			return nil, err
		}
		remaining := timeout
		if hasDeadline && i > 0 {
			remaining = deadline.Sub(s.now())
			if remaining <= 0 {
				rollback()
				return nil, fmt.Errorf("%w: %s", lock.ErrTimeout, spec.name)
			}
		}

		var (
			rel lock.ReleaseFunc
			err error
		)
		if spec.exclusive {
			rel, err = s.locker.Acquire(ctx, spec.name, remaining)
		} else {
			rel, err = s.locker.AcquireShared(ctx, spec.name, remaining)
		}
		if err != nil {
			rollback()
			return nil, err
		}
		releases = append(releases, rel)
	}
	return releases, nil
}

func releaseLocks(releases []lock.ReleaseFunc, operation string, errOut io.Writer) error {
	var errs []error
	for i := len(releases) - 1; i >= 0; i-- {
		if err := releases[i](); err != nil {
			writeLogLine(errOut, "ERROR: release lock for %s failed: %v\n", operation, err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) runWrapped(ctx context.Context, operation string, needRepo bool, fn func(ctx context.Context, stdout, stderr io.Writer) (int, error)) (int, error) {
	return s.runWrappedWithLocks(ctx, operation, nil, needRepo, fn)
}

func (s *Service) runWrappedWithLocks(
	ctx context.Context,
	operation string,
	extraLocks []lockSpec,
	needRepo bool,
	fn func(ctx context.Context, stdout, stderr io.Writer) (int, error),
) (code int, retErr error) {
	// Acquire all locks before opening log files so a blocked caller never truncates active logs.
	lockSpecs := make([]lockSpec, 0, 1+len(extraLocks))
	lockSpecs = append(lockSpecs, lockSpec{name: operation, exclusive: true})
	lockSpecs = append(lockSpecs, extraLocks...)

	labels := map[string]string{"operation": operation}
	releases, err := s.acquireLocks(ctx, lockSpecs, s.cfg.Runtime.LockTimeout.Duration)
	if err != nil {
		exitCode := 1
		if errors.Is(err, lock.ErrTimeout) {
			exitCode = ExitCodeLockTimeout
		}
		writeLogLine(s.consoleErr, "ERROR: lock for %s failed: %v\n", operation, err)
		s.pushMetricBestEffort("restic_status", float64(exitCode), labels, s.consoleErr)
		return exitCode, err
	}

	locksReleased := false
	defer func() {
		if locksReleased {
			return
		}
		if rErr := releaseLocks(releases, operation, s.consoleErr); rErr != nil {
			if retErr == nil {
				retErr = rErr
				code = nonZero(code)
			}
		}
	}()

	// Wait for network before opening log streams so remote log shipping does not flush while offline.
	waitRes, waitErr := s.waitForNetwork(ctx, needRepo, s.consoleOut)

	streams, err := s.newStreams(s.cfg.Runtime.LogDir, operation, s.logs, s.consoleOut, s.consoleErr)
	if err != nil {
		writeLogLine(s.consoleErr, "ERROR: open logs for %s failed: %v\n", operation, err)
		s.pushMetricBestEffort("restic_status", 1, labels, s.consoleErr)
		return 1, err
	}
	// Keep an idempotent Close defer as a panic safety net.
	defer func() {
		// Normal close runs below, so fallback close during panic unwind is best-effort.
		_ = streams.Close()
	}()

	for _, msg := range waitRes.InfoMessages {
		writeLogLine(streams.Stdout, "%s\n", msg)
	}
	for _, msg := range waitRes.WarnMessages {
		writeLogLine(streams.Stderr, "%s\n", msg)
	}

	var startTime time.Time
	started := false
	if waitErr != nil {
		writeLogLine(streams.Stderr, "ERROR: %v\n", waitErr)
		code, retErr = 1, waitErr
	} else {
		startTime = s.now()
		started = true
		s.pushMetricBestEffort("restic_start", float64(startTime.Unix()), labels, streams.Stderr)
		s.pushOpsVersionBestEffort(operation, streams.Stderr)

		code, retErr = fn(ctx, streams.Stdout, streams.Stderr)
		if retErr != nil {
			if errors.Is(retErr, lock.ErrTimeout) {
				code = ExitCodeLockTimeout
			} else {
				code = nonZero(code)
			}
		}
	}

	// Close and flush streams before releasing locks and pushing final metrics.
	if cErr := streams.Close(); cErr != nil {
		writeLogLine(s.consoleErr, "[logs] close %s failed: %v\n", operation, cErr)
		if retErr == nil {
			retErr = cErr
			code = nonZero(code)
		}
	}

	locksReleased = true
	if rErr := releaseLocks(releases, operation, s.consoleErr); rErr != nil {
		if retErr == nil {
			retErr = rErr
			code = nonZero(code)
		}
	}

	endTime := s.now()
	s.pushMetricBestEffort("restic_end", float64(endTime.Unix()), labels, s.consoleErr)
	if started {
		dur := endTime.Sub(startTime).Seconds()
		if dur < 0 {
			dur = 0
		}
		s.pushMetricBestEffort("restic_duration_seconds", dur, labels, s.consoleErr)
	}
	s.pushMetricBestEffort("restic_status", float64(code), labels, s.consoleErr)
	if started && code == 0 && retErr == nil {
		s.pushMetricBestEffort("restic_last_success_timestamp", float64(endTime.Unix()), labels, s.consoleErr)
	}
	return code, retErr
}

// Backup runs optional auto-update, version reporting, pre-hooks, restic backup, post-hooks, and optional chown.
// It holds a shared maintenance lock to block exclusive forget operations.
func (s *Service) Backup(ctx context.Context, profileName string) (int, error) {
	eff, err := s.cfg.ResolveBackup(profileName)
	if err != nil {
		return 1, err
	}

	extra := []lockSpec{{name: repoMaintenanceLock, exclusive: false}}
	return s.runWrappedWithLocks(ctx, eff.Operation, extra, true, func(ctx context.Context, stdout, stderr io.Writer) (int, error) {
		if err := ctx.Err(); err != nil {
			return 1, err
		}
		if eff.ExpectedMaxAge > 0 {
			s.pushMetricBestEffort("restic_expected_max_age_seconds", eff.ExpectedMaxAge.Seconds(), map[string]string{
				"operation": eff.Operation,
			}, stderr)
			if override := strings.TrimSpace(eff.HostOverride); override != "" && override != s.cfg.Runtime.Hostname {
				s.pushMetricBestEffort("restic_expected_max_age_seconds", eff.ExpectedMaxAge.Seconds(), map[string]string{
					"host":      override,
					"operation": eff.Operation,
				}, stderr)
			}
		}
		if err := s.ensureSelfUpdate(ctx, eff.Operation, stdout, stderr); err != nil {
			return 1, err
		}
		if err := s.ensureManagedRestic(ctx, eff.Operation, stdout, stderr); err != nil {
			return 1, err
		}
		if s.cfg.Repository.AutoUpdate && !s.resticManagedByTools() {
			writeLogLine(stdout, "[restic-ops] auto_update is active. Start restic self-update.\n")
			upCode, upErr := s.restic.SelfUpdate(ctx, stdout, stderr)
			if upErr != nil {
				upCode = nonZero(upCode)
			} else if upCode != 0 {
				upErr = fmt.Errorf("restic self-update exited with code %d", upCode)
			}
			if errors.Is(upErr, restic.ErrSelfUpdateUnsupported) && !s.cfg.Repository.AutoUpdateFailBackup && ctx.Err() == nil {
				writeLogLine(stderr, "WARNING: restic binary omits self-update. Skip auto-update. Set repository.auto_update = false.\n")
			} else {
				s.pushMetricBestEffort("restic_self_update_status", float64(upCode), map[string]string{"operation": eff.Operation}, stderr)
				if upErr != nil {
					writeLogLine(stderr, "ERROR: restic self-update failed (exit %d): %v\n", upCode, upErr)
					if ctx.Err() != nil {
						return upCode, ctx.Err()
					}
					if s.cfg.Repository.AutoUpdateFailBackup {
						return upCode, fmt.Errorf("restic self-update failed: %w", upErr)
					}
				}
			}
			if err := ctx.Err(); err != nil {
				return 1, err
			}
		}

		if ver, vErr := s.restic.Version(ctx, stderr); vErr != nil {
			writeLogLine(stderr, "WARNING: query restic version failed: %v\n", vErr)
		} else {
			writeLogLine(stdout, "[restic-ops] restic version: %s\n", ver)
			s.pushMetricBestEffort("restic_version_info", 1, map[string]string{
				"operation": eff.Operation,
				"version":   ver,
			}, stderr)
		}

		if err := ctx.Err(); err != nil {
			return 1, err
		}

		postRan := false
		cleanupBudget := postHookCleanupBudget(s.cfg.Hooks)
		runPost := func(state hooks.PreState) error {
			if !eff.RunHooks || postRan {
				return nil
			}
			postRan = true
			// Use a dedicated timeout context so post-hooks still remove snapshots after cancellation.
			cleanupCtx, cancel := context.WithTimeout(context.Background(), cleanupBudget)
			defer cancel()
			err := s.hooks.RunPostTracked(cleanupCtx, s.cfg.Hooks, state, stdout, stderr)
			if hasPostHooks(s.cfg.Hooks) && (state.AnyStarted() || state.AllPreSucceeded) {
				status := 0.0
				if err != nil {
					status = 1.0
				}
				s.pushMetricBestEffort("restic_hook_status", status, map[string]string{
					"operation": eff.Operation,
					"phase":     "post",
				}, stderr)
			}
			return err
		}

		var preState hooks.PreState
		if eff.RunHooks {
			var preErr error
			preState, preErr = s.hooks.RunPreTracked(ctx, s.cfg.Hooks, stdout, stderr)
			if hasPreHooks(s.cfg.Hooks) {
				status := 0.0
				if preErr != nil {
					status = 1.0
				}
				s.pushMetricBestEffort("restic_hook_status", status, map[string]string{
					"operation": eff.Operation,
					"phase":     "pre",
				}, stderr)
			}
			if preErr != nil {
				writeLogLine(stderr, "ERROR: pre-hooks failed: %v\n", preErr)
				if preState.AnyStarted() {
					if pErr := runPost(preState); pErr != nil {
						writeLogLine(stderr, "ERROR: post-hooks after pre-hook failure: %v\n", pErr)
						return 1, errors.Join(preErr, pErr)
					}
				}
				return 1, preErr
			}
		}

		targets, targetIssues := restic.InspectTargets(eff.Targets)
		var targetErrs []error
		for _, issue := range targetIssues {
			writeLogLine(stderr, "ERROR: %v\n", issue)
			targetErrs = append(targetErrs, issue)
		}

		var code int
		var backupErr error
		backupRan := false
		if len(targets) == 0 {
			backupErr = errors.New("no backup targets exist")
			writeLogLine(stderr, "ERROR: %v\n", backupErr)
			code = 1
		} else {
			args := restic.BuildBackupArgs(restic.BackupOptions{
				Targets:                targets,
				OneFileSystem:          eff.OneFileSystem,
				UseVSS:                 eff.UseVSS,
				ExcludeCaches:          eff.ExcludeCaches,
				ExcludeCaseInsensitive: eff.ExcludeCaseInsensitive,
				Excludes:               eff.Excludes,
				ExcludeFiles:           eff.ExcludeFiles,
				HostOverride:           eff.HostOverride,
				Tags:                   eff.Tags,
			})

			backupRan = true
			summaryObserver := restic.NewBackupSummaryObserver(stdout)
			code, backupErr = s.restic.Run(ctx, args, nil, summaryObserver, stderr)
			if backupErr == nil && code != 0 {
				backupErr = fmt.Errorf("restic backup exited with code %d", code)
			}
			if backupErr != nil {
				writeLogLine(stderr, "ERROR: restic backup exited with %d: %v\n", code, backupErr)
			}
			if summary, ok := summaryObserver.Summary(); ok {
				opLabels := map[string]string{"operation": eff.Operation}
				s.pushMetricBestEffort("restic_backup_bytes_added", summary.BytesAdded, opLabels, stderr)
				s.pushMetricBestEffort("restic_backup_bytes_total", summary.BytesTotal, opLabels, stderr)
				s.pushMetricBestEffort("restic_backup_files_new", summary.FilesNew, opLabels, stderr)
				s.pushMetricBestEffort("restic_backup_files_changed", summary.FilesChanged, opLabels, stderr)
				s.pushMetricBestEffort("restic_backup_files_total", summary.FilesTotal, opLabels, stderr)
			}
		}

		postErr := runPost(preState)
		if postErr != nil {
			writeLogLine(stderr, "ERROR: post-hooks failed: %v\n", postErr)
		}

		var chownErr error
		if backupRan && eff.PostChown.Enabled && ctx.Err() == nil {
			chownErr = s.chown(ctx, eff.PostChown, stdout)
			if chownErr != nil {
				writeLogLine(stderr, "ERROR: post-backup chown failed: %v\n", chownErr)
			}
		}

		if backupErr != nil {
			return nonZero(code), errors.Join(append([]error{backupErr, postErr, chownErr}, targetErrs...)...)
		}
		if postErr != nil || chownErr != nil || len(targetErrs) > 0 {
			return 1, errors.Join(append([]error{postErr, chownErr}, targetErrs...)...)
		}
		return 0, nil
	})
}

// SelfUpdate updates the restic binary and reports the resulting version.
func (s *Service) SelfUpdate(ctx context.Context) (int, error) {
	return s.runWrapped(ctx, "self-update", false, func(ctx context.Context, stdout, stderr io.Writer) (int, error) {
		var (
			code int
			err  error
		)
		if s.resticManagedByTools() {
			err = s.ensureManagedTools(ctx, "self-update", []string{"restic"}, true, true, stdout, stderr)
			if err != nil {
				code = 1
			}
		} else {
			code, err = s.restic.SelfUpdate(ctx, stdout, stderr)
			if err != nil {
				code = nonZero(code)
			} else if code != 0 {
				err = fmt.Errorf("restic self-update exited with code %d", code)
			}
		}
		s.pushMetricBestEffort("restic_self_update_status", float64(code), map[string]string{"operation": "self-update"}, stderr)
		if err != nil {
			writeLogLine(stderr, "ERROR: restic self-update failed: %v\n", err)
			return code, err
		}
		if ver, vErr := s.restic.Version(ctx, stderr); vErr != nil {
			writeLogLine(stderr, "WARNING: query restic version failed: %v\n", vErr)
		} else {
			writeLogLine(stdout, "[restic-ops] restic version: %s\n", ver)
			s.pushMetricBestEffort("restic_version_info", 1, map[string]string{
				"operation": "self-update",
				"version":   ver,
			}, stderr)
		}
		return 0, nil
	})
}

// Forget runs restic forget and optional synchronous chown under an exclusive maintenance lock.
func (s *Service) Forget(ctx context.Context) (int, error) {
	extra := []lockSpec{{name: repoMaintenanceLock, exclusive: true}}
	return s.runWrappedWithLocks(ctx, "forget", extra, true, func(ctx context.Context, stdout, stderr io.Writer) (int, error) {
		if err := s.ensureSelfUpdate(ctx, "forget", stdout, stderr); err != nil {
			return 1, err
		}
		if err := s.ensureManagedRestic(ctx, "forget", stdout, stderr); err != nil {
			return 1, err
		}
		args := restic.BuildForgetArgs(s.cfg.Maintenance.Forget)
		code, forgetErr := s.restic.Run(ctx, args, nil, stdout, stderr)
		if forgetErr == nil && code != 0 {
			forgetErr = fmt.Errorf("restic forget exited with code %d", code)
		}
		if forgetErr != nil {
			writeLogLine(stderr, "ERROR: restic forget failed (exit %d): %v\n", nonZero(code), forgetErr)
		}

		var chownErr error
		if s.cfg.Maintenance.Chown.Enabled && ctx.Err() == nil {
			if cErr := s.chown(ctx, s.cfg.Maintenance.Chown, stdout); cErr != nil {
				writeLogLine(stderr, "ERROR: chown after forget failed: %v\n", cErr)
				chownErr = fmt.Errorf("%w: %w", errMaintenanceChown, cErr)
			}
		}

		if forgetErr != nil {
			return nonZero(code), errors.Join(forgetErr, chownErr)
		}
		if chownErr != nil {
			return 1, chownErr
		}
		return 0, nil
	})
}

// Check runs one sharded restic check under a shared maintenance lock.
// A non-positive subsetNum selects the rotating shard for the current day.
func (s *Service) Check(ctx context.Context, subsetNum, subsetCount int, extraArgs []string) (int, error) {
	if subsetCount <= 0 {
		subsetCount = s.cfg.Maintenance.Check.SubsetCount
	}
	if subsetCount < 1 {
		return 1, fmt.Errorf("subset count %d must be at least 1", subsetCount)
	}
	if subsetNum <= 0 {
		subsetNum = defaultShard(s.now(), subsetCount)
	}
	if subsetNum > subsetCount {
		return 1, fmt.Errorf("subset number %d exceeds subset count %d", subsetNum, subsetCount)
	}

	operation := fmt.Sprintf("check_%d_of_%d", subsetNum, subsetCount)
	extra := []lockSpec{{name: repoMaintenanceLock, exclusive: false}}
	return s.runWrappedWithLocks(ctx, operation, extra, true, func(ctx context.Context, stdout, stderr io.Writer) (int, error) {
		// Compute in float64 seconds to prevent int64 time.Duration overflow for large subsetCount values.
		checkMaxAgeSeconds := float64(subsetCount)*86400 + 7200
		s.pushMetricBestEffort("restic_expected_max_age_seconds", checkMaxAgeSeconds, map[string]string{
			"operation": operation,
		}, stderr)
		if err := s.ensureSelfUpdate(ctx, operation, stdout, stderr); err != nil {
			return 1, err
		}
		if err := s.ensureManagedRestic(ctx, operation, stdout, stderr); err != nil {
			return 1, err
		}
		args := restic.BuildCheckArgs(subsetNum, subsetCount, extraArgs)
		code, err := s.restic.Run(ctx, args, nil, stdout, stderr)
		if err == nil && code != 0 {
			err = fmt.Errorf("restic check %s exited with code %d", operation, code)
		}
		if err != nil {
			writeLogLine(stderr, "ERROR: restic check %s failed (exit %d): %v\n", operation, nonZero(code), err)
			return nonZero(code), err
		}
		return 0, nil
	})
}

// CheckShards rejects invalid or duplicate shards before running each shard sequentially.
func (s *Service) CheckShards(ctx context.Context, shards []int, subsetCount int, extraArgs []string) (int, error) {
	if subsetCount <= 0 {
		subsetCount = s.cfg.Maintenance.Check.SubsetCount
	}
	if subsetCount < 1 {
		return 1, fmt.Errorf("subset count %d must be at least 1", subsetCount)
	}
	if len(shards) == 0 {
		return s.Check(ctx, 0, subsetCount, extraArgs)
	}
	seen := make(map[int]struct{}, len(shards))
	for _, shard := range shards {
		if shard < 1 || shard > subsetCount {
			return 1, fmt.Errorf("shard %d is outside range 1..%d", shard, subsetCount)
		}
		if _, dup := seen[shard]; dup {
			return 1, fmt.Errorf("duplicate shard %d", shard)
		}
		seen[shard] = struct{}{}
	}

	var errs []error
	firstCode := 0
	for _, shard := range shards {
		if err := ctx.Err(); err != nil {
			if len(errs) == 0 || !errors.Is(errs[len(errs)-1], err) {
				errs = append(errs, err)
			}
			if firstCode == 0 {
				firstCode = 1
			}
			break
		}
		code, err := s.Check(ctx, shard, subsetCount, extraArgs)
		if err != nil {
			errs = append(errs, err)
			if firstCode == 0 {
				firstCode = nonZero(code)
			}
		}
	}
	return firstCode, errors.Join(errs...)
}

// Mirror runs one named mirror target, or all enabled mirror targets in parallel when targetName is empty.
func (s *Service) Mirror(ctx context.Context, targetName string) (int, error) {
	if targetName != "" {
		m, ok := s.cfg.Mirrors[targetName]
		if !ok {
			return 1, fmt.Errorf("unknown mirror target %q", targetName)
		}
		if !m.Enabled {
			return 1, fmt.Errorf("mirror target %q is disabled", targetName)
		}
		return s.runOneMirror(ctx, targetName, m)
	}

	names := s.enabledMirrorNames()
	if len(names) == 0 {
		return 0, nil
	}

	type result struct {
		code int
		err  error
	}
	results := make([]result, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(idx int, mirrorName string) {
			defer wg.Done()
			c, e := s.runOneMirror(ctx, mirrorName, s.cfg.Mirrors[mirrorName])
			results[idx] = result{code: c, err: e}
		}(i, name)
	}
	wg.Wait()

	var errs []error
	firstCode := 0
	for _, r := range results {
		if r.err != nil {
			errs = append(errs, r.err)
			if firstCode == 0 {
				firstCode = nonZero(r.code)
			}
		}
	}
	return firstCode, errors.Join(errs...)
}

func (s *Service) runOneMirror(ctx context.Context, name string, m config.MirrorConfig) (int, error) {
	opName := "mirror_" + name
	extra := []lockSpec{{name: repoMaintenanceLock, exclusive: false}}
	return s.runWrappedWithLocks(ctx, opName, extra, false, func(ctx context.Context, stdout, stderr io.Writer) (int, error) {
		if err := s.ensureManagedMirrorTool(ctx, opName, m.Type, m.Binary, stdout, stderr); err != nil {
			return 1, err
		}
		if !s.cfg.Repository.AllowInsecureSecretPerms && m.ConfigFile != "" {
			if err := config.CheckSecretFilePerm(m.ConfigFile); err != nil {
				writeLogLine(stderr, "ERROR: mirror %q has invalid config permissions: %v\n", name, err)
				return 1, err
			}
		}
		code, err := mirror.Run(ctx, s.runner, m, s.sleep, stdout, stderr)
		if err == nil && code != 0 {
			err = fmt.Errorf("mirror %q exited with code %d", name, code)
		}
		if err != nil {
			writeLogLine(stderr, "ERROR: mirror %q failed (exit %d): %v\n", name, nonZero(code), err)
			return nonZero(code), err
		}
		return 0, nil
	})
}

// Daily runs backup, forget with chown, and parallel check and mirror tasks under an exclusive daily lock.
func (s *Service) Daily(ctx context.Context) (code int, retErr error) {
	labels := map[string]string{"operation": dailyLock}
	release, err := s.locker.Acquire(ctx, dailyLock, s.cfg.Runtime.LockTimeout.Duration)
	if err != nil {
		exitCode := 1
		if errors.Is(err, lock.ErrTimeout) {
			exitCode = ExitCodeLockTimeout
		}
		writeLogLine(s.consoleErr, "ERROR: lock for %s failed: %v\n", dailyLock, err)
		s.pushMetricBestEffort("restic_status", float64(exitCode), labels, s.consoleErr)
		return exitCode, err
	}
	var startTime time.Time
	started := false
	defer func() {
		if rErr := release(); rErr != nil {
			writeLogLine(s.consoleErr, "ERROR: release lock for %s failed: %v\n", dailyLock, rErr)
			if retErr == nil {
				retErr = rErr
				code = nonZero(code)
			}
		}
		if retErr != nil {
			code = nonZero(code)
		}
		endTime := s.now()
		s.pushMetricBestEffort("restic_end", float64(endTime.Unix()), labels, s.consoleErr)
		if started {
			dur := endTime.Sub(startTime).Seconds()
			if dur < 0 {
				dur = 0
			}
			s.pushMetricBestEffort("restic_duration_seconds", dur, labels, s.consoleErr)
		}
		s.pushMetricBestEffort("restic_status", float64(code), labels, s.consoleErr)
		if started && code == 0 && retErr == nil {
			s.pushMetricBestEffort("restic_last_success_timestamp", float64(endTime.Unix()), labels, s.consoleErr)
		}
	}()

	waitRes, waitErr := s.waitForNetwork(ctx, true, s.consoleOut)
	for _, msg := range waitRes.InfoMessages {
		writeLogLine(s.consoleOut, "%s\n", msg)
	}
	for _, msg := range waitRes.WarnMessages {
		writeLogLine(s.consoleErr, "%s\n", msg)
	}
	if waitErr != nil {
		writeLogLine(s.consoleErr, "ERROR: %v\n", waitErr)
		return 1, waitErr
	}
	// Mark network wait complete so child operations do not repeat waits.
	ctx = context.WithValue(ctx, networkWaitedKey{}, true)

	startTime = s.now()
	started = true
	s.pushMetricBestEffort("restic_start", float64(startTime.Unix()), labels, s.consoleErr)
	s.pushOpsVersionBestEffort(dailyLock, s.consoleErr)

	var errs []error
	firstCode := 0
	record := func(stepCode int, stepErr error) {
		if stepErr != nil {
			errs = append(errs, stepErr)
			if firstCode == 0 {
				firstCode = nonZero(stepCode)
			}
		}
	}
	recordCtxErr := func(ctxErr error) {
		if ctxErr == nil {
			return
		}
		for _, existing := range errs {
			if errors.Is(existing, ctxErr) {
				return
			}
		}
		record(1, ctxErr)
	}

	if len(s.cfg.Backup.Targets) > 0 {
		bCode, bErr := s.Backup(ctx, "")
		record(bCode, bErr)
		if err := ctx.Err(); err != nil {
			recordCtxErr(err)
			return firstCode, errors.Join(errs...)
		}
	}

	fCode, fErr := s.Forget(ctx)
	record(fCode, fErr)
	if err := ctx.Err(); err != nil {
		recordCtxErr(err)
		return firstCode, errors.Join(errs...)
	}

	// Skip restic check and mirrors when forget times out on a lock or chown fails.
	if errors.Is(fErr, lock.ErrTimeout) || errors.Is(fErr, errMaintenanceChown) {
		writeLogLine(s.consoleErr, "ERROR: skip check and mirrors after forget lock timeout or when chown fails\n")
		return firstCode, errors.Join(errs...)
	}

	mirrorNames := s.enabledMirrorNames()
	type taskRes struct {
		code int
		err  error
	}
	results := make([]taskRes, 1+len(mirrorNames))

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c, e := s.Check(ctx, 0, 0, nil)
		results[0] = taskRes{code: c, err: e}
	}()

	for i, name := range mirrorNames {
		wg.Add(1)
		go func(idx int, mirrorName string) {
			defer wg.Done()
			c, e := s.runOneMirror(ctx, mirrorName, s.cfg.Mirrors[mirrorName])
			results[idx] = taskRes{code: c, err: e}
		}(i+1, name)
	}
	wg.Wait()

	for _, r := range results {
		record(r.code, r.err)
	}
	return firstCode, errors.Join(errs...)
}

// ExportMetrics pushes per-host snapshot metrics and repository lock metrics.
func (s *Service) ExportMetrics(ctx context.Context) (int, error) {
	const opName = "last-snap-export"
	return s.runWrapped(ctx, opName, true, func(ctx context.Context, stdout, stderr io.Writer) (int, error) {
		if err := s.ensureSelfUpdate(ctx, opName, stdout, stderr); err != nil {
			return 1, err
		}
		if err := s.ensureManagedRestic(ctx, opName, stdout, stderr); err != nil {
			return 1, err
		}
		now := s.now()
		writeLogLine(stdout, "Starting last snapshot export %s (%d)\n", now.Format(time.RFC3339), now.Unix())

		rawSnaps, err := s.restic.ListSnapshotsJSON(ctx, stderr)
		if err != nil {
			writeLogLine(stderr, "ERROR: %v\n", err)
			return 1, err
		}

		maxAgeDays := s.cfg.Maintenance.MetricsExport.EffectiveMaxSnapshotAgeDays()
		if maxAgeDays > maxExportSnapshotAgeDays {
			maxAgeDays = maxExportSnapshotAgeDays
		}
		maxAge := time.Duration(maxAgeDays) * 24 * time.Hour
		kept, skipped, err := restic.ParseLatestSnapshots(rawSnaps, now, maxAge)
		if err != nil {
			writeLogLine(stderr, "ERROR: %v\n", err)
			return 1, err
		}

		for _, sk := range skipped {
			writeLogLine(stdout, "Skip export for %s (%s): older than %d days\n",
				sk.Hostname, sk.Time.Format(time.RFC3339), maxAgeDays)
		}

		var errs []error
		for _, hs := range kept {
			if err := ctx.Err(); err != nil {
				writeLogLine(stderr, "ERROR: %v\n", err)
				errs = append(errs, err)
				return 1, errors.Join(errs...)
			}
			ts := hs.Time.Unix()
			writeLogLine(stdout, "Host %s=%d (%s, snapshots=%d)\n", hs.Hostname, ts, hs.Time.Format(time.RFC3339), hs.Count)
			hostLabels := map[string]string{
				"host":      hs.Hostname,
				"operation": opName,
			}
			if pErr := s.metrics.Push(ctx, "restic_last_snap", float64(ts), hostLabels); pErr != nil {
				writeLogLine(stderr, "ERROR: push restic_last_snap for %s: %v\n", hs.Hostname, pErr)
				errs = append(errs, pErr)
			}
			if pErr := s.metrics.Push(ctx, "restic_snapshot_count", float64(hs.Count), hostLabels); pErr != nil {
				writeLogLine(stderr, "ERROR: push restic_snapshot_count for %s: %v\n", hs.Hostname, pErr)
				errs = append(errs, pErr)
			}
		}

		if err := ctx.Err(); err != nil {
			writeLogLine(stderr, "ERROR: %v\n", err)
			errs = append(errs, err)
			return 1, errors.Join(errs...)
		}

		lockIDs, err := s.restic.ListLockIDs(ctx, stderr)
		if err != nil {
			writeLogLine(stderr, "ERROR: %v\n", err)
			errs = append(errs, err)
			return 1, errors.Join(errs...)
		}

		var locks []restic.LockInfo
		var inspectErrs []error
		for _, id := range lockIDs {
			if err := ctx.Err(); err != nil {
				writeLogLine(stderr, "ERROR: %v\n", err)
				errs = append(errs, err)
				return 1, errors.Join(errs...)
			}
			info, iErr := s.restic.InspectLock(ctx, id, stderr)
			if iErr != nil {
				if err := ctx.Err(); err != nil {
					writeLogLine(stderr, "ERROR: %v\n", err)
					errs = append(errs, err)
					return 1, errors.Join(errs...)
				}
				writeLogLine(stderr, "WARNING: inspect lock %s failed: %v\n", id, iErr)
				inspectErrs = append(inspectErrs, iErr)
				continue
			}
			locks = append(locks, info)
		}
		if len(lockIDs) > 0 && len(locks) == 0 && len(inspectErrs) > 0 {
			errs = append(errs, inspectErrs...)
			return 1, errors.Join(errs...)
		}

		lockSummary := restic.SummarizeLocks(locks, now)
		writeLogLine(stdout, "Lock count = %d (shared=%d, exclusive=%d)\n",
			lockSummary.SharedCount+lockSummary.ExclusiveCount, lockSummary.SharedCount, lockSummary.ExclusiveCount)

		lockMetrics := []struct {
			name     string
			value    float64
			lockType string
		}{
			{name: "restic_lock_count", value: float64(lockSummary.SharedCount), lockType: "shared"},
			{name: "restic_lock_count", value: float64(lockSummary.ExclusiveCount), lockType: "exclusive"},
			{name: "restic_oldest_lock_age_seconds", value: lockSummary.OldestSharedAgeSec, lockType: "shared"},
			{name: "restic_oldest_lock_age_seconds", value: lockSummary.OldestExclusiveAgeSec, lockType: "exclusive"},
		}
		for _, lm := range lockMetrics {
			if pErr := s.metrics.Push(ctx, lm.name, lm.value, map[string]string{
				"operation": opName,
				"type":      lm.lockType,
			}); pErr != nil {
				writeLogLine(stderr, "ERROR: push %s (%s): %v\n", lm.name, lm.lockType, pErr)
				errs = append(errs, pErr)
			}
		}

		if len(errs) > 0 {
			return 1, errors.Join(errs...)
		}
		return 0, nil
	})
}

// UnlockStale inspects repository locks and unlocks locks that exceed configured age limits.
func (s *Service) UnlockStale(ctx context.Context) (int, error) {
	const opName = "rm_stale_locks"
	return s.runWrapped(ctx, opName, true, func(ctx context.Context, stdout, stderr io.Writer) (int, error) {
		if err := s.ensureSelfUpdate(ctx, opName, stdout, stderr); err != nil {
			return 1, err
		}
		if err := s.ensureManagedRestic(ctx, opName, stdout, stderr); err != nil {
			return 1, err
		}
		ids, err := s.restic.ListLockIDs(ctx, stderr)
		if err != nil {
			writeLogLine(stderr, "ERROR: %v\n", err)
			return 1, err
		}

		now := s.now()
		var locks []restic.LockInfo
		var inspectErrs []error
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				writeLogLine(stderr, "ERROR: %v\n", err)
				return 1, err
			}
			info, iErr := s.restic.InspectLock(ctx, id, stderr)
			if iErr != nil {
				if err := ctx.Err(); err != nil {
					writeLogLine(stderr, "ERROR: %v\n", err)
					return 1, err
				}
				writeLogLine(stderr, "WARNING: inspect lock %s failed: %v\n", id, iErr)
				inspectErrs = append(inspectErrs, iErr)
				continue
			}
			ageHours := int(now.Sub(info.Time).Hours())
			writeLogLine(stdout, "Inspect lock %s from %s: exclusive=%t time=%s age=%dh\n",
				info.ID, info.Hostname, info.Exclusive, info.Time.Format(time.RFC3339), ageHours)
			locks = append(locks, info)
		}

		if len(ids) > 0 && len(locks) == 0 && len(inspectErrs) > 0 {
			return 1, errors.Join(inspectErrs...)
		}

		stale := restic.EvaluateStaleLocks(
			locks,
			now,
			s.cfg.Maintenance.StaleLocks.ExclusiveMaxAge.Duration,
			s.cfg.Maintenance.StaleLocks.SharedMaxAge.Duration,
		)
		if len(stale) == 0 {
			writeLogLine(stdout, "No stale locks\n")
			s.pushMetricBestEffort("restic_stale_locks_unlocked", 0, map[string]string{"operation": opName}, stderr)
			return 0, nil
		}

		for _, sl := range stale {
			writeLogLine(stdout, "Found stale lock %s from %s (exclusive=%t, age=%s)\n",
				sl.Lock.ID, sl.Lock.Hostname, sl.Lock.Exclusive, sl.Age.Truncate(time.Minute))
		}

		code, err := s.restic.Unlock(ctx, stdout, stderr)
		if err == nil && code != 0 {
			err = fmt.Errorf("restic unlock exited with code %d", code)
		}
		if err != nil {
			writeLogLine(stderr, "ERROR: restic unlock failed (exit %d): %v\n", nonZero(code), err)
			return nonZero(code), err
		}

		s.pushMetricBestEffort("restic_stale_locks_unlocked", float64(len(stale)), map[string]string{"operation": opName}, stderr)
		if s.cfg.Maintenance.StaleLocks.ExitNonZeroOnUnlock {
			return 1, nil
		}
		return 0, nil
	})
}

// ResticPassthrough runs restic interactively with configured credentials and global flags.
func (s *Service) ResticPassthrough(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if s.resticManagedByTools() {
		// Auto-install missing managed restic on first run without triggering cooldown updates during interactive commands.
		if err := s.ensureManagedTools(ctx, "", []string{"restic"}, false, false, stderr, stderr); err != nil {
			if errors.Is(err, lock.ErrTimeout) {
				return ExitCodeLockTimeout, err
			}
			return 1, err
		}
	}
	return s.restic.Run(ctx, args, stdin, stdout, stderr)
}

func (s *Service) enabledMirrorNames() []string {
	var names []string
	for name, m := range s.cfg.Mirrors {
		if m.Enabled {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func postHookCleanupBudget(cfg config.HooksConfig) time.Duration {
	var total time.Duration
	for _, h := range cfg.Post {
		d := h.Timeout.Duration
		if d <= 0 {
			d = defaultCustomPostHookTimeout
		}
		total = saturatingAddDuration(total, d)
	}
	if cfg.VictoriaMetrics.Enabled {
		d := cfg.VictoriaMetrics.Timeout.Duration
		if d <= 0 {
			d = defaultModulePostHookTimeout
		}
		total = saturatingAddDuration(total, d)
	}
	if cfg.VictoriaLogs.Enabled {
		d := cfg.VictoriaLogs.Timeout.Duration
		if d <= 0 {
			d = defaultModulePostHookTimeout
		}
		total = saturatingAddDuration(total, d)
	}
	budget := saturatingAddDuration(total, postHookCleanupSlack)
	if budget < minPostHookCleanupBudget {
		budget = minPostHookCleanupBudget
	}
	if budget > maxPostHookCleanupBudget {
		budget = maxPostHookCleanupBudget
	}
	return budget
}

func saturatingAddDuration(a, b time.Duration) time.Duration {
	if b <= 0 {
		return a
	}
	if a > maxPostHookCleanupBudget-b {
		return maxPostHookCleanupBudget
	}
	return a + b
}

func defaultShard(now time.Time, subsetCount int) int {
	utc := now.UTC()
	if subsetCount == 7 {
		return isoWeekday(utc)
	}
	unix := utc.Unix()
	days := unix / 86400
	if unix < 0 && unix%86400 != 0 {
		days--
	}
	n := int64(subsetCount)
	mod := ((days % n) + n) % n
	return int(mod) + 1
}

func isoWeekday(t time.Time) int {
	wd := int(t.Weekday())
	if wd == 0 {
		return 7
	}
	return wd
}

func nonZero(code int) int {
	if code == 0 {
		return 1
	}
	return code
}

func hasPreHooks(cfg config.HooksConfig) bool {
	return len(cfg.SQLite) > 0 ||
		cfg.Proxmox.Enabled ||
		cfg.OPNsense.Enabled ||
		cfg.VictoriaMetrics.Enabled ||
		cfg.VictoriaLogs.Enabled ||
		len(cfg.Pre) > 0
}

func hasPostHooks(cfg config.HooksConfig) bool {
	return len(cfg.SQLite) > 0 ||
		cfg.Proxmox.Enabled ||
		cfg.OPNsense.Enabled ||
		cfg.VictoriaMetrics.Enabled ||
		cfg.VictoriaLogs.Enabled ||
		len(cfg.Post) > 0
}
