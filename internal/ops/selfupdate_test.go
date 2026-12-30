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
	"testing"
	"time"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/lock"
	"github.com/neoautomata/restic-ops/internal/selfupdate"
)

func TestEnsureSelfUpdateCooldownAndErrorHandling(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("self-update via install.sh is Unix-only")
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	logDir := filepath.Join(dir, "logs")
	if err := os.MkdirAll(logDir, 0o750); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	baseCfg := func() *config.Config {
		return &config.Config{
			Runtime: config.RuntimeConfig{
				LogDir:      logDir,
				LockDir:     filepath.Join(dir, "locks"),
				LockTimeout: config.Duration{Duration: 5 * time.Second},
			},
			Tools: config.ToolsConfig{
				UpdateInterval: config.Duration{Duration: 24 * time.Hour},
			},
		}
	}

	t.Run("skips silently when self-update.toml is absent", func(t *testing.T) {
		called := 0
		svc := NewService(Dependencies{
			Config:     baseCfg(),
			ConfigPath: cfgPath,
			Locker:     lock.NewFileLocker(filepath.Join(dir, "locks")),
			Now:        clock,
			SelfUpdateRun: func(context.Context, *selfupdate.Metadata, selfupdate.Options, io.Writer, io.Writer) (selfupdate.Result, error) {
				called++
				return selfupdate.Result{}, nil
			},
		})
		var out, errBuf bytes.Buffer
		if err := svc.ensureSelfUpdate(context.Background(), "backup", &out, &errBuf); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if called != 0 || errBuf.Len() != 0 {
			t.Fatalf("expected silent skip, called=%d err=%q", called, errBuf.String())
		}
	})

	metaPath := selfupdate.MetadataPath(cfgPath)
	if err := os.WriteFile(metaPath, []byte("repo_dir = \"/opt/restic-ops\"\nsystemd = \"none\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("skips when tools.auto_update is false", func(t *testing.T) {
		cfg := baseCfg()
		disabled := false
		cfg.Tools.AutoUpdate = &disabled
		called := 0
		svc := NewService(Dependencies{
			Config:     cfg,
			ConfigPath: cfgPath,
			Locker:     lock.NewFileLocker(filepath.Join(dir, "locks")),
			Now:        clock,
			SelfUpdateRun: func(context.Context, *selfupdate.Metadata, selfupdate.Options, io.Writer, io.Writer) (selfupdate.Result, error) {
				called++
				return selfupdate.Result{}, nil
			},
		})
		var out, errBuf bytes.Buffer
		if err := svc.ensureSelfUpdate(context.Background(), "backup", &out, &errBuf); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if called != 0 {
			t.Fatalf("expected auto_update=false to skip, called=%d", called)
		}
	})

	t.Run("updates once and respects 24h cooldown", func(t *testing.T) {
		metrics := &recordingMetrics{}
		called := 0
		svc := NewService(Dependencies{
			Config:     baseCfg(),
			ConfigPath: cfgPath,
			Locker:     lock.NewFileLocker(filepath.Join(dir, "locks")),
			Metrics:    metrics,
			Now:        clock,
			SelfUpdateRun: func(context.Context, *selfupdate.Metadata, selfupdate.Options, io.Writer, io.Writer) (selfupdate.Result, error) {
				called++
				return selfupdate.Result{
					VCS:         "jj",
					BeforeRev:   "1111111",
					AfterRev:    "2222222",
					Changed:     true,
					Reinstalled: true,
				}, nil
			},
		})
		var out, errBuf bytes.Buffer
		if err := svc.ensureSelfUpdate(context.Background(), "backup", &out, &errBuf); err != nil {
			t.Fatalf("first ensureSelfUpdate failed: %v", err)
		}
		if called != 1 {
			t.Fatalf("called = %d, want 1", called)
		}
		if !strings.Contains(out.String(), "updated restic-ops from 1111111 to 2222222 via jj") {
			t.Fatalf("unexpected stdout: %q", out.String())
		}
		if got := metrics.find("restic_tool_update_status"); len(got) != 1 || got[0].value != 0 || got[0].labels["tool"] != "restic-ops" {
			t.Fatalf("unexpected metrics: %+v", got)
		}

		// Within 24h cooldown: must skip.
		now = now.Add(12 * time.Hour)
		if err := svc.ensureSelfUpdate(context.Background(), "backup", &out, &errBuf); err != nil {
			t.Fatalf("second ensureSelfUpdate failed: %v", err)
		}
		if called != 1 {
			t.Fatalf("expected cooldown skip, called = %d", called)
		}

		// After 24h cooldown: must check again.
		now = now.Add(13 * time.Hour)
		if err := svc.ensureSelfUpdate(context.Background(), "backup", &out, &errBuf); err != nil {
			t.Fatalf("third ensureSelfUpdate failed: %v", err)
		}
		if called != 2 {
			t.Fatalf("expected check after cooldown, called = %d", called)
		}
	})

	t.Run("error handling respects tools.fail_on_error", func(t *testing.T) {
		now = now.Add(48 * time.Hour)
		metrics := &recordingMetrics{}
		cfg := baseCfg()
		cfg.Tools.FailOnError = false

		svc := NewService(Dependencies{
			Config:     cfg,
			ConfigPath: cfgPath,
			Locker:     lock.NewFileLocker(filepath.Join(dir, "locks")),
			Metrics:    metrics,
			Now:        clock,
			SelfUpdateRun: func(context.Context, *selfupdate.Metadata, selfupdate.Options, io.Writer, io.Writer) (selfupdate.Result, error) {
				return selfupdate.Result{}, errors.New("network unreachable")
			},
		})
		var out, errBuf bytes.Buffer
		if err := svc.ensureSelfUpdate(context.Background(), "backup", &out, &errBuf); err != nil {
			t.Fatalf("expected best-effort continue when fail_on_error=false, got %v", err)
		}
		if !strings.Contains(errBuf.String(), "auto-update restic-ops failed") {
			t.Fatalf("expected error log on stderr, got %q", errBuf.String())
		}
		if got := metrics.find("restic_tool_update_status"); len(got) != 1 || got[0].value != 1 || got[0].labels["tool"] != "restic-ops" {
			t.Fatalf("unexpected error metrics: %+v", got)
		}

		cfg.Tools.FailOnError = true
		if err := svc.ensureSelfUpdate(context.Background(), "backup", &out, &errBuf); err == nil {
			t.Fatal("expected error when fail_on_error=true")
		}
	})
}
