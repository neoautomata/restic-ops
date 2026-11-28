package mirror

import (
	"bytes"
	"context"
	"errors"
	"reflect"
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
	if err := DefaultSleep(context.Background(), time.Millisecond); err != nil {
		t.Fatalf("short delay failed: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := DefaultSleep(canceledCtx, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("zero delay with canceled context got %v want context.Canceled", err)
	}

	ctx, cancelLater := context.WithCancel(context.Background())
	go func() {
		time.Sleep(5 * time.Millisecond)
		cancelLater()
	}()
	if err := DefaultSleep(ctx, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("active sleep cancel got %v want context.Canceled", err)
	}
}

func TestRunValidationAndNilWriters(t *testing.T) {
	if code, err := Run(context.Background(), nil, config.MirrorConfig{Type: "rclone"}, nil, nil, nil); code != 1 || err == nil {
		t.Fatalf("expected error on nil runner, got code=%d err=%v", code, err)
	}
	if code, err := Run(context.Background(), &stubRunner{}, config.MirrorConfig{Type: "unknown"}, nil, nil, nil); code != 1 || err == nil {
		t.Fatalf("expected error on unsupported type, got code=%d err=%v", code, err)
	}

	// mc mirror must fail closed if ca_cert_file or config_file is set.
	srRejectCA := &stubRunner{}
	if code, err := Run(context.Background(), srRejectCA, config.MirrorConfig{
		Type:        "mc",
		Binary:      "mc",
		Source:      "a",
		Destination: "b",
		CACertFile:  "/etc/ssl/ca.pem",
	}, nil, nil, nil); code != 1 || err == nil || !strings.Contains(err.Error(), "ca_cert_file") {
		t.Fatalf("expected mc ca_cert_file rejection, got code=%d err=%v", code, err)
	}
	if len(srRejectCA.calls) != 0 {
		t.Fatalf("mc runner must not execute when ca_cert_file is set, got %d calls", len(srRejectCA.calls))
	}

	srRejectCfg := &stubRunner{}
	if code, err := Run(context.Background(), srRejectCfg, config.MirrorConfig{
		Type:        "mc",
		Binary:      "mc",
		Source:      "a",
		Destination: "b",
		ConfigFile:  "/etc/restic/mc.conf",
	}, nil, nil, nil); code != 1 || err == nil || !strings.Contains(err.Error(), "config_file") {
		t.Fatalf("expected mc config_file rejection, got code=%d err=%v", code, err)
	}
	if len(srRejectCfg.calls) != 0 {
		t.Fatalf("mc runner must not execute when config_file is set, got %d calls", len(srRejectCfg.calls))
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
}

func TestRunMCRetries(t *testing.T) {
	baseCfg := config.MirrorConfig{
		Type:        "mc",
		Binary:      "mc",
		Source:      "local/restic",
		Destination: "offsite/restic",
		MaxAttempts: 5,
		RetryDelay:  config.Duration{Duration: time.Second},
	}

	t.Run("succeeds on third attempt", func(t *testing.T) {
		sr := &stubRunner{
			fn: func(call int, _ runner.CommandSpec) (int, error) {
				if call < 2 {
					return 1, errors.New("network blip")
				}
				return 0, nil
			},
		}
		sleeps := 0
		noSleep := func(_ context.Context, _ time.Duration) error {
			sleeps++
			return nil
		}
		code, err := Run(context.Background(), sr, baseCfg, noSleep, &bytes.Buffer{}, &bytes.Buffer{})
		if code != 0 || err != nil {
			t.Fatalf("expected success on 3rd attempt, got code=%d err=%v", code, err)
		}
		if len(sr.calls) != 3 || sleeps != 2 {
			t.Fatalf("expected 3 calls and 2 sleeps, got calls=%d sleeps=%d", len(sr.calls), sleeps)
		}
	})

	t.Run("exhausts retries and synthesizes error on non-zero nil err", func(t *testing.T) {
		sr := &stubRunner{
			fn: func(_ int, _ runner.CommandSpec) (int, error) {
				return 7, nil
			},
		}
		cfg := baseCfg
		cfg.MaxAttempts = 2
		noSleep := func(_ context.Context, _ time.Duration) error { return nil }
		code, err := Run(context.Background(), sr, cfg, noSleep, nil, nil)
		if code != 7 || err == nil || !strings.Contains(err.Error(), "code 7") {
			t.Fatalf("expected exit 7 and synthesized error, got code=%d err=%v", code, err)
		}
		if len(sr.calls) != 2 {
			t.Fatalf("expected 2 attempts, got %d", len(sr.calls))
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

	t.Run("canceled context checked before next retry even if custom sleep returns nil", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		sr := &stubRunner{
			fn: func(_ int, _ runner.CommandSpec) (int, error) {
				cancel()
				return 3, errors.New("failed")
			},
		}
		ignoringSleep := func(_ context.Context, _ time.Duration) error { return nil }
		code, err := Run(ctx, sr, baseCfg, ignoringSleep, nil, nil)
		if code != 3 || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected code 3 and context.Canceled, got code=%d err=%v", code, err)
		}
		if len(sr.calls) != 1 {
			t.Fatalf("expected 1 call, got %d", len(sr.calls))
		}
	})
}
