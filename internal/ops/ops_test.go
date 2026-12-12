package ops

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/lock"
	"github.com/neoautomata/restic-ops/internal/restic"
	"github.com/neoautomata/restic-ops/internal/runner"
	"github.com/neoautomata/restic-ops/internal/telemetry"
)

func mustWrite(t *testing.T, w io.Writer, s string) {
	t.Helper()
	if _, err := io.WriteString(w, s); err != nil {
		t.Errorf("write mock output: %v", err)
	}
}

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

func (m *recordingMetrics) findOp(name, op string) []metricSample {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []metricSample
	for _, s := range m.samples {
		if s.name == name && s.labels["operation"] == op {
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

type scriptedLocker struct {
	acquireFn func(ctx context.Context, name string, timeout time.Duration, exclusive bool) (lock.ReleaseFunc, error)
}

func (l *scriptedLocker) Acquire(ctx context.Context, name string, timeout time.Duration) (lock.ReleaseFunc, error) {
	return l.acquireFn(ctx, name, timeout, true)
}

func (l *scriptedLocker) AcquireShared(ctx context.Context, name string, timeout time.Duration) (lock.ReleaseFunc, error) {
	return l.acquireFn(ctx, name, timeout, false)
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

func writeExecutableScript(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write script %q: %v", path, err)
	}
}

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
network_wait_timeout = "0s"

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

func TestNewServiceNilConfigDoesNotPanic(t *testing.T) {
	svc := NewService(Dependencies{})
	if svc == nil || svc.cfg == nil {
		t.Fatalf("expected non-nil Service and Config when Dependencies.Config is nil")
	}
}

func TestNonZeroExitCodeNormalization(t *testing.T) {
	tests := []struct {
		in   int
		want int
	}{
		{in: 0, want: 1},
		{in: 1, want: 1},
		{in: 3, want: 3},
		{in: ExitCodeLockTimeout, want: ExitCodeLockTimeout},
	}
	for _, tc := range tests {
		if got := nonZero(tc.in); got != tc.want {
			t.Errorf("nonZero(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestPostHookCleanupBudget(t *testing.T) {
	tests := []struct {
		name string
		cfg  config.HooksConfig
		want time.Duration
	}{
		{
			name: "empty hooks use 5 minute baseline floor",
			cfg:  config.HooksConfig{},
			want: 5 * time.Minute,
		},
		{
			name: "single default custom post hook gets default plus slack",
			cfg: config.HooksConfig{
				Post: []config.CustomHookConfig{{Name: "p1", Command: "true"}},
			},
			want: 6 * time.Minute,
		},
		{
			name: "custom post timeout over 5 minutes is honored",
			cfg: config.HooksConfig{
				Post: []config.CustomHookConfig{
					{Name: "p1", Command: "true", Timeout: config.Duration{Duration: 8 * time.Minute}},
				},
			},
			want: 9 * time.Minute,
		},
		{
			name: "custom post plus VM and VL timeouts sum with slack",
			cfg: config.HooksConfig{
				Post: []config.CustomHookConfig{
					{Name: "p1", Command: "true", Timeout: config.Duration{Duration: 4 * time.Minute}},
				},
				VictoriaMetrics: config.VMetricsHookConfig{
					Enabled: true,
					Timeout: config.Duration{Duration: 2 * time.Minute},
				},
				VictoriaLogs: config.VLogsHookConfig{
					Enabled: true,
					Timeout: config.Duration{Duration: 3 * time.Minute},
				},
			},
			want: 10 * time.Minute,
		},
		{
			name: "huge timeouts saturate at 30 minute cap without overflow",
			cfg: config.HooksConfig{
				Post: []config.CustomHookConfig{
					{Name: "huge1", Command: "true", Timeout: config.Duration{Duration: time.Duration(math.MaxInt64)}},
					{Name: "huge2", Command: "true", Timeout: config.Duration{Duration: time.Hour}},
				},
			},
			want: 30 * time.Minute,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := postHookCleanupBudget(tc.cfg); got != tc.want {
				t.Fatalf("postHookCleanupBudget() = %v, want %v", got, tc.want)
			}
		})
	}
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
				mustWrite(t, spec.Stdout, "restic 0.17.3\n")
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
					mustWrite(t, spec.Stdout, "updated restic\n")
					return 0, nil
				case "version":
					mustWrite(t, spec.Stdout, "restic 0.17.3 compiled with go1.23.3 on linux/amd64\n")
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
	t.Run("AutoUpdateFailBackup stops before hooks and backup on non-zero exit", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Repository.AutoUpdate = true
		cfg.Repository.AutoUpdateFailBackup = true
		metrics := &recordingMetrics{}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && spec.Args[0] == "self-update" {
					return 2, errors.New("exit status 2")
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Metrics: metrics, Runner: sr})
		code, err := svc.Backup(context.Background(), "")
		if code != 2 || err == nil {
			t.Fatalf("expected failure code 2, got code=%d err=%v", code, err)
		}
		if got := sr.snapshotEvents(); len(got) != 1 || got[0] != "fake-restic self-update" {
			t.Fatalf("expected stop after self-update, got %v", got)
		}
		samples := metrics.find("restic_self_update_status")
		if len(samples) != 1 || samples[0].value != 2 {
			t.Fatalf("expected restic_self_update_status=2, got %+v", samples)
		}
	})

	t.Run("AutoUpdateFailBackup false continues to backup after self-update error", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Repository.AutoUpdate = true
		cfg.Repository.AutoUpdateFailBackup = false
		metrics := &recordingMetrics{}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 {
					switch spec.Args[0] {
					case "self-update":
						return 2, errors.New("exit status 2")
					case "version":
						mustWrite(t, spec.Stdout, "restic 0.17.3\n")
					}
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Metrics: metrics, Runner: sr})
		code, err := svc.Backup(context.Background(), "")
		if code != 0 || err != nil {
			t.Fatalf("expected backup to succeed after non-fatal self-update failure, got code=%d err=%v", code, err)
		}
		want := []string{"fake-restic self-update", "fake-restic version", "fake-pre", "fake-restic backup", "fake-post"}
		if strings.Join(sr.snapshotEvents(), "|") != strings.Join(want, "|") {
			t.Fatalf("unexpected call order: got %v want %v", sr.snapshotEvents(), want)
		}
		if samples := metrics.find("restic_self_update_status"); len(samples) != 1 || samples[0].value != 2 {
			t.Fatalf("expected restic_self_update_status=2, got %+v", samples)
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

	t.Run("unsupported self-update warns and skips during backup when AutoUpdateFailBackup is false", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Repository.AutoUpdate = true
		cfg.Repository.AutoUpdateFailBackup = false
		metrics := &recordingMetrics{}
		var errBuf bytes.Buffer
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 {
					switch spec.Args[0] {
					case "self-update":
						mustWrite(t, spec.Stderr, `unknown command "self-update" for "restic"`+"\n")
						return 1, errors.New("exit status 1")
					case "version":
						mustWrite(t, spec.Stdout, "restic 0.18.0\n")
					}
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Metrics: metrics, Runner: sr, ConsoleErr: &errBuf})
		code, err := svc.Backup(context.Background(), "")
		if code != 0 || err != nil {
			t.Fatalf("expected backup to succeed when self-update is unsupported, got code=%d err=%v", code, err)
		}
		if samples := metrics.find("restic_self_update_status"); len(samples) != 0 {
			t.Fatalf("expected no restic_self_update_status metric when unsupported self-update is skipped, got %+v", samples)
		}
		if !strings.Contains(errBuf.String(), "WARNING: restic binary omits self-update") {
			t.Fatalf("expected unsupported self-update warning on stderr, got %q", errBuf.String())
		}
		if strings.Contains(errBuf.String(), "ERROR: restic self-update failed") {
			t.Fatalf("unexpected ERROR log for skipped unsupported self-update: %q", errBuf.String())
		}
	})

	t.Run("unsupported self-update still fails backup when AutoUpdateFailBackup is true", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Repository.AutoUpdate = true
		cfg.Repository.AutoUpdateFailBackup = true
		metrics := &recordingMetrics{}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 && spec.Args[0] == "self-update" {
					mustWrite(t, spec.Stderr, `unknown command "self-update" for "restic"`+"\n")
					return 1, errors.New("exit status 1")
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Metrics: metrics, Runner: sr})
		code, err := svc.Backup(context.Background(), "")
		if code != 1 || !errors.Is(err, restic.ErrSelfUpdateUnsupported) {
			t.Fatalf("expected ErrSelfUpdateUnsupported exit 1, got code=%d err=%v", code, err)
		}
		if samples := metrics.find("restic_self_update_status"); len(samples) != 1 || samples[0].value != 1 {
			t.Fatalf("expected restic_self_update_status=1, got %+v", samples)
		}
	})
}

func TestBackupCancellationAndScopedPostHooks(t *testing.T) {
	t.Run("pre-canceled ctx with AutoUpdate false skips pre and post hooks", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Repository.AutoUpdate = false

		// Use a permissive locker so the test exercises Backup's internal ctx.Err() guard directly.
		permissiveLocker := &scriptedLocker{
			acquireFn: func(_ context.Context, _ string, _ time.Duration, _ bool) (lock.ReleaseFunc, error) {
				return func() error { return nil }, nil
			},
		}
		sr := &scriptedRunner{
			fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
				return 0, nil
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		svc := NewService(Dependencies{Config: cfg, Locker: permissiveLocker, Runner: sr})
		code, err := svc.Backup(ctx, "")
		if code != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected code=1 context.Canceled, got code=%d err=%v", code, err)
		}
		if got := sr.snapshotEvents(); len(got) != 0 {
			t.Fatalf("expected zero commands on pre-canceled ctx, got %v", got)
		}
	})

	t.Run("cancel during Version skips pre and post hooks", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Repository.AutoUpdate = false
		ctx, cancel := context.WithCancel(context.Background())

		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && spec.Args[0] == "version" {
					cancel()
					return 1, context.Canceled
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Runner: sr})
		code, err := svc.Backup(ctx, "")
		if code != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected code=1 context.Canceled, got code=%d err=%v", code, err)
		}
		if got := sr.snapshotEvents(); len(got) != 1 || got[0] != "fake-restic version" {
			t.Fatalf("expected only version command before cancel, got %v", got)
		}
	})

	t.Run("partial RunPre failure cleans up only completed SQLite hook and skips VM and custom Post", func(t *testing.T) {
		cfg, dir := newTestConfig(t)
		cfg.Repository.AutoUpdate = false
		cfg.Hooks.Pre = nil

		now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
		oldTime := now.AddDate(0, 0, -20)

		db1Src := filepath.Join(dir, "db1.sqlite")
		db2Src := filepath.Join(dir, "db2.sqlite")
		if err := os.WriteFile(db1Src, []byte("db1"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(db2Src, []byte("db2"), 0o600); err != nil {
			t.Fatal(err)
		}
		db1Dir := filepath.Join(dir, "db1-bak")
		db2Dir := filepath.Join(dir, "db2-bak")
		if err := os.MkdirAll(db1Dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(db2Dir, 0o755); err != nil {
			t.Fatal(err)
		}
		db1Old := filepath.Join(db1Dir, "db1_old.db")
		db2Old := filepath.Join(db2Dir, "db2_old.db")
		if err := os.WriteFile(db1Old, []byte("old1"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(db2Old, []byte("old2"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(db1Old, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(db2Old, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}

		cfg.Hooks.SQLite = []config.SQLiteHookConfig{
			{
				Name:          "db1",
				SourceDB:      db1Src,
				BackupDir:     db1Dir,
				FilePrefix:    "db1_",
				FileSuffix:    ".db",
				RetentionDays: config.IntPtr(7),
				SQLiteBinary:  "fake-sqlite",
			},
			{
				Name:          "db2",
				SourceDB:      db2Src,
				BackupDir:     db2Dir,
				FilePrefix:    "db2_",
				FileSuffix:    ".db",
				RetentionDays: config.IntPtr(7),
				SQLiteBinary:  "fake-sqlite",
			},
		}
		cfg.Hooks.VictoriaMetrics = config.VMetricsHookConfig{
			Enabled:         true,
			PodmanContainer: "vm",
			PodmanBinary:    "fake-podman",
		}
		cfg.Hooks.Post = []config.CustomHookConfig{
			{Name: "post1", Command: "fake-post"},
		}

		sqliteCalls := 0
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && spec.Args[0] == "version" {
					mustWrite(t, spec.Stdout, "restic 0.17.3\n")
					return 0, nil
				}
				if spec.Name == "fake-sqlite" {
					sqliteCalls++
					if sqliteCalls == 1 {
						// Populate the reserved temp file with a valid 16-byte SQLite header.
						last := spec.Args[len(spec.Args)-1]
						trimmed := strings.TrimPrefix(last, ".backup '")
						tmpPath := strings.TrimSuffix(trimmed, "'")
						if wErr := os.WriteFile(tmpPath, []byte("SQLite format 3\x00"), 0o600); wErr != nil {
							return 1, wErr
						}
						return 0, nil
					}
					return 1, errors.New("db2 locked")
				}
				return 0, nil
			},
		}

		svc := NewService(Dependencies{
			Config: cfg,
			Runner: sr,
			Now:    func() time.Time { return now },
		})

		code, err := svc.Backup(context.Background(), "")
		if code != 1 || err == nil || !strings.Contains(err.Error(), "db2 locked") {
			t.Fatalf("expected db2 pre-hook error, got code=%d err=%v", code, err)
		}
		// SQLite #1 old backup must be pruned by scoped RunPostTracked.
		if _, statErr := os.Stat(db1Old); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected db1 old backup to be pruned, statErr=%v", statErr)
		}
		// SQLite #2 did not complete, so its old backup must remain untouched.
		if _, statErr := os.Stat(db2Old); statErr != nil {
			t.Fatalf("expected db2 old backup to remain untouched, statErr=%v", statErr)
		}
		for _, ev := range sr.snapshotEvents() {
			if strings.HasPrefix(ev, "fake-podman") || strings.HasPrefix(ev, "fake-post") {
				t.Fatalf("expected VM and custom post hooks to be skipped, got events %v", sr.snapshotEvents())
			}
		}
	})

	t.Run("first pre-hook failing before any started skips RunPost", func(t *testing.T) {
		cfg, dir := newTestConfig(t)
		cfg.Repository.AutoUpdate = false
		cfg.Hooks.Pre = nil
		cfg.Hooks.SQLite = []config.SQLiteHookConfig{
			{
				Name:         "db1",
				SourceDB:     filepath.Join(dir, "missing.sqlite"),
				BackupDir:    filepath.Join(dir, "bak"),
				FilePrefix:   "db1_",
				FileSuffix:   ".db",
				SQLiteBinary: "fake-sqlite",
			},
		}

		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && spec.Args[0] == "version" {
					mustWrite(t, spec.Stdout, "restic 0.17.3\n")
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Runner: sr})
		code, err := svc.Backup(context.Background(), "")
		if code != 1 || err == nil {
			t.Fatalf("expected SQLite pre-hook error, got code=%d err=%v", code, err)
		}
		for _, ev := range sr.snapshotEvents() {
			if strings.HasPrefix(ev, "fake-post") {
				t.Fatalf("expected post-hook skipped when no pre-hook started, got %v", sr.snapshotEvents())
			}
		}
	})

	t.Run("post-only hooks execute when no pre-hooks are configured", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Repository.AutoUpdate = false
		cfg.Hooks.Pre = nil

		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && spec.Args[0] == "version" {
					mustWrite(t, spec.Stdout, "restic 0.17.3\n")
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Runner: sr})
		code, err := svc.Backup(context.Background(), "")
		if code != 0 || err != nil {
			t.Fatalf("backup failed: code=%d err=%v", code, err)
		}
		want := []string{"fake-restic version", "fake-restic backup", "fake-post"}
		if strings.Join(sr.snapshotEvents(), "|") != strings.Join(want, "|") {
			t.Fatalf("expected post-only hook to run, got %v want %v", sr.snapshotEvents(), want)
		}
	})

	t.Run("all targets missing skips backup and post_chown but runs post-hooks", func(t *testing.T) {
		cfg, dir := newTestConfig(t)
		cfg.Repository.AutoUpdate = false
		cfg.Backup.Targets = []string{filepath.Join(dir, "missing-only")}
		cfg.Backup.PostChown = config.ChownConfig{
			Enabled: true,
			Path:    dir,
			UID:     config.IntPtr(1000),
			GID:     config.IntPtr(1000),
		}

		chownCalled := false
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && spec.Args[0] == "version" {
					mustWrite(t, spec.Stdout, "restic 0.17.3\n")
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
		if code != 1 || err == nil || !strings.Contains(err.Error(), "no backup targets exist") {
			t.Fatalf("expected 'no backup targets exist' error, got code=%d err=%v", code, err)
		}
		want := []string{"fake-restic version", "fake-pre", "fake-post"}
		if strings.Join(sr.snapshotEvents(), "|") != strings.Join(want, "|") {
			t.Fatalf("expected restic backup skipped and post-hooks run, got %v want %v", sr.snapshotEvents(), want)
		}
		if chownCalled {
			t.Fatalf("expected post_chown skipped when backup never ran")
		}
	})

	t.Run("mid-backup cancel gives RunPost a non-canceled context honoring custom post timeout", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Repository.AutoUpdate = false
		cfg.Hooks.Post = []config.CustomHookConfig{
			{Name: "long-post", Command: "fake-post", Timeout: config.Duration{Duration: 8 * time.Minute}},
		}

		ctx, cancel := context.WithCancel(context.Background())
		var postCtxErr error
		var postRemaining time.Duration

		sr := &scriptedRunner{
			fn: func(cmdCtx context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 {
					switch spec.Args[0] {
					case "version":
						mustWrite(t, spec.Stdout, "restic 0.17.3\n")
					case "backup":
						cancel()
						return 1, context.Canceled
					}
				}
				if spec.Name == "fake-post" {
					postCtxErr = cmdCtx.Err()
					if dl, ok := cmdCtx.Deadline(); ok {
						postRemaining = time.Until(dl)
					}
				}
				return 0, nil
			},
		}

		svc := NewService(Dependencies{Config: cfg, Runner: sr})
		code, err := svc.Backup(ctx, "")
		if code != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected backup context.Canceled exit 1, got code=%d err=%v", code, err)
		}
		if postCtxErr != nil {
			t.Fatalf("expected non-canceled context in post-hook, got %v", postCtxErr)
		}
		if postRemaining < 7*time.Minute || postRemaining > 9*time.Minute {
			t.Fatalf("expected post-hook deadline near 8m (not truncated to 5m), got %v", postRemaining)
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
				mustWrite(t, spec.Stdout, "restic 0.17.3\n")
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
				mustWrite(t, spec.Stdout, "restic 0.17.3\n")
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
					mustWrite(t, spec.Stdout, "restic 0.17.3\n")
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

func TestSelfUpdateSuccessFailureAndVersionWarning(t *testing.T) {
	t.Run("success exports updated version", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		metrics := &recordingMetrics{}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Args[0] == "version" {
					mustWrite(t, spec.Stdout, "restic 0.18.0\n")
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
	})

	t.Run("non-zero self-update exit propagates code and metric", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		metrics := &recordingMetrics{}
		sr := &scriptedRunner{
			fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
				return 2, errors.New("checksum mismatch")
			},
		}
		svc := NewService(Dependencies{Config: cfg, Metrics: metrics, Runner: sr})
		code, err := svc.SelfUpdate(context.Background())
		if code != 2 || err == nil {
			t.Fatalf("expected code=2 error, got code=%d err=%v", code, err)
		}
		if got := metrics.find("restic_self_update_status"); len(got) != 1 || got[0].value != 2 {
			t.Fatalf("expected restic_self_update_status=2, got %+v", got)
		}
	})

	t.Run("explicit self-update fails clearly when restic lacks self-update command", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		metrics := &recordingMetrics{}
		var errBuf bytes.Buffer
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				mustWrite(t, spec.Stderr, `unknown command "self-update" for "restic"`+"\n")
				return 1, errors.New("exit status 1")
			},
		}
		svc := NewService(Dependencies{Config: cfg, Metrics: metrics, Runner: sr, ConsoleErr: &errBuf})
		code, err := svc.SelfUpdate(context.Background())
		if code != 1 || !errors.Is(err, restic.ErrSelfUpdateUnsupported) {
			t.Fatalf("expected ErrSelfUpdateUnsupported exit 1, got code=%d err=%v", code, err)
		}
		if got := metrics.find("restic_self_update_status"); len(got) != 1 || got[0].value != 1 {
			t.Fatalf("expected restic_self_update_status=1, got %+v", got)
		}
		if !strings.Contains(errBuf.String(), "does not include self-update") {
			t.Fatalf("expected unsupported self-update error on stderr, got %q", errBuf.String())
		}
	})

	t.Run("post-update version error logs WARNING to stderr", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		metrics := &recordingMetrics{}
		var errBuf bytes.Buffer
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Args[0] == "version" {
					return 1, errors.New("version command unavailable")
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{
			Config:     cfg,
			Metrics:    metrics,
			Runner:     sr,
			ConsoleErr: &errBuf,
		})
		code, err := svc.SelfUpdate(context.Background())
		if code != 0 || err != nil {
			t.Fatalf("expected SelfUpdate to succeed despite version warning, got code=%d err=%v", code, err)
		}
		if !strings.Contains(errBuf.String(), "WARNING: query restic version failed") {
			t.Fatalf("expected WARNING on stderr, got %q", errBuf.String())
		}
		if got := metrics.find("restic_version_info"); len(got) != 0 {
			t.Fatalf("expected no restic_version_info on version error, got %+v", got)
		}
	})
}

func TestForgetChownOutcomesAndCancel(t *testing.T) {
	t.Run("runs chown even when restic forget fails", func(t *testing.T) {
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
				mustWrite(t, out, "[chown] ran after failed forget\n")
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
	})

	t.Run("chown failure returns exit 1 wrapping errMaintenanceChown", func(t *testing.T) {
		cfg, dir := newTestConfig(t)
		cfg.Maintenance.Chown = config.ChownConfig{
			Enabled: true,
			Path:    dir,
			UID:     config.IntPtr(1000),
		}
		sr := &scriptedRunner{fn: func(_ context.Context, _ runner.CommandSpec) (int, error) { return 0, nil }}
		svc := NewService(Dependencies{
			Config: cfg,
			Runner: sr,
			Chown: func(_ context.Context, _ config.ChownConfig, _ io.Writer) error {
				return errors.New("eperm")
			},
		})
		code, err := svc.Forget(context.Background())
		if code != 1 || !errors.Is(err, errMaintenanceChown) {
			t.Fatalf("expected exit 1 wrapping errMaintenanceChown, got code=%d err=%v", code, err)
		}
	})

	t.Run("canceled context during forget skips chown", func(t *testing.T) {
		cfg, dir := newTestConfig(t)
		cfg.Maintenance.Chown = config.ChownConfig{
			Enabled: true,
			Path:    dir,
			UID:     config.IntPtr(1000),
		}
		ctx, cancel := context.WithCancel(context.Background())
		chownCalled := false
		sr := &scriptedRunner{
			fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
				cancel()
				return 1, context.Canceled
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
		code, err := svc.Forget(ctx)
		if code != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled exit 1, got code=%d err=%v", code, err)
		}
		if chownCalled {
			t.Fatalf("expected chown skipped when context canceled")
		}
	})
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
		defer func() {
			if err := rel(); err != nil {
				t.Errorf("release repo maintenance lock: %v", err)
			}
		}()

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
		defer func() {
			if err := rel(); err != nil {
				t.Errorf("release shared repo maintenance lock: %v", err)
			}
		}()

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
		assertBlocks := func(t *testing.T, triggerArg string, holder func(*Service) (int, error), blocked func(*Service) (int, error)) {
			t.Helper()
			cfg2, _ := newTestConfig(t)
			cfg2.Repository.AutoUpdate = false
			cfg2.Hooks.Pre = nil
			cfg2.Hooks.Post = nil
			cfg2.Runtime.LockTimeout.Duration = 60 * time.Millisecond
			locker2 := lock.NewFileLocker(cfg2.Runtime.LockDir)
			locker2.PollInterval = 10 * time.Millisecond

			entered := make(chan struct{})
			releaseCh := make(chan struct{})
			var releaseOnce sync.Once
			releaseHolder := func() { releaseOnce.Do(func() { close(releaseCh) }) }

			sr := &scriptedRunner{
				fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
					if spec.Name == "fake-restic" && len(spec.Args) > 0 && spec.Args[0] == triggerArg {
						close(entered)
						<-releaseCh
					}
					return 0, nil
				},
			}
			svc := NewService(Dependencies{Config: cfg2, Locker: locker2, Runner: sr})

			var wg sync.WaitGroup
			var holderCode int
			var holderErr error
			wg.Add(1)
			go func() {
				defer wg.Done()
				holderCode, holderErr = holder(svc)
			}()
			defer func() {
				releaseHolder()
				wg.Wait()
			}()

			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s did not enter", triggerArg)
			}
			if code, err := blocked(svc); code != ExitCodeLockTimeout || !errors.Is(err, lock.ErrTimeout) {
				t.Fatalf("expected lock timeout while %s runs, got code=%d err=%v", triggerArg, code, err)
			}
			releaseHolder()
			wg.Wait()
			if holderCode != 0 || holderErr != nil {
				t.Fatalf("%s failed: code=%d err=%v", triggerArg, holderCode, holderErr)
			}
		}

		assertBlocks(t, "backup",
			func(s *Service) (int, error) { return s.Backup(context.Background(), "") },
			func(s *Service) (int, error) { return s.Forget(context.Background()) },
		)
		assertBlocks(t, "forget",
			func(s *Service) (int, error) { return s.Forget(context.Background()) },
			func(s *Service) (int, error) { return s.Backup(context.Background(), "") },
		)
	})

	t.Run("backup, check, and mirror share repo_maintenance concurrently", func(t *testing.T) {
		cfg2, _ := newTestConfig(t)
		cfg2.Repository.AutoUpdate = false
		cfg2.Hooks.Pre = nil
		cfg2.Hooks.Post = nil
		cfg2.Runtime.LockTimeout.Duration = 2 * time.Second
		cfg2.Mirrors = cfg.Mirrors
		locker2 := lock.NewFileLocker(cfg2.Runtime.LockDir)
		locker2.PollInterval = 10 * time.Millisecond

		backupEntered := make(chan struct{})
		checkEntered := make(chan struct{})
		mirrorEntered := make(chan struct{})
		releaseAllCh := make(chan struct{})
		var releaseOnce sync.Once
		releaseAll := func() { releaseOnce.Do(func() { close(releaseAllCh) }) }

		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				switch {
				case spec.Name == "fake-restic" && len(spec.Args) > 0 && spec.Args[0] == "backup":
					close(backupEntered)
					<-releaseAllCh
				case spec.Name == "fake-restic" && len(spec.Args) > 0 && spec.Args[0] == "check":
					close(checkEntered)
					<-releaseAllCh
				case spec.Name == "fake-rclone":
					close(mirrorEntered)
					<-releaseAllCh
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
		var backupErr, checkErr, mirrorErr error
		wg.Add(3)
		go func() {
			defer wg.Done()
			_, backupErr = svc.Backup(context.Background(), "")
		}()
		go func() {
			defer wg.Done()
			_, checkErr = svc.Check(context.Background(), 1, 7, nil)
		}()
		go func() {
			defer wg.Done()
			_, mirrorErr = svc.Mirror(context.Background(), "cloud")
		}()
		defer func() {
			releaseAll()
			wg.Wait()
		}()

		for name, ch := range map[string]chan struct{}{
			"backup": backupEntered,
			"check":  checkEntered,
			"mirror": mirrorEntered,
		} {
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s did not enter concurrently with peers", name)
			}
		}

		releaseAll()
		wg.Wait()
		if backupErr != nil || checkErr != nil || mirrorErr != nil {
			t.Fatalf("concurrent operations failed: backup=%v check=%v mirror=%v", backupErr, checkErr, mirrorErr)
		}
	})
}

func TestAcquireLocksSharedDeadline(t *testing.T) {
	t.Run("subsequent lock receives remaining budget from shared deadline", func(t *testing.T) {
		now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
		var observed []time.Duration
		locker := &scriptedLocker{
			acquireFn: func(_ context.Context, name string, timeout time.Duration, _ bool) (lock.ReleaseFunc, error) {
				observed = append(observed, timeout)
				if name == "first" {
					now = now.Add(60 * time.Millisecond)
				}
				return func() error { return nil }, nil
			},
		}
		svc := NewService(Dependencies{
			Locker: locker,
			Now:    func() time.Time { return now },
		})

		rels, err := svc.acquireLocks(context.Background(), []lockSpec{
			{name: "first", exclusive: true},
			{name: "second", exclusive: false},
		}, 100*time.Millisecond)
		if err != nil {
			t.Fatalf("acquireLocks failed: %v", err)
		}
		for _, rel := range rels {
			if err := rel(); err != nil {
				t.Fatalf("release lock: %v", err)
			}
		}
		if len(observed) != 2 || observed[0] != 100*time.Millisecond || observed[1] != 40*time.Millisecond {
			t.Fatalf("expected lock timeouts [100ms, 40ms], got %v", observed)
		}
	})

	t.Run("expired shared deadline skips second lock and rolls back first", func(t *testing.T) {
		now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
		firstReleased := false
		secondCalled := false
		locker := &scriptedLocker{
			acquireFn: func(_ context.Context, name string, _ time.Duration, _ bool) (lock.ReleaseFunc, error) {
				if name == "first" {
					now = now.Add(120 * time.Millisecond)
					return func() error {
						firstReleased = true
						return nil
					}, nil
				}
				secondCalled = true
				return func() error { return nil }, nil
			},
		}
		svc := NewService(Dependencies{
			Locker: locker,
			Now:    func() time.Time { return now },
		})

		_, err := svc.acquireLocks(context.Background(), []lockSpec{
			{name: "first", exclusive: true},
			{name: "second", exclusive: false},
		}, 100*time.Millisecond)
		if !errors.Is(err, lock.ErrTimeout) {
			t.Fatalf("expected lock.ErrTimeout, got %v", err)
		}
		if secondCalled {
			t.Fatalf("expected second lock not to be called after deadline expired")
		}
		if !firstReleased {
			t.Fatalf("expected first lock rolled back when deadline expired before second lock")
		}
	})

	t.Run("real FileLocker shares single deadline across two locks", func(t *testing.T) {
		lockDir := t.TempDir()
		locker := lock.NewFileLocker(lockDir)
		locker.PollInterval = 5 * time.Millisecond

		relFirst, err := locker.Acquire(context.Background(), "first", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		relSecond, err := locker.Acquire(context.Background(), "second", time.Second)
		if err != nil {
			if relErr := relFirst(); relErr != nil {
				t.Errorf("release first lock: %v", relErr)
			}
			t.Fatal(err)
		}
		defer func() {
			if err := relSecond(); err != nil {
				t.Errorf("release second lock: %v", err)
			}
		}()

		// Release the first lock before the deadline while the second stays held.
		firstDone := make(chan struct{})
		go func() {
			defer close(firstDone)
			time.Sleep(10 * time.Millisecond)
			if err := relFirst(); err != nil {
				t.Errorf("release first lock: %v", err)
			}
		}()
		defer func() { <-firstDone }()

		svc := NewService(Dependencies{Locker: locker})
		start := time.Now()
		_, err = svc.acquireLocks(context.Background(), []lockSpec{
			{name: "first", exclusive: true},
			{name: "second", exclusive: true},
		}, 150*time.Millisecond)
		elapsed := time.Since(start)
		if !errors.Is(err, lock.ErrTimeout) {
			t.Fatalf("expected lock.ErrTimeout, got %v", err)
		}
		if elapsed >= time.Second {
			t.Fatalf("expected shared deadline timeout well under 1s, elapsed=%v", elapsed)
		}
		// Verify the first lock was rolled back and can be acquired immediately.
		checkRel, err := locker.Acquire(context.Background(), "first", 0)
		if err != nil {
			t.Fatalf("expected first lock to be released after second timed out, got %v", err)
		}
		if err := checkRel(); err != nil {
			t.Fatalf("release first lock: %v", err)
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
	defer func() {
		if err := release(); err != nil {
			t.Errorf("release forget lock: %v", err)
		}
	}()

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

func TestCheckLargeSubsetCountExpectedMaxAge(t *testing.T) {
	cfg, _ := newTestConfig(t)
	cfg.Repository.AutoUpdate = false
	metrics := &recordingMetrics{}
	sr := &scriptedRunner{
		fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
			return 0, nil
		},
	}
	svc := NewService(Dependencies{
		Config:  cfg,
		Runner:  sr,
		Metrics: metrics,
	})

	const subsetCount = 200000
	code, err := svc.Check(context.Background(), 1, subsetCount, nil)
	if code != 0 || err != nil {
		t.Fatalf("Check with subsetCount=%d failed: code=%d err=%v", subsetCount, code, err)
	}

	want := float64(subsetCount)*86400 + 7200
	samples := metrics.findOp("restic_expected_max_age_seconds", "check_1_of_200000")
	if len(samples) != 1 || samples[0].value != want || samples[0].value <= 0 {
		t.Fatalf("restic_expected_max_age_seconds = %+v, want single positive sample %v", samples, want)
	}
}

func TestDefaultShardAndCheckShards(t *testing.T) {
	utcMinus8 := time.FixedZone("UTC-8", -8*3600)

	tests := []struct {
		name        string
		now         time.Time
		subsetCount int
		want        int
	}{
		{
			name:        "subsetCount 7 uses ISO weekday Friday=5 in UTC",
			now:         time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC),
			subsetCount: 7,
			want:        5,
		},
		{
			name:        "subsetCount 7 uses ISO weekday Sunday=7 in UTC",
			now:         time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC),
			subsetCount: 7,
			want:        7,
		},
		{
			name:        "subsetCount 7 normalizes UTC-8 17:00 Friday to Saturday UTC=6",
			now:         time.Date(2026, 11, 27, 17, 0, 0, 0, utcMinus8),
			subsetCount: 7,
			want:        6,
		},
		{
			name:        "subsetCount 5 normalizes UTC-8 17:00 to next UTC day",
			now:         time.Date(1970, 1, 1, 17, 0, 0, 0, utcMinus8), // 1970-01-02 01:00 UTC -> day 1
			subsetCount: 5,
			want:        2,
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
			name:        "pre-1970 negative timestamp uses floor division (-1s is day -1)",
			now:         time.Unix(-1, 0).UTC(),
			subsetCount: 5,
			want:        5, // floor(-1 / 86400) = -1 -> (-1 mod 5)+1 = 5
		},
		{
			name:        "pre-1970 exact day boundary (-86400s is day -1)",
			now:         time.Unix(-86400, 0).UTC(),
			subsetCount: 5,
			want:        5,
		},
		{
			name:        "pre-1970 previous day (-86401s is day -2)",
			now:         time.Unix(-86401, 0).UTC(),
			subsetCount: 5,
			want:        4, // floor(-86401 / 86400) = -2 -> (-2 mod 5)+1 = 4
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := defaultShard(tc.now, tc.subsetCount); got != tc.want {
				t.Fatalf("defaultShard(%v, %d) = %d, want %d", tc.now, tc.subsetCount, got, tc.want)
			}
		})
	}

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

	// Check validation errors.
	cfgZero := *cfg
	cfgZero.Maintenance.Check.SubsetCount = 0
	svcZero := NewService(Dependencies{Config: &cfgZero, Runner: sr})
	if code, err := svcZero.Check(context.Background(), 1, 0, nil); code != 1 || err == nil {
		t.Fatalf("expected error for subsetCount < 1, got code=%d err=%v", code, err)
	}
	if code, err := svc.Check(context.Background(), 6, 5, nil); code != 1 || err == nil {
		t.Fatalf("expected error for subsetNum > subsetCount, got code=%d err=%v", code, err)
	}
	if code, err := svcZero.CheckShards(context.Background(), []int{1}, 0, nil); code != 1 || err == nil {
		t.Fatalf("expected error for CheckShards subsetCount < 1, got code=%d err=%v", code, err)
	}

	// Non-7 subset_count in Check uses rotating shard.
	if code, err := svc.Check(context.Background(), 0, 0, nil); code != 0 || err != nil {
		t.Fatalf("Check with subsetCount=5 failed: code=%d err=%v", code, err)
	}
	if !strings.Contains(strings.Join(checkArgs, " "), "--read-data-subset 3/5") {
		t.Fatalf("expected --read-data-subset 3/5, got %v", checkArgs)
	}

	// Empty shards delegates to default shard.
	checkArgs = nil
	if code, err := svc.CheckShards(context.Background(), nil, 0, nil); code != 0 || err != nil {
		t.Fatalf("CheckShards with empty shards failed: code=%d err=%v", code, err)
	}
	if !strings.Contains(strings.Join(checkArgs, " "), "--read-data-subset 3/5") {
		t.Fatalf("expected empty CheckShards to delegate to 3/5, got %v", checkArgs)
	}

	// CheckShards validates all shards and rejects duplicates upfront BEFORE running shard 1.
	ran := 0
	sr2 := &scriptedRunner{
		fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
			ran++
			return 0, nil
		},
	}
	svc2 := NewService(Dependencies{Config: cfg, Runner: sr2})
	if code, err := svc2.CheckShards(context.Background(), []int{1, 9}, 5, nil); code != 1 || err == nil {
		t.Fatalf("expected upfront out-of-range validation error, got code=%d err=%v", code, err)
	}
	if code, err := svc2.CheckShards(context.Background(), []int{1, 1}, 5, nil); code != 1 || err == nil || !strings.Contains(err.Error(), "duplicate shard 1") {
		t.Fatalf("expected upfront duplicate shard error, got code=%d err=%v", code, err)
	}
	if ran != 0 {
		t.Fatalf("expected zero checks run on invalid/duplicate shards, ran=%d", ran)
	}

	// Shard 1 failure still runs shard 2 and preserves firstCode.
	var ranSubsets []string
	srFailFirst := &scriptedRunner{
		fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
			joined := strings.Join(spec.Args, " ")
			ranSubsets = append(ranSubsets, joined)
			if strings.Contains(joined, "1/5") {
				return 2, errors.New("shard 1 corrupt")
			}
			return 0, nil
		},
	}
	svcFailFirst := NewService(Dependencies{Config: cfg, Runner: srFailFirst})
	code, err := svcFailFirst.CheckShards(context.Background(), []int{1, 2}, 5, nil)
	if code != 2 || err == nil || !strings.Contains(err.Error(), "shard 1 corrupt") {
		t.Fatalf("expected firstCode=2 and shard 1 error, got code=%d err=%v", code, err)
	}
	if len(ranSubsets) != 2 || !strings.Contains(ranSubsets[1], "2/5") {
		t.Fatalf("expected shard 2 to still run after shard 1 failed, got %v", ranSubsets)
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
	code, err = svc3.CheckShards(ctx, []int{1, 2, 3}, 5, nil)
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

	// Zero enabled mirrors returns (0, nil) without running any command.
	srEmpty := &scriptedRunner{fn: func(_ context.Context, _ runner.CommandSpec) (int, error) { return 0, nil }}
	svcEmpty := NewService(Dependencies{Config: cfg, Runner: srEmpty})
	if code, err := svcEmpty.Mirror(context.Background(), ""); code != 0 || err != nil {
		t.Fatalf("expected (0, nil) with 0 enabled mirrors, got code=%d err=%v", code, err)
	}
	if got := srEmpty.snapshotEvents(); len(got) != 0 {
		t.Fatalf("expected no runner calls with 0 enabled mirrors, got %v", got)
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
			mustWrite(t, spec.Stdout, "syncing "+strings.Join(spec.Args, " ")+"\n")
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

	// Parallel partial failure: m1 fails with exit 2 while m2 succeeds, and both complete.
	var mu sync.Mutex
	var completed []string
	srPartial := &scriptedRunner{
		fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
			joined := strings.Join(spec.Args, " ")
			mu.Lock()
			if strings.Contains(joined, "cloud:a") {
				completed = append(completed, "m1")
				mu.Unlock()
				return 2, errors.New("m1 transfer failed")
			}
			completed = append(completed, "m2")
			mu.Unlock()
			return 0, nil
		},
	}
	svcPartial := NewService(Dependencies{Config: cfg, Runner: srPartial})
	code, err := svcPartial.Mirror(context.Background(), "")
	if code != 2 || err == nil || !strings.Contains(err.Error(), "m1 transfer failed") {
		t.Fatalf("expected parallel partial failure code=2, got code=%d err=%v", code, err)
	}
	sort.Strings(completed)
	if strings.Join(completed, ",") != "m1,m2" {
		t.Fatalf("expected both mirrors to complete on partial failure, got %v", completed)
	}

	// Test insecure rclone config file permission check on Unix, and AllowInsecureSecretPerms bypass.
	if runtime.GOOS != "windows" {
		m := cfg.Mirrors["badperm"]
		m.Enabled = true
		cfg.Mirrors["badperm"] = m
		code, err := svc.Mirror(context.Background(), "badperm")
		if code != 1 || err == nil || !strings.Contains(err.Error(), "insecure permissions") {
			t.Fatalf("expected insecure permissions error for badperm mirror, got code=%d err=%v", code, err)
		}

		cfgInsecure := *cfg
		cfgInsecure.Repository.AllowInsecureSecretPerms = true
		svcInsecure := NewService(Dependencies{Config: &cfgInsecure, Runner: sr})
		if code, err := svcInsecure.Mirror(context.Background(), "badperm"); code != 0 || err != nil {
			t.Fatalf("expected AllowInsecureSecretPerms=true to permit 0644 rclone config, got code=%d err=%v", code, err)
		}
	}
}

func TestDailyOrderingTelemetryAndFailureHandling(t *testing.T) {
	t.Run("happy path ordering, exact task set, and daily telemetry", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			// Skip on Windows because chown requires Unix ownership semantics.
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
					mustWrite(t, spec.Stdout, "restic 0.17.3\n")
				case spec.Name == "fake-restic":
					mustWrite(t, spec.Stdout, "running "+spec.Args[0]+"\n")
					record("restic:" + spec.Args[0])
				case spec.Name == "fake-rclone":
					mustWrite(t, spec.Stdout, "mirroring\n")
					record("mirror")
				}
				return 0, nil
			},
		}

		metrics := &recordingMetrics{}
		var out, errBuf bytes.Buffer
		svc := NewService(Dependencies{
			Config:     cfg,
			Metrics:    metrics,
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
		parallelTasks := append([]string(nil), logOrder[2:]...)
		sort.Strings(parallelTasks)
		wantParallel := []string{"mirror", "mirror", "restic:check"}
		if strings.Join(parallelTasks, "|") != strings.Join(wantParallel, "|") {
			t.Fatalf("unexpected parallel tasks: got %v want %v", parallelTasks, wantParallel)
		}
		forgetLog, err := os.ReadFile(filepath.Join(cfg.Runtime.LogDir, "forget_stdout.log"))
		if err != nil || !strings.Contains(string(forgetLog), "[chown] updated ownership") {
			t.Fatalf("expected chown output inside forget log, err=%v log=%q", err, string(forgetLog))
		}
		if starts := metrics.findOp("restic_start", dailyLock); len(starts) != 1 {
			t.Fatalf("expected 1 daily restic_start metric, got %+v", starts)
		}
		if ends := metrics.findOp("restic_end", dailyLock); len(ends) != 1 {
			t.Fatalf("expected 1 daily restic_end metric, got %+v", ends)
		}
		if statuses := metrics.findOp("restic_status", dailyLock); len(statuses) != 1 || statuses[0].value != 0 {
			t.Fatalf("expected daily restic_status=0, got %+v", statuses)
		}
	})

	t.Run("daily telemetry resets to 0 on subsequent successful run after lock timeout", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Repository.AutoUpdate = false
		cfg.Hooks.Pre = nil
		cfg.Hooks.Post = nil
		cfg.Runtime.LockTimeout.Duration = 40 * time.Millisecond
		locker := lock.NewFileLocker(cfg.Runtime.LockDir)
		locker.PollInterval = 10 * time.Millisecond
		metrics := &recordingMetrics{}

		rel, err := locker.Acquire(context.Background(), dailyLock, time.Second)
		if err != nil {
			t.Fatal(err)
		}

		svc := NewService(Dependencies{
			Config:  cfg,
			Locker:  locker,
			Metrics: metrics,
			Runner:  &scriptedRunner{fn: func(_ context.Context, _ runner.CommandSpec) (int, error) { return 0, nil }},
		})
		if code, err := svc.Daily(context.Background()); code != ExitCodeLockTimeout || !errors.Is(err, lock.ErrTimeout) {
			if relErr := rel(); relErr != nil {
				t.Errorf("release daily lock: %v", relErr)
			}
			t.Fatalf("expected ExitCodeLockTimeout on daily overlap, got code=%d err=%v", code, err)
		}
		if err := rel(); err != nil {
			t.Fatal(err)
		}
		if code, err := svc.Daily(context.Background()); code != 0 || err != nil {
			t.Fatalf("expected second Daily to succeed, got code=%d err=%v", code, err)
		}

		statuses := metrics.findOp("restic_status", dailyLock)
		if len(statuses) != 2 || statuses[0].value != float64(ExitCodeLockTimeout) || statuses[1].value != 0 {
			t.Fatalf("expected daily restic_status sequence [6, 0], got %+v", statuses)
		}
	})

	t.Run("daily lock release failure reports non-zero exit and daily restic_status=1", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Backup.Targets = nil
		metrics := &recordingMetrics{}
		fileLocker := lock.NewFileLocker(cfg.Runtime.LockDir)
		locker := &scriptedLocker{
			acquireFn: func(ctx context.Context, name string, timeout time.Duration, exclusive bool) (lock.ReleaseFunc, error) {
				if name == dailyLock {
					return func() error { return errors.New("daily unlock io error") }, nil
				}
				if exclusive {
					return fileLocker.Acquire(ctx, name, timeout)
				}
				return fileLocker.AcquireShared(ctx, name, timeout)
			},
		}
		svc := NewService(Dependencies{
			Config:  cfg,
			Locker:  locker,
			Metrics: metrics,
			Runner:  &scriptedRunner{fn: func(_ context.Context, _ runner.CommandSpec) (int, error) { return 0, nil }},
		})
		code, err := svc.Daily(context.Background())
		if code != 1 || err == nil || !strings.Contains(err.Error(), "daily unlock io error") {
			t.Fatalf("expected daily lock release error exit 1, got code=%d err=%v", code, err)
		}
		if statuses := metrics.findOp("restic_status", dailyLock); len(statuses) != 1 || statuses[0].value != 1 {
			t.Fatalf("expected daily restic_status=1 after lock release failure, got %+v", statuses)
		}
	})

	t.Run("after non-cancel backup failure, forget, check, and mirrors still run", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Repository.AutoUpdate = false
		cfg.Hooks.Pre = nil
		cfg.Hooks.Post = nil
		cfg.Mirrors = map[string]config.MirrorConfig{
			"cloud": {Enabled: true, Type: "rclone", Binary: "fake-rclone", Source: "a", Destination: "b"},
		}

		metrics := &recordingMetrics{}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 && spec.Args[0] == "backup" {
					return 3, errors.New("partial backup warning")
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Metrics: metrics, Runner: sr})
		code, err := svc.Daily(context.Background())
		if code != 3 || err == nil || !strings.Contains(err.Error(), "partial backup warning") {
			t.Fatalf("expected backup exit 3 and error, got code=%d err=%v", code, err)
		}
		events := sr.snapshotEvents()
		joined := strings.Join(events, "|")
		for _, want := range []string{"fake-restic backup", "fake-restic forget", "fake-restic check", "fake-rclone"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("expected %q to still run after backup failure, got %v", want, events)
			}
		}
		if statuses := metrics.findOp("restic_status", dailyLock); len(statuses) != 1 || statuses[0].value != 3 {
			t.Fatalf("expected daily restic_status=3, got %+v", statuses)
		}
	})

	t.Run("after forget restic error, check and mirrors still run", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Backup.Targets = nil
		cfg.Mirrors = map[string]config.MirrorConfig{
			"cloud": {Enabled: true, Type: "rclone", Binary: "fake-rclone", Source: "a", Destination: "b"},
		}
		metrics := &recordingMetrics{}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 && spec.Args[0] == "forget" {
					return 2, errors.New("prune index error")
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Metrics: metrics, Runner: sr})
		code, err := svc.Daily(context.Background())
		if code != 2 || err == nil || !strings.Contains(err.Error(), "prune index error") {
			t.Fatalf("expected forget exit 2 and error, got code=%d err=%v", code, err)
		}
		events := sr.snapshotEvents()
		joined := strings.Join(events, "|")
		for _, want := range []string{"fake-restic forget", "fake-restic check", "fake-rclone"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("expected %q to still run after forget restic error, got %v", want, events)
			}
		}
		if statuses := metrics.findOp("restic_status", dailyLock); len(statuses) != 1 || statuses[0].value != 2 {
			t.Fatalf("expected daily restic_status=2, got %+v", statuses)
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
		defer func() {
			if err := rel(); err != nil {
				t.Errorf("release shared repo maintenance lock: %v", err)
			}
		}()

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

func TestExportMetricsBoundariesOverflowAndErrors(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	t.Run("default max age skips stale host and maxAge=0 keeps all hosts", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		metrics := &recordingMetrics{}

		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				joined := strings.Join(spec.Args, " ")
				switch {
				case strings.Contains(joined, "snapshots"):
					mustWrite(t, spec.Stdout, `[
						{"hostname":"host-a","time":"2026-11-26T01:00:00Z"},
						{"hostname":"host-a","time":"2026-11-27T01:00:00Z"},
						{"hostname":"old-host","time":"2026-01-01T01:00:00Z"}
					]`)
				case strings.Contains(joined, "list locks"):
					mustWrite(t, spec.Stdout, "aa11\nbb22\n")
				case strings.Contains(joined, "cat lock -- aa11"):
					mustWrite(t, spec.Stdout, `{"time":"2026-11-27T11:00:00Z","exclusive":false,"hostname":"h1","username":"root","pid":1}`)
				case strings.Contains(joined, "cat lock -- bb22"):
					mustWrite(t, spec.Stdout, `{"time":"2026-11-27T11:30:00Z","exclusive":true,"hostname":"h2","username":"root","pid":2}`)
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
		snapCounts := metrics.find("restic_snapshot_count")
		if len(snapCounts) != 1 || snapCounts[0].labels["host"] != "host-a" || snapCounts[0].value != 2 {
			t.Fatalf("expected restic_snapshot_count=2 for host-a, got %+v", snapCounts)
		}
		lockCounts := metrics.find("restic_lock_count")
		if len(lockCounts) != 2 {
			t.Fatalf("expected shared and exclusive restic_lock_count, got %+v", lockCounts)
		}
		for _, lc := range lockCounts {
			if lc.value != 1 || (lc.labels["type"] != "shared" && lc.labels["type"] != "exclusive") {
				t.Fatalf("unexpected restic_lock_count sample: %+v", lc)
			}
		}
		lockAges := metrics.find("restic_oldest_lock_age_seconds")
		if len(lockAges) != 2 {
			t.Fatalf("expected shared and exclusive restic_oldest_lock_age_seconds, got %+v", lockAges)
		}
		for _, la := range lockAges {
			switch la.labels["type"] {
			case "shared":
				if la.value != 3600 {
					t.Fatalf("expected shared oldest lock age 3600s, got %+v", la)
				}
			case "exclusive":
				if la.value != 1800 {
					t.Fatalf("expected exclusive oldest lock age 1800s, got %+v", la)
				}
			default:
				t.Fatalf("unexpected lock type label: %+v", la)
			}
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

	t.Run("empty repo exports zero lock count and no snapshot metrics", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		metrics := &recordingMetrics{}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if strings.Contains(strings.Join(spec.Args, " "), "snapshots") {
					mustWrite(t, spec.Stdout, "[]")
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Metrics: metrics, Runner: sr, Now: func() time.Time { return now }})
		if code, err := svc.ExportMetrics(context.Background()); code != 0 || err != nil {
			t.Fatalf("ExportMetrics on empty repo failed: code=%d err=%v", code, err)
		}
		if got := metrics.find("restic_last_snap"); len(got) != 0 {
			t.Fatalf("expected no restic_last_snap samples, got %+v", got)
		}
		if got := metrics.find("restic_lock_count"); len(got) != 2 || got[0].value != 0 || got[1].value != 0 {
			t.Fatalf("expected shared and exclusive restic_lock_count=0, got %+v", got)
		}
	})

	t.Run("huge maxAgeDays clamps without int64 overflow", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Maintenance.MetricsExport.MaxSnapshotAgeDays = config.IntPtr(999999)
		metrics := &recordingMetrics{}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if strings.Contains(strings.Join(spec.Args, " "), "snapshots") {
					mustWrite(t, spec.Stdout, `[{"hostname":"host-a","time":"2026-11-27T01:00:00Z"}]`)
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Metrics: metrics, Runner: sr, Now: func() time.Time { return now }})
		if code, err := svc.ExportMetrics(context.Background()); code != 0 || err != nil {
			t.Fatalf("ExportMetrics failed with huge maxAgeDays: code=%d err=%v", code, err)
		}
		if got := metrics.find("restic_last_snap"); len(got) != 1 || got[0].labels["host"] != "host-a" {
			t.Fatalf("expected host-a exported without cutoff overflow, got %+v", got)
		}
	})

	t.Run("push error on host 1 still pushes host 2 and lock count", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				joined := strings.Join(spec.Args, " ")
				switch {
				case strings.Contains(joined, "snapshots"):
					mustWrite(t, spec.Stdout, `[
						{"hostname":"host-a","time":"2026-11-27T01:00:00Z"},
						{"hostname":"host-b","time":"2026-11-27T02:00:00Z"}
					]`)
				case strings.Contains(joined, "list locks"):
					mustWrite(t, spec.Stdout, "aa11\n")
				case strings.Contains(joined, "cat lock -- aa11"):
					mustWrite(t, spec.Stdout, `{"time":"2026-11-27T11:50:00Z","exclusive":false,"hostname":"h1","username":"root","pid":1}`)
				}
				return 0, nil
			},
		}
		metrics := &recordingMetrics{
			pushFn: func(_ context.Context, name string, _ float64, labels map[string]string) error {
				if name == "restic_last_snap" && labels["host"] == "host-a" {
					return errors.New("push host-a failed")
				}
				return nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Metrics: metrics, Runner: sr, Now: func() time.Time { return now }})
		code, err := svc.ExportMetrics(context.Background())
		if code != 1 || err == nil || !strings.Contains(err.Error(), "push host-a failed") {
			t.Fatalf("expected push error for host-a, got code=%d err=%v", code, err)
		}
		if snaps := metrics.find("restic_last_snap"); len(snaps) != 2 {
			t.Fatalf("expected both host-a and host-b attempted, got %+v", snaps)
		}
		if locks := metrics.find("restic_lock_count"); len(locks) != 2 || locks[0].value != 1 || locks[1].value != 0 {
			t.Fatalf("expected shared=1 exclusive=0 restic_lock_count still pushed, got %+v", locks)
		}
	})

	t.Run("ListSnapshotsJSON and ListLockIDs errors propagate", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		srSnapErr := &scriptedRunner{
			fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
				return 1, errors.New("snapshots failed")
			},
		}
		svcSnapErr := NewService(Dependencies{Config: cfg, Runner: srSnapErr, Now: func() time.Time { return now }})
		if code, err := svcSnapErr.ExportMetrics(context.Background()); code != 1 || err == nil || !strings.Contains(err.Error(), "snapshots failed") {
			t.Fatalf("expected ListSnapshotsJSON error, got code=%d err=%v", code, err)
		}

		srLockErr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if strings.Contains(strings.Join(spec.Args, " "), "snapshots") {
					mustWrite(t, spec.Stdout, "[]")
					return 0, nil
				}
				return 1, errors.New("list locks failed")
			},
		}
		svcLockErr := NewService(Dependencies{Config: cfg, Runner: srLockErr, Now: func() time.Time { return now }})
		if code, err := svcLockErr.ExportMetrics(context.Background()); code != 1 || err == nil || !strings.Contains(err.Error(), "list locks failed") {
			t.Fatalf("expected ListLockIDs error, got code=%d err=%v", code, err)
		}
	})

	t.Run("cancel inside host push loop stops immediately", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		ctx, cancel := context.WithCancel(context.Background())

		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if strings.Contains(strings.Join(spec.Args, " "), "snapshots") {
					mustWrite(t, spec.Stdout, `[
						{"hostname":"host-a","time":"2026-11-27T01:00:00Z"},
						{"hostname":"host-b","time":"2026-11-27T02:00:00Z"}
					]`)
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

func TestUnlockStaleBoundariesAndErrors(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	t.Run("no stale locks skips unlock and reports zero unlocked", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		metrics := &recordingMetrics{}
		var outBuf bytes.Buffer
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				joined := strings.Join(spec.Args, " ")
				switch {
				case strings.Contains(joined, "list locks"):
					mustWrite(t, spec.Stdout, "aaaa1111\n")
				case strings.Contains(joined, "cat lock -- aaaa1111"):
					mustWrite(t, spec.Stdout, `{"time":"2026-11-27T11:30:00Z","exclusive":false,"hostname":"fresh-host"}`)
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{
			Config:     cfg,
			Metrics:    metrics,
			Runner:     sr,
			Now:        func() time.Time { return now },
			ConsoleOut: &outBuf,
		})
		code, err := svc.UnlockStale(context.Background())
		if code != 0 || err != nil {
			t.Fatalf("expected (0, nil) with no stale locks, got code=%d err=%v", code, err)
		}
		if !strings.Contains(outBuf.String(), "Inspect lock aaaa1111 from fresh-host") || !strings.Contains(outBuf.String(), "No stale locks") {
			t.Fatalf("unexpected stdout: %q", outBuf.String())
		}
		if unlocked := metrics.find("restic_stale_locks_unlocked"); len(unlocked) != 1 || unlocked[0].value != 0 {
			t.Fatalf("expected restic_stale_locks_unlocked=0, got %+v", unlocked)
		}
		for _, ev := range sr.snapshotEvents() {
			if strings.Contains(ev, "unlock") {
				t.Fatalf("expected no unlock command when no locks are stale, got %v", sr.snapshotEvents())
			}
		}
	})

	t.Run("ExitNonZeroOnUnlock false returns 0 after unlocking stale lock", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Maintenance.StaleLocks.ExitNonZeroOnUnlock = false
		metrics := &recordingMetrics{}
		var outBuf bytes.Buffer
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				joined := strings.Join(spec.Args, " ")
				switch {
				case strings.Contains(joined, "list locks"):
					mustWrite(t, spec.Stdout, "bbbb2222\n")
				case strings.Contains(joined, "cat lock -- bbbb2222"):
					mustWrite(t, spec.Stdout, `{"time":"2026-11-27T06:00:00Z","exclusive":true,"hostname":"stale-host"}`)
				case strings.Contains(joined, "unlock"):
					mustWrite(t, spec.Stdout, "successfully removed 1 locks\n")
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{
			Config:     cfg,
			Metrics:    metrics,
			Runner:     sr,
			Now:        func() time.Time { return now },
			ConsoleOut: &outBuf,
		})
		code, err := svc.UnlockStale(context.Background())
		if code != 0 || err != nil {
			t.Fatalf("expected (0, nil) with ExitNonZeroOnUnlock=false, got code=%d err=%v", code, err)
		}
		if !strings.Contains(outBuf.String(), "Found stale lock bbbb2222 from stale-host") {
			t.Fatalf("expected Found stale lock line, got %q", outBuf.String())
		}
		if unlocked := metrics.find("restic_stale_locks_unlocked"); len(unlocked) != 1 || unlocked[0].value != 1 {
			t.Fatalf("expected restic_stale_locks_unlocked=1, got %+v", unlocked)
		}
	})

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
					mustWrite(t, spec.Stdout, "aaaa1111\nbbbb2222\n")
				case strings.Contains(joined, "cat lock -- aaaa1111"):
					return 1, errors.New("lock vanished")
				case strings.Contains(joined, "cat lock -- bbbb2222"):
					mustWrite(t, spec.Stdout, `{"time":"2026-11-27T06:00:00Z","exclusive":true,"hostname":"win-laptop"}`)
				case strings.Contains(joined, "unlock"):
					mustWrite(t, spec.Stdout, "successfully removed 1 locks\n")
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

	t.Run("restic unlock error returns non-zero without pushing unlocked count", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		metrics := &recordingMetrics{}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				joined := strings.Join(spec.Args, " ")
				switch {
				case strings.Contains(joined, "list locks"):
					mustWrite(t, spec.Stdout, "bbbb2222\n")
				case strings.Contains(joined, "cat lock -- bbbb2222"):
					mustWrite(t, spec.Stdout, `{"time":"2026-11-27T06:00:00Z","exclusive":true,"hostname":"stale-host"}`)
				case strings.Contains(joined, "unlock"):
					return 2, errors.New("unlock denied")
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Metrics: metrics, Runner: sr, Now: func() time.Time { return now }})
		code, err := svc.UnlockStale(context.Background())
		if code != 2 || err == nil || !strings.Contains(err.Error(), "unlock denied") {
			t.Fatalf("expected unlock exit 2 error, got code=%d err=%v", code, err)
		}
		if unlocked := metrics.find("restic_stale_locks_unlocked"); len(unlocked) != 0 {
			t.Fatalf("expected no restic_stale_locks_unlocked metric on unlock failure, got %+v", unlocked)
		}
	})

	t.Run("context cancel mid-inspection stops before remaining locks and unlock", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		ctx, cancel := context.WithCancel(context.Background())
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				joined := strings.Join(spec.Args, " ")
				switch {
				case strings.Contains(joined, "list locks"):
					mustWrite(t, spec.Stdout, "aaaa1111\nbbbb2222\n")
				case strings.Contains(joined, "cat lock -- aaaa1111"):
					cancel()
					return 1, context.Canceled
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Runner: sr, Now: func() time.Time { return now }})
		code, err := svc.UnlockStale(ctx)
		if code != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled exit 1, got code=%d err=%v", code, err)
		}
		if events := sr.snapshotEvents(); len(events) != 2 {
			t.Fatalf("expected stop after first lock inspection, got %v", events)
		}
	})

	t.Run("all locks failing to inspect returns error", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				joined := strings.Join(spec.Args, " ")
				if strings.Contains(joined, "list locks") {
					mustWrite(t, spec.Stdout, "aaaa1111\n")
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

	t.Run("ListLockIDs error propagates", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		sr := &scriptedRunner{
			fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
				return 1, errors.New("list locks failed")
			},
		}
		svc := NewService(Dependencies{Config: cfg, Runner: sr, Now: func() time.Time { return now }})
		if code, err := svc.UnlockStale(context.Background()); code != 1 || err == nil || !strings.Contains(err.Error(), "list locks failed") {
			t.Fatalf("expected list locks error, got code=%d err=%v", code, err)
		}
	})
}

func TestResticPassthroughRealExecRunner(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because this test runs a POSIX shell stub.
		t.Skip("POSIX shell stub test is Unix-specific")
	}

	cfg, dir := newTestConfig(t)
	stubPath := filepath.Join(dir, "stub-restic.sh")
	writeExecutableScript(t, stubPath, `#!/bin/sh
printf 'REPO=%s\n' "$RESTIC_REPOSITORY"
printf 'PASSFILE=%s\n' "$RESTIC_PASSWORD_FILE"
printf 'ARGS=%s\n' "$*"
printf 'STDIN='
cat
printf '\n'
printf 'stderr-marker\n' >&2
if [ "$1" = "fail-exit-3" ]; then
  exit 3
fi
`)
	cfg.Repository.ResticBinary = stubPath

	svc := NewService(Dependencies{
		Config: cfg,
		Runner: runner.ExecRunner{},
	})

	var out, errBuf bytes.Buffer
	code, err := svc.ResticPassthrough(context.Background(), []string{"snapshots", "--compact"}, strings.NewReader("in-payload"), &out, &errBuf)
	if code != 0 || err != nil {
		t.Fatalf("ResticPassthrough failed: code=%d err=%v stderr=%q", code, err, errBuf.String())
	}
	gotOut := out.String()
	for _, want := range []string{
		"REPO=" + cfg.Repository.URI,
		"PASSFILE=" + cfg.Repository.PasswordFile,
		"ARGS=snapshots --compact",
		"STDIN=in-payload",
	} {
		if !strings.Contains(gotOut, want) {
			t.Fatalf("expected %q in stdout, got %q", want, gotOut)
		}
	}
	if strings.Contains(gotOut, "secret-pass") {
		t.Fatalf("password secret must not leak into argv or stdout: %q", gotOut)
	}
	if !strings.Contains(errBuf.String(), "stderr-marker") {
		t.Fatalf("expected stderr streaming, got %q", errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code, err = svc.ResticPassthrough(context.Background(), []string{"fail-exit-3"}, nil, &out, &errBuf)
	if code != 3 || err == nil {
		t.Fatalf("expected exit 3 error propagation, got code=%d err=%v", code, err)
	}
}

func TestRunWrappedStreamCloseLockReleaseAndMetricsTimeout(t *testing.T) {
	t.Run("stream close error and metrics timeout", func(t *testing.T) {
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
	})

	t.Run("lock release failure updates exit code and restic_status metric", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		metrics := &recordingMetrics{}
		var consoleErr bytes.Buffer
		locker := &scriptedLocker{
			acquireFn: func(_ context.Context, name string, _ time.Duration, _ bool) (lock.ReleaseFunc, error) {
				if name == "forget" {
					return func() error { return errors.New("flock unlock failed") }, nil
				}
				return func() error { return nil }, nil
			},
		}
		svc := NewService(Dependencies{
			Config:     cfg,
			Locker:     locker,
			Metrics:    metrics,
			Runner:     &scriptedRunner{fn: func(_ context.Context, _ runner.CommandSpec) (int, error) { return 0, nil }},
			ConsoleErr: &consoleErr,
		})
		code, err := svc.Forget(context.Background())
		if code != 1 || err == nil || !strings.Contains(err.Error(), "flock unlock failed") {
			t.Fatalf("expected lock release failure exit 1, got code=%d err=%v", code, err)
		}
		if statuses := metrics.findOp("restic_status", "forget"); len(statuses) != 1 || statuses[0].value != 1 {
			t.Fatalf("expected restic_status=1 after lock release failure, got %+v", statuses)
		}
	})
}

func TestServiceRealExecRunnerEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because this test runs POSIX shell stubs.
		t.Skip("POSIX shell end-to-end test is Unix-specific")
	}

	cfg, dir := newTestConfig(t)
	cfg.Repository.AutoUpdate = false

	traceFile := filepath.Join(dir, "trace.log")
	resticStub := filepath.Join(dir, "restic-stub.sh")
	writeExecutableScript(t, resticStub, `#!/bin/sh
printf 'restic:%s\n' "$1" >> "`+traceFile+`"
if [ "$1" = "version" ]; then
  printf 'restic 0.17.3 compiled with go1.23.3 on linux/amd64\n'
  exit 0
fi
printf 'restic ran %s repo=%s\n' "$*" "$RESTIC_REPOSITORY"
`)

	rcloneStub := filepath.Join(dir, "rclone-stub.sh")
	writeExecutableScript(t, rcloneStub, `#!/bin/sh
printf 'rclone:%s\n' "$1" >> "`+traceFile+`"
printf 'rclone synced %s\n' "$*"
`)

	preHookScript := filepath.Join(dir, "pre-hook.sh")
	writeExecutableScript(t, preHookScript, `#!/bin/sh
printf 'hook:pre\n' >> "`+traceFile+`"
printf 'pre-hook ran\n'
`)

	postHookScript := filepath.Join(dir, "post-hook.sh")
	writeExecutableScript(t, postHookScript, `#!/bin/sh
printf 'hook:post\n' >> "`+traceFile+`"
printf 'post-hook ran\n'
`)

	repoDir := filepath.Join(dir, "repo-tree")
	if err := os.MkdirAll(filepath.Join(repoDir, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "data", "pack1"), []byte("pack"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg.Repository.ResticBinary = resticStub
	cfg.Hooks.Pre = []config.CustomHookConfig{{Name: "pre", Command: preHookScript}}
	cfg.Hooks.Post = []config.CustomHookConfig{{Name: "post", Command: postHookScript}}
	cfg.Backup.PostChown = config.ChownConfig{
		Enabled: true,
		Path:    repoDir,
		UID:     config.IntPtr(os.Getuid()),
		GID:     config.IntPtr(os.Getgid()),
	}
	cfg.Maintenance.Chown = cfg.Backup.PostChown
	cfg.Mirrors = map[string]config.MirrorConfig{
		"offsite": {
			Enabled:     true,
			Type:        "rclone",
			Binary:      rcloneStub,
			Source:      "local:repo",
			Destination: "offsite:repo",
		},
	}

	// Include a real SQLite DB hook when sqlite3 is installed.
	sqliteBackupDir := filepath.Join(dir, "sqlite-bak")
	hasSQLite := false
	if sqliteBin, err := exec.LookPath("sqlite3"); err == nil {
		hasSQLite = true
		sourceDB := filepath.Join(dir, "app.db")
		cmd := exec.Command(sqliteBin, sourceDB, "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT); INSERT INTO t(v) VALUES('ok');")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("create test sqlite db: %v (%s)", err, string(out))
		}
		cfg.Hooks.SQLite = []config.SQLiteHookConfig{
			{
				Name:          "app",
				SourceDB:      sourceDB,
				BackupDir:     sqliteBackupDir,
				FilePrefix:    "app_",
				FileSuffix:    ".db",
				RetentionDays: config.IntPtr(7),
				SQLiteBinary:  sqliteBin,
			},
		}
	}

	locker := lock.NewFileLocker(cfg.Runtime.LockDir)
	metrics := &recordingMetrics{}
	var consoleOut, consoleErr bytes.Buffer

	svc := NewService(Dependencies{
		Config:     cfg,
		Locker:     locker,
		Metrics:    metrics,
		Runner:     runner.ExecRunner{},
		Chown:      ChownRecursive,
		NewStreams: runner.NewStreamOutputs,
		ConsoleOut: &consoleOut,
		ConsoleErr: &consoleErr,
	})

	if code, err := svc.Backup(context.Background(), ""); code != 0 || err != nil {
		t.Fatalf("real Backup failed: code=%d err=%v stderr=%q", code, err, consoleErr.String())
	}
	if code, err := svc.Forget(context.Background()); code != 0 || err != nil {
		t.Fatalf("real Forget failed: code=%d err=%v stderr=%q", code, err, consoleErr.String())
	}
	if code, err := svc.Check(context.Background(), 1, 7, nil); code != 0 || err != nil {
		t.Fatalf("real Check failed: code=%d err=%v stderr=%q", code, err, consoleErr.String())
	}

	// Clear trace and run full Daily end-to-end.
	if err := os.WriteFile(traceFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, err := svc.Daily(context.Background()); code != 0 || err != nil {
		t.Fatalf("real Daily failed: code=%d err=%v stderr=%q", code, err, consoleErr.String())
	}

	traceBytes, err := os.ReadFile(traceFile)
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(traceBytes)), "\n")
	if len(lines) != 7 {
		t.Fatalf("expected 7 traced commands in Daily, got %v", lines)
	}
	// First 5 steps are strictly ordered: version, pre-hook, backup, post-hook, forget.
	wantPrefix := []string{"restic:version", "hook:pre", "restic:backup", "hook:post", "restic:forget"}
	if strings.Join(lines[:5], "|") != strings.Join(wantPrefix, "|") {
		t.Fatalf("unexpected Daily sequential prefix: got %v want %v", lines[:5], wantPrefix)
	}
	tail := append([]string(nil), lines[5:]...)
	sort.Strings(tail)
	if strings.Join(tail, "|") != "rclone:sync|restic:check" {
		t.Fatalf("unexpected Daily parallel tail: got %v", tail)
	}

	// Verify real log files contain real subprocess and chown output.
	backupLog, err := os.ReadFile(filepath.Join(cfg.Runtime.LogDir, "backup_stdout.log"))
	if err != nil || !strings.Contains(string(backupLog), "pre-hook ran") || !strings.Contains(string(backupLog), "[chown] updated ownership") {
		t.Fatalf("unexpected backup_stdout.log: err=%v content=%q", err, string(backupLog))
	}
	forgetLog, err := os.ReadFile(filepath.Join(cfg.Runtime.LogDir, "forget_stdout.log"))
	if err != nil || !strings.Contains(string(forgetLog), "[chown] updated ownership") {
		t.Fatalf("unexpected forget_stdout.log: err=%v content=%q", err, string(forgetLog))
	}

	if hasSQLite {
		entries, err := os.ReadDir(sqliteBackupDir)
		if err != nil || len(entries) == 0 {
			t.Fatalf("expected real SQLite backup file in %q, err=%v entries=%v", sqliteBackupDir, err, entries)
		}
	}

	// Verify daily telemetry was emitted with status=0.
	if statuses := metrics.findOp("restic_status", dailyLock); len(statuses) != 1 || statuses[0].value != 0 {
		t.Fatalf("expected daily restic_status=0, got %+v", statuses)
	}

	// Verify locks were cleanly released.
	for _, name := range []string{dailyLock, repoMaintenanceLock, "backup", "forget"} {
		rel, err := locker.Acquire(context.Background(), name, 0)
		if err != nil {
			t.Fatalf("lock %q was not released after Daily: %v", name, err)
		}
		if err := rel(); err != nil {
			t.Fatalf("release lock %q: %v", name, err)
		}
	}
}

func TestOpsVersionMetricExport(t *testing.T) {
	t.Run("exports restic_ops_version_info for wrapped operations and daily", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Maintenance.Check.SubsetCount = 7
		metrics := &recordingMetrics{}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 && spec.Args[0] == "version" {
					mustWrite(t, spec.Stdout, "restic 0.17.3 compiled with go1.24\n")
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{
			Config:  cfg,
			Version: "2026.12.03_0",
			Metrics: metrics,
			Runner:  sr,
			Now:     func() time.Time { return time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC) },
		})

		code, err := svc.Daily(context.Background())
		if code != 0 || err != nil {
			t.Fatalf("Daily failed: code=%d err=%v", code, err)
		}

		for _, op := range []string{dailyLock, "backup", "forget", "check_4_of_7"} {
			got := metrics.findOp("restic_ops_version_info", op)
			if len(got) != 1 || got[0].value != 1 || got[0].labels["version"] != "2026.12.03_0" {
				t.Fatalf("unexpected restic_ops_version_info for %s: %+v", op, got)
			}
		}
	})

	t.Run("omits restic_ops_version_info when version is blank", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		metrics := &recordingMetrics{}
		svc := NewService(Dependencies{
			Config:  cfg,
			Version: "   ",
			Metrics: metrics,
			Runner: &scriptedRunner{
				fn: func(context.Context, runner.CommandSpec) (int, error) { return 0, nil },
			},
		})

		code, err := svc.Forget(context.Background())
		if code != 0 || err != nil {
			t.Fatalf("Forget failed: code=%d err=%v", code, err)
		}
		if got := metrics.find("restic_ops_version_info"); len(got) != 0 {
			t.Fatalf("expected no restic_ops_version_info when version is blank, got %+v", got)
		}
	})
}

func TestObservabilityMetrics(t *testing.T) {
	t.Run("backup exports duration, last_success_timestamp, hook_status, and backup summary metrics", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Hooks.Pre = []config.CustomHookConfig{{Name: "pre-ok", Command: "fake-pre"}}
		cfg.Hooks.Post = []config.CustomHookConfig{{Name: "post-ok", Command: "fake-post"}}

		metrics := &recordingMetrics{}
		baseTime := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
		currentTime := baseTime
		nowFn := func() time.Time { return currentTime }

		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 {
					switch spec.Args[0] {
					case "version":
						mustWrite(t, spec.Stdout, "restic 0.17.3\n")
					case "backup":
						mustWrite(t, spec.Stdout, "Files: 5 new, 2 changed, 100 unmodified\nAdded to the repository: 1.000 MiB (512.000 KiB stored)\nprocessed 107 files, 2.000 MiB in 0:42\n")
						currentTime = baseTime.Add(42 * time.Second)
					}
				}
				return 0, nil
			},
		}

		svc := NewService(Dependencies{
			Config:  cfg,
			Metrics: metrics,
			Runner:  sr,
			Now:     nowFn,
		})
		if code, err := svc.Backup(context.Background(), ""); code != 0 || err != nil {
			t.Fatalf("Backup failed: code=%d err=%v", code, err)
		}

		if dur := metrics.findOp("restic_duration_seconds", "backup"); len(dur) != 1 || dur[0].value != 42 {
			t.Fatalf("unexpected restic_duration_seconds: %+v", dur)
		}
		if maxAge := metrics.findOp("restic_expected_max_age_seconds", "backup"); len(maxAge) != 1 || maxAge[0].value != (26*time.Hour).Seconds() {
			t.Fatalf("unexpected restic_expected_max_age_seconds: %+v", maxAge)
		}
		if okTS := metrics.findOp("restic_last_success_timestamp", "backup"); len(okTS) != 1 || okTS[0].value != float64(baseTime.Add(42*time.Second).Unix()) {
			t.Fatalf("unexpected restic_last_success_timestamp: %+v", okTS)
		}
		hookSamples := metrics.findOp("restic_hook_status", "backup")
		if len(hookSamples) != 2 {
			t.Fatalf("expected pre and post restic_hook_status, got %+v", hookSamples)
		}
		for _, hs := range hookSamples {
			if hs.value != 0 || (hs.labels["phase"] != "pre" && hs.labels["phase"] != "post") {
				t.Fatalf("unexpected restic_hook_status sample: %+v", hs)
			}
		}
		wantBackupMetrics := map[string]float64{
			"restic_backup_bytes_added":   1048576,
			"restic_backup_bytes_total":   2097152,
			"restic_backup_files_new":     5,
			"restic_backup_files_changed": 2,
			"restic_backup_files_total":   107,
		}
		for name, wantVal := range wantBackupMetrics {
			got := metrics.findOp(name, "backup")
			if len(got) != 1 || got[0].value != wantVal {
				t.Fatalf("%s got %+v want %v", name, got, wantVal)
			}
		}
	})

	t.Run("failed post-hook emits hook_status=1 and omits last_success_timestamp", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Hooks.Pre = []config.CustomHookConfig{{Name: "pre-ok", Command: "fake-pre"}}
		cfg.Hooks.Post = []config.CustomHookConfig{{Name: "post-fail", Command: "fake-post"}}

		metrics := &recordingMetrics{}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-post" {
					return 1, errors.New("post boom")
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Metrics: metrics, Runner: sr})
		code, err := svc.Backup(context.Background(), "")
		if code != 1 || err == nil {
			t.Fatalf("expected post-hook failure, got code=%d err=%v", code, err)
		}
		if okTS := metrics.findOp("restic_last_success_timestamp", "backup"); len(okTS) != 0 {
			t.Fatalf("failed backup must not push restic_last_success_timestamp, got %+v", okTS)
		}
		hookSamples := metrics.findOp("restic_hook_status", "backup")
		if len(hookSamples) != 2 {
			t.Fatalf("expected pre and post restic_hook_status, got %+v", hookSamples)
		}
		var sawPreOK, sawPostFail bool
		for _, hs := range hookSamples {
			if hs.labels["phase"] == "pre" && hs.value == 0 {
				sawPreOK = true
			}
			if hs.labels["phase"] == "post" && hs.value == 1 {
				sawPostFail = true
			}
		}
		if !sawPreOK || !sawPostFail {
			t.Fatalf("expected pre=0 and post=1, got %+v", hookSamples)
		}
	})
}
