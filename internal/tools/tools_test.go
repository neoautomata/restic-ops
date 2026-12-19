package tools

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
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
	// bzip2-compressed empty payload (0 bytes)
	emptyBZ2Base64 = "QlpoORdyRThQkAAAAAA="
)

func writeResp(t *testing.T, w http.ResponseWriter, data []byte) {
	t.Helper()
	if _, err := w.Write(data); err != nil {
		t.Errorf("write HTTP response: %v", err)
	}
}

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
			if got := r.Header.Get("Accept"); got != "application/vnd.github+json" {
				t.Errorf("restic metadata request Accept header = %q, want application/vnd.github+json", got)
			}
			metaHits.Add(1)
			writeResp(t, w, []byte(`{"tag_name":"v`+ver+`"}`))
		case "/restic/restic/releases/download/v0.17.3/SHA256SUMS":
			if got := r.Header.Get("Accept"); got != "" {
				t.Errorf("checksum request must not send Accept header, got %q", got)
			}
			writeResp(t, w, []byte(v1Sum+"  restic_0.17.3_linux_amd64.bz2\n"))
		case "/restic/restic/releases/download/v0.17.3/restic_0.17.3_linux_amd64.bz2":
			if got := r.Header.Get("Accept"); got != "" {
				t.Errorf("download request must not send Accept header, got %q", got)
			}
			downloadHits.Add(1)
			http.Redirect(w, r, "/cdn/restic-v1.bz2", http.StatusFound)
		case "/cdn/restic-v1.bz2":
			writeResp(t, w, v1BZ2)
		case "/restic/restic/releases/download/v0.18.0/SHA256SUMS":
			writeResp(t, w, []byte(v2Sum+"  restic_0.18.0_linux_amd64.bz2\n"))
		case "/restic/restic/releases/download/v0.18.0/restic_0.18.0_linux_amd64.bz2":
			downloadHits.Add(1)
			writeResp(t, w, v2BZ2)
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
			writeResp(t, w, []byte("rclone v1.69.1\n"))
		case "/v1.69.1/SHA256SUMS":
			writeResp(t, w, []byte(rcloneSum+"  rclone-v1.69.1-linux-amd64.zip\n"))
		case "/v1.69.1/rclone-v1.69.1-linux-amd64.zip":
			writeResp(t, w, rcloneZip)
		case "/client/mc/release/linux-amd64/mc.sha256sum":
			writeResp(t, w, []byte(mcSum+"  mc.RELEASE.2025-08-13T08-35-41Z\n"))
		case "/client/mc/release/linux-amd64/mc":
			mcDownloads.Add(1)
			writeResp(t, w, mcBin)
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
				writeResp(t, w, []byte(strings.Repeat("f", 64)+"  mc.RELEASE.2026-01-01T00-00-00Z\n"))
			case "/client/mc/release/linux-amd64/mc":
				writeResp(t, w, badPayload)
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
		if _, err := mgr.Ensure(context.Background(), "mc", true, 0, true); err == nil || !strings.Contains(err.Error(), "SHA-256 does not match") {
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
			writeResp(t, w, []byte("insecure"))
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
			// Skip symlink test on Windows because unprivileged accounts cannot create symbolic links.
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
		if _, err := mgr.Ensure(context.Background(), "mc", false, 0, false); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("expected ErrUnsafePath for symlink dir, got %v", err)
		}

		realTarget := filepath.Join(realDir, "other")
		if err := os.WriteFile(realTarget, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realTarget, filepath.Join(realDir, "mc")); err != nil {
			t.Fatal(err)
		}
		mgr2 := &Manager{Dir: realDir, GOOS: "linux", GOARCH: "amd64"}
		if _, err := mgr2.Ensure(context.Background(), "mc", false, 0, false); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("expected ErrUnsafePath for symlink binary, got %v", err)
		}
	})
}

func TestNewManagerAndNeedsWork(t *testing.T) {
	mDefault := NewManager("/tmp/tools", 0)
	if mDefault.Timeout != defaultDownloadTimeout {
		t.Fatalf("NewManager default timeout = %v, want %v", mDefault.Timeout, defaultDownloadTimeout)
	}
	if mDefault.GOOS != runtime.GOOS || mDefault.GOARCH != runtime.GOARCH || mDefault.Now == nil {
		t.Fatalf("NewManager defaults not initialized: %+v", mDefault)
	}

	mCustom := NewManager("/tmp/tools", 30*time.Second)
	if mCustom.Timeout != 30*time.Second {
		t.Fatalf("NewManager custom timeout = %v, want 30s", mCustom.Timeout)
	}

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	mgr := &Manager{
		Dir:    dir,
		GOOS:   "linux",
		GOARCH: "amd64",
		Now:    func() time.Time { return now },
	}

	// Invalid tool names never need work.
	if mgr.NeedsWork("../../bin/sh", true, time.Hour, true) {
		t.Fatalf("NeedsWork must return false for invalid tool name")
	}

	// Missing binary needs work even when autoUpdate is false.
	if !mgr.NeedsWork("restic", false, time.Hour, false) {
		t.Fatalf("NeedsWork must return true when binary is missing")
	}

	// Install binary without state file.
	if err := os.WriteFile(mgr.BinaryPath("restic"), []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if mgr.NeedsWork("restic", false, time.Hour, false) {
		t.Fatalf("NeedsWork must return false when binary exists and autoUpdate is false")
	}
	if !mgr.NeedsWork("restic", false, time.Hour, true) {
		t.Fatalf("NeedsWork must return true when forceUpdate is true")
	}
	if !mgr.NeedsWork("restic", true, 0, false) {
		t.Fatalf("NeedsWork must return true when interval <= 0")
	}
	if !mgr.NeedsWork("restic", true, time.Hour, false) {
		t.Fatalf("NeedsWork must return true when state entry is missing")
	}

	// Save a recent check timestamp: within cooldown -> false.
	if err := saveState(dir, stateFile{
		Tools: map[string]ToolState{
			"restic": {Version: "0.18.0", CheckedAt: now.Add(-10 * time.Minute)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if mgr.NeedsWork("restic", true, time.Hour, false) {
		t.Fatalf("NeedsWork must return false within cooldown")
	}

	// Advance clock past cooldown -> true.
	now = now.Add(time.Hour)
	if !mgr.NeedsWork("restic", true, time.Hour, false) {
		t.Fatalf("NeedsWork must return true after cooldown expires")
	}

	// Backward clock skew (CheckedAt in future) -> cooldown expired -> true.
	now = now.Add(-2 * time.Hour)
	if !mgr.NeedsWork("restic", true, time.Hour, false) {
		t.Fatalf("NeedsWork must return true on backward clock skew")
	}
}

func TestInvalidToolNamesRejected(t *testing.T) {
	dir := t.TempDir()
	mgr := &Manager{Dir: dir, GOOS: "linux", GOARCH: "amd64"}
	badTools := []string{"", "../../bin/sh", "restic/..", "unknown", "RESTIC"}

	for _, tool := range badTools {
		if got := mgr.BinaryPath(tool); got != "" {
			t.Fatalf("BinaryPath(%q) = %q, want empty string", tool, got)
		}
		if mgr.NeedsWork(tool, true, time.Hour, true) {
			t.Fatalf("NeedsWork(%q) = true, want false", tool)
		}
		st := mgr.Status(tool, time.Hour)
		if st.Tool != tool || st.Path != "" || st.Installed {
			t.Fatalf("Status(%q) = %+v, want empty StatusEntry", tool, st)
		}
		if _, err := mgr.Ensure(context.Background(), tool, true, time.Hour, true); err == nil {
			t.Fatalf("Ensure(%q) succeeded, want error", tool)
		}
	}
}

func TestStrictVersionAndURLValidation(t *testing.T) {
	badTags := []string{"", "v", "v1.0?x=1", "v1.0#frag", "v1.0%20", "v1..0", "../bad", "very-bad"}
	for _, tag := range badTags {
		if _, err := parseResticVersionTag(tag); err == nil {
			t.Fatalf("parseResticVersionTag(%q) succeeded, want error", tag)
		}
	}
	for _, good := range []string{"v0.18.0", "0.18.0-rc1", "v1.2.3-beta.1"} {
		if _, err := parseResticVersionTag(good); err != nil {
			t.Fatalf("parseResticVersionTag(%q) failed: %v", good, err)
		}
	}

	badRclone := []string{"", "invalid\n", "rclone very-bad-response\n", "rclone v1.0?x=1\n", "rclone v1..2\n", "rclone v1.0#f\n"}
	for _, raw := range badRclone {
		if _, err := parseRcloneVersionText([]byte(raw)); err == nil {
			t.Fatalf("parseRcloneVersionText(%q) succeeded, want error", raw)
		}
	}

	hosts := map[string]struct{}{"downloads.example.com": {}}
	urlCases := []struct {
		raw     string
		wantErr string
	}{
		{"https://user:pass@downloads.example.com/mc", "credentials"},
		{"https://downloads.example.com/mc#section", "fragment"},
		{"http://downloads.example.com/mc", "must use https"},
		{"https://evil.example.com/mc", "not in allowlist"},
	}
	for _, tc := range urlCases {
		u, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", tc.raw, err)
		}
		err = validateDownloadURL(u, hosts)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("validateDownloadURL(%q) = %v, want substring %q", tc.raw, err, tc.wantErr)
		}
	}
}

func TestArchiveEdgeCases(t *testing.T) {
	t.Run("corrupt bzip2", func(t *testing.T) {
		var out bytes.Buffer
		if err := extractBzip2(strings.NewReader("not-bzip2-data"), &out, maxExtractedBytes); err == nil {
			t.Fatalf("expected error on corrupt bzip2")
		}
	})

	t.Run("empty bzip2", func(t *testing.T) {
		emptyBZ2 := mustDecodeBase64(t, emptyBZ2Base64)
		var out bytes.Buffer
		if err := extractBzip2(bytes.NewReader(emptyBZ2), &out, maxExtractedBytes); err == nil || !strings.Contains(err.Error(), "empty output") {
			t.Fatalf("expected empty output error on empty bzip2, got %v", err)
		}
	})

	t.Run("zip with symlink member is skipped", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)

		// Add a symlink member named rclone.
		symHeader := &zip.FileHeader{Name: "rclone-v1/rclone"}
		symHeader.SetMode(os.ModeSymlink | 0o777)
		sw, err := zw.CreateHeader(symHeader)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sw.Write([]byte("/etc/passwd")); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}

		zipPath := filepath.Join(t.TempDir(), "sym.zip")
		if err := os.WriteFile(zipPath, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := extractZipBinary(zipPath, "rclone", "rclone", &out, maxExtractedBytes); err == nil || !strings.Contains(err.Error(), "does not contain binary") {
			t.Fatalf("expected symlink-only zip rejection, got %v", err)
		}
	})

	t.Run("zip missing member", func(t *testing.T) {
		zipPath := filepath.Join(t.TempDir(), "missing.zip")
		if err := os.WriteFile(zipPath, makeZipBytes(t, map[string][]byte{"README.txt": []byte("hi")}), 0o644); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := extractZipBinary(zipPath, "rclone", "rclone", &out, maxExtractedBytes); err == nil || !strings.Contains(err.Error(), "does not contain binary") {
			t.Fatalf("expected missing binary error, got %v", err)
		}
	})

	t.Run("zip duplicate member", func(t *testing.T) {
		zipPath := filepath.Join(t.TempDir(), "dup.zip")
		data := makeZipBytes(t, map[string][]byte{
			"a/rclone": []byte("one"),
			"b/rclone": []byte("two"),
		})
		if err := os.WriteFile(zipPath, data, 0o644); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := extractZipBinary(zipPath, "rclone", "rclone", &out, maxExtractedBytes); err == nil || !strings.Contains(err.Error(), "multiple matching binaries") {
			t.Fatalf("expected duplicate binary error, got %v", err)
		}
	})

	t.Run("zip empty member", func(t *testing.T) {
		zipPath := filepath.Join(t.TempDir(), "empty.zip")
		data := makeZipBytes(t, map[string][]byte{"rclone": []byte{}})
		if err := os.WriteFile(zipPath, data, 0o644); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := extractZipBinary(zipPath, "rclone", "rclone", &out, maxExtractedBytes); err == nil || !strings.Contains(err.Error(), "file is empty") {
			t.Fatalf("expected empty member error, got %v", err)
		}
	})

	t.Run("windows restic exe zip extraction", func(t *testing.T) {
		zipPath := filepath.Join(t.TempDir(), "restic-win.zip")
		want := []byte("MZ-fake-windows-restic")
		data := makeZipBytes(t, map[string][]byte{
			"restic_0.18.0_windows_amd64.exe": want,
		})
		if err := os.WriteFile(zipPath, data, 0o644); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := extractZipBinary(zipPath, "restic", "restic.exe", &out, maxExtractedBytes); err != nil {
			t.Fatalf("windows restic zip extraction failed: %v", err)
		}
		if !bytes.Equal(out.Bytes(), want) {
			t.Fatalf("extracted bytes = %q, want %q", out.Bytes(), want)
		}
	})
}

func TestStateRecoveryAndSymlinkFailClosed(t *testing.T) {
	mcBin := []byte("#!/bin/sh\necho mc-good\n")
	mcSum := sha256Hex(mcBin)
	var hits atomic.Int32

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/client/mc/release/linux-amd64/mc.sha256sum":
			writeResp(t, w, []byte(mcSum+"  mc.RELEASE.2026-01-01T00-00-00Z\n"))
		case "/client/mc/release/linux-amd64/mc":
			writeResp(t, w, mcBin)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Run("corrupt state file self-heals", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, stateFilename), []byte("{corrupt-json"), 0o644); err != nil {
			t.Fatal(err)
		}
		mgr := &Manager{
			Dir:        dir,
			GOOS:       "linux",
			GOARCH:     "amd64",
			HTTPClient: srv.Client(),
			Endpoints:  Endpoints{MC: srv.URL},
		}
		res, err := mgr.Ensure(context.Background(), "mc", true, time.Hour, false)
		if err != nil || res.Action != ActionInstalled {
			t.Fatalf("expected recovery install, got (%+v, %v)", res, err)
		}
		st, err := loadState(dir)
		if err != nil || st.Tools["mc"].SHA256 != mcSum {
			t.Fatalf("expected healed state file, got (%+v, %v)", st, err)
		}
	})

	t.Run("symlink state file fails closed before any HTTP request", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			// Skip symlink test on Windows because unprivileged accounts cannot create symbolic links.
			t.Skip("unix symlink test")
		}
		dir := t.TempDir()
		target := filepath.Join(dir, "other.json")
		if err := os.WriteFile(target, []byte(`{"tools":{}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, stateFilename)); err != nil {
			t.Fatal(err)
		}
		beforeHits := hits.Load()
		mgr := &Manager{
			Dir:        dir,
			GOOS:       "linux",
			GOARCH:     "amd64",
			HTTPClient: srv.Client(),
			Endpoints:  Endpoints{MC: srv.URL},
		}
		_, err := mgr.Ensure(context.Background(), "mc", true, time.Hour, false)
		if !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("expected ErrUnsafePath, got %v", err)
		}
		if hits.Load() != beforeHits {
			t.Fatalf("symlink state file must fail before issuing HTTP requests")
		}
	})

	t.Run("symlink tools dir fails NeedsWork and Ensure within cooldown", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			// Skip symlink test on Windows because unprivileged accounts cannot create symbolic links.
			t.Skip("unix symlink test")
		}
		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		base := t.TempDir()
		realDir := filepath.Join(base, "real-tools")
		if err := os.MkdirAll(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realDir, "mc"), mcBin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := saveState(realDir, stateFile{
			Tools: map[string]ToolState{
				"mc": {
					Version:   "2026-01-01T00-00-00Z",
					SHA256:    mcSum,
					CheckedAt: now.Add(-5 * time.Minute),
					UpdatedAt: now.Add(-5 * time.Minute),
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(base, "symlink-tools")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}

		for _, dirCandidate := range []string{linkDir, linkDir + "/"} {
			mgr := &Manager{
				Dir:        dirCandidate,
				GOOS:       "linux",
				GOARCH:     "amd64",
				Now:        func() time.Time { return now },
				HTTPClient: srv.Client(),
				Endpoints:  Endpoints{MC: srv.URL},
			}
			if st := mgr.Status("mc", time.Hour); st.Installed {
				t.Fatalf("Status(dir=%q) must report Installed=false for symlinked tools dir", dirCandidate)
			}
			for _, autoUpdate := range []bool{false, true} {
				if !mgr.NeedsWork("mc", autoUpdate, time.Hour, false) {
					t.Fatalf("NeedsWork(dir=%q, autoUpdate=%v) must return true for symlinked tools dir", dirCandidate, autoUpdate)
				}
				beforeHits := hits.Load()
				_, err := mgr.Ensure(context.Background(), "mc", autoUpdate, time.Hour, false)
				if !errors.Is(err, ErrUnsafePath) {
					t.Fatalf("Ensure(dir=%q, autoUpdate=%v) expected ErrUnsafePath, got %v", dirCandidate, autoUpdate, err)
				}
				if hits.Load() != beforeHits {
					t.Fatalf("symlink tools dir (dir=%q, autoUpdate=%v) must fail before issuing HTTP requests", dirCandidate, autoUpdate)
				}
			}
		}
	})
}

func TestBinaryCorruptionRepairClockSkewAndActionPresent(t *testing.T) {
	v1BZ2 := mustDecodeBase64(t, resticBZ2V1Base64)
	v1Sum := sha256Hex(v1BZ2)
	mcBin := []byte("#!/bin/sh\necho mc-good\n")
	mcSum := sha256Hex(mcBin)
	var resticDL, mcDL, metaHits atomic.Int32

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/restic/restic/releases/latest":
			metaHits.Add(1)
			writeResp(t, w, []byte(`{"tag_name":"v0.17.3"}`))
		case "/restic/restic/releases/download/v0.17.3/SHA256SUMS":
			writeResp(t, w, []byte(v1Sum+"  restic_0.17.3_linux_amd64.bz2\n"))
		case "/restic/restic/releases/download/v0.17.3/restic_0.17.3_linux_amd64.bz2":
			resticDL.Add(1)
			writeResp(t, w, v1BZ2)
		case "/client/mc/release/linux-amd64/mc.sha256sum":
			writeResp(t, w, []byte(mcSum+"  mc.RELEASE.2026-01-01T00-00-00Z\n"))
		case "/client/mc/release/linux-amd64/mc":
			mcDL.Add(1)
			writeResp(t, w, mcBin)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	mgr := &Manager{
		Dir:        dir,
		GOOS:       "linux",
		GOARCH:     "amd64",
		Now:        func() time.Time { return now },
		HTTPClient: srv.Client(),
		Endpoints: Endpoints{
			ResticAPI:      srv.URL,
			ResticDownload: srv.URL,
			MC:             srv.URL,
		},
	}

	// Install restic and mc.
	if _, err := mgr.Ensure(context.Background(), "restic", true, 24*time.Hour, false); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Ensure(context.Background(), "mc", true, 24*time.Hour, false); err != nil {
		t.Fatal(err)
	}

	// ActionPresent when installed and autoUpdate is false makes zero HTTP requests.
	prevMeta := metaHits.Load()
	res, err := mgr.Ensure(context.Background(), "restic", false, 24*time.Hour, false)
	if err != nil || res.Action != ActionPresent {
		t.Fatalf("expected ActionPresent, got (%+v, %v)", res, err)
	}
	if metaHits.Load() != prevMeta {
		t.Fatalf("ActionPresent must not make HTTP requests")
	}

	// Externally corrupt both binaries on disk.
	if err := os.WriteFile(mgr.BinaryPath("restic"), []byte("corrupted"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mgr.BinaryPath("mc"), []byte("corrupted"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Force update detects mismatch on disk and repairs both binaries.
	res, err = mgr.Ensure(context.Background(), "restic", true, 24*time.Hour, true)
	if err != nil || res.Action != ActionUpdated {
		t.Fatalf("expected restic repair ActionUpdated, got (%+v, %v)", res, err)
	}
	if resticDL.Load() != 2 {
		t.Fatalf("expected restic re-download on corruption, got %d downloads", resticDL.Load())
	}
	gotRestic, err := os.ReadFile(mgr.BinaryPath("restic"))
	if err != nil || !strings.Contains(string(gotRestic), "restic-0.17.3") {
		t.Fatalf("restic binary not repaired: err=%v content=%q", err, string(gotRestic))
	}

	res, err = mgr.Ensure(context.Background(), "mc", true, 24*time.Hour, true)
	if err != nil || res.Action != ActionUpdated {
		t.Fatalf("expected mc repair ActionUpdated, got (%+v, %v)", res, err)
	}
	if mcDL.Load() != 2 {
		t.Fatalf("expected mc re-download on corruption, got %d downloads", mcDL.Load())
	}
	gotMC, err := os.ReadFile(mgr.BinaryPath("mc"))
	if err != nil || !bytes.Equal(gotMC, mcBin) {
		t.Fatalf("mc binary not repaired: err=%v content=%q", err, string(gotMC))
	}

	// Backward clock skew triggers an update check instead of staying in cooldown.
	now = now.Add(-2 * time.Hour)
	prevMeta = metaHits.Load()
	res, err = mgr.Ensure(context.Background(), "restic", true, 24*time.Hour, false)
	if err != nil || res.Action != ActionUpToDate {
		t.Fatalf("expected backward clock skew to check upstream and return ActionUpToDate, got (%+v, %v)", res, err)
	}
	if metaHits.Load() != prevMeta+1 {
		t.Fatalf("expected metadata check on backward clock skew")
	}
}

func TestHTTPErrorsAndRedirectGuards(t *testing.T) {
	t.Run("HTTP 500 error", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "upstream failure", http.StatusInternalServerError)
		}))
		defer srv.Close()

		mgr := &Manager{
			Dir:        t.TempDir(),
			GOOS:       "linux",
			GOARCH:     "amd64",
			HTTPClient: srv.Client(),
			Endpoints:  Endpoints{MC: srv.URL},
		}
		if _, err := mgr.Ensure(context.Background(), "mc", true, 0, true); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatalf("expected HTTP 500 error, got %v", err)
		}
	})

	t.Run("more than 5 redirects rejected", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, r.URL.Path, http.StatusFound)
		}))
		defer srv.Close()

		mgr := &Manager{
			Dir:        t.TempDir(),
			GOOS:       "linux",
			GOARCH:     "amd64",
			HTTPClient: srv.Client(),
			Endpoints:  Endpoints{MC: srv.URL},
		}
		if _, err := mgr.Ensure(context.Background(), "mc", true, 0, true); err == nil || !strings.Contains(err.Error(), "stopped after 5 redirects") {
			t.Fatalf("expected redirect limit error, got %v", err)
		}
	})

	t.Run("HTTPS to HTTP downgrade redirect rejected", func(t *testing.T) {
		plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeResp(t, w, []byte("downgraded"))
		}))
		defer plainSrv.Close()

		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, plainSrv.URL+"/mc", http.StatusFound)
		}))
		defer tlsSrv.Close()

		mgr := &Manager{
			Dir:        t.TempDir(),
			GOOS:       "linux",
			GOARCH:     "amd64",
			HTTPClient: tlsSrv.Client(),
			Endpoints:  Endpoints{MC: tlsSrv.URL},
		}
		if _, err := mgr.Ensure(context.Background(), "mc", true, 0, true); err == nil || !strings.Contains(err.Error(), "must use https") {
			t.Fatalf("expected HTTPS downgrade rejection, got %v", err)
		}
	})
}

func TestSecurityBoundaryCapsAndSpecialFiles(t *testing.T) {
	t.Run("copyBounded enforces exact byte cap", func(t *testing.T) {
		var out bytes.Buffer
		n, err := copyBounded(&out, strings.NewReader("12345678"), 8)
		if err != nil || n != 8 || out.String() != "12345678" {
			t.Fatalf("copyBounded at exact cap got (%d, %v, %q), want (8, nil, 12345678)", n, err, out.String())
		}
		out.Reset()
		if _, err := copyBounded(&out, strings.NewReader("123456789"), 8); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected copyBounded cap error, got %v", err)
		}
	})

	t.Run("extractBzip2 rejects payload exceeding maxBytes", func(t *testing.T) {
		v1BZ2 := mustDecodeBase64(t, resticBZ2V1Base64)
		var out bytes.Buffer
		if err := extractBzip2(bytes.NewReader(v1BZ2), &out, 10); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected bzip2 size cap error, got %v", err)
		}
	})

	t.Run("extractZipBinary rejects payload exceeding maxBytes", func(t *testing.T) {
		zipPath := filepath.Join(t.TempDir(), "bomb.zip")
		data := makeZipBytes(t, map[string][]byte{
			"rclone-v1/rclone": bytes.Repeat([]byte("A"), 128),
		})
		if err := os.WriteFile(zipPath, data, 0o644); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := extractZipBinary(zipPath, "rclone", "rclone", &out, 32); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected zip size cap error, got %v", err)
		}
	})

	t.Run("fetchBytes enforces metadata response size cap", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/exact":
				writeResp(t, w, bytes.Repeat([]byte("x"), 16))
			case "/oversized":
				writeResp(t, w, bytes.Repeat([]byte("x"), 17))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		mgr := &Manager{
			Dir:        t.TempDir(),
			HTTPClient: srv.Client(),
		}
		hosts := []string{extractHost(srv.URL)}

		got, err := mgr.fetchBytes(context.Background(), srv.URL+"/exact", hosts, 16, "")
		if err != nil || len(got) != 16 {
			t.Fatalf("fetchBytes exact cap got (len=%d, err=%v), want (16, nil)", len(got), err)
		}
		if _, err := mgr.fetchBytes(context.Background(), srv.URL+"/oversized", hosts, 16, ""); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected fetchBytes size cap error, got %v", err)
		}
	})

	t.Run("loadState and Ensure reject FIFO state file without blocking", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			// Skip FIFO test on Windows because Windows does not support POSIX named pipes.
			t.Skip("POSIX FIFOs are not supported on Windows")
		}
		dir := t.TempDir()
		fifoPath := filepath.Join(dir, stateFilename)
		if out, err := exec.Command("mkfifo", fifoPath).CombinedOutput(); err != nil {
			t.Fatalf("mkfifo failed: %v (%s)", err, string(out))
		}

		start := time.Now()
		if _, err := loadState(dir); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("loadState on FIFO expected ErrUnsafePath, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("loadState blocked on FIFO for %v", elapsed)
		}

		var hits atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			http.NotFound(w, nil)
		}))
		defer srv.Close()

		mgr := &Manager{
			Dir:        dir,
			GOOS:       "linux",
			GOARCH:     "amd64",
			HTTPClient: srv.Client(),
			Endpoints:  Endpoints{MC: srv.URL},
		}
		start = time.Now()
		if _, err := mgr.Ensure(context.Background(), "mc", true, time.Hour, false); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("Ensure on FIFO state file expected ErrUnsafePath, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("Ensure blocked on FIFO state file for %v", elapsed)
		}
		if hits.Load() != 0 {
			t.Fatalf("Ensure with FIFO state file must fail before issuing HTTP requests")
		}
	})

	t.Run("fileSHA256 hashes regular file and rejects symlink and FIFO", func(t *testing.T) {
		dir := t.TempDir()
		regPath := filepath.Join(dir, "bin")
		payload := []byte("regular-binary-content")
		if err := os.WriteFile(regPath, payload, 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := fileSHA256(regPath)
		if err != nil || got != sha256Hex(payload) {
			t.Fatalf("fileSHA256 regular file got (%q, %v), want (%q, nil)", got, err, sha256Hex(payload))
		}

		if runtime.GOOS == "windows" {
			// Skip symlink and FIFO checks on Windows because they require POSIX primitives.
			t.Skip("unix symlink and FIFO test")
		}
		symPath := filepath.Join(dir, "sym-bin")
		if err := os.Symlink(regPath, symPath); err != nil {
			t.Fatal(err)
		}
		if _, err := fileSHA256(symPath); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("fileSHA256 on symlink expected ErrUnsafePath, got %v", err)
		}

		fifoPath := filepath.Join(dir, "fifo-bin")
		if out, err := exec.Command("mkfifo", fifoPath).CombinedOutput(); err != nil {
			t.Fatalf("mkfifo failed: %v (%s)", err, string(out))
		}
		start := time.Now()
		if _, err := fileSHA256(fifoPath); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("fileSHA256 on FIFO expected ErrUnsafePath, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("fileSHA256 blocked on FIFO for %v", elapsed)
		}
	})

	t.Run("installed raw and extracted binaries have executable mode", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			// Skip POSIX permission check on Windows because Windows does not use Unix mode bits.
			t.Skip("unix file mode test")
		}
		v1BZ2 := mustDecodeBase64(t, resticBZ2V1Base64)
		v1Sum := sha256Hex(v1BZ2)
		mcBin := []byte("#!/bin/sh\necho mc\n")
		mcSum := sha256Hex(mcBin)

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/restic/restic/releases/latest":
				writeResp(t, w, []byte(`{"tag_name":"v0.17.3"}`))
			case "/restic/restic/releases/download/v0.17.3/SHA256SUMS":
				writeResp(t, w, []byte(v1Sum+"  restic_0.17.3_linux_amd64.bz2\n"))
			case "/restic/restic/releases/download/v0.17.3/restic_0.17.3_linux_amd64.bz2":
				writeResp(t, w, v1BZ2)
			case "/client/mc/release/linux-amd64/mc.sha256sum":
				writeResp(t, w, []byte(mcSum+"  mc.RELEASE.2026-01-01T00-00-00Z\n"))
			case "/client/mc/release/linux-amd64/mc":
				writeResp(t, w, mcBin)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		mgr := &Manager{
			Dir:        t.TempDir(),
			GOOS:       "linux",
			GOARCH:     "amd64",
			HTTPClient: srv.Client(),
			Endpoints: Endpoints{
				ResticAPI:      srv.URL,
				ResticDownload: srv.URL,
				MC:             srv.URL,
			},
		}
		for _, tool := range []string{"restic", "mc"} {
			res, err := mgr.Ensure(context.Background(), tool, false, 0, false)
			if err != nil {
				t.Fatalf("Ensure(%q) failed: %v", tool, err)
			}
			info, err := os.Stat(res.Path)
			if err != nil {
				t.Fatalf("stat %q: %v", res.Path, err)
			}
			if perm := info.Mode().Perm(); perm != 0o755 {
				t.Fatalf("%s mode = %04o, want 0755", tool, perm)
			}
		}
	})

	t.Run("directory mode checks reject NTFS junctions and non-directories", func(t *testing.T) {
		cases := []struct {
			name     string
			mode     os.FileMode
			wantSafe bool
			wantErr  string
		}{
			{
				name:     "regular directory",
				mode:     os.ModeDir | 0o755,
				wantSafe: true,
			},
			{
				name:     "NTFS directory junction",
				mode:     os.ModeDir | os.ModeIrregular | 0o755,
				wantSafe: false,
				wantErr:  "must not be a symbolic link or junction",
			},
			{
				name:     "symbolic link",
				mode:     os.ModeSymlink | 0o777,
				wantSafe: false,
				wantErr:  "must not be a symbolic link",
			},
			{
				name:     "regular file",
				mode:     0o644,
				wantSafe: false,
				wantErr:  "is not a directory",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := isRegularDirMode(tc.mode); got != tc.wantSafe {
					t.Fatalf("isRegularDirMode(%v) = %v, want %v", tc.mode, got, tc.wantSafe)
				}
				err := checkSafeDirMode("/tmp/tools", tc.mode)
				if tc.wantSafe {
					if err != nil {
						t.Fatalf("checkSafeDirMode(%v) unexpected error: %v", tc.mode, err)
					}
					return
				}
				if !errors.Is(err, ErrUnsafePath) || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("checkSafeDirMode(%v) = %v, want ErrUnsafePath containing %q", tc.mode, err, tc.wantErr)
				}
			})
		}
	})
}
