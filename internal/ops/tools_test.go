package ops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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
		switch r.URL.Path {
		case "/repos/restic/restic/releases/latest":
			metaHits.Add(1)
			_, _ = w.Write([]byte(`{"tag_name":"v` + ver + `"}`))
		case "/restic/restic/releases/download/v0.17.3/SHA256SUMS":
			_, _ = w.Write([]byte(v1Sum + "  restic_0.17.3_linux_amd64.bz2\n"))
		case "/restic/restic/releases/download/v0.17.3/restic_0.17.3_linux_amd64.bz2":
			_, _ = w.Write(v1BZ2)
		case "/restic/restic/releases/download/v0.18.0/SHA256SUMS":
			_, _ = w.Write([]byte(v2Sum + "  restic_0.18.0_linux_amd64.bz2\n"))
		case "/restic/restic/releases/download/v0.18.0/restic_0.18.0_linux_amd64.bz2":
			_, _ = w.Write(v2BZ2)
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
						_, _ = spec.Stdout.Write([]byte("restic 0.17.3\n"))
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
