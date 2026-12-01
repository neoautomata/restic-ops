package ops

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/runner"
	"github.com/neoautomata/restic-ops/internal/telemetry"
)

func TestNetworkWaitDelay(t *testing.T) {
	tests := []struct {
		name      string
		attempt   int
		remaining time.Duration
		want      time.Duration
	}{
		{name: "attempt 0 uses 1s", attempt: 0, remaining: time.Minute, want: time.Second},
		{name: "attempt 1 uses 2s", attempt: 1, remaining: time.Minute, want: 2 * time.Second},
		{name: "attempt 2 uses 5s", attempt: 2, remaining: time.Minute, want: 5 * time.Second},
		{name: "attempt 10 stays capped at 5s", attempt: 10, remaining: time.Minute, want: 5 * time.Second},
		{name: "clamps to remaining", attempt: 2, remaining: 1500 * time.Millisecond, want: 1500 * time.Millisecond},
		{name: "zero remaining returns 0", attempt: 0, remaining: 0, want: 0},
		{name: "negative remaining returns 0", attempt: 0, remaining: -time.Second, want: 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := networkWaitDelay(tc.attempt, tc.remaining); got != tc.want {
				t.Errorf("networkWaitDelay(%d, %s) = %s, want %s", tc.attempt, tc.remaining, got, tc.want)
			}
		})
	}
}

func TestBackupNetworkWaitLifecycle(t *testing.T) {
	t.Run("waits for repo and telemetry before opening streams and pushing restic_start", func(t *testing.T) {
		cfg, dir := newTestConfig(t)
		cfg.Repository.AutoUpdate = false
		cfg.Runtime.NetworkWaitTimeout = config.Duration{Duration: 2 * time.Minute}
		cfg.Telemetry.Metrics.Enabled = true
		cfg.Telemetry.Metrics.Endpoint = "https://vmetrics.example.internal/api/v1/import/prometheus"

		var (
			mu       sync.Mutex
			now      = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			events   []string
			repoHits int
			vmHits   int
		)
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		sleepFn := func(_ context.Context, d time.Duration) error {
			mu.Lock()
			now = now.Add(d)
			events = append(events, "sleep:"+d.String())
			mu.Unlock()
			return nil
		}
		probeFn := func(_ context.Context, addr string) error {
			mu.Lock()
			defer mu.Unlock()
			switch addr {
			case "minio.example.internal:443":
				repoHits++
				events = append(events, "probe:repo")
				if repoHits < 4 {
					return errors.New("lookup minio.example.internal on [::1]:53: connection refused")
				}
				return nil
			case "vmetrics.example.internal:443":
				vmHits++
				events = append(events, "probe:metrics")
				if vmHits < 2 {
					return errors.New("temporary DNS failure")
				}
				return nil
			default:
				return errors.New("unexpected addr: " + addr)
			}
		}

		metrics := &recordingMetrics{}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 && spec.Args[0] == "version" {
					_, _ = spec.Stdout.Write([]byte("restic 0.18.0\n"))
				}
				return 0, nil
			},
		}

		var outBuf, errBuf bytes.Buffer
		svc := NewService(Dependencies{
			Config:       cfg,
			Metrics:      metrics,
			Runner:       sr,
			Now:          clock,
			Sleep:        sleepFn,
			NetworkProbe: probeFn,
			NewStreams: func(logDir, operation string, ship telemetry.LogShipper, consoleOut, consoleErr io.Writer) (*runner.StreamOutputs, error) {
				mu.Lock()
				events = append(events, "open_streams")
				mu.Unlock()
				return runner.NewStreamOutputs(logDir, operation, ship, consoleOut, consoleErr)
			},
			ConsoleOut: &outBuf,
			ConsoleErr: &errBuf,
		})

		code, err := svc.Backup(context.Background(), "")
		if code != 0 || err != nil {
			t.Fatalf("Backup failed: code=%d err=%v stderr=%q", code, err, errBuf.String())
		}

		// Streams must open only after network probing succeeds.
		wantPrefix := []string{
			"probe:repo", "sleep:1s",
			"probe:repo", "sleep:2s",
			"probe:repo", "sleep:5s",
			"probe:repo",
			"probe:metrics", "sleep:1s",
			"probe:metrics",
			"open_streams",
		}
		if strings.Join(events, "|") != strings.Join(wantPrefix, "|") {
			t.Fatalf("unexpected event order:\ngot:  %v\nwant: %v", events, wantPrefix)
		}

		// Verify restic_start used the post-wait timestamp (8s + 1s = 9s).
		starts := metrics.find("restic_start")
		if len(starts) != 1 || int64(starts[0].value) != time.Date(2026, 12, 1, 10, 0, 9, 0, time.UTC).Unix() {
			t.Fatalf("unexpected restic_start sample: %+v", starts)
		}
		if !strings.Contains(outBuf.String(), "repository endpoint minio.example.internal:443 is not reachable yet") {
			t.Fatalf("expected progress message on consoleOut, got %q", outBuf.String())
		}

		logRaw, err := os.ReadFile(filepath.Join(dir, "logs", "backup_stdout.log"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(logRaw), "repository endpoint minio.example.internal:443 is reachable after 8s") {
			t.Fatalf("expected reachable log line in backup_stdout.log, got %q", string(logRaw))
		}
	})

	t.Run("online repo skips telemetry wait even when telemetry is down", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Repository.AutoUpdate = false
		cfg.Runtime.NetworkWaitTimeout = config.Duration{Duration: 2 * time.Minute}
		cfg.Telemetry.Metrics.Enabled = true
		cfg.Telemetry.Metrics.Endpoint = "https://vmetrics.example.internal/api/v1/import/prometheus"

		var probed []string
		probeFn := func(_ context.Context, addr string) error {
			probed = append(probed, addr)
			if addr == "vmetrics.example.internal:443" {
				return errors.New("metrics down")
			}
			return nil
		}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 && spec.Args[0] == "version" {
					_, _ = spec.Stdout.Write([]byte("restic 0.18.0\n"))
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{
			Config:       cfg,
			Runner:       sr,
			NetworkProbe: probeFn,
			Sleep: func(_ context.Context, _ time.Duration) error {
				t.Fatalf("sleep must not be called when repository is immediately reachable")
				return nil
			},
		})
		if code, err := svc.Backup(context.Background(), ""); code != 0 || err != nil {
			t.Fatalf("Backup failed: code=%d err=%v", code, err)
		}
		if len(probed) != 1 || probed[0] != "minio.example.internal:443" {
			t.Fatalf("expected single repo probe, got %v", probed)
		}
	})

	t.Run("repo timeout fails cleanly without running hooks or backup", func(t *testing.T) {
		cfg, dir := newTestConfig(t)
		cfg.Repository.AutoUpdate = false
		cfg.Runtime.NetworkWaitTimeout = config.Duration{Duration: 10 * time.Second}

		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		metrics := &recordingMetrics{}
		sr := &scriptedRunner{}
		svc := NewService(Dependencies{
			Config:  cfg,
			Metrics: metrics,
			Runner:  sr,
			Now:     func() time.Time { return now },
			Sleep: func(_ context.Context, d time.Duration) error {
				now = now.Add(d)
				return nil
			},
			NetworkProbe: func(_ context.Context, _ string) error {
				return errors.New("network is unreachable")
			},
		})

		code, err := svc.Backup(context.Background(), "")
		if code != 1 || err == nil || !strings.Contains(err.Error(), "timed out after 10s") {
			t.Fatalf("expected timeout error code 1, got code=%d err=%v", code, err)
		}
		if len(sr.snapshotEvents()) != 0 {
			t.Fatalf("expected no commands to run after network timeout, got %v", sr.snapshotEvents())
		}
		if len(metrics.find("restic_start")) != 0 {
			t.Fatalf("expected no restic_start on network timeout, got %+v", metrics.find("restic_start"))
		}
		if status := metrics.find("restic_status"); len(status) != 1 || status[0].value != 1 {
			t.Fatalf("expected restic_status=1 on timeout, got %+v", status)
		}
		errLog, readErr := os.ReadFile(filepath.Join(dir, "logs", "backup_stderr.log"))
		if readErr != nil || !strings.Contains(string(errLog), "timed out after 10s") {
			t.Fatalf("expected timeout error in backup_stderr.log, err=%v content=%q", readErr, string(errLog))
		}
	})

	t.Run("context cancel stops wait immediately", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Runtime.NetworkWaitTimeout = config.Duration{Duration: 5 * time.Minute}
		ctx, cancel := context.WithCancel(context.Background())

		svc := NewService(Dependencies{
			Config: cfg,
			Runner: &scriptedRunner{},
			NetworkProbe: func(_ context.Context, _ string) error {
				return errors.New("offline")
			},
			Sleep: func(_ context.Context, _ time.Duration) error {
				cancel()
				return context.Canceled
			},
		})

		code, err := svc.Backup(ctx, "")
		if code != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled exit 1, got code=%d err=%v", code, err)
		}
	})

	t.Run("local repo with unreachable telemetry logs warning and succeeds", func(t *testing.T) {
		cfg, dir := newTestConfig(t)
		cfg.Repository.URI = "local:/srv/repo"
		cfg.Repository.AutoUpdate = false
		cfg.Runtime.NetworkWaitTimeout = config.Duration{Duration: 4 * time.Second}
		cfg.Telemetry.Metrics.Enabled = true
		cfg.Telemetry.Metrics.Endpoint = "https://vmetrics.example.internal/api/v1/import/prometheus"

		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 && spec.Args[0] == "version" {
					_, _ = spec.Stdout.Write([]byte("restic 0.18.0\n"))
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{
			Config: cfg,
			Runner: sr,
			Now:    func() time.Time { return now },
			Sleep: func(_ context.Context, d time.Duration) error {
				now = now.Add(d)
				return nil
			},
			NetworkProbe: func(_ context.Context, _ string) error {
				return errors.New("connection refused")
			},
		})

		code, err := svc.Backup(context.Background(), "")
		if code != 0 || err != nil {
			t.Fatalf("expected local backup to succeed despite unreachable telemetry, got code=%d err=%v", code, err)
		}
		errLog, readErr := os.ReadFile(filepath.Join(dir, "logs", "backup_stderr.log"))
		if readErr != nil || !strings.Contains(string(errLog), "WARNING: telemetry endpoint vmetrics.example.internal:443 remained unreachable") {
			t.Fatalf("expected telemetry warning in stderr log, err=%v content=%q", readErr, string(errLog))
		}
	})

	t.Run("daily waits before pushing daily restic_start and aborts on timeout", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Runtime.NetworkWaitTimeout = config.Duration{Duration: 3 * time.Second}
		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		metrics := &recordingMetrics{}
		sr := &scriptedRunner{}
		svc := NewService(Dependencies{
			Config:  cfg,
			Metrics: metrics,
			Runner:  sr,
			Now:     func() time.Time { return now },
			Sleep: func(_ context.Context, d time.Duration) error {
				now = now.Add(d)
				return nil
			},
			NetworkProbe: func(_ context.Context, _ string) error {
				return errors.New("offline")
			},
		})

		code, err := svc.Daily(context.Background())
		if code != 1 || err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("expected daily timeout exit 1, got code=%d err=%v", code, err)
		}
		if len(sr.snapshotEvents()) != 0 {
			t.Fatalf("expected no daily sub-commands after network timeout, got %v", sr.snapshotEvents())
		}
		if len(metrics.find("restic_start")) != 0 {
			t.Fatalf("expected no daily restic_start on timeout, got %+v", metrics.find("restic_start"))
		}
		if status := metrics.find("restic_status"); len(status) != 1 || status[0].value != 1 {
			t.Fatalf("expected daily restic_status=1, got %+v", status)
		}
	})

	t.Run("zero network_wait_timeout disables probing", func(t *testing.T) {
		cfg, _ := newTestConfig(t)
		cfg.Repository.AutoUpdate = false
		cfg.Runtime.NetworkWaitTimeout = config.Duration{Duration: 0}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "fake-restic" && len(spec.Args) > 0 && spec.Args[0] == "version" {
					_, _ = spec.Stdout.Write([]byte("restic 0.18.0\n"))
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{
			Config: cfg,
			Runner: sr,
			NetworkProbe: func(_ context.Context, addr string) error {
				t.Fatalf("probe must not run when network_wait_timeout is 0, got addr %q", addr)
				return nil
			},
		})
		if code, err := svc.Backup(context.Background(), ""); code != 0 || err != nil {
			t.Fatalf("Backup failed: code=%d err=%v", code, err)
		}
	})
}

func TestDefaultNetworkProbeLoopbackIntegration(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	addr := ln.Addr().String()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	if err := defaultNetworkProbe(context.Background(), addr); err != nil {
		_ = ln.Close()
		<-done
		t.Fatalf("defaultNetworkProbe against open listener %s failed: %v", addr, err)
	}

	_ = ln.Close()
	<-done

	if err := defaultNetworkProbe(context.Background(), addr); err == nil {
		t.Fatalf("expected defaultNetworkProbe against closed listener %s to fail", addr)
	}
}
