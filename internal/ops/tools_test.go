package ops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/lock"
	"github.com/neoautomata/restic-ops/internal/runner"
	"github.com/neoautomata/restic-ops/internal/tools"
)

const (
	// bzip2-compressed "#!/bin/sh\necho restic-0.17.3\n"
	testResticBZ2V1 = "QlpoOTFBWSZTWa5BObMAAAJZgAAQaAPogBphnAAgACKADJtRk0KBpoZGTE0FvUGmlPcAFU28jvhnIs/F3JFOFCQrkE5swA=="
	// bzip2-compressed "#!/bin/sh\necho restic-0.18.0\n"
	testResticBZ2V2 = "QlpoOTFBWSZTWTnCAAEAAAJZgAAQaAPgQBphnAAgADFMJpoDTEKAZMnqNMhBs3G8myrQBmXziIJ4RD+LuSKcKEgc4QAAgA=="
)

func TestManagedToolsBackupInstallCooldownAndFailurePolicy(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because this test uses a Linux bzip2 binary fixture.
		t.Skip("linux bzip2 fixture test")
	}

	v1BZ2, err := base64.StdEncoding.DecodeString(testResticBZ2V1)
	if err != nil {
		t.Fatal(err)
	}
	v2BZ2, err := base64.StdEncoding.DecodeString(testResticBZ2V2)
	if err != nil {
		t.Fatal(err)
	}
	sumHex := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	v1Sum := sumHex(v1BZ2)
	v2Sum := sumHex(v2BZ2)

	var (
		activeVer  atomic.Value
		failServer atomic.Bool
		metaHits   atomic.Int32
	)
	activeVer.Store("0.17.3")

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failServer.Load() {
			http.Error(w, "upstream down", http.StatusServiceUnavailable)
			return
		}
		ver := activeVer.Load().(string)
		writeResp := func(body []byte) {
			if _, wErr := w.Write(body); wErr != nil {
				t.Errorf("write mock response for %s: %v", r.URL.Path, wErr)
			}
		}
		switch r.URL.Path {
		case "/repos/restic/restic/releases/latest":
			metaHits.Add(1)
			writeResp([]byte(`{"tag_name":"v` + ver + `"}`))
		case "/restic/restic/releases/download/v0.17.3/SHA256SUMS":
			writeResp([]byte(v1Sum + "  restic_0.17.3_linux_amd64.bz2\n"))
		case "/restic/restic/releases/download/v0.17.3/restic_0.17.3_linux_amd64.bz2":
			writeResp(v1BZ2)
		case "/restic/restic/releases/download/v0.18.0/SHA256SUMS":
			writeResp([]byte(v2Sum + "  restic_0.18.0_linux_amd64.bz2\n"))
		case "/restic/restic/releases/download/v0.18.0/restic_0.18.0_linux_amd64.bz2":
			writeResp(v2BZ2)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg, dir := newTestConfig(t)
	toolsDir := filepath.Join(dir, "managed-bin")
	cfg.Tools.Managed = true
	cfg.Tools.Dir = toolsDir
	cfg.Tools.UpdateInterval = config.Duration{Duration: 24 * time.Hour}
	cfg.Tools.FailOnError = false
	cfg.Repository.ResticBinary = cfg.Tools.BinaryPath("restic")
	// Even with repository.auto_update = true, managed tools auto-update suppresses redundant `restic self-update`.
	cfg.Repository.AutoUpdate = true

	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	tm := &tools.Manager{
		Dir:        toolsDir,
		GOOS:       "linux",
		GOARCH:     "amd64",
		Timeout:    10 * time.Second,
		Now:        func() time.Time { return now },
		HTTPClient: srv.Client(),
		Endpoints: tools.Endpoints{
			ResticAPI:      srv.URL,
			ResticDownload: srv.URL,
		},
	}

	makeRunner := func() *scriptedRunner {
		return &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == cfg.Repository.ResticBinary && len(spec.Args) > 0 {
					if spec.Args[0] == "self-update" {
						t.Errorf("restic self-update must not run when managed tools auto_update handles restic")
					}
					if spec.Args[0] == "version" {
						if _, err := spec.Stdout.Write([]byte("restic 0.17.3\n")); err != nil {
							return 1, err
						}
					}
				}
				return 0, nil
			},
		}
	}

	// 1. First run auto-installs restic.
	sr1 := makeRunner()
	var outBuf, errBuf bytes.Buffer
	svc := NewService(Dependencies{
		Config:     cfg,
		Runner:     sr1,
		Tools:      tm,
		Now:        func() time.Time { return now },
		ConsoleOut: &outBuf,
		ConsoleErr: &errBuf,
	})
	if code, err := svc.Backup(context.Background(), ""); code != 0 || err != nil {
		t.Fatalf("first backup failed: code=%d err=%v stderr=%q", code, err, errBuf.String())
	}
	if !strings.Contains(outBuf.String(), "installed managed restic 0.17.3") {
		t.Fatalf("expected install message on stdout, got %q", outBuf.String())
	}
	if _, err := os.Stat(cfg.Repository.ResticBinary); err != nil {
		t.Fatalf("managed restic binary missing after first run: %v", err)
	}

	// 2. Second run within cooldown does not query upstream.
	hitsAfterInstall := metaHits.Load()
	now = now.Add(2 * time.Hour)
	if code, err := svc.Backup(context.Background(), ""); code != 0 || err != nil {
		t.Fatalf("cooldown backup failed: code=%d err=%v", code, err)
	}
	if metaHits.Load() != hitsAfterInstall {
		t.Fatalf("expected no upstream query during cooldown, hits=%d want %d", metaHits.Load(), hitsAfterInstall)
	}

	// 3. After cooldown with upstream failure and FailOnError=false: logs ERROR and still runs backup.
	now = now.Add(24 * time.Hour)
	failServer.Store(true)
	errBuf.Reset()
	if code, err := svc.Backup(context.Background(), ""); code != 0 || err != nil {
		t.Fatalf("backup should continue when update fails and fail_on_error=false: code=%d err=%v", code, err)
	}
	if !strings.Contains(errBuf.String(), "ERROR: update managed restic failed") {
		t.Fatalf("expected update error log, got %q", errBuf.String())
	}

	// 4. With FailOnError=true, update failure aborts backup.
	cfg.Tools.FailOnError = true
	if code, err := svc.Backup(context.Background(), ""); code != 1 || err == nil {
		t.Fatalf("expected backup failure when fail_on_error=true, got code=%d err=%v", code, err)
	}

	// 5. Upstream recovers with v0.18.0: backup updates binary automatically.
	failServer.Store(false)
	activeVer.Store("0.18.0")
	outBuf.Reset()
	if code, err := svc.Backup(context.Background(), ""); code != 0 || err != nil {
		t.Fatalf("backup update failed: code=%d err=%v", code, err)
	}
	if !strings.Contains(outBuf.String(), "updated managed restic from 0.17.3 to 0.18.0") {
		t.Fatalf("expected update log on stdout, got %q", outBuf.String())
	}

	// 6. ToolsStatus reports 0.18.0 and SyncTools force-checks cleanly.
	entries := svc.ToolsStatus()
	if len(entries) != 1 || entries[0].Tool != "restic" || entries[0].Version != "0.18.0" || !entries[0].Installed {
		t.Fatalf("unexpected ToolsStatus: %+v", entries)
	}
	if code, err := svc.SyncTools(context.Background(), "restic", true); code != 0 || err != nil {
		t.Fatalf("SyncTools failed: code=%d err=%v", code, err)
	}
}

func newTestResticToolServer(t *testing.T, ver string, fail *atomic.Bool) *httptest.Server {
	t.Helper()
	v1BZ2, err := base64.StdEncoding.DecodeString(testResticBZ2V1)
	if err != nil {
		t.Fatal(err)
	}
	v2BZ2, err := base64.StdEncoding.DecodeString(testResticBZ2V2)
	if err != nil {
		t.Fatal(err)
	}
	sumHex := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	v1Sum := sumHex(v1BZ2)
	v2Sum := sumHex(v2BZ2)

	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail != nil && fail.Load() {
			http.Error(w, "upstream down", http.StatusServiceUnavailable)
			return
		}
		writeResp := func(body []byte) {
			if _, wErr := w.Write(body); wErr != nil {
				t.Errorf("write mock response for %s: %v", r.URL.Path, wErr)
			}
		}
		switch r.URL.Path {
		case "/repos/restic/restic/releases/latest":
			writeResp([]byte(`{"tag_name":"v` + ver + `"}`))
		case "/restic/restic/releases/download/v0.17.3/SHA256SUMS":
			writeResp([]byte(v1Sum + "  restic_0.17.3_linux_amd64.bz2\n"))
		case "/restic/restic/releases/download/v0.17.3/restic_0.17.3_linux_amd64.bz2":
			writeResp(v1BZ2)
		case "/restic/restic/releases/download/v0.18.0/SHA256SUMS":
			writeResp([]byte(v2Sum + "  restic_0.18.0_linux_amd64.bz2\n"))
		case "/restic/restic/releases/download/v0.18.0/restic_0.18.0_linux_amd64.bz2":
			writeResp(v2BZ2)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestManagedToolsEdgeCasesAndSecurity(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because this test uses Linux managed tool fixtures.
		t.Skip("linux managed tools fixture test")
	}

	t.Run("managed restic with tools.auto_update=false never runs restic self-update", func(t *testing.T) {
		srv := newTestResticToolServer(t, "0.17.3", nil)
		defer srv.Close()

		cfg, dir := newTestConfig(t)
		toolsDir := filepath.Join(dir, "managed-bin")
		falseVal := false
		cfg.Tools.Managed = true
		cfg.Tools.Dir = toolsDir
		cfg.Tools.AutoUpdate = &falseVal
		cfg.Repository.ResticBinary = cfg.Tools.BinaryPath("restic")
		cfg.Repository.AutoUpdate = true

		tm := &tools.Manager{
			Dir:        toolsDir,
			GOOS:       "linux",
			GOARCH:     "amd64",
			Timeout:    10 * time.Second,
			HTTPClient: srv.Client(),
			Endpoints: tools.Endpoints{
				ResticAPI:      srv.URL,
				ResticDownload: srv.URL,
			},
		}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == cfg.Repository.ResticBinary && len(spec.Args) > 0 {
					if spec.Args[0] == "self-update" {
						t.Errorf("restic self-update must not run for managed restic even when tools.auto_update=false")
					}
					if spec.Args[0] == "version" {
						if _, err := spec.Stdout.Write([]byte("restic 0.17.3\n")); err != nil {
							return 1, err
						}
					}
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Runner: sr, Tools: tm})
		if code, err := svc.Backup(context.Background(), ""); code != 0 || err != nil {
			t.Fatalf("Backup failed: code=%d err=%v", code, err)
		}
	})

	t.Run("ErrUnsafePath fails closed even when FailOnError is false and binary was installed", func(t *testing.T) {
		srv := newTestResticToolServer(t, "0.17.3", nil)
		defer srv.Close()

		cfg, dir := newTestConfig(t)
		toolsDir := filepath.Join(dir, "managed-bin")
		if err := os.MkdirAll(toolsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		resticBin := filepath.Join(toolsDir, "restic")
		if err := os.WriteFile(resticBin, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		// Replace .state.json with a symlink to trigger tools.ErrUnsafePath during update.
		if err := os.Symlink(filepath.Join(dir, "elsewhere"), filepath.Join(toolsDir, ".state.json")); err != nil {
			t.Fatal(err)
		}

		cfg.Tools.Managed = true
		cfg.Tools.Dir = toolsDir
		cfg.Tools.FailOnError = false
		cfg.Repository.ResticBinary = resticBin
		cfg.Repository.AutoUpdate = false

		tm := &tools.Manager{
			Dir:        toolsDir,
			GOOS:       "linux",
			GOARCH:     "amd64",
			Timeout:    10 * time.Second,
			HTTPClient: srv.Client(),
			Endpoints: tools.Endpoints{
				ResticAPI:      srv.URL,
				ResticDownload: srv.URL,
			},
		}
		svc := NewService(Dependencies{Config: cfg, Runner: &scriptedRunner{}, Tools: tm})
		code, err := svc.Backup(context.Background(), "")
		if code != 1 || !errors.Is(err, tools.ErrUnsafePath) {
			t.Fatalf("expected fail-closed ErrUnsafePath (code 1), got code=%d err=%v", code, err)
		}
	})

	t.Run("symlinked tools dir fails closed with ErrUnsafePath even when FailOnError is false", func(t *testing.T) {
		srv := newTestResticToolServer(t, "0.17.3", nil)
		defer srv.Close()

		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		for _, autoUpdate := range []bool{false, true} {
			cfg, dir := newTestConfig(t)
			realDir := filepath.Join(dir, "real-managed-bin")
			if err := os.MkdirAll(realDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(realDir, "restic"), []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			stateBytes, err := json.Marshal(struct {
				Tools map[string]tools.ToolState `json:"tools"`
			}{
				Tools: map[string]tools.ToolState{
					"restic": {
						Version:   "0.17.3",
						CheckedAt: now.Add(-5 * time.Minute),
						UpdatedAt: now.Add(-5 * time.Minute),
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(realDir, ".state.json"), stateBytes, 0o600); err != nil {
				t.Fatal(err)
			}

			toolsDir := filepath.Join(dir, "managed-bin")
			if err := os.Symlink(realDir, toolsDir); err != nil {
				t.Fatal(err)
			}

			for _, dirCandidate := range []string{toolsDir, toolsDir + "/"} {
				au := autoUpdate
				cfg.Tools.Managed = true
				cfg.Tools.Dir = dirCandidate
				cfg.Tools.AutoUpdate = &au
				cfg.Tools.UpdateInterval = config.Duration{Duration: time.Hour}
				cfg.Tools.FailOnError = false
				cfg.Repository.ResticBinary = cfg.Tools.BinaryPath("restic")
				cfg.Repository.AutoUpdate = false

				tm := &tools.Manager{
					Dir:        dirCandidate,
					GOOS:       "linux",
					GOARCH:     "amd64",
					Timeout:    10 * time.Second,
					Now:        func() time.Time { return now },
					HTTPClient: srv.Client(),
					Endpoints: tools.Endpoints{
						ResticAPI:      srv.URL,
						ResticDownload: srv.URL,
					},
				}
				if !tm.NeedsWork("restic", au, time.Hour, false) {
					t.Fatalf("NeedsWork(dir=%q, autoUpdate=%v) must return true for symlinked tools.dir", dirCandidate, au)
				}
				svc := NewService(Dependencies{
					Config: cfg,
					Runner: &scriptedRunner{},
					Tools:  tm,
					Now:    func() time.Time { return now },
				})
				if st := svc.ToolsStatus(); len(st) == 0 || st[0].Installed {
					t.Fatalf("ToolsStatus(dir=%q) must report Installed=false for symlinked tools.dir, got %+v", dirCandidate, st)
				}
				code, err := svc.Backup(context.Background(), "")
				if code != 1 || !errors.Is(err, tools.ErrUnsafePath) {
					t.Fatalf("dir=%q autoUpdate=%v expected fail-closed ErrUnsafePath (code 1), got code=%d err=%v", dirCandidate, au, code, err)
				}
			}
		}
	})

	t.Run("toolsLock timeout maps to ExitCodeLockTimeout (6)", func(t *testing.T) {
		srv := newTestResticToolServer(t, "0.17.3", nil)
		defer srv.Close()

		cfg, dir := newTestConfig(t)
		toolsDir := filepath.Join(dir, "managed-bin")
		cfg.Tools.Managed = true
		cfg.Tools.Dir = toolsDir
		cfg.Repository.ResticBinary = cfg.Tools.BinaryPath("restic")
		cfg.Repository.AutoUpdate = false
		cfg.Runtime.LockTimeout = config.Duration{Duration: 50 * time.Millisecond}

		locker := lock.NewFileLocker(cfg.Runtime.LockDir)
		rel, err := locker.Acquire(context.Background(), toolsLock, time.Second)
		if err != nil {
			t.Fatalf("acquire tools lock: %v", err)
		}
		defer func() {
			if rErr := rel(); rErr != nil {
				t.Errorf("release tools lock: %v", rErr)
			}
		}()

		tm := &tools.Manager{
			Dir:        toolsDir,
			GOOS:       "linux",
			GOARCH:     "amd64",
			Timeout:    10 * time.Second,
			HTTPClient: srv.Client(),
			Endpoints: tools.Endpoints{
				ResticAPI:      srv.URL,
				ResticDownload: srv.URL,
			},
		}
		svc := NewService(Dependencies{Config: cfg, Locker: locker, Runner: &scriptedRunner{}, Tools: tm})
		code, err := svc.Backup(context.Background(), "")
		if code != ExitCodeLockTimeout || !errors.Is(err, lock.ErrTimeout) {
			t.Fatalf("expected ExitCodeLockTimeout (6) + lock.ErrTimeout, got code=%d err=%v", code, err)
		}
	})

	t.Run("ResticPassthrough writes install log to stderr and preserves stdout", func(t *testing.T) {
		srv := newTestResticToolServer(t, "0.17.3", nil)
		defer srv.Close()

		cfg, dir := newTestConfig(t)
		toolsDir := filepath.Join(dir, "managed-bin")
		cfg.Tools.Managed = true
		cfg.Tools.Dir = toolsDir
		cfg.Repository.ResticBinary = cfg.Tools.BinaryPath("restic")

		tm := &tools.Manager{
			Dir:        toolsDir,
			GOOS:       "linux",
			GOARCH:     "amd64",
			Timeout:    10 * time.Second,
			HTTPClient: srv.Client(),
			Endpoints: tools.Endpoints{
				ResticAPI:      srv.URL,
				ResticDownload: srv.URL,
			},
		}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if _, err := spec.Stdout.Write([]byte(`[{"id":"snap1"}]` + "\n")); err != nil {
					return 1, err
				}
				return 0, nil
			},
		}
		svc := NewService(Dependencies{Config: cfg, Runner: sr, Tools: tm})
		var stdout, stderr bytes.Buffer
		code, err := svc.ResticPassthrough(context.Background(), []string{"snapshots", "--json"}, nil, &stdout, &stderr)
		if code != 0 || err != nil {
			t.Fatalf("ResticPassthrough failed: code=%d err=%v stderr=%q", code, err, stderr.String())
		}
		if strings.TrimSpace(stdout.String()) != `[{"id":"snap1"}]` {
			t.Fatalf("stdout was polluted by managed tool install logs: %q", stdout.String())
		}
		if !strings.Contains(stderr.String(), "installed managed restic 0.17.3") {
			t.Fatalf("expected install message on stderr, got %q", stderr.String())
		}
	})

	t.Run("SelfUpdate uses managed tools path when restic is managed", func(t *testing.T) {
		srv := newTestResticToolServer(t, "0.18.0", nil)
		defer srv.Close()

		cfg, dir := newTestConfig(t)
		toolsDir := filepath.Join(dir, "managed-bin")
		cfg.Tools.Managed = true
		cfg.Tools.Dir = toolsDir
		cfg.Repository.ResticBinary = cfg.Tools.BinaryPath("restic")

		tm := &tools.Manager{
			Dir:        toolsDir,
			GOOS:       "linux",
			GOARCH:     "amd64",
			Timeout:    10 * time.Second,
			HTTPClient: srv.Client(),
			Endpoints: tools.Endpoints{
				ResticAPI:      srv.URL,
				ResticDownload: srv.URL,
			},
		}
		sr := &scriptedRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if len(spec.Args) > 0 && spec.Args[0] == "self-update" {
					t.Errorf("SelfUpdate must not run restic self-update when managed")
				}
				if len(spec.Args) > 0 && spec.Args[0] == "version" {
					if _, err := spec.Stdout.Write([]byte("restic 0.18.0\n")); err != nil {
						return 1, err
					}
				}
				return 0, nil
			},
		}
		var outBuf, errBuf bytes.Buffer
		svc := NewService(Dependencies{Config: cfg, Runner: sr, Tools: tm, ConsoleOut: &outBuf, ConsoleErr: &errBuf})
		if code, err := svc.SelfUpdate(context.Background()); code != 0 || err != nil {
			t.Fatalf("SelfUpdate failed: code=%d err=%v stderr=%q", code, err, errBuf.String())
		}
		if !strings.Contains(outBuf.String(), "installed managed restic 0.18.0") {
			t.Fatalf("expected managed install log, got %q", outBuf.String())
		}
	})

	t.Run("first-run install failure returns error even when FailOnError is false", func(t *testing.T) {
		var fail atomic.Bool
		fail.Store(true)
		srv := newTestResticToolServer(t, "0.17.3", &fail)
		defer srv.Close()

		cfg, dir := newTestConfig(t)
		toolsDir := filepath.Join(dir, "managed-bin")
		cfg.Tools.Managed = true
		cfg.Tools.Dir = toolsDir
		cfg.Tools.FailOnError = false
		cfg.Repository.ResticBinary = cfg.Tools.BinaryPath("restic")

		tm := &tools.Manager{
			Dir:        toolsDir,
			GOOS:       "linux",
			GOARCH:     "amd64",
			Timeout:    10 * time.Second,
			HTTPClient: srv.Client(),
			Endpoints: tools.Endpoints{
				ResticAPI:      srv.URL,
				ResticDownload: srv.URL,
			},
		}
		svc := NewService(Dependencies{Config: cfg, Runner: &scriptedRunner{}, Tools: tm})
		code, err := svc.Backup(context.Background(), "")
		if code != 1 || err == nil || !strings.Contains(err.Error(), "install managed restic") {
			t.Fatalf("expected first-run install failure, got code=%d err=%v", code, err)
		}
	})

	t.Run("ensureManagedMirrorTool skips unmanaged binary and fails on missing managed mirror download", func(t *testing.T) {
		var fail atomic.Bool
		fail.Store(true)
		srv := newTestResticToolServer(t, "0.17.3", &fail)
		defer srv.Close()

		cfg, dir := newTestConfig(t)
		toolsDir := filepath.Join(dir, "managed-bin")
		cfg.Tools.Managed = true
		cfg.Tools.Dir = toolsDir
		cfg.Mirrors = map[string]config.MirrorConfig{
			"offsite": {
				Enabled:     true,
				Type:        "rclone",
				Binary:      cfg.Tools.BinaryPath("rclone"),
				Source:      "/srv/repo",
				Destination: "b2:bucket",
			},
		}

		tm := &tools.Manager{
			Dir:        toolsDir,
			GOOS:       "linux",
			GOARCH:     "amd64",
			Timeout:    10 * time.Second,
			HTTPClient: srv.Client(),
			Endpoints: tools.Endpoints{
				Rclone: srv.URL,
			},
		}
		svc := NewService(Dependencies{Config: cfg, Runner: &scriptedRunner{}, Tools: tm})
		if err := svc.ensureManagedMirrorTool(context.Background(), "mirror_cloud", "rclone", "/usr/bin/rclone", io.Discard, io.Discard); err != nil {
			t.Fatalf("unmanaged mirror binary should be skipped, got %v", err)
		}
		code, err := svc.Mirror(context.Background(), "offsite")
		if code != 1 || err == nil || !strings.Contains(err.Error(), "install managed rclone") {
			t.Fatalf("expected managed mirror install error, got code=%d err=%v", code, err)
		}
	})

	t.Run("SyncTools handles empty ManagedTools and unsupported tool", func(t *testing.T) {
		cfg, dir := newTestConfig(t)
		cfg.Tools.Managed = true
		cfg.Tools.Dir = filepath.Join(dir, "managed-bin")
		// Keep explicit non-managed restic binary so ManagedTools() is empty.
		cfg.Repository.ResticBinary = "/usr/bin/restic"

		var outBuf bytes.Buffer
		svc := NewService(Dependencies{Config: cfg, ConsoleOut: &outBuf})

		code, err := svc.SyncTools(context.Background(), "", false)
		if code != 0 || err != nil {
			t.Fatalf("SyncTools with empty ManagedTools failed: code=%d err=%v", code, err)
		}
		if !strings.Contains(outBuf.String(), "no managed tools are configured") {
			t.Fatalf("expected empty managed tools notice, got %q", outBuf.String())
		}

		code, err = svc.SyncTools(context.Background(), "borg", false)
		if code != 1 || err == nil || !strings.Contains(err.Error(), "unsupported tool") {
			t.Fatalf("expected unsupported tool error, got code=%d err=%v", code, err)
		}
	})

	t.Run("SyncTools propagates tools lock release error", func(t *testing.T) {
		srv := newTestResticToolServer(t, "0.17.3", nil)
		defer srv.Close()

		cfg, dir := newTestConfig(t)
		toolsDir := filepath.Join(dir, "managed-bin")
		cfg.Tools.Managed = true
		cfg.Tools.Dir = toolsDir
		cfg.Repository.ResticBinary = cfg.Tools.BinaryPath("restic")

		tm := &tools.Manager{
			Dir:        toolsDir,
			GOOS:       "linux",
			GOARCH:     "amd64",
			Timeout:    10 * time.Second,
			HTTPClient: srv.Client(),
			Endpoints: tools.Endpoints{
				ResticAPI:      srv.URL,
				ResticDownload: srv.URL,
			},
		}

		releaseErr := errors.New("tools unlock failed")
		locker := &scriptedLocker{
			acquireFn: func(_ context.Context, name string, _ time.Duration, _ bool) (lock.ReleaseFunc, error) {
				if name == toolsLock {
					return func() error { return releaseErr }, nil
				}
				return func() error { return nil }, nil
			},
		}

		var errBuf bytes.Buffer
		svc := NewService(Dependencies{
			Config:     cfg,
			Locker:     locker,
			Tools:      tm,
			ConsoleErr: &errBuf,
		})
		code, err := svc.SyncTools(context.Background(), "restic", false)
		if code != 1 || !errors.Is(err, releaseErr) {
			t.Fatalf("expected SyncTools to fail with releaseErr, got code=%d err=%v", code, err)
		}
		if !strings.Contains(errBuf.String(), "ERROR: release tools lock failed: tools unlock failed") {
			t.Fatalf("expected release tools lock error in stderr, got %q", errBuf.String())
		}
	})
}
