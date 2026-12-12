package mirror

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/runner"
)

type stubRunner struct {
	calls []runner.CommandSpec
	fn    func(call int, spec runner.CommandSpec) (int, error)
}

func (s *stubRunner) Run(_ context.Context, spec runner.CommandSpec) (int, error) {
	idx := len(s.calls)
	s.calls = append(s.calls, spec)
	if s.fn == nil {
		return 0, nil
	}
	return s.fn(idx, spec)
}

func writeExecutableScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBuildMirrorArgs(t *testing.T) {
	rcloneCfg := config.MirrorConfig{
		Type:         "rclone",
		ConfigFile:   "/etc/restic/secrets/rclone.conf",
		CACertFile:   "/etc/ssl/ca.pem",
		Source:       "local:restic",
		Destination:  "cloud:backups",
		Transfers:    32,
		DeleteDuring: true,
		FastList:     true,
		InsecureTLS:  false,
	}
	wantSync := []string{
		"sync", "-v",
		"--config=/etc/restic/secrets/rclone.conf",
		"--ca-cert=/etc/ssl/ca.pem",
		"--delete-during", "--fast-list",
		"--transfers", "32",
		"--", "local:restic", "cloud:backups",
	}
	if got := BuildRcloneSyncArgs(rcloneCfg); !reflect.DeepEqual(got, wantSync) {
		t.Fatalf("rclone sync got %v want %v", got, wantSync)
	}

	wantCleanup := []string{
		"cleanup", "-v",
		"--config=/etc/restic/secrets/rclone.conf",
		"--ca-cert=/etc/ssl/ca.pem",
		"--fast-list",
		"--", "cloud:backups",
	}
	if got := BuildRcloneCleanupArgs(rcloneCfg); !reflect.DeepEqual(got, wantCleanup) {
		t.Fatalf("rclone cleanup got %v want %v", got, wantCleanup)
	}

	rcloneInsecure := config.MirrorConfig{
		Type:        "rclone",
		Source:      "-local:restic",
		Destination: "-cloud:backups",
		InsecureTLS: true,
	}
	wantSyncInsecure := []string{"sync", "-v", "--no-check-certificate", "--", "-local:restic", "-cloud:backups"}
	if got := BuildRcloneSyncArgs(rcloneInsecure); !reflect.DeepEqual(got, wantSyncInsecure) {
		t.Fatalf("rclone insecure sync got %v want %v", got, wantSyncInsecure)
	}
	wantCleanupInsecure := []string{"cleanup", "-v", "--no-check-certificate", "--", "-cloud:backups"}
	if got := BuildRcloneCleanupArgs(rcloneInsecure); !reflect.DeepEqual(got, wantCleanupInsecure) {
		t.Fatalf("rclone insecure cleanup got %v want %v", got, wantCleanupInsecure)
	}

	rcloneWhitespace := config.MirrorConfig{
		Type:        "rclone",
		ConfigFile:  " \t ",
		CACertFile:  "   ",
		Source:      "local:restic",
		Destination: "cloud:backups",
		InsecureTLS: true,
	}
	wantSyncWhitespace := []string{"sync", "-v", "--no-check-certificate", "--", "local:restic", "cloud:backups"}
	if got := BuildRcloneSyncArgs(rcloneWhitespace); !reflect.DeepEqual(got, wantSyncWhitespace) {
		t.Fatalf("rclone whitespace sync got %v want %v", got, wantSyncWhitespace)
	}
	wantCleanupWhitespace := []string{"cleanup", "-v", "--no-check-certificate", "--", "cloud:backups"}
	if got := BuildRcloneCleanupArgs(rcloneWhitespace); !reflect.DeepEqual(got, wantCleanupWhitespace) {
		t.Fatalf("rclone whitespace cleanup got %v want %v", got, wantCleanupWhitespace)
	}

	rclonePadded := config.MirrorConfig{
		Type:        "rclone",
		ConfigFile:  "  /etc/restic/rclone.conf  ",
		CACertFile:  "  /etc/ssl/ca.pem  ",
		Source:      "local:restic",
		Destination: "cloud:backups",
	}
	wantSyncPadded := []string{"sync", "-v", "--config=/etc/restic/rclone.conf", "--ca-cert=/etc/ssl/ca.pem", "--", "local:restic", "cloud:backups"}
	if got := BuildRcloneSyncArgs(rclonePadded); !reflect.DeepEqual(got, wantSyncPadded) {
		t.Fatalf("rclone padded sync got %v want %v", got, wantSyncPadded)
	}
	wantCleanupPadded := []string{"cleanup", "-v", "--config=/etc/restic/rclone.conf", "--ca-cert=/etc/ssl/ca.pem", "--", "cloud:backups"}
	if got := BuildRcloneCleanupArgs(rclonePadded); !reflect.DeepEqual(got, wantCleanupPadded) {
		t.Fatalf("rclone padded cleanup got %v want %v", got, wantCleanupPadded)
	}

	mcCfg := config.MirrorConfig{
		Type:        "mc",
		Source:      "-local/restic",
		Destination: "-offsite/restic",
		Remove:      true,
		Overwrite:   true,
		InsecureTLS: true,
	}
	wantMC := []string{"mirror", "--insecure", "--remove", "--overwrite", "--", "-local/restic", "-offsite/restic"}
	if got := BuildMCMirrorArgs(mcCfg); !reflect.DeepEqual(got, wantMC) {
		t.Fatalf("mc mirror got %v want %v", got, wantMC)
	}
}

func TestDefaultSleep(t *testing.T) {
	if err := DefaultSleep(context.Background(), 0); err != nil {
		t.Fatalf("zero delay with active context failed: %v", err)
	}
	if err := DefaultSleep(context.Background(), -5*time.Millisecond); err != nil {
		t.Fatalf("negative delay with active context failed: %v", err)
	}
	if err := DefaultSleep(context.Background(), time.Millisecond); err != nil {
		t.Fatalf("short delay failed: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := DefaultSleep(canceledCtx, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("zero delay with canceled context got %v want context.Canceled", err)
	}

	ctx, cancelLater := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancelLater()
	if err := DefaultSleep(ctx, time.Minute); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("active sleep cancel got %v want context.DeadlineExceeded", err)
	}
}

func TestRunValidationAndNilWriters(t *testing.T) {
	if code, err := Run(context.Background(), nil, config.MirrorConfig{
		Type:        "rclone",
		Binary:      "rclone",
		Source:      "a",
		Destination: "b",
	}, nil, nil, nil); code != 1 || err == nil {
		t.Fatalf("expected error on nil runner, got code=%d err=%v", code, err)
	}

	validationTests := []struct {
		name    string
		cfg     config.MirrorConfig
		wantSub string
	}{
		{
			name:    "empty binary",
			cfg:     config.MirrorConfig{Type: "rclone", Binary: "", Source: "a", Destination: "b"},
			wantSub: "binary",
		},
		{
			name:    "whitespace binary",
			cfg:     config.MirrorConfig{Type: "mc", Binary: "   ", Source: "a", Destination: "b"},
			wantSub: "binary",
		},
		{
			name:    "empty source",
			cfg:     config.MirrorConfig{Type: "rclone", Binary: "rclone", Source: "", Destination: "b"},
			wantSub: "source",
		},
		{
			name:    "whitespace source",
			cfg:     config.MirrorConfig{Type: "mc", Binary: "mc", Source: "\t", Destination: "b"},
			wantSub: "source",
		},
		{
			name:    "empty destination",
			cfg:     config.MirrorConfig{Type: "rclone", Binary: "rclone", Source: "a", Destination: ""},
			wantSub: "destination",
		},
		{
			name:    "whitespace destination",
			cfg:     config.MirrorConfig{Type: "mc", Binary: "mc", Source: "a", Destination: " \n "},
			wantSub: "destination",
		},
		{
			name:    "unsupported type",
			cfg:     config.MirrorConfig{Type: "unknown", Binary: "bin", Source: "a", Destination: "b"},
			wantSub: "unsupported mirror type",
		},
		{
			name: "rclone rejects contradictory ca_cert_file and insecure_tls",
			cfg: config.MirrorConfig{
				Type:        "rclone",
				Binary:      "rclone",
				Source:      "a",
				Destination: "b",
				CACertFile:  "/etc/ssl/ca.pem",
				InsecureTLS: true,
			},
			wantSub: "insecure_tls",
		},
		{
			name: "rclone rejects padded ca_cert_file with insecure_tls",
			cfg: config.MirrorConfig{
				Type:        "rclone",
				Binary:      "rclone",
				Source:      "a",
				Destination: "b",
				CACertFile:  "  /etc/ssl/ca.pem  ",
				InsecureTLS: true,
			},
			wantSub: "ca_cert_file",
		},
		{
			name: "mc rejects ca_cert_file",
			cfg: config.MirrorConfig{
				Type:        "mc",
				Binary:      "mc",
				Source:      "a",
				Destination: "b",
				CACertFile:  "/etc/ssl/ca.pem",
			},
			wantSub: "ca_cert_file",
		},
		{
			name: "mc rejects config_file",
			cfg: config.MirrorConfig{
				Type:        "mc",
				Binary:      "mc",
				Source:      "a",
				Destination: "b",
				ConfigFile:  "/etc/restic/mc.conf",
			},
			wantSub: "config_file",
		},
	}

	for _, tc := range validationTests {
		t.Run(tc.name, func(t *testing.T) {
			sr := &stubRunner{}
			code, err := Run(context.Background(), sr, tc.cfg, nil, nil, nil)
			if code != 1 || err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("got code=%d err=%v, want code=1 error containing %q", code, err, tc.wantSub)
			}
			if len(sr.calls) != 0 {
				t.Fatalf("runner must not execute on validation failure, got %d calls", len(sr.calls))
			}
		})
	}

	// Nil stdout/stderr must default to io.Discard without panicking.
	sr := &stubRunner{}
	code, err := Run(context.Background(), sr, config.MirrorConfig{
		Type:        "mc",
		Binary:      "mc",
		Source:      "a",
		Destination: "b",
		MaxAttempts: 1,
	}, nil, nil, nil)
	if code != 0 || err != nil {
		t.Fatalf("mc with nil writers failed: code=%d err=%v", code, err)
	}
	if sr.calls[0].Stdout == nil || sr.calls[0].Stderr == nil {
		t.Fatalf("expected non-nil default writers on CommandSpec")
	}
}

func TestRunRcloneSyncAndCleanup(t *testing.T) {
	baseCfg := config.MirrorConfig{
		Type:        "rclone",
		Binary:      "rclone",
		Source:      "local:restic",
		Destination: "cloud:restic",
		Cleanup:     true,
	}

	t.Run("cleanup false runs sync only", func(t *testing.T) {
		cfg := baseCfg
		cfg.Cleanup = false
		sr := &stubRunner{}
		code, err := Run(context.Background(), sr, cfg, nil, &bytes.Buffer{}, &bytes.Buffer{})
		if code != 0 || err != nil {
			t.Fatalf("expected success, got code=%d err=%v", code, err)
		}
		if len(sr.calls) != 1 || sr.calls[0].Args[0] != "sync" {
			t.Fatalf("expected single sync call, got calls=%+v", sr.calls)
		}
	})

	t.Run("sync failure skips destructive cleanup", func(t *testing.T) {
		sr := &stubRunner{
			fn: func(call int, _ runner.CommandSpec) (int, error) {
				return 3, errors.New("sync transient error")
			},
		}
		code, err := Run(context.Background(), sr, baseCfg, nil, &bytes.Buffer{}, &bytes.Buffer{})
		if code != 3 || err == nil {
			t.Fatalf("expected sync exit code 3 and error, got code=%d err=%v", code, err)
		}
		if len(sr.calls) != 1 || sr.calls[0].Args[0] != "sync" {
			t.Fatalf("cleanup must not run after failed sync, got calls=%+v", sr.calls)
		}
	})

	t.Run("sync non-zero without error synthesizes error and skips cleanup", func(t *testing.T) {
		sr := &stubRunner{
			fn: func(_ int, _ runner.CommandSpec) (int, error) {
				return 4, nil
			},
		}
		code, err := Run(context.Background(), sr, baseCfg, nil, nil, nil)
		if code != 4 || err == nil || !strings.Contains(err.Error(), "code 4") {
			t.Fatalf("expected synthesized error with code 4, got code=%d err=%v", code, err)
		}
		if len(sr.calls) != 1 {
			t.Fatalf("cleanup must not run after non-zero sync, got %d calls", len(sr.calls))
		}
	})

	t.Run("sync ok runs cleanup ok", func(t *testing.T) {
		sr := &stubRunner{}
		code, err := Run(context.Background(), sr, baseCfg, nil, &bytes.Buffer{}, &bytes.Buffer{})
		if code != 0 || err != nil {
			t.Fatalf("expected success, got code=%d err=%v", code, err)
		}
		if len(sr.calls) != 2 || sr.calls[0].Args[0] != "sync" || sr.calls[1].Args[0] != "cleanup" {
			t.Fatalf("expected sync then cleanup, got calls=%+v", sr.calls)
		}
	})

	t.Run("sync ok and cleanup fails returns cleanup error", func(t *testing.T) {
		sr := &stubRunner{
			fn: func(call int, _ runner.CommandSpec) (int, error) {
				if call == 1 {
					return 5, errors.New("quota error")
				}
				return 0, nil
			},
		}
		var stderr bytes.Buffer
		code, err := Run(context.Background(), sr, baseCfg, nil, &bytes.Buffer{}, &stderr)
		if code != 5 || err == nil || !strings.Contains(err.Error(), "rclone cleanup failed") {
			t.Fatalf("expected cleanup failure exit 5, got code=%d err=%v", code, err)
		}
		if !strings.Contains(stderr.String(), "cleanup failed") {
			t.Fatalf("expected stderr log, got %q", stderr.String())
		}
	})

	t.Run("sync ok and cleanup non-zero without error synthesizes error", func(t *testing.T) {
		sr := &stubRunner{
			fn: func(call int, _ runner.CommandSpec) (int, error) {
				if call == 1 {
					return 6, nil
				}
				return 0, nil
			},
		}
		code, err := Run(context.Background(), sr, baseCfg, nil, nil, nil)
		if code != 6 || err == nil {
			t.Fatalf("expected cleanup code 6 and error, got code=%d err=%v", code, err)
		}
	})

	t.Run("canceled context before sync skips execution", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		sr := &stubRunner{}
		code, err := Run(ctx, sr, baseCfg, nil, nil, nil)
		if code != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got code=%d err=%v", code, err)
		}
		if len(sr.calls) != 0 {
			t.Fatalf("expected 0 calls on canceled context, got %d", len(sr.calls))
		}
	})

	t.Run("canceled context after sync skips cleanup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		sr := &stubRunner{
			fn: func(_ int, _ runner.CommandSpec) (int, error) {
				cancel()
				return 0, nil
			},
		}
		code, err := Run(ctx, sr, baseCfg, nil, nil, nil)
		if code != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got code=%d err=%v", code, err)
		}
		if len(sr.calls) != 1 {
			t.Fatalf("expected cleanup to be skipped after cancel, got %d calls", len(sr.calls))
		}
	})

	t.Run("whitespace-only ca_cert_file and config_file work with insecure_tls", func(t *testing.T) {
		cfg := baseCfg
		cfg.ConfigFile = "  \t "
		cfg.CACertFile = "   "
		cfg.InsecureTLS = true
		sr := &stubRunner{}
		code, err := Run(context.Background(), sr, cfg, nil, nil, nil)
		if code != 0 || err != nil {
			t.Fatalf("expected success, got code=%d err=%v", code, err)
		}
		if len(sr.calls) != 2 {
			t.Fatalf("expected 2 calls, got %d", len(sr.calls))
		}
		for _, call := range sr.calls {
			for _, arg := range call.Args {
				if strings.HasPrefix(arg, "--ca-cert=") || strings.HasPrefix(arg, "--config=") {
					t.Fatalf("unexpected blank flag %q in args %v", arg, call.Args)
				}
			}
		}
	})
}

func TestRunMCRetries(t *testing.T) {
	baseCfg := config.MirrorConfig{
		Type:        "mc",
		Binary:      "mc",
		Source:      "local/restic",
		Destination: "offsite/restic",
		MaxAttempts: 5,
		RetryDelay:  config.Duration{Duration: 3 * time.Second},
	}

	t.Run("succeeds on third attempt and propagates RetryDelay", func(t *testing.T) {
		sr := &stubRunner{
			fn: func(call int, _ runner.CommandSpec) (int, error) {
				if call < 2 {
					return 1, errors.New("network blip")
				}
				return 0, nil
			},
		}
		var delays []time.Duration
		recordSleep := func(_ context.Context, d time.Duration) error {
			delays = append(delays, d)
			return nil
		}
		code, err := Run(context.Background(), sr, baseCfg, recordSleep, &bytes.Buffer{}, &bytes.Buffer{})
		if code != 0 || err != nil {
			t.Fatalf("expected success on 3rd attempt, got code=%d err=%v", code, err)
		}
		wantDelays := []time.Duration{3 * time.Second, 3 * time.Second}
		if len(sr.calls) != 3 || !reflect.DeepEqual(delays, wantDelays) {
			t.Fatalf("got calls=%d delays=%v, want calls=3 delays=%v", len(sr.calls), delays, wantDelays)
		}
	})

	t.Run("exhausts retries and propagates exact RetryDelay", func(t *testing.T) {
		sr := &stubRunner{
			fn: func(_ int, _ runner.CommandSpec) (int, error) {
				return 7, nil
			},
		}
		cfg := baseCfg
		cfg.MaxAttempts = 2
		cfg.RetryDelay = config.Duration{Duration: 1500 * time.Millisecond}
		var delays []time.Duration
		recordSleep := func(_ context.Context, d time.Duration) error {
			delays = append(delays, d)
			return nil
		}
		code, err := Run(context.Background(), sr, cfg, recordSleep, nil, nil)
		if code != 7 || err == nil || !strings.Contains(err.Error(), "code 7") {
			t.Fatalf("expected exit 7 and synthesized error, got code=%d err=%v", code, err)
		}
		wantDelays := []time.Duration{1500 * time.Millisecond}
		if len(sr.calls) != 2 || !reflect.DeepEqual(delays, wantDelays) {
			t.Fatalf("got calls=%d delays=%v, want calls=2 delays=%v", len(sr.calls), delays, wantDelays)
		}
	})

	t.Run("zero max attempts runs once and normalizes zero code on err", func(t *testing.T) {
		sr := &stubRunner{
			fn: func(_ int, _ runner.CommandSpec) (int, error) {
				return 0, errors.New("boom")
			},
		}
		cfg := baseCfg
		cfg.MaxAttempts = 0
		code, err := Run(context.Background(), sr, cfg, nil, nil, nil)
		if code != 1 || err == nil {
			t.Fatalf("expected code 1 and error, got code=%d err=%v", code, err)
		}
		if len(sr.calls) != 1 {
			t.Fatalf("expected 1 attempt, got %d", len(sr.calls))
		}
	})

	t.Run("canceled before first attempt skips execution", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		sr := &stubRunner{}
		code, err := Run(ctx, sr, baseCfg, nil, nil, nil)
		if code != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected code 1 and context.Canceled, got code=%d err=%v", code, err)
		}
		if len(sr.calls) != 0 {
			t.Fatalf("expected 0 calls, got %d", len(sr.calls))
		}
	})

	t.Run("canceled during zero-delay retry stops immediately", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		sr := &stubRunner{
			fn: func(_ int, _ runner.CommandSpec) (int, error) {
				cancel()
				return 2, errors.New("interrupted")
			},
		}
		cfg := baseCfg
		cfg.RetryDelay = config.Duration{Duration: 0}
		code, err := Run(ctx, sr, cfg, nil, nil, nil)
		if code != 2 || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected code 2 and context.Canceled, got code=%d err=%v", code, err)
		}
		if len(sr.calls) != 1 {
			t.Fatalf("expected 1 call before cancel, got %d", len(sr.calls))
		}
	})

	t.Run("canceled during real non-zero DefaultSleep retry delay", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
		defer cancel()
		sr := &stubRunner{
			fn: func(_ int, _ runner.CommandSpec) (int, error) {
				return 2, errors.New("transient failure")
			},
		}
		cfg := baseCfg
		cfg.MaxAttempts = 3
		cfg.RetryDelay = config.Duration{Duration: 10 * time.Second}

		start := time.Now()
		code, err := Run(ctx, sr, cfg, nil, nil, nil)
		elapsed := time.Since(start)
		if code != 2 || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected code 2 and context.DeadlineExceeded, got code=%d err=%v", code, err)
		}
		if len(sr.calls) != 1 {
			t.Fatalf("expected 1 call before cancel during sleep, got %d", len(sr.calls))
		}
		if elapsed > 2*time.Second {
			t.Fatalf("sleep cancellation took too long: %v", elapsed)
		}
	})

	t.Run("canceled context checked before next retry even if custom sleep returns nil", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		sr := &stubRunner{
			fn: func(_ int, _ runner.CommandSpec) (int, error) {
				cancel()
				return 3, errors.New("failed")
			},
		}
		var delays []time.Duration
		ignoringSleep := func(_ context.Context, d time.Duration) error {
			delays = append(delays, d)
			return nil
		}
		code, err := Run(ctx, sr, baseCfg, ignoringSleep, nil, nil)
		if code != 3 || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected code 3 and context.Canceled, got code=%d err=%v", code, err)
		}
		if len(sr.calls) != 1 || !reflect.DeepEqual(delays, []time.Duration{baseCfg.RetryDelay.Duration}) {
			t.Fatalf("got calls=%d delays=%v", len(sr.calls), delays)
		}
	})
}

func TestRunExecRunnerIntegration(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip this test on Windows because the shell stub requires POSIX /bin/sh.
		t.Skip("POSIX shell stub required")
	}

	t.Run("mc fails first attempt and succeeds second attempt with real subprocess", func(t *testing.T) {
		dir := t.TempDir()
		stateFile := filepath.Join(dir, "attempt")
		script := writeExecutableScript(t, dir, "fake-mc.sh", `#!/bin/sh
set -eu
if [ ! -f "`+stateFile+`" ]; then
  printf '1\n' > "`+stateFile+`"
  printf 'mc stdout fail: %s\n' "$*"
  printf 'mc stderr transient error\n' >&2
  exit 2
fi
printf 'mc stdout ok: %s\n' "$*"
printf 'mc stderr ok\n' >&2
`)

		var stdout, stderr bytes.Buffer
		cfg := config.MirrorConfig{
			Type:        "mc",
			Binary:      script,
			Source:      "local/repo",
			Destination: "offsite/repo",
			Remove:      true,
			MaxAttempts: 3,
			RetryDelay:  config.Duration{Duration: 5 * time.Millisecond},
		}

		code, err := Run(context.Background(), runner.ExecRunner{}, cfg, nil, &stdout, &stderr)
		if code != 0 || err != nil {
			t.Fatalf("expected success on retry, got code=%d err=%v stdout=%q stderr=%q", code, err, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "[mirror:mc] attempt 1 of 3") ||
			!strings.Contains(stdout.String(), "[mirror:mc] attempt 2 of 3") ||
			!strings.Contains(stdout.String(), "mc stdout ok: mirror --remove -- local/repo offsite/repo") {
			t.Fatalf("unexpected stdout: %q", stdout.String())
		}
		if !strings.Contains(stderr.String(), "mc stderr transient error") || !strings.Contains(stderr.String(), "mc stderr ok") {
			t.Fatalf("unexpected stderr: %q", stderr.String())
		}
	})

	t.Run("rclone sync and cleanup stream stdout and stderr", func(t *testing.T) {
		dir := t.TempDir()
		script := writeExecutableScript(t, dir, "fake-rclone.sh", `#!/bin/sh
set -eu
printf 'rclone out: %s\n' "$*"
printf 'rclone err: %s\n' "$1" >&2
`)

		var stdout, stderr bytes.Buffer
		cfg := config.MirrorConfig{
			Type:        "rclone",
			Binary:      script,
			Source:      "local:repo",
			Destination: "cloud:repo",
			Cleanup:     true,
		}
		code, err := Run(context.Background(), runner.ExecRunner{}, cfg, nil, &stdout, &stderr)
		if code != 0 || err != nil {
			t.Fatalf("expected rclone success, got code=%d err=%v", code, err)
		}
		if !strings.Contains(stdout.String(), "rclone out: sync -v -- local:repo cloud:repo") ||
			!strings.Contains(stdout.String(), "rclone out: cleanup -v -- cloud:repo") {
			t.Fatalf("unexpected stdout: %q", stdout.String())
		}
		if !strings.Contains(stderr.String(), "rclone err: sync") || !strings.Contains(stderr.String(), "rclone err: cleanup") {
			t.Fatalf("unexpected stderr: %q", stderr.String())
		}
	})

	t.Run("context cancellation stops real subprocess promptly", func(t *testing.T) {
		dir := t.TempDir()
		script := writeExecutableScript(t, dir, "slow-mirror.sh", `#!/bin/sh
sleep 30
`)

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		cfg := config.MirrorConfig{
			Type:        "rclone",
			Binary:      script,
			Source:      "local:repo",
			Destination: "cloud:repo",
		}
		start := time.Now()
		code, err := Run(ctx, runner.ExecRunner{WaitDelay: time.Second}, cfg, nil, &bytes.Buffer{}, &bytes.Buffer{})
		elapsed := time.Since(start)
		if code == 0 || err == nil {
			t.Fatalf("expected non-zero canceled error, got code=%d err=%v", code, err)
		}
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("expected context deadline exceeded, got ctx.Err()=%v", ctx.Err())
		}
		if elapsed > 3*time.Second {
			t.Fatalf("subprocess cancellation took too long: %v", elapsed)
		}
	})
}
