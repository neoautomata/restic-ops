package ops

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/lock"
	"github.com/neoautomata/restic-ops/internal/runner"
	"github.com/neoautomata/restic-ops/internal/telemetry"
)

type metricSample struct {
	name   string
	value  float64
	labels map[string]string
}

type recordingMetrics struct {
	mu        sync.Mutex
	samples   []metricSample
	pushFn    func(ctx context.Context, name string, value float64, labels map[string]string) error
	deadlines []time.Duration
}

func (m *recordingMetrics) Push(ctx context.Context, name string, value float64, labels map[string]string) error {
	cp := make(map[string]string, len(labels))
	for k, v := range labels {
		cp[k] = v
	}
	m.mu.Lock()
	m.samples = append(m.samples, metricSample{name: name, value: value, labels: cp})
	if dl, ok := ctx.Deadline(); ok {
		m.deadlines = append(m.deadlines, time.Until(dl))
	}
	fn := m.pushFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, name, value, labels)
	}
	return nil
}

func (m *recordingMetrics) find(name string) []metricSample {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []metricSample
	for _, s := range m.samples {
		if s.name == name {
			out = append(out, s)
		}
	}
	return out
}

type scriptedRunner struct {
	mu     sync.Mutex
	events []string
	fn     func(ctx context.Context, spec runner.CommandSpec) (int, error)
}

func (r *scriptedRunner) Run(ctx context.Context, spec runner.CommandSpec) (int, error) {
	key := spec.Name
	if len(spec.Args) > 0 {
		key += " " + spec.Args[0]
	}
	r.mu.Lock()
	r.events = append(r.events, key)
	r.mu.Unlock()
	return r.fn(ctx, spec)
}

func (r *scriptedRunner) snapshotEvents() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

type failingCloseShipper struct {
	closeErr error
}

func (f failingCloseShipper) Writer(_, _ string) io.WriteCloser {
	return failingWriteCloser(f)
}

type failingWriteCloser struct {
	closeErr error
}

func (f failingWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (f failingWriteCloser) Close() error                { return f.closeErr }

func newTestConfig(t *testing.T) (*config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	passFile := filepath.Join(dir, "repo_pass")
	if err := os.WriteFile(passFile, []byte("secret-pass\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	targetDir := filepath.Join(dir, "data")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "sample.txt"), []byte("payload\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	raw := `
[repository]
restic_binary = "fake-restic"
uri = "s3:https://minio.example.internal/restic"
password_file = "` + filepath.ToSlash(passFile) + `"
auto_update = true
auto_update_fail_backup = false

[runtime]
hostname = "testhost"
log_dir = "` + filepath.ToSlash(filepath.Join(dir, "logs")) + `"
lock_dir = "` + filepath.ToSlash(filepath.Join(dir, "locks")) + `"
lock_timeout = "5s"

[backup]
targets = ["` + filepath.ToSlash(targetDir) + `"]

[[hooks.pre]]
name = "pre1"
command = "fake-pre"

[[hooks.post]]
name = "post1"
command = "fake-post"
`
	cfg, err := config.Parse([]byte(raw), "linux")
	if err != nil {
		t.Fatalf("parse test config: %v", err)
	}
	return cfg, dir
}

func TestBackupHappyPathAndProfiles(t *testing.T) {
	cfg, dir := newTestConfig(t)
	cfg.Repository.AutoUpdate = false
	nasDir := filepath.Join(dir, "nas")
	if err := os.MkdirAll(nasDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nasDir, "file.bin"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.Backup.Profiles = map[string]config.BackupProfile{
		"nas": {
			Targets:  []string{nasDir},
			Tags:     []string{"nas"},
			RunHooks: false,
			PostChown: config.ChownConfig{
				Enabled: true,
				Path:    nasDir,
				UID:     config.IntPtr(1000),
				GID:     config.IntPtr(1000),
			},
		},
	}

	metrics := &recordingMetrics{}
	var chownPaths []string
	sr := &scriptedRunner{
		fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
			if spec.Name == "fake-restic" && len(spec.Args) > 0 && spec.Args[0] == "version" {
				_, _ = spec.Stdout.Write([]byte("restic 0.17.3\n"))
			}
			return 0, nil
		},
	}

	svc := NewService(Dependencies{
		Config:  cfg,
		Metrics: metrics,
		Runner:  sr,
		Chown: func(_ context.Context, c config.ChownConfig, _ io.Writer) error {
			chownPaths = append(chownPaths, c.Path)
			return nil
		},
	})

	// Default backup runs hooks.
	code, err := svc.Backup(context.Background(), "")
	if code != 0 || err != nil {
		t.Fatalf("default backup failed: code=%d err=%v", code, err)
	}
	wantDefault := []string{"fake-restic version", "fake-pre", "fake-restic backup", "fake-post"}
	if strings.Join(sr.snapshotEvents(), "|") != strings.Join(wantDefault, "|") {
		t.Fatalf("unexpected default events: got %v want %v", sr.snapshotEvents(), wantDefault)
	}

	// Named profile skips hooks and runs profile post_chown.
	sr.mu.Lock()
	sr.events = nil
	sr.mu.Unlock()

	code, err = svc.Backup(context.Background(), "nas")
	if code != 0 || err != nil {
		t.Fatalf("profile backup failed: code=%d err=%v", code, err)
	}
	wantProfile := []string{"fake-restic version", "fake-restic backup"}
	if strings.Join(sr.snapshotEvents(), "|") != strings.Join(wantProfile, "|") {
		t.Fatalf("unexpected profile events: got %v want %v", sr.snapshotEvents(), wantProfile)
	}
	if len(chownPaths) != 1 || chownPaths[0] != nasDir {
		t.Fatalf("expected profile post_chown on %q, got %v", nasDir, chownPaths)
	}

	// Unknown profile fails immediately.
	if code, err := svc.Backup(context.Background(), "unknown"); code != 1 || err == nil {
		t.Fatalf("expected error for unknown profile, got code=%d err=%v", code, err)
	}
}

func TestBackupAutoUpdateVersionExportAndPostHookOnFailure(t *testing.T) {
	cfg, _ := newTestConfig(t)
	metrics := &recordingMetrics{}

	var consoleOut bytes.Buffer
	sr := &scriptedRunner{
		fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
			if spec.Name == "fake-restic" && len(spec.Args) > 0 {
				switch spec.Args[0] {
				case "self-update":
					_, _ = spec.Stdout.Write([]byte("updated restic\n"))
					return 0, nil
				case "version":
					_, _ = spec.Stdout.Write([]byte("restic 0.17.3 compiled with go1.23.3 on linux/amd64\n"))
					return 0, nil
				case "backup":
					return 1, errors.New("simulated backup failure")
				}
			}
			return 0, nil
		},
	}

	svc := NewService(Dependencies{
		Config:     cfg,
		Metrics:    metrics,
		Runner:     sr,
		Now:        func() time.Time { return time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC) },
		ConsoleOut: &consoleOut,
	})

	code, err := svc.Backup(context.Background(), "")
	if code != 1 || err == nil {
		t.Fatalf("expected backup failure code 1, got code=%d err=%v", code, err)
	}

	wantOrder := []string{"fake-restic self-update", "fake-restic version", "fake-pre", "fake-restic backup", "fake-post"}
	if strings.Join(sr.snapshotEvents(), "|") != strings.Join(wantOrder, "|") {
		t.Fatalf("unexpected call order: got %v want %v", sr.snapshotEvents(), wantOrder)
	}

	if !strings.Contains(consoleOut.String(), "restic version: 0.17.3") {
		t.Fatalf("expected version log line, got %q", consoleOut.String())
	}
	verSamples := metrics.find("restic_version_info")
	if len(verSamples) != 1 || verSamples[0].labels["version"] != "0.17.3" || verSamples[0].value != 1 {
		t.Fatalf("unexpected restic_version_info samples: %+v", verSamples)
	}
	updateSamples := metrics.find("restic_self_update_status")
	if len(updateSamples) != 1 || updateSamples[0].value != 0 {
		t.Fatalf("unexpected restic_self_update_status samples: %+v", updateSamples)
	}
	statusSamples := metrics.find("restic_status")
	if len(statusSamples) != 1 || statusSamples[0].value != 1 {
		t.Fatalf("expected restic_status=1, got %+v", statusSamples)
	}
}

func TestBackupAutoUpdateFailBackupAndCancel(t *testing.T) {
	t.Run("AutoUpdateFailBackup normalizes zero exit code before pushing metric", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Repository.AutoUpdate = true
		cfg.Repository.AutoUpdateFailBackup = true
		metrics := &recordingMetrics{}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && spec.Args[0] == "self-update" {
					return 0, errors.New("network unreachable")
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Metrics: metrics, Runner: sr})
		code, err := svc.Backup(context.Background(), "")
		if code != 1 || err == nil {
			t.Fatalf("expected failure code 1, got code=%d err=%v", code, err)
		}
		if got := sr.snapshotEvents(); len(got) != 1 || got[0] != "fake-restic self-update" {
			t.Fatalf("expected stop after self-update, got %v", got)
		}
		samples := metrics.find("restic_self_update_status")
		if len(samples) != 1 || samples[0].value != 1 {
			t.Fatalf("expected normalized restic_self_update_status=1, got %+v", samples)
		}
	})

	t.Run("cancel during AutoUpdate stops before hooks and backup", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Repository.AutoUpdate = true
		cfg.Repository.AutoUpdateFailBackup = false
		ctx, cancel := context.WithCancel(context.Background())

		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && spec.Args[0] == "self-update" {
					cancel()
					return 1, context.Canceled
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Runner: sr})
		code, err := svc.Backup(ctx, "")
		if code != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled exit 1, got code=%d err=%v", code, err)
		}
		if got := sr.snapshotEvents(); len(got) != 1 || got[0] != "fake-restic self-update" {
			t.Fatalf("expected no commands after canceled self-update, got %v", got)
		}
	})
}

func TestBackupExitCode3StillRunsPostChown(t *testing.T) {
	cfg, dir := newTestConfig(t)
	cfg.Repository.AutoUpdate = false
	cfg.Hooks.Pre = nil
	cfg.Hooks.Post = nil
	cfg.Backup.PostChown = config.ChownConfig{
		Enabled: true,
		Path:    dir,
		UID:     config.IntPtr(1000),
		GID:     config.IntPtr(1000),
	}

	chownCalled := false
	sr := &scriptedRunner{
		fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
			if spec.Args[0] == "version" {
				_, _ = spec.Stdout.Write([]byte("restic 0.17.3\n"))
				return 0, nil
			}
			if spec.Args[0] == "backup" {
				return 3, errors.New("exit status 3")
			}
			return 0, nil
		},
	}

	svc := NewService(Dependencies{
		Config: cfg,
		Runner: sr,
		Chown: func(_ context.Context, _ config.ChownConfig, _ io.Writer) error {
			chownCalled = true
			return nil
		},
	})

	code, err := svc.Backup(context.Background(), "")
	if code != 3 || err == nil {
		t.Fatalf("expected exit 3 with error, got code=%d err=%v", code, err)
	}
	if !chownCalled {
		t.Fatalf("expected post_chown to run after restic backup exit code 3")
	}
}

func TestBackupPreHookFailureJoinsPostHookError(t *testing.T) {
	cfg, _ := newTestConfig(t)
	cfg.Repository.AutoUpdate = false

	sr := &scriptedRunner{
		fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
			switch spec.Name {
			case "fake-restic":
				_, _ = spec.Stdout.Write([]byte("restic 0.17.3\n"))
				return 0, nil
			case "fake-pre":
				return 1, errors.New("pre-hook boom")
			case "fake-post":
				return 1, errors.New("post-hook boom")
			}
			return 0, nil
		},
	}

	svc := NewService(Dependencies{Config: cfg, Runner: sr})
	code, err := svc.Backup(context.Background(), "")
	if code != 1 || err == nil {
		t.Fatalf("expected code=1 and joined error, got code=%d err=%v", code, err)
	}
	if !strings.Contains(err.Error(), "pre-hook boom") || !strings.Contains(err.Error(), "post-hook boom") {
		t.Fatalf("expected joined pre and post hook errors, got %q", err.Error())
	}
}

func TestBackupCompletesThenErrorsOnMissingOrEmptyTargets(t *testing.T) {
	cfg, dir := newTestConfig(t)
	cfg.Repository.AutoUpdate = false
	cfg.Hooks.Pre = nil
	cfg.Hooks.Post = nil

	emptyDir := filepath.Join(dir, "empty")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	missingDir := filepath.Join(dir, "does-not-exist")
	cfg.Backup.Targets = append(cfg.Backup.Targets, emptyDir, missingDir)

	metrics := &recordingMetrics{}
	backupRan := false
	var backupArgs []string

	sr := &scriptedRunner{
		fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
			if spec.Name == "fake-restic" && len(spec.Args) > 0 {
				if spec.Args[0] == "version" {
					_, _ = spec.Stdout.Write([]byte("restic 0.17.3\n"))
				}
				if spec.Args[0] == "backup" {
					backupRan = true
					backupArgs = append([]string(nil), spec.Args...)
				}
			}
			return 0, nil
		},
	}

	var errBuf bytes.Buffer
	svc := NewService(Dependencies{
		Config:     cfg,
		Metrics:    metrics,
		Runner:     sr,
		ConsoleErr: &errBuf,
	})

	code, err := svc.Backup(context.Background(), "")
	if !backupRan {
		t.Fatalf("expected restic backup to still run and complete for existing targets")
	}
	if code == 0 || err == nil {
		t.Fatalf("expected non-zero exit and error due to missing/empty targets, got code=%d err=%v", code, err)
	}
	for _, a := range backupArgs {
		if a == missingDir {
			t.Fatalf("missing directory %q should not be passed to restic backup", missingDir)
		}
	}
	if !strings.Contains(errBuf.String(), "does not exist") || !strings.Contains(errBuf.String(), "directory is empty") {
		t.Fatalf("expected stderr to report missing and empty targets, got %q", errBuf.String())
	}
	statuses := metrics.find("restic_status")
	if len(statuses) != 1 || statuses[0].value != 1 {
		t.Fatalf("expected restic_status=1 metric, got %+v", statuses)
	}
}

func TestSelfUpdateSuccessAndFailureNormalization(t *testing.T) {
	cfg, _ := newTestConfig(t)
	metrics := &recordingMetrics{}

	sr := &scriptedRunner{
		fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
			if spec.Args[0] == "self-update" {
				return 0, nil
			}
			if spec.Args[0] == "version" {
				_, _ = spec.Stdout.Write([]byte("restic 0.18.0\n"))
				return 0, nil
			}
			return 0, nil
		},
	}

	svc := NewService(Dependencies{Config: cfg, Metrics: metrics, Runner: sr})
	if code, err := svc.SelfUpdate(context.Background()); code != 0 || err != nil {
		t.Fatalf("SelfUpdate failed: code=%d err=%v", code, err)
	}
	if got := metrics.find("restic_version_info"); len(got) != 1 || got[0].labels["version"] != "0.18.0" {
		t.Fatalf("expected version metric 0.18.0, got %+v", got)
	}

	// Failure with zero exit code normalizes metric to 1.
	metrics2 := &recordingMetrics{}
	sr2 := &scriptedRunner{
		fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
			return 0, errors.New("checksum mismatch")
		},
	}
	svc2 := NewService(Dependencies{Config: cfg, Metrics: metrics2, Runner: sr2})
	code, err := svc2.SelfUpdate(context.Background())
	if code != 1 || err == nil {
		t.Fatalf("expected code=1 error, got code=%d err=%v", code, err)
	}
	if got := metrics2.find("restic_self_update_status"); len(got) != 1 || got[0].value != 1 {
		t.Fatalf("expected normalized restic_self_update_status=1, got %+v", got)
	}
}

func TestForgetRunsChownEvenWhenResticForgetFails(t *testing.T) {
	cfg, dir := newTestConfig(t)
	cfg.Maintenance.Chown = config.ChownConfig{
		Enabled: true,
		Path:    dir,
		UID:     config.IntPtr(1000),
		GID:     config.IntPtr(1000),
	}

	chownCalled := false
	sr := &scriptedRunner{
		fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
			return 2, errors.New("prune failed")
		},
	}
	svc := NewService(Dependencies{
		Config: cfg,
		Runner: sr,
		Chown: func(_ context.Context, _ config.ChownConfig, out io.Writer) error {
			chownCalled = true
			_, _ = io.WriteString(out, "[chown] ran after failed forget\n")
			return nil
		},
	})

	code, err := svc.Forget(context.Background())
	if code != 2 || err == nil {
		t.Fatalf("expected exit 2 error, got code=%d err=%v", code, err)
	}
	if !chownCalled {
		t.Fatalf("expected chown to run after failed restic forget")
	}
	forgetLog, rErr := os.ReadFile(filepath.Join(cfg.Runtime.LogDir, "forget_stdout.log"))
	if rErr != nil || !strings.Contains(string(forgetLog), "[chown] ran after failed forget") {
		t.Fatalf("expected chown output inside forget log, err=%v log=%q", rErr, string(forgetLog))
	}
}

func TestRepoMaintenanceLockExclusionAndSharing(t *testing.T) {
	cfg, _ := newTestConfig(t)
	cfg.Runtime.LockTimeout.Duration = 60 * time.Millisecond
	cfg.Mirrors = map[string]config.MirrorConfig{
		"cloud": {
			Enabled:     true,
			Type:        "rclone",
			Binary:      "fake-rclone",
			Source:      "local:restic",
			Destination: "cloud:restic",
		},
	}
	locker := lock.NewFileLocker(cfg.Runtime.LockDir)
	locker.PollInterval = 10 * time.Millisecond

	t.Run("exclusive repo_maintenance blocks backup, check, and mirror", func(t *testing.T) {
		rel, err := locker.Acquire(context.Background(), repoMaintenanceLock, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rel() }()

		svc := NewService(Dependencies{
			Config: cfg,
			Locker: locker,
			Runner: &scriptedRunner{fn: func(_ context.Context, _ runner.CommandSpec) (int, error) { return 0, nil }},
		})

		if code, err := svc.Backup(context.Background(), ""); code != ExitCodeLockTimeout || !errors.Is(err, lock.ErrTimeout) {
			t.Fatalf("expected Backup lock timeout, got code=%d err=%v", code, err)
		}
		if code, err := svc.Check(context.Background(), 1, 7, nil); code != ExitCodeLockTimeout || !errors.Is(err, lock.ErrTimeout) {
			t.Fatalf("expected Check lock timeout, got code=%d err=%v", code, err)
		}
		if code, err := svc.Mirror(context.Background(), "cloud"); code != ExitCodeLockTimeout || !errors.Is(err, lock.ErrTimeout) {
			t.Fatalf("expected Mirror lock timeout, got code=%d err=%v", code, err)
		}
	})

	t.Run("shared repo_maintenance blocks forget", func(t *testing.T) {
		rel, err := locker.AcquireShared(context.Background(), repoMaintenanceLock, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rel() }()

		svc := NewService(Dependencies{
			Config: cfg,
			Locker: locker,
			Runner: &scriptedRunner{fn: func(_ context.Context, _ runner.CommandSpec) (int, error) { return 0, nil }},
		})

		if code, err := svc.Forget(context.Background()); code != ExitCodeLockTimeout || !errors.Is(err, lock.ErrTimeout) {
			t.Fatalf("expected Forget lock timeout, got code=%d err=%v", code, err)
		}
	})

	t.Run("backup and forget are mutually exclusive", func(t *testing.T) {
		cfg2, _ := newTestConfig(t)
		cfg2.Repository.AutoUpdate = false
		cfg2.Hooks.Pre = nil
		cfg2.Hooks.Post = nil
		cfg2.Runtime.LockTimeout.Duration = 60 * time.Millisecond
		locker2 := lock.NewFileLocker(cfg2.Runtime.LockDir)
		locker2.PollInterval = 10 * time.Millisecond

		// Active Backup blocks Forget.
		backupEntered := make(chan struct{})
		releaseBackup := make(chan struct{})
		srBackup := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 && spec.Args[0] == "backup" {
					close(backupEntered)
					<-releaseBackup
				}
				return 0, nil
			},
		}
		svc1 := NewService(Dependencies{Config: cfg2, Locker: locker2, Runner: srBackup})

		var wg sync.WaitGroup
		var backupCode int
		var backupErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			backupCode, backupErr = svc1.Backup(context.Background(), "")
		}()

		select {
		case <-backupEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("backup did not start")
		}
		if code, err := svc1.Forget(context.Background()); code != ExitCodeLockTimeout || !errors.Is(err, lock.ErrTimeout) {
			close(releaseBackup)
			wg.Wait()
			t.Fatalf("expected Forget lock timeout while Backup runs, got code=%d err=%v", code, err)
		}
		close(releaseBackup)
		wg.Wait()
		if backupCode != 0 || backupErr != nil {
			t.Fatalf("backup failed: code=%d err=%v", backupCode, backupErr)
		}

		// Active Forget blocks Backup.
		forgetEntered := make(chan struct{})
		releaseForget := make(chan struct{})
		srForget := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 && spec.Args[0] == "forget" {
					close(forgetEntered)
					<-releaseForget
				}
				return 0, nil
			},
		}
		svc2 := NewService(Dependencies{Config: cfg2, Locker: locker2, Runner: srForget})

		var forgetCode int
		var forgetErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			forgetCode, forgetErr = svc2.Forget(context.Background())
		}()

		select {
		case <-forgetEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("forget did not start")
		}
		if code, err := svc2.Backup(context.Background(), ""); code != ExitCodeLockTimeout || !errors.Is(err, lock.ErrTimeout) {
			close(releaseForget)
			wg.Wait()
			t.Fatalf("expected Backup lock timeout while Forget runs, got code=%d err=%v", code, err)
		}
		close(releaseForget)
		wg.Wait()
		if forgetCode != 0 || forgetErr != nil {
			t.Fatalf("forget failed: code=%d err=%v", forgetCode, forgetErr)
		}
	})

	t.Run("backup and check share repo_maintenance concurrently", func(t *testing.T) {
		cfg2, _ := newTestConfig(t)
		cfg2.Repository.AutoUpdate = false
		cfg2.Hooks.Pre = nil
		cfg2.Hooks.Post = nil
		cfg2.Runtime.LockTimeout.Duration = 2 * time.Second
		locker2 := lock.NewFileLocker(cfg2.Runtime.LockDir)
		locker2.PollInterval = 10 * time.Millisecond

		backupEntered := make(chan struct{})
		checkEntered := make(chan struct{})
		releaseBoth := make(chan struct{})

		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 {
					switch spec.Args[0] {
					case "backup":
						close(backupEntered)
						<-releaseBoth
					case "check":
						close(checkEntered)
						<-releaseBoth
					}
				}
				return 0, nil
			},
		}

		var outBuf, errBuf bytes.Buffer
		svc := NewService(Dependencies{
			Config:     cfg2,
			Locker:     locker2,
			Runner:     sr,
			ConsoleOut: &outBuf,
			ConsoleErr: &errBuf,
		})

		var wg sync.WaitGroup
		var backupErr, checkErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, backupErr = svc.Backup(context.Background(), "")
		}()
		go func() {
			defer wg.Done()
			_, checkErr = svc.Check(context.Background(), 1, 7, nil)
		}()

		select {
		case <-backupEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("backup did not enter concurrently")
		}
		select {
		case <-checkEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("check did not enter concurrently with backup")
		}
		close(releaseBoth)
		wg.Wait()

		if backupErr != nil || checkErr != nil {
			t.Fatalf("concurrent backup/check failed: backupErr=%v checkErr=%v", backupErr, checkErr)
		}
	})

	t.Run("backup and mirror share repo_maintenance concurrently", func(t *testing.T) {
		cfg2, _ := newTestConfig(t)
		cfg2.Repository.AutoUpdate = false
		cfg2.Hooks.Pre = nil
		cfg2.Hooks.Post = nil
		cfg2.Runtime.LockTimeout.Duration = 2 * time.Second
		cfg2.Mirrors = cfg.Mirrors
		locker2 := lock.NewFileLocker(cfg2.Runtime.LockDir)
		locker2.PollInterval = 10 * time.Millisecond

		backupEntered := make(chan struct{})
		mirrorEntered := make(chan struct{})
		releaseBoth := make(chan struct{})

		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 && spec.Args[0] == "backup" {
					close(backupEntered)
					<-releaseBoth
				}
				if spec.Name == "fake-rclone" {
					close(mirrorEntered)
					<-releaseBoth
				}
				return 0, nil
			},
		}

		var outBuf, errBuf bytes.Buffer
		svc := NewService(Dependencies{
			Config:     cfg2,
			Locker:     locker2,
			Runner:     sr,
			ConsoleOut: &outBuf,
			ConsoleErr: &errBuf,
		})

		var wg sync.WaitGroup
		var backupErr, mirrorErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, backupErr = svc.Backup(context.Background(), "")
		}()
		go func() {
			defer wg.Done()
			_, mirrorErr = svc.Mirror(context.Background(), "cloud")
		}()

		select {
		case <-backupEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("backup did not enter concurrently")
		}
		select {
		case <-mirrorEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("mirror did not enter concurrently with backup")
		}
		close(releaseBoth)
		wg.Wait()

		if backupErr != nil || mirrorErr != nil {
			t.Fatalf("concurrent backup/mirror failed: backupErr=%v mirrorErr=%v", backupErr, mirrorErr)
		}
	})

	t.Run("check and mirror share repo_maintenance concurrently", func(t *testing.T) {
		cfg2, _ := newTestConfig(t)
		cfg2.Runtime.LockTimeout.Duration = 2 * time.Second
		cfg2.Mirrors = cfg.Mirrors
		locker2 := lock.NewFileLocker(cfg2.Runtime.LockDir)
		locker2.PollInterval = 10 * time.Millisecond

		checkEntered := make(chan struct{})
		mirrorEntered := make(chan struct{})
		releaseBoth := make(chan struct{})

		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && spec.Args[0] == "check" {
					close(checkEntered)
					<-releaseBoth
				}
				if spec.Name == "fake-rclone" {
					close(mirrorEntered)
					<-releaseBoth
				}
				return 0, nil
			},
		}

		var outBuf, errBuf bytes.Buffer
		svc := NewService(Dependencies{
			Config:     cfg2,
			Locker:     locker2,
			Runner:     sr,
			ConsoleOut: &outBuf,
			ConsoleErr: &errBuf,
		})

		var wg sync.WaitGroup
		var checkErr, mirrorErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, checkErr = svc.Check(context.Background(), 1, 7, nil)
		}()
		go func() {
			defer wg.Done()
			_, mirrorErr = svc.Mirror(context.Background(), "cloud")
		}()

		select {
		case <-checkEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("check did not enter concurrently")
		}
		select {
		case <-mirrorEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("mirror did not enter concurrently with check")
		}
		close(releaseBoth)
		wg.Wait()

		if checkErr != nil || mirrorErr != nil {
			t.Fatalf("concurrent check/mirror failed: checkErr=%v mirrorErr=%v", checkErr, mirrorErr)
		}
	})
}

func TestLockTimeoutDoesNotTruncateExistingLogs(t *testing.T) {
	cfg, _ := newTestConfig(t)
	cfg.Runtime.LockTimeout.Duration = 40 * time.Millisecond
	metrics := &recordingMetrics{}
	locker := lock.NewFileLocker(cfg.Runtime.LockDir)
	locker.PollInterval = 10 * time.Millisecond

	if err := os.MkdirAll(cfg.Runtime.LogDir, 0o750); err != nil {
		t.Fatal(err)
	}
	stdoutPath := filepath.Join(cfg.Runtime.LogDir, "forget_stdout.log")
	stderrPath := filepath.Join(cfg.Runtime.LogDir, "forget_stderr.log")
	const sentinelOut = "active holder stdout line\n"
	const sentinelErr = "active holder stderr line\n"
	if err := os.WriteFile(stdoutPath, []byte(sentinelOut), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stderrPath, []byte(sentinelErr), 0o640); err != nil {
		t.Fatal(err)
	}

	release, err := locker.Acquire(context.Background(), "forget", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = release() }()

	var consoleErr bytes.Buffer
	svc := NewService(Dependencies{
		Config:     cfg,
		Locker:     locker,
		Metrics:    metrics,
		Runner:     &scriptedRunner{fn: func(_ context.Context, _ runner.CommandSpec) (int, error) { return 0, nil }},
		ConsoleErr: &consoleErr,
	})

	code, err := svc.Forget(context.Background())
	if code != ExitCodeLockTimeout || !errors.Is(err, lock.ErrTimeout) {
		t.Fatalf("expected exit %d and ErrTimeout, got code=%d err=%v", ExitCodeLockTimeout, code, err)
	}
	statuses := metrics.find("restic_status")
	if len(statuses) != 1 || statuses[0].value != float64(ExitCodeLockTimeout) {
		t.Fatalf("expected restic_status=%d reported on timeout, got %+v", ExitCodeLockTimeout, statuses)
	}
	if !strings.Contains(consoleErr.String(), "lock for forget failed") {
		t.Fatalf("expected lock error on consoleErr, got %q", consoleErr.String())
	}

	gotOut, err := os.ReadFile(stdoutPath)
	if err != nil || string(gotOut) != sentinelOut {
		t.Fatalf("stdout log was modified on lock timeout: err=%v got=%q", err, string(gotOut))
	}
	gotErr, err := os.ReadFile(stderrPath)
	if err != nil || string(gotErr) != sentinelErr {
		t.Fatalf("stderr log was modified on lock timeout: err=%v got=%q", err, string(gotErr))
	}
}

func TestDefaultShardAndCheckShards(t *testing.T) {
	tests := []struct {
		name        string
		now         time.Time
		subsetCount int
		want        int
	}{
		{
			name:        "subsetCount 7 uses ISO weekday Friday=5",
			now:         time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC),
			subsetCount: 7,
			want:        5,
		},
		{
			name:        "subsetCount 7 uses ISO weekday Sunday=7",
			now:         time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC),
			subsetCount: 7,
			want:        7,
		},
		{
			name:        "subsetCount 1 always returns 1",
			now:         time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC),
			subsetCount: 1,
			want:        1,
		},
		{
			name:        "subsetCount 5 rotates deterministically",
			now:         time.Unix(12*86400, 0).UTC(),
			subsetCount: 5,
			want:        3, // 12 % 5 + 1
		},
		{
			name:        "negative unix day stays in 1..subsetCount",
			now:         time.Unix(-86400, 0).UTC(),
			subsetCount: 5,
			want:        5, // (-1 mod 5) = 4 -> 5
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := defaultShard(tc.now, tc.subsetCount); got != tc.want {
				t.Fatalf("defaultShard(%v, %d) = %d, want %d", tc.now, tc.subsetCount, got, tc.want)
			}
		})
	}

	// Non-7 subset_count in Check uses rotating shard.
	cfg, _ := newTestConfig(t)
	cfg.Maintenance.Check.SubsetCount = 5
	var checkArgs []string
	sr := &scriptedRunner{
		fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
			checkArgs = append([]string(nil), spec.Args...)
			return 0, nil
		},
	}
	svc := NewService(Dependencies{
		Config: cfg,
		Runner: sr,
		Now:    func() time.Time { return time.Unix(12*86400, 0).UTC() },
	})
	if code, err := svc.Check(context.Background(), 0, 0, nil); code != 0 || err != nil {
		t.Fatalf("Check with subsetCount=5 failed: code=%d err=%v", code, err)
	}
	if !strings.Contains(strings.Join(checkArgs, " "), "--read-data-subset 3/5") {
		t.Fatalf("expected --read-data-subset 3/5, got %v", checkArgs)
	}

	// CheckShards validates all shards upfront BEFORE running shard 1.
	ran := 0
	sr2 := &scriptedRunner{
		fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
			ran++
			return 0, nil
		},
	}
	svc2 := NewService(Dependencies{Config: cfg, Runner: sr2})
	if code, err := svc2.CheckShards(context.Background(), []int{1, 9}, 5, nil); code != 1 || err == nil {
		t.Fatalf("expected upfront validation error, got code=%d err=%v", code, err)
	}
	if ran != 0 {
		t.Fatalf("expected zero checks run when a later shard is invalid, ran=%d", ran)
	}

	// CheckShards breaks immediately on context cancellation.
	ctx, cancel := context.WithCancel(context.Background())
	ran = 0
	sr3 := &scriptedRunner{
		fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
			ran++
			cancel()
			return 0, nil
		},
	}
	svc3 := NewService(Dependencies{Config: cfg, Runner: sr3})
	code, err := svc3.CheckShards(ctx, []int{1, 2, 3}, 5, nil)
	if code != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled after shard 1, got code=%d err=%v", code, err)
	}
	if ran != 1 {
		t.Fatalf("expected CheckShards to stop after shard 1 on cancel, ran=%d", ran)
	}
}

func TestMirrorNamedDisabledParallelAndSecretPerms(t *testing.T) {
	cfg, dir := newTestConfig(t)
	goodConf := filepath.Join(dir, "rclone-good.conf")
	badConf := filepath.Join(dir, "rclone-bad.conf")
	if err := os.WriteFile(goodConf, []byte("[cloud]\ntype = s3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badConf, []byte("[bad]\ntype = s3\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg.Mirrors = map[string]config.MirrorConfig{
		"m1": {
			Enabled:     true,
			Type:        "rclone",
			Binary:      "fake-rclone",
			ConfigFile:  goodConf,
			Source:      "local:a",
			Destination: "cloud:a",
		},
		"m2": {
			Enabled:     true,
			Type:        "rclone",
			Binary:      "fake-rclone",
			ConfigFile:  goodConf,
			Source:      "local:b",
			Destination: "cloud:b",
		},
		"off": {
			Enabled:     false,
			Type:        "rclone",
			Binary:      "fake-rclone",
			Source:      "local:c",
			Destination: "cloud:c",
		},
		"badperm": {
			Enabled:     false,
			Type:        "rclone",
			Binary:      "fake-rclone",
			ConfigFile:  badConf,
			Source:      "local:d",
			Destination: "cloud:d",
		},
	}

	var outBuf, errBuf bytes.Buffer
	sr := &scriptedRunner{
		fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
			_, _ = spec.Stdout.Write([]byte("syncing " + strings.Join(spec.Args, " ") + "\n"))
			return 0, nil
		},
	}

	svc := NewService(Dependencies{
		Config:     cfg,
		Runner:     sr,
		ConsoleOut: &outBuf,
		ConsoleErr: &errBuf,
	})

	if code, err := svc.Mirror(context.Background(), "nonexistent"); code != 1 || err == nil {
		t.Fatalf("expected unknown mirror error, got code=%d err=%v", code, err)
	}
	if code, err := svc.Mirror(context.Background(), "off"); code != 1 || err == nil {
		t.Fatalf("expected disabled mirror error, got code=%d err=%v", code, err)
	}
	if code, err := svc.Mirror(context.Background(), "m1"); code != 0 || err != nil {
		t.Fatalf("named mirror m1 failed: code=%d err=%v", code, err)
	}
	// Parallel run of m1 and m2 writing to shared bytes.Buffer under -race.
	if code, err := svc.Mirror(context.Background(), ""); code != 0 || err != nil {
		t.Fatalf("parallel mirrors failed: code=%d err=%v", code, err)
	}

	// Test insecure rclone config file permission check on Unix.
	if runtime.GOOS != "windows" {
		m := cfg.Mirrors["badperm"]
		m.Enabled = true
		cfg.Mirrors["badperm"] = m
		code, err := svc.Mirror(context.Background(), "badperm")
		if code != 1 || err == nil || !strings.Contains(err.Error(), "insecure permissions") {
			t.Fatalf("expected insecure permissions error for badperm mirror, got code=%d err=%v", code, err)
		}
	}

	// Non-zero exit code with nil error normalized.
	srNonZero := &scriptedRunner{
		fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
			return 2, nil
		},
	}
	svcNonZero := NewService(Dependencies{Config: cfg, Runner: srNonZero})
	if code, err := svcNonZero.Mirror(context.Background(), "m1"); code != 2 || err == nil {
		t.Fatalf("expected normalized code=2 err, got code=%d err=%v", code, err)
	}
}

func TestDailyOrderingExclusiveLockAndAbortConditions(t *testing.T) {
	t.Run("happy path ordering with concurrent output", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("chown ordering test is Unix-specific")
		}
		cfg, dir := newTestConfig(t)
		cfg.Repository.AutoUpdate = false
		cfg.Hooks.Pre = nil
		cfg.Hooks.Post = nil

		repoDir := filepath.Join(dir, "repo-storage")
		if err := os.MkdirAll(repoDir, 0o755); err != nil {
			t.Fatal(err)
		}
		cfg.Maintenance.Chown = config.ChownConfig{
			Enabled: true,
			Path:    repoDir,
			UID:     config.IntPtr(os.Getuid()),
			GID:     config.IntPtr(os.Getgid()),
		}
		cfg.Mirrors = map[string]config.MirrorConfig{
			"cloud": {
				Enabled:     true,
				Type:        "rclone",
				Binary:      "fake-rclone",
				Source:      "local:restic",
				Destination: "cloud:restic",
			},
			"offsite": {
				Enabled:     true,
				Type:        "rclone",
				Binary:      "fake-rclone",
				Source:      "local:restic",
				Destination: "offsite:restic",
			},
		}

		var mu sync.Mutex
		var logOrder []string
		record := func(step string) {
			mu.Lock()
			logOrder = append(logOrder, step)
			mu.Unlock()
		}

		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				switch {
				case spec.Name == "fake-restic" && spec.Args[0] == "version":
					_, _ = spec.Stdout.Write([]byte("restic 0.17.3\n"))
				case spec.Name == "fake-restic":
					_, _ = spec.Stdout.Write([]byte("running " + spec.Args[0] + "\n"))
					record("restic:" + spec.Args[0])
				case spec.Name == "fake-rclone":
					_, _ = spec.Stdout.Write([]byte("mirroring\n"))
					record("mirror")
				}
				return 0, nil
			},
		}

		var out, errBuf bytes.Buffer
		svc := NewService(Dependencies{
			Config:     cfg,
			Runner:     sr,
			Now:        func() time.Time { return time.Date(2026, 11, 27, 2, 47, 0, 0, time.UTC) },
			ConsoleOut: &out,
			ConsoleErr: &errBuf,
		})

		code, err := svc.Daily(context.Background())
		if code != 0 || err != nil {
			t.Fatalf("Daily failed: code=%d err=%v", code, err)
		}
		if len(logOrder) != 5 {
			t.Fatalf("expected 5 steps, got %v", logOrder)
		}
		if logOrder[0] != "restic:backup" || logOrder[1] != "restic:forget" {
			t.Fatalf("expected backup then forget first, got %v", logOrder)
		}
		forgetLog, err := os.ReadFile(filepath.Join(cfg.Runtime.LogDir, "forget_stdout.log"))
		if err != nil || !strings.Contains(string(forgetLog), "[chown] updated ownership") {
			t.Fatalf("expected chown output inside forget log, err=%v log=%q", err, string(forgetLog))
		}
	})

	t.Run("daily lock prevents overlap", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Runtime.LockTimeout.Duration = 40 * time.Millisecond
		locker := lock.NewFileLocker(cfg.Runtime.LockDir)
		locker.PollInterval = 10 * time.Millisecond

		rel, err := locker.Acquire(context.Background(), dailyLock, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rel() }()

		svc := NewService(Dependencies{
			Config: cfg,
			Locker: locker,
			Runner: &scriptedRunner{fn: func(_ context.Context, _ runner.CommandSpec) (int, error) { return 0, nil }},
		})
		code, err := svc.Daily(context.Background())
		if code != ExitCodeLockTimeout || !errors.Is(err, lock.ErrTimeout) {
			t.Fatalf("expected ExitCodeLockTimeout on daily overlap, got code=%d err=%v", code, err)
		}
	})

	t.Run("abort check and mirrors when forget hits lock timeout", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Backup.Targets = nil
		cfg.Runtime.LockTimeout.Duration = 40 * time.Millisecond
		cfg.Mirrors = map[string]config.MirrorConfig{
			"cloud": {Enabled: true, Type: "rclone", Binary: "fake-rclone", Source: "a", Destination: "b"},
		}
		locker := lock.NewFileLocker(cfg.Runtime.LockDir)
		locker.PollInterval = 10 * time.Millisecond

		rel, err := locker.AcquireShared(context.Background(), repoMaintenanceLock, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rel() }()

		sr := &scriptedRunner{
			fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Locker: locker, Runner: sr})
		code, err := svc.Daily(context.Background())
		if code != ExitCodeLockTimeout || !errors.Is(err, lock.ErrTimeout) {
			t.Fatalf("expected lock timeout from forget, got code=%d err=%v", code, err)
		}
		if got := sr.snapshotEvents(); len(got) != 0 {
			t.Fatalf("expected check and mirrors to be skipped after forget lock timeout, got %v", got)
		}
	})

	t.Run("abort check and mirrors when post-forget chown fails", func(t *testing.T) {
		cfg, dir := newTestConfig(t)
		cfg.Backup.Targets = nil
		cfg.Maintenance.Chown = config.ChownConfig{
			Enabled: true,
			Path:    dir,
			UID:     config.IntPtr(1000),
		}
		cfg.Mirrors = map[string]config.MirrorConfig{
			"cloud": {Enabled: true, Type: "rclone", Binary: "fake-rclone", Source: "a", Destination: "b"},
		}

		sr := &scriptedRunner{
			fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
				return 0, nil
			},
		}
		svc := NewService(Dependencies{
			Config: cfg,
			Runner: sr,
			Chown: func(_ context.Context, _ config.ChownConfig, _ io.Writer) error {
				return errors.New("permission denied")
			},
		})
		code, err := svc.Daily(context.Background())
		if code != 1 || err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("expected chown failure exit 1, got code=%d err=%v", code, err)
		}
		if got := sr.snapshotEvents(); len(got) != 1 || got[0] != "fake-restic forget" {
			t.Fatalf("expected check and mirrors to be skipped after chown failure, got %v", got)
		}
	})

	t.Run("cancel after zero-exit backup returns non-zero and context error", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Repository.AutoUpdate = false
		cfg.Hooks.Pre = nil
		cfg.Hooks.Post = nil
		cfg.Mirrors = map[string]config.MirrorConfig{
			"cloud": {Enabled: true, Type: "rclone", Binary: "fake-rclone", Source: "a", Destination: "b"},
		}

		ctx, cancel := context.WithCancel(context.Background())
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 && spec.Args[0] == "backup" {
					cancel()
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Runner: sr})
		code, err := svc.Daily(ctx)
		if code != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected exit 1 and context.Canceled after backup cancel, got code=%d err=%v", code, err)
		}
		want := []string{"fake-restic version", "fake-restic backup"}
		if strings.Join(sr.snapshotEvents(), "|") != strings.Join(want, "|") {
			t.Fatalf("expected forget, check, and mirrors to be skipped after cancel, got %v", sr.snapshotEvents())
		}
	})

	t.Run("cancel after zero-exit forget returns non-zero and context error", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Repository.AutoUpdate = false
		cfg.Hooks.Pre = nil
		cfg.Hooks.Post = nil
		cfg.Mirrors = map[string]config.MirrorConfig{
			"cloud": {Enabled: true, Type: "rclone", Binary: "fake-rclone", Source: "a", Destination: "b"},
		}

		ctx, cancel := context.WithCancel(context.Background())
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 && spec.Args[0] == "forget" {
					cancel()
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Runner: sr})
		code, err := svc.Daily(ctx)
		if code != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected exit 1 and context.Canceled after forget cancel, got code=%d err=%v", code, err)
		}
		want := []string{"fake-restic version", "fake-restic backup", "fake-restic forget"}
		if strings.Join(sr.snapshotEvents(), "|") != strings.Join(want, "|") {
			t.Fatalf("expected check and mirrors to be skipped after cancel, got %v", sr.snapshotEvents())
		}
	})
}

func TestExportMetricsMaxAgeAndCancel(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	t.Run("default max age skips stale host and maxAge=0 keeps all hosts", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		metrics := &recordingMetrics{}

		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				joined := strings.Join(spec.Args, " ")
				switch {
				case strings.Contains(joined, "snapshots"):
					_, _ = spec.Stdout.Write([]byte(`[
						{"hostname":"host-a","time":"2026-11-27T01:00:00Z"},
						{"hostname":"old-host","time":"2026-01-01T01:00:00Z"}
					]`))
				case strings.Contains(joined, "list locks"):
					_, _ = spec.Stdout.Write([]byte("aa11\nbb22\n"))
				}
				return 0, nil
			},
		}

		svc := NewService(Dependencies{Config: cfg, Metrics: metrics, Runner: sr, Now: func() time.Time { return now }})
		if code, err := svc.ExportMetrics(context.Background()); code != 0 || err != nil {
			t.Fatalf("ExportMetrics failed: code=%d err=%v", code, err)
		}
		snaps := metrics.find("restic_last_snap")
		if len(snaps) != 1 || snaps[0].labels["host"] != "host-a" {
			t.Fatalf("expected only fresh host-a exported, got %+v", snaps)
		}
		if lockCounts := metrics.find("restic_lock_count"); len(lockCounts) != 1 || lockCounts[0].value != 2 {
			t.Fatalf("expected restic_lock_count=2, got %+v", lockCounts)
		}

		// MaxSnapshotAgeDays = 0 disables expiration.
		cfg.Maintenance.MetricsExport.MaxSnapshotAgeDays = config.IntPtr(0)
		metricsAll := &recordingMetrics{}
		svcAll := NewService(Dependencies{Config: cfg, Metrics: metricsAll, Runner: sr, Now: func() time.Time { return now }})
		if code, err := svcAll.ExportMetrics(context.Background()); code != 0 || err != nil {
			t.Fatalf("ExportMetrics maxAge=0 failed: code=%d err=%v", code, err)
		}
		if got := metricsAll.find("restic_last_snap"); len(got) != 2 {
			t.Fatalf("expected both hosts exported when max_snapshot_age_days=0, got %+v", got)
		}
	})

	t.Run("cancel inside host push loop stops immediately", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		ctx, cancel := context.WithCancel(context.Background())

		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if strings.Contains(strings.Join(spec.Args, " "), "snapshots") {
					_, _ = spec.Stdout.Write([]byte(`[
						{"hostname":"host-a","time":"2026-11-27T01:00:00Z"},
						{"hostname":"host-b","time":"2026-11-27T02:00:00Z"}
					]`))
				}
				return 0, nil
			},
		}
		metrics := &recordingMetrics{
			pushFn: func(_ context.Context, name string, _ float64, _ map[string]string) error {
				if name == "restic_last_snap" {
					cancel()
				}
				return nil
			},
		}

		svc := NewService(Dependencies{Config: cfg, Metrics: metrics, Runner: sr, Now: func() time.Time { return now }})
		code, err := svc.ExportMetrics(ctx)
		if code != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled exit 1, got code=%d err=%v", code, err)
		}
		if got := metrics.find("restic_last_snap"); len(got) != 1 {
			t.Fatalf("expected only 1 host pushed before cancel, got %+v", got)
		}
	})
}

func TestUnlockStaleVanishedLockContinuesAndExitNonZero(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	t.Run("vanished lock logs warning and remaining stale lock unlocks", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Maintenance.StaleLocks.ExitNonZeroOnUnlock = true
		metrics := &recordingMetrics{}
		var errBuf bytes.Buffer

		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				joined := strings.Join(spec.Args, " ")
				switch {
				case strings.Contains(joined, "list locks"):
					_, _ = spec.Stdout.Write([]byte("aaaa1111\nbbbb2222\n"))
				case strings.Contains(joined, "cat lock -- aaaa1111"):
					return 1, errors.New("lock vanished")
				case strings.Contains(joined, "cat lock -- bbbb2222"):
					_, _ = spec.Stdout.Write([]byte(`{"time":"2026-11-27T06:00:00Z","exclusive":true,"hostname":"win-laptop"}`))
				case strings.Contains(joined, "unlock"):
					_, _ = spec.Stdout.Write([]byte("successfully removed 1 locks\n"))
				}
				return 0, nil
			},
		}

		svc := NewService(Dependencies{
			Config:     cfg,
			Metrics:    metrics,
			Runner:     sr,
			Now:        func() time.Time { return now },
			ConsoleErr: &errBuf,
		})
		code, err := svc.UnlockStale(context.Background())
		if code != 1 || err != nil {
			t.Fatalf("expected code=1 err=nil with ExitNonZeroOnUnlock, got code=%d err=%v", code, err)
		}
		if !strings.Contains(errBuf.String(), "WARNING: inspect lock aaaa1111 failed") {
			t.Fatalf("expected warning for vanished lock, got %q", errBuf.String())
		}
		if unlocked := metrics.find("restic_stale_locks_unlocked"); len(unlocked) != 1 || unlocked[0].value != 1 {
			t.Fatalf("expected 1 unlocked stale lock metric, got %+v", unlocked)
		}
	})

	t.Run("all locks failing to inspect returns error", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				joined := strings.Join(spec.Args, " ")
				if strings.Contains(joined, "list locks") {
					_, _ = spec.Stdout.Write([]byte("aaaa1111\n"))
					return 0, nil
				}
				return 1, errors.New("repo unreadable")
			},
		}
		svc := NewService(Dependencies{Config: cfg, Runner: sr, Now: func() time.Time { return now }})
		if code, err := svc.UnlockStale(context.Background()); code != 1 || err == nil {
			t.Fatalf("expected error when all lock inspections fail, got code=%d err=%v", code, err)
		}
	})
}

func TestResticPassthrough(t *testing.T) {
	cfg, _ := newTestConfig(t)
	var gotArgs []string
	var gotStdin string
	sr := &scriptedRunner{
		fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
			gotArgs = append([]string(nil), spec.Args...)
			if spec.Stdin != nil {
				b, _ := io.ReadAll(spec.Stdin)
				gotStdin = string(b)
			}
			_, _ = spec.Stdout.Write([]byte("ok-out"))
			return 0, nil
		},
	}

	svc := NewService(Dependencies{Config: cfg, Runner: sr})
	var out, errBuf bytes.Buffer
	code, err := svc.ResticPassthrough(context.Background(), []string{"snapshots", "--compact"}, strings.NewReader("in-data"), &out, &errBuf)
	if code != 0 || err != nil {
		t.Fatalf("ResticPassthrough failed: code=%d err=%v", code, err)
	}
	if strings.Join(gotArgs, " ") != "snapshots --compact" || gotStdin != "in-data" || out.String() != "ok-out" {
		t.Fatalf("unexpected passthrough results: args=%v stdin=%q out=%q", gotArgs, gotStdin, out.String())
	}
}

func TestRunWrappedStreamCloseErrorAndMetricsTimeout(t *testing.T) {
	cfg, _ := newTestConfig(t)
	cfg.Telemetry.Metrics.Timeout.Duration = 3 * time.Second

	metrics := &recordingMetrics{}
	var consoleErr bytes.Buffer
	sr := &scriptedRunner{
		fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
			return 0, nil
		},
	}

	svc := NewService(Dependencies{
		Config:     cfg,
		Metrics:    metrics,
		Logs:       failingCloseShipper{closeErr: errors.New("flush failed")},
		Runner:     sr,
		ConsoleErr: &consoleErr,
		NewStreams: func(logDir, operation string, ship telemetry.LogShipper, consoleOut, consoleErr io.Writer) (*runner.StreamOutputs, error) {
			return runner.NewStreamOutputs(logDir, operation, ship, consoleOut, consoleErr)
		},
	})

	code, err := svc.Forget(context.Background())
	if code != 1 || err == nil || !strings.Contains(err.Error(), "flush failed") {
		t.Fatalf("expected stream close error to propagate when op succeeded, got code=%d err=%v", code, err)
	}
	if !strings.Contains(consoleErr.String(), "[logs] close forget failed") {
		t.Fatalf("expected consoleErr log close report, got %q", consoleErr.String())
	}
	statuses := metrics.find("restic_status")
	if len(statuses) != 1 || statuses[0].value != 1 {
		t.Fatalf("expected restic_status=1 after stream close error, got %+v", statuses)
	}
	if ends := metrics.find("restic_end"); len(ends) != 1 {
		t.Fatalf("expected restic_end sample after stream close error, got %+v", ends)
	}
	metrics.mu.Lock()
	defer metrics.mu.Unlock()
	if len(metrics.deadlines) == 0 || metrics.deadlines[0] > 3500*time.Millisecond || metrics.deadlines[0] < 2*time.Second {
		t.Fatalf("expected pushMetricBestEffort deadline near 3s, got %v", metrics.deadlines)
	}
}
