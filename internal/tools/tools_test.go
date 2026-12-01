package tools

import (
	"archive/zip"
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
)

const (
	// bzip2-compressed "#!/bin/sh\necho restic-0.17.3\n"
	resticBZ2V1Base64 = "QlpoOTFBWSZTWa5BObMAAAJZgAAQaAPogBphnAAgACKADJtRk0KBpoZGTE0FvUGmlPcAFU28jvhnIs/F3JFOFCQrkE5swA=="
	// bzip2-compressed "#!/bin/sh\necho restic-0.18.0\n"
	resticBZ2V2Base64 = "QlpoOTFBWSZTWTnCAAEAAAJZgAAQaAPgQBphnAAgADFMJpoDTEKAZMnqNMhBs3G8myrQBmXziIJ4RD+LuSKcKEgc4QAAgA=="
)

func mustDecodeBase64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("decode base64: %v", err)
	}
	return b
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func makeZipBytes(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %q: %v", name, err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatalf("zip write %q: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func TestChecksumAndVersionParsers(t *testing.T) {
	validDigest := strings.Repeat("a", 64)
	sumFile := []byte("# comment\n" + validDigest + "  *restic_0.18.0_linux_amd64.bz2\n" + strings.Repeat("b", 64) + "  ./other.zip\n")

	if got, err := parseSHA256Sum(sumFile, "restic_0.18.0_linux_amd64.bz2"); err != nil || got != validDigest {
		t.Fatalf("parseSHA256Sum got (%q, %v), want (%q, nil)", got, err, validDigest)
	}
	if _, err := parseSHA256Sum(sumFile, "missing.bz2"); err == nil {
		t.Fatalf("expected error for missing checksum entry")
	}
	if _, err := parseSHA256Sum([]byte("not-hex  restic.bz2\n"), "restic.bz2"); err == nil {
		t.Fatalf("expected error for invalid hex digest")
	}

	digest, label, err := parseSingleSHA256Sum([]byte(strings.ToUpper(validDigest) + "  mc.RELEASE.2025-08-13T08-35-41Z\n"))
	if err != nil || digest != validDigest || parseMCReleaseVersion(label) != "RELEASE.2025-08-13T08-35-41Z" {
		t.Fatalf("parseSingleSHA256Sum got (%q, %q, %v)", digest, label, err)
	}
	if _, _, err := parseSingleSHA256Sum([]byte("   \n")); err == nil {
		t.Fatalf("expected error on empty checksum file")
	}

	if v, err := parseResticVersionTag("v0.18.0"); err != nil || v != "0.18.0" {
		t.Fatalf("parseResticVersionTag got (%q, %v)", v, err)
	}
	if _, err := parseResticVersionTag("../bad"); err == nil {
		t.Fatalf("expected error on invalid restic tag")
	}

	if v, err := parseRcloneVersionText([]byte("rclone v1.69.1\n")); err != nil || v != "1.69.1" {
		t.Fatalf("parseRcloneVersionText got (%q, %v)", v, err)
	}
	if _, err := parseRcloneVersionText([]byte("invalid\n")); err == nil {
		t.Fatalf("expected error on invalid rclone version")
	}
}

func TestPlatformMappings(t *testing.T) {
	if osName, archName, fmtKind, err := mapResticPlatform("linux", "amd64"); err != nil || osName != "linux" || archName != "amd64" || fmtKind != formatBZ2 {
		t.Fatalf("restic linux/amd64 got (%q, %q, %q, %v)", osName, archName, fmtKind, err)
	}
	if _, _, fmtKind, err := mapResticPlatform("windows", "amd64"); err != nil || fmtKind != formatZip {
		t.Fatalf("restic windows/amd64 got fmt=%q err=%v", fmtKind, err)
	}
	if _, _, _, err := mapResticPlatform("plan9", "amd64"); err == nil {
		t.Fatalf("expected unsupported OS error for restic")
	}

	if osName, archName, err := mapRclonePlatform("darwin", "arm"); err != nil || osName != "osx" || archName != "arm-v7" {
		t.Fatalf("rclone darwin/arm got (%q, %q, %v)", osName, archName, err)
	}
	if _, _, err := mapRclonePlatform("linux", "riscv64"); err == nil {
		t.Fatalf("expected unsupported arch error for rclone")
	}

	if osName, archName, err := mapMCPlatform("linux", "arm64"); err != nil || osName != "linux" || archName != "arm64" {
		t.Fatalf("mc linux/arm64 got (%q, %q, %v)", osName, archName, err)
	}
	if _, _, err := mapMCPlatform("freebsd", "amd64"); err == nil {
		t.Fatalf("expected unsupported OS error for mc")
	}
}

func TestManagerResticInstallCooldownAndUpdate(t *testing.T) {
	v1BZ2 := mustDecodeBase64(t, resticBZ2V1Base64)
	v2BZ2 := mustDecodeBase64(t, resticBZ2V2Base64)
	v1Sum := sha256Hex(v1BZ2)
	v2Sum := sha256Hex(v2BZ2)

	var (
		currentVer   atomic.Value
		metaHits     atomic.Int32
		downloadHits atomic.Int32
	)
	currentVer.Store("0.17.3")

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ver := currentVer.Load().(string)
		switch r.URL.Path {
		case "/repos/restic/restic/releases/latest":
			metaHits.Add(1)
			_, _ = w.Write([]byte(`{"tag_name":"v` + ver + `"}`))
		case "/restic/restic/releases/download/v0.17.3/SHA256SUMS":
			_, _ = w.Write([]byte(v1Sum + "  restic_0.17.3_linux_amd64.bz2\n"))
		case "/restic/restic/releases/download/v0.17.3/restic_0.17.3_linux_amd64.bz2":
			downloadHits.Add(1)
			http.Redirect(w, r, "/cdn/restic-v1.bz2", http.StatusFound)
		case "/cdn/restic-v1.bz2":
			_, _ = w.Write(v1BZ2)
		case "/restic/restic/releases/download/v0.18.0/SHA256SUMS":
			_, _ = w.Write([]byte(v2Sum + "  restic_0.18.0_linux_amd64.bz2\n"))
		case "/restic/restic/releases/download/v0.18.0/restic_0.18.0_linux_amd64.bz2":
			downloadHits.Add(1)
			_, _ = w.Write(v2BZ2)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "bin")
	mgr := &Manager{
		Dir:        dir,
		GOOS:       "linux",
		GOARCH:     "amd64",
		Timeout:    10 * time.Second,
		Now:        func() time.Time { return now },
		HTTPClient: srv.Client(),
		Endpoints: Endpoints{
			ResticAPI:      srv.URL,
			ResticDownload: srv.URL,
		},
	}

	// 1. First run auto-installs missing binary even if autoUpdate is false.
	res, err := mgr.Ensure(context.Background(), "restic", false, 24*time.Hour, false)
	if err != nil {
		t.Fatalf("first install failed: %v", err)
	}
	if res.Action != ActionInstalled || res.Version != "0.17.3" {
		t.Fatalf("first install got %+v, want installed 0.17.3", res)
	}
	gotBin, err := os.ReadFile(res.Path)
	if err != nil || !strings.Contains(string(gotBin), "restic-0.17.3") {
		t.Fatalf("installed binary content unexpected: err=%v content=%q", err, string(gotBin))
	}

	// 2. Within cooldown, Ensure makes zero HTTP calls.
	prevMeta := metaHits.Load()
	prevDL := downloadHits.Load()
	now = now.Add(2 * time.Hour)
	res, err = mgr.Ensure(context.Background(), "restic", true, 24*time.Hour, false)
	if err != nil || res.Action != ActionCooldown {
		t.Fatalf("cooldown got (%+v, %v), want cooldown", res, err)
	}
	if metaHits.Load() != prevMeta || downloadHits.Load() != prevDL {
		t.Fatalf("cooldown must not issue HTTP requests")
	}

	// 3. After cooldown with same version: checks metadata only, skips archive download.
	now = now.Add(23 * time.Hour)
	res, err = mgr.Ensure(context.Background(), "restic", true, 24*time.Hour, false)
	if err != nil || res.Action != ActionUpToDate || res.Version != "0.17.3" {
		t.Fatalf("up_to_date got (%+v, %v)", res, err)
	}
	if downloadHits.Load() != prevDL {
		t.Fatalf("up-to-date check must not re-download archive")
	}

	// 4. Newer version + forceUpdate bypasses cooldown and atomically updates binary.
	currentVer.Store("0.18.0")
	res, err = mgr.Ensure(context.Background(), "restic", true, 24*time.Hour, true)
	if err != nil || res.Action != ActionUpdated || res.Version != "0.18.0" || res.PreviousVersion != "0.17.3" {
		t.Fatalf("update got (%+v, %v)", res, err)
	}
	gotBin, err = os.ReadFile(res.Path)
	if err != nil || !strings.Contains(string(gotBin), "restic-0.18.0") {
		t.Fatalf("updated binary content unexpected: err=%v content=%q", err, string(gotBin))
	}

	// 5. Status reflects installed state and next check time.
	st := mgr.Status("restic", 24*time.Hour)
	if !st.Installed || st.Version != "0.18.0" || !st.NextCheckAt.Equal(now.UTC().Add(24*time.Hour)) {
		t.Fatalf("unexpected status: %+v", st)
	}
}

func TestManagerRcloneAndMCProviders(t *testing.T) {
	rcloneZip := makeZipBytes(t, map[string][]byte{
		"rclone-v1.69.1-linux-amd64/README.txt": []byte("docs\n"),
		"rclone-v1.69.1-linux-amd64/rclone":     []byte("#!/bin/sh\necho rclone-1.69.1\n"),
	})
	rcloneSum := sha256Hex(rcloneZip)

	mcBin := []byte("#!/bin/sh\necho mc-release\n")
	mcSum := sha256Hex(mcBin)
	var mcDownloads atomic.Int32

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version.txt":
			_, _ = w.Write([]byte("rclone v1.69.1\n"))
		case "/v1.69.1/SHA256SUMS":
			_, _ = w.Write([]byte(rcloneSum + "  rclone-v1.69.1-linux-amd64.zip\n"))
		case "/v1.69.1/rclone-v1.69.1-linux-amd64.zip":
			_, _ = w.Write(rcloneZip)
		case "/client/mc/release/linux-amd64/mc.sha256sum":
			_, _ = w.Write([]byte(mcSum + "  mc.RELEASE.2025-08-13T08-35-41Z\n"))
		case "/client/mc/release/linux-amd64/mc":
			mcDownloads.Add(1)
			_, _ = w.Write(mcBin)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "bin")
	mgr := &Manager{
		Dir:        dir,
		GOOS:       "linux",
		GOARCH:     "amd64",
		Timeout:    10 * time.Second,
		HTTPClient: srv.Client(),
		Endpoints: Endpoints{
			Rclone: srv.URL,
			MC:     srv.URL,
		},
	}

	res, err := mgr.Ensure(context.Background(), "rclone", true, 24*time.Hour, false)
	if err != nil || res.Action != ActionInstalled || res.Version != "1.69.1" {
		t.Fatalf("rclone install got (%+v, %v)", res, err)
	}
	got, err := os.ReadFile(res.Path)
	if err != nil || !strings.Contains(string(got), "rclone-1.69.1") {
		t.Fatalf("rclone binary unexpected: err=%v content=%q", err, string(got))
	}

	res, err = mgr.Ensure(context.Background(), "mc", true, 24*time.Hour, false)
	if err != nil || res.Action != ActionInstalled || res.Version != "RELEASE.2025-08-13T08-35-41Z" {
		t.Fatalf("mc install got (%+v, %v)", res, err)
	}
	if mcDownloads.Load() != 1 {
		t.Fatalf("expected 1 mc download, got %d", mcDownloads.Load())
	}

	// Forced re-check with matching SHA-256 skips re-downloading mc.
	res, err = mgr.Ensure(context.Background(), "mc", true, 24*time.Hour, true)
	if err != nil || res.Action != ActionUpToDate {
		t.Fatalf("mc force check got (%+v, %v), want up_to_date", res, err)
	}
	if mcDownloads.Load() != 1 {
		t.Fatalf("expected mc download count to remain 1 when SHA-256 matches, got %d", mcDownloads.Load())
	}
}

func TestManagerSecurityGuards(t *testing.T) {
	t.Run("checksum mismatch aborts install and preserves existing binary", func(t *testing.T) {
		badPayload := []byte("tampered-binary")
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/client/mc/release/linux-amd64/mc.sha256sum":
				_, _ = w.Write([]byte(strings.Repeat("f", 64) + "  mc.RELEASE.2026-01-01T00-00-00Z\n"))
			case "/client/mc/release/linux-amd64/mc":
				_, _ = w.Write(badPayload)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		dir := t.TempDir()
		existing := filepath.Join(dir, "mc")
		if err := os.WriteFile(existing, []byte("original-good-mc"), 0o755); err != nil {
			t.Fatal(err)
		}
		mgr := &Manager{
			Dir:        dir,
			GOOS:       "linux",
			GOARCH:     "amd64",
			HTTPClient: srv.Client(),
			Endpoints:  Endpoints{MC: srv.URL},
		}
		if _, err := mgr.Ensure(context.Background(), "mc", true, 0, true); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
			t.Fatalf("expected SHA-256 mismatch error, got %v", err)
		}
		got, err := os.ReadFile(existing)
		if err != nil || string(got) != "original-good-mc" {
			t.Fatalf("existing binary was modified after checksum failure: err=%v content=%q", err, string(got))
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.Contains(e.Name(), ".dl.") || strings.Contains(e.Name(), ".bin.") {
				t.Fatalf("leftover temp file after failure: %q", e.Name())
			}
		}
	})

	t.Run("rejects plain HTTP endpoint", func(t *testing.T) {
		httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("insecure"))
		}))
		defer httpSrv.Close()

		mgr := &Manager{
			Dir:        t.TempDir(),
			GOOS:       "linux",
			GOARCH:     "amd64",
			HTTPClient: httpSrv.Client(),
			Endpoints:  Endpoints{MC: httpSrv.URL},
		}
		if _, err := mgr.Ensure(context.Background(), "mc", true, 0, true); err == nil || !strings.Contains(err.Error(), "must use https") {
			t.Fatalf("expected HTTPS enforcement error, got %v", err)
		}
	})

	t.Run("rejects redirect to disallowed host", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://evil.example.invalid/mc", http.StatusFound)
		}))
		defer srv.Close()

		mgr := &Manager{
			Dir:        t.TempDir(),
			GOOS:       "linux",
			GOARCH:     "amd64",
			HTTPClient: srv.Client(),
			Endpoints:  Endpoints{MC: srv.URL},
		}
		if _, err := mgr.Ensure(context.Background(), "mc", true, 0, true); err == nil || !strings.Contains(err.Error(), "not in allowlist") {
			t.Fatalf("expected redirect host allowlist rejection, got %v", err)
		}
	})

	t.Run("rejects symlink destination directory and binary", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix symlink test")
		}
		base := t.TempDir()
		realDir := filepath.Join(base, "real")
		if err := os.MkdirAll(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		symDir := filepath.Join(base, "sym")
		if err := os.Symlink(realDir, symDir); err != nil {
			t.Fatal(err)
		}
		mgr := &Manager{Dir: symDir, GOOS: "linux", GOARCH: "amd64"}
		if _, err := mgr.Ensure(context.Background(), "mc", false, 0, false); err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("expected symlink dir rejection, got %v", err)
		}

		realTarget := filepath.Join(realDir, "other")
		if err := os.WriteFile(realTarget, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realTarget, filepath.Join(realDir, "mc")); err != nil {
			t.Fatal(err)
		}
		mgr2 := &Manager{Dir: realDir, GOOS: "linux", GOARCH: "amd64"}
		if _, err := mgr2.Ensure(context.Background(), "mc", false, 0, false); err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("expected symlink binary rejection, got %v", err)
		}
	})
}
