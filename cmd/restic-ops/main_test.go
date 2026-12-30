package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neoautomata/restic-ops/internal/config"
)

type failWriter struct {
	err error
}

func (f failWriter) Write(_ []byte) (int, error) {
	return 0, f.err
}

type fakeSyncFile struct {
	writeErr error
	syncErr  error
	closeErr error
	closed   bool
	synced   bool
	written  []byte
}

func (f *fakeSyncFile) Write(p []byte) (int, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	f.written = append(f.written, p...)
	return len(p), nil
}

func (f *fakeSyncFile) Sync() error {
	f.synced = true
	return f.syncErr
}

func (f *fakeSyncFile) Close() error {
	f.closed = true
	return f.closeErr
}

func writeExecutableScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		// Skip on Windows because this helper writes a POSIX shell script.
		t.Skip("POSIX shell script test is Unix-only")
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func generateSelfSignedPEM(t *testing.T) []byte {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func writeBasicCLIConfig(t *testing.T, dir, resticBin string) (cfgPath, passFile, logDir, lockDir string) {
	t.Helper()
	passFile = filepath.Join(dir, "pass")
	if err := os.WriteFile(passFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	logDir = filepath.Join(dir, "logs")
	lockDir = filepath.Join(dir, "locks")
	cfgPath = filepath.Join(dir, "config.toml")
	cfgBody := `
[repository]
restic_binary = "` + filepath.ToSlash(resticBin) + `"
uri = "local:/tmp/repo"
password_file = "` + filepath.ToSlash(passFile) + `"

[runtime]
hostname = "test-host"
log_dir = "` + filepath.ToSlash(logDir) + `"
lock_dir = "` + filepath.ToSlash(lockDir) + `"
dropin_dir = "` + filepath.ToSlash(filepath.Join(dir, "conf.d")) + `"

[backup]
targets = ["` + filepath.ToSlash(dir) + `"]

[maintenance.check]
subset_count = 7
`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgPath, passFile, logDir, lockDir
}

func TestPureParsersAndSingleUseFlags(t *testing.T) {
	t.Run("splitArgsAtDoubleDash", func(t *testing.T) {
		tests := []struct {
			name      string
			in        []string
			wantFlags []string
			wantExtra []string
		}{
			{name: "no separator", in: []string{"--subset", "1/7"}, wantFlags: []string{"--subset", "1/7"}, wantExtra: nil},
			{name: "leading separator", in: []string{"--", "--with-cache"}, wantFlags: []string{}, wantExtra: []string{"--with-cache"}},
			{name: "flags and extra", in: []string{"--count", "5", "--", "--read-data", "--verbose"}, wantFlags: []string{"--count", "5"}, wantExtra: []string{"--read-data", "--verbose"}},
			{name: "double separator keeps second in extra", in: []string{"--", "--", "a"}, wantFlags: []string{}, wantExtra: []string{"--", "a"}},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				gotFlags, gotExtra := splitArgsAtDoubleDash(tc.in)
				if !reflect.DeepEqual(gotFlags, tc.wantFlags) || !reflect.DeepEqual(gotExtra, tc.wantExtra) {
					t.Fatalf("splitArgsAtDoubleDash(%v) = (%v, %v), want (%v, %v)", tc.in, gotFlags, gotExtra, tc.wantFlags, tc.wantExtra)
				}
			})
		}
	})

	t.Run("parseSubset", func(t *testing.T) {
		tests := []struct {
			raw     string
			wantN   int
			wantM   int
			wantErr bool
		}{
			{raw: "1/7", wantN: 1, wantM: 7},
			{raw: "7/7", wantN: 7, wantM: 7},
			{raw: "0/7", wantErr: true},
			{raw: "8/7", wantErr: true},
			{raw: "1/0", wantErr: true},
			{raw: "-1/7", wantErr: true},
			{raw: "1/2/3", wantErr: true},
			{raw: "bad", wantErr: true},
		}
		for _, tc := range tests {
			n, m, err := parseSubset(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Errorf("parseSubset(%q) succeeded (%d/%d), want error", tc.raw, n, m)
				}
				continue
			}
			if err != nil || n != tc.wantN || m != tc.wantM {
				t.Errorf("parseSubset(%q) = (%d, %d, %v), want (%d, %d, nil)", tc.raw, n, m, err, tc.wantN, tc.wantM)
			}
		}
	})

	t.Run("parseShardList", func(t *testing.T) {
		tests := []struct {
			raw     string
			want    []int
			wantErr bool
		}{
			{raw: "1", want: []int{1}},
			{raw: "3, 1, 5", want: []int{3, 1, 5}},
			{raw: "1,2,1", wantErr: true},
			{raw: "0,2", wantErr: true},
			{raw: "-1", wantErr: true},
			{raw: "1,", wantErr: true},
			{raw: "abc", wantErr: true},
		}
		for _, tc := range tests {
			got, err := parseShardList(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Errorf("parseShardList(%q) = %v, want error", tc.raw, got)
				}
				continue
			}
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("parseShardList(%q) = (%v, %v), want (%v, nil)", tc.raw, got, err, tc.want)
			}
		}
	})

	t.Run("onceFlags", func(t *testing.T) {
		sf := &onceStringFlag{name: "profile", rejectEmpty: true}
		if err := sf.Set("   "); err == nil {
			t.Fatal("expected whitespace-only value to fail")
		}
		if err := sf.Set("nas"); err != nil {
			t.Fatalf("first Set failed: %v", err)
		}
		if sf.String() != "nas" || !sf.set {
			t.Fatalf("unexpected string flag state: value=%q set=%v", sf.String(), sf.set)
		}
		if err := sf.Set("other"); err == nil {
			t.Fatal("expected duplicate string Set to fail")
		}

		inf := &onceIntFlag{name: "count"}
		if err := inf.Set("nope"); err == nil {
			t.Fatal("expected non-integer Set to fail")
		}
		if err := inf.Set("5"); err != nil {
			t.Fatalf("first int Set failed: %v", err)
		}
		if inf.String() != "5" || !inf.set {
			t.Fatalf("unexpected int flag state: value=%q set=%v", inf.String(), inf.set)
		}
		if err := inf.Set("7"); err == nil {
			t.Fatal("expected duplicate int Set to fail")
		}

		bf := &onceBoolFlag{name: "quiet"}
		if !bf.IsBoolFlag() {
			t.Fatal("expected onceBoolFlag.IsBoolFlag() == true")
		}
		if err := bf.Set("notbool"); err == nil {
			t.Fatal("expected invalid bool Set to fail")
		}
		if err := bf.Set("true"); err != nil {
			t.Fatalf("first bool Set failed: %v", err)
		}
		if bf.String() != "true" || !bf.set {
			t.Fatalf("unexpected bool flag state: value=%q set=%v", bf.String(), bf.set)
		}
		if err := bf.Set("false"); err == nil {
			t.Fatal("expected duplicate bool Set to fail")
		}
	})

	t.Run("stringListFlag", func(t *testing.T) {
		lf := &stringListFlag{name: "has-target"}
		for _, bad := range []string{"", "   ", "\t\n"} {
			if err := lf.Set(bad); err == nil {
				t.Fatalf("expected %q to fail", bad)
			}
		}
		if err := lf.Set("/etc"); err != nil {
			t.Fatalf("first Set failed: %v", err)
		}
		if err := lf.Set("/var/lib/svc"); err != nil {
			t.Fatalf("second Set failed: %v", err)
		}
		if lf.String() != "/etc,/var/lib/svc" {
			t.Fatalf("unexpected stringListFlag String(): %q", lf.String())
		}
	})
}

func TestResolveVersion(t *testing.T) {
	tests := []struct {
		name     string
		explicit string
		info     *debug.BuildInfo
		hasInfo  bool
		want     string
	}{
		{
			name:     "explicit ldflags overrides BuildInfo",
			explicit: "2026.12.20_1324-abc1234",
			info: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.time", Value: "2026-01-01T00:00:00Z"},
					{Key: "vcs.revision", Value: "ffffffffffffffff"},
				},
			},
			hasInfo: true,
			want:    "2026.12.20_1324-abc1234",
		},
		{
			name:     "explicit ldflags trims whitespace",
			explicit: "  2026.12.20_1324  ",
			want:     "2026.12.20_1324",
		},
		{
			name: "vcs time and full revision formats YYYY.MM.DD_HHMM-short7",
			info: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.time", Value: "2026-12-20T15:24:57+02:00"},
					{Key: "vcs.revision", Value: "0123456789abcdef0123456789abcdef01234567"},
				},
			},
			hasInfo: true,
			want:    "2026.12.20_1324-0123456",
		},
		{
			name: "vcs time with short revision preserves revision",
			info: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.time", Value: "2026-12-20T13:24:00Z"},
					{Key: "vcs.revision", Value: "abc12"},
				},
			},
			hasInfo: true,
			want:    "2026.12.20_1324-abc12",
		},
		{
			name: "vcs time without revision omits commit hash",
			info: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.time", Value: "2026-12-20T13:24:00Z"},
				},
			},
			hasInfo: true,
			want:    "2026.12.20_1324",
		},
		{
			name: "invalid vcs time with revision falls back to dev-hash",
			info: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.time", Value: "not-a-time"},
					{Key: "vcs.revision", Value: "deadbeefcafebabe"},
				},
			},
			hasInfo: true,
			want:    "dev-deadbee",
		},
		{
			name:    "no build info falls back to dev",
			hasInfo: false,
			want:    "dev",
		},
		{
			name:    "empty build settings falls back to dev",
			info:    &debug.BuildInfo{},
			hasInfo: true,
			want:    "dev",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveVersion(tc.explicit, tc.info, tc.hasInfo)
			if got != tc.want {
				t.Fatalf("resolveVersion(%q) = %q, want %q", tc.explicit, got, tc.want)
			}
		})
	}
}

func TestCLIVersionHelpAndStrictSubcommandParsing(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"--version"}, nil, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "restic-ops "+effectiveVersion()+" ") {
		t.Fatalf("--version failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"help"}, nil, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "Usage: restic-ops") {
		t.Fatalf("help failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	for _, want := range []string{
		"[--count M]",
		"| --count M",
		"[-- extra restic args...]",
		"[--detect] [--config-dir <dir>] [--output <path>]",
		"Validate configuration",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("help output missing %q:\n%s", want, out.String())
		}
	}

	// Create a config whose restic binary writes a sentinel file if executed.
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran.marker")
	fakeBin := "/bin/sh"
	if runtime.GOOS != "windows" {
		fakeBin = writeExecutableScript(t, dir, "fake-restic", "echo ran > \""+marker+"\"\nexit 0\n")
	}
	cfgPath, _, _, _ := writeBasicCLIConfig(t, dir, fakeBin)

	helpCases := [][]string{
		{"--help"},
		{"help", "--help"},
		{"init-config", "--help"},
		{"validate", "--help"},
		{"inspect", "--help"},
		{"--config", cfgPath, "backup", "--help"},
		{"--config", cfgPath, "daily", "--help"},
		{"--config", cfgPath, "forget", "--help"},
		{"--config", cfgPath, "check", "--help"},
		{"--config", cfgPath, "mirror", "--help"},
		{"--config", cfgPath, "export-metrics", "--help"},
		{"--config", cfgPath, "unlock-stale", "--help"},
		{"--config", cfgPath, "self-update", "--help"},
	}
	for _, argv := range helpCases {
		out.Reset()
		errBuf.Reset()
		if code := run(argv, nil, &out, &errBuf); code != 0 {
			t.Errorf("argv %v returned code=%d, want 0 (err=%q)", argv, code, errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "Usage:") {
			t.Errorf("argv %v did not print Usage: to stderr (out=%q err=%q)", argv, out.String(), errBuf.String())
		}
	}

	// Verify check --help includes --count M and -- extra restic args.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"check", "--help"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("check --help returned code=%d, want 0 (err=%q)", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "| --count M") || !strings.Contains(errBuf.String(), "[-- extra restic args...]") {
		t.Errorf("check --help missing synced usage text: %q", errBuf.String())
	}

	rejectCases := [][]string{
		{},
		{"unknown-cmd"},
		{"--config", "", "validate"},
		{"--config", "   ", "validate"},
		{"--config", cfgPath, "--config", cfgPath, "validate"},
		{"--quiet", "--quiet", "validate"},
		{"--version", "--version"},
		{"--version", "bogus-subcmd"},
		{"--config", cfgPath, "--version"},
		{"--quiet", "--version"},
		{"help", "extra"},
		{"init-config", "extra"},
		{"init-config", "--template", ""},
		{"init-config", "--template", "   "},
		{"init-config", "--template", "client", "--template", "server"},
		{"init-config", "--detect", "--detect"},
		{"init-config", "--config-dir", ""},
		{"init-config", "--config-dir", "   "},
		{"init-config", "--config-dir", "/a", "--config-dir", "/b"},
		{"init-config", "--output", ""},
		{"init-config", "--output", "   "},
		{"init-config", "--output", "-"},
		{"init-config", "--output", " - "},
		{"init-config", "--output", "/a", "--output", "/b"},
		{"validate", "extra"},
		{"inspect", "extra"},
		{"--config", cfgPath, "inspect", "--profile", ""},
		{"--config", cfgPath, "inspect", "--profile", "   "},
		{"--config", cfgPath, "inspect", "--profile", "a", "--profile", "b"},
		{"--config", cfgPath, "inspect", "--json", "--json"},
		{"--config", cfgPath, "inspect", "--has-target", ""},
		{"--config", cfgPath, "inspect", "--has-target", "   "},
		{"--config", cfgPath, "inspect", "--has-target", "/etc", "--has-target", ""},
		{"--config", cfgPath, "inspect", "--has-hook", ""},
		{"--config", cfgPath, "inspect", "--has-hook", "   "},
		{"--config", cfgPath, "inspect", "--has-dropin", ""},
		{"--config", cfgPath, "inspect", "--has-dropin", "   "},
		{"--config", cfgPath, "forget", "--dry-run"},
		{"--config", cfgPath, "forget", "extra"},
		{"--config", cfgPath, "daily", "extra"},
		{"--config", cfgPath, "backup", "nas"},
		{"--config", cfgPath, "backup", "--profile", ""},
		{"--config", cfgPath, "backup", "--profile", "   "},
		{"--config", cfgPath, "backup", "--profile", "a", "--profile", "b"},
		{"--config", cfgPath, "mirror", "cloud"},
		{"--config", cfgPath, "mirror", "--target", ""},
		{"--config", cfgPath, "mirror", "--target", "   "},
		{"--config", cfgPath, "mirror", "--target", "a", "--target", "b"},
		{"--config", cfgPath, "unlock-stale", "extra"},
		{"--config", cfgPath, "export-metrics", "extra"},
		{"--config", cfgPath, "self-update", "extra"},
	}
	for _, argv := range rejectCases {
		out.Reset()
		errBuf.Reset()
		if code := run(argv, nil, &out, &errBuf); code != 2 {
			t.Errorf("argv %v returned code=%d, want 2 (err=%q)", argv, code, errBuf.String())
		}
	}

	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("live restic command executed during help or rejected flag parsing")
	}
}

func TestCLIStdoutWriteErrorsReturnExitOne(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _, _, _ := writeBasicCLIConfig(t, dir, "/bin/sh")
	if runtime.GOOS == "windows" {
		// Use a real existing binary on Windows so validate succeeds up to stdout write.
		if exe, err := os.Executable(); err == nil {
			cfgPath, _, _, _ = writeBasicCLIConfig(t, dir, exe)
		}
	}

	fw := failWriter{err: errors.New("broken pipe")}
	cases := []struct {
		name string
		argv []string
	}{
		{name: "version", argv: []string{"--version"}},
		{name: "help", argv: []string{"help"}},
		{name: "validate", argv: []string{"--config", cfgPath, "validate"}},
		{name: "inspect human", argv: []string{"--config", cfgPath, "inspect"}},
		{name: "inspect has-target ok", argv: []string{"--config", cfgPath, "inspect", "--has-target", filepath.ToSlash(dir)}},
		{name: "inspect json", argv: []string{"--config", cfgPath, "inspect", "--json"}},
		{name: "inspect has-target json", argv: []string{"--config", cfgPath, "inspect", "--has-target", filepath.ToSlash(dir), "--json"}},
		{name: "init-config stdout", argv: []string{"init-config", "--template", "client"}},
		{name: "init-config output summary", argv: []string{"init-config", "--template", "client", "--output", filepath.Join(dir, "gen.toml")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var errBuf bytes.Buffer
			if code := run(tc.argv, nil, fw, &errBuf); code != 1 {
				t.Fatalf("argv %v returned code=%d, want 1 (err=%q)", tc.argv, code, errBuf.String())
			}
			if !strings.Contains(errBuf.String(), "broken pipe") {
				t.Fatalf("expected broken pipe on stderr, got %q", errBuf.String())
			}
		})
	}
}

func TestCLIInitConfigOptionsDetectionAndFileSafety(t *testing.T) {
	var out, errBuf bytes.Buffer

	// Stdout with --config-dir rewrites /etc/restic and produces valid TOML.
	code := run([]string{"init-config", "--template", "client", "--config-dir", "/opt/custom-restic"}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("init-config stdout failed: code=%d err=%q", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "/opt/custom-restic/") {
		t.Fatalf("expected rewritten config dir /opt/custom-restic/ in output, got:\n%s", out.String())
	}
	if _, err := config.Parse(out.Bytes(), "linux"); err != nil {
		t.Fatalf("generated client config failed config.Parse: %v", err)
	}

	// --template auto and --detect both generate parseable TOML.
	for _, argv := range [][]string{
		{"init-config", "--template", "auto"},
		{"init-config", "--detect"},
	} {
		out.Reset()
		errBuf.Reset()
		if code := run(argv, nil, &out, &errBuf); code != 0 {
			t.Fatalf("argv %v failed: code=%d err=%q", argv, code, errBuf.String())
		}
		if _, err := config.Parse(out.Bytes(), runtime.GOOS); err != nil {
			t.Fatalf("argv %v generated unparseable TOML: %v", argv, err)
		}
	}

	// Invalid template name returns exit code 2.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"init-config", "--template", "bogus"}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("invalid --template returned code=%d, want 2 (err=%q)", code, errBuf.String())
	}

	// --detect with --output writes file and prints detection summary.
	dir := t.TempDir()
	detectPath := filepath.Join(dir, "detected.toml")
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"init-config", "--detect", "--output", detectPath}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("init-config --detect --output failed: code=%d err=%q", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Detected template:") || !strings.Contains(out.String(), "Wrote starter config to") {
		t.Fatalf("expected detection summary on stdout, got %q", out.String())
	}
	rawDetected, err := os.ReadFile(detectPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.Parse(rawDetected, runtime.GOOS); err != nil {
		t.Fatalf("detected config file failed config.Parse: %v", err)
	}

	cfgPath := filepath.Join(dir, "client.toml")
	out.Reset()
	errBuf.Reset()
	code = run([]string{"init-config", "--template", "client", "--output", cfgPath}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("init-config file failed: code=%d err=%q", code, errBuf.String())
	}

	// Re-running init-config must refuse overwriting an existing file.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"init-config", "--template", "client", "--output", cfgPath}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("expected init-config to refuse overwriting existing file with code 1, got %d", code)
	}

	// Dangling symbolic link at --output must be rejected atomically without creating its target.
	if runtime.GOOS != "windows" {
		target := filepath.Join(dir, "should-not-exist.toml")
		dangling := filepath.Join(dir, "dangling.toml")
		if err := os.Symlink(target, dangling); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		errBuf.Reset()
		if code := run([]string{"init-config", "--template", "client", "--output", dangling}, nil, &out, &errBuf); code != 1 {
			t.Fatalf("expected init-config to reject dangling symlink with code 1, got %d (err=%q)", code, errBuf.String())
		}
		if _, err := os.Stat(target); err == nil {
			t.Fatalf("dangling symlink target %q was created", target)
		}
	}
}

func TestWriteAndSyncFileCleanupAndErrorJoining(t *testing.T) {
	writeErr := errors.New("disk full")
	syncErr := errors.New("fsync io error")
	closeErr := errors.New("close io error")
	rmErr := errors.New("unlink failed")

	t.Run("success syncs and closes", func(t *testing.T) {
		f := &fakeSyncFile{}
		removed := false
		err := writeAndSyncFile(f, "/tmp/out", []byte("abc"), func(string) error {
			removed = true
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !f.synced || !f.closed || removed || string(f.written) != "abc" {
			t.Fatalf("unexpected state: synced=%v closed=%v removed=%v written=%q", f.synced, f.closed, removed, string(f.written))
		}
	})

	t.Run("write failure closes removes and joins remove error", func(t *testing.T) {
		f := &fakeSyncFile{writeErr: writeErr}
		removed := false
		err := writeAndSyncFile(f, "/tmp/out", []byte("abc"), func(string) error {
			removed = true
			return rmErr
		})
		if !errors.Is(err, writeErr) || !errors.Is(err, rmErr) || !f.closed || !removed {
			t.Fatalf("unexpected write failure handling: err=%v closed=%v removed=%v", err, f.closed, removed)
		}
	})

	t.Run("sync failure closes removes and joins remove error", func(t *testing.T) {
		f := &fakeSyncFile{syncErr: syncErr}
		removed := false
		err := writeAndSyncFile(f, "/tmp/out", []byte("abc"), func(string) error {
			removed = true
			return rmErr
		})
		if !errors.Is(err, syncErr) || !errors.Is(err, rmErr) || !f.closed || !removed {
			t.Fatalf("unexpected sync failure handling: err=%v closed=%v removed=%v", err, f.closed, removed)
		}
	})

	t.Run("close failure removes and joins remove error", func(t *testing.T) {
		f := &fakeSyncFile{closeErr: closeErr}
		removed := false
		err := writeAndSyncFile(f, "/tmp/out", []byte("abc"), func(string) error {
			removed = true
			return rmErr
		})
		if !errors.Is(err, closeErr) || !errors.Is(err, rmErr) || !removed {
			t.Fatalf("unexpected close failure handling: err=%v removed=%v", err, removed)
		}
	})

	t.Run("missing file during remove is ignored", func(t *testing.T) {
		f := &fakeSyncFile{syncErr: syncErr}
		err := writeAndSyncFile(f, "/tmp/out", []byte("abc"), func(string) error {
			return os.ErrNotExist
		})
		if !errors.Is(err, syncErr) || errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestCLIValidateChecksSecretsDropInCAHooksExcludesAndStaleWarning(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because this test checks Unix file modes and /bin/sh hooks.
		t.Skip("Unix permissions and /bin/sh validate test")
	}
	dir := t.TempDir()
	passFile := filepath.Join(dir, "repo_pass")
	if err := os.WriteFile(passFile, []byte("pw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	goodCA := filepath.Join(dir, "good-ca.pem")
	if err := os.WriteFile(goodCA, generateSelfSignedPEM(t), 0o644); err != nil {
		t.Fatal(err)
	}
	badCA := filepath.Join(dir, "bad-ca.pem")
	if err := os.WriteFile(badCA, []byte("not a certificate"), 0o644); err != nil {
		t.Fatal(err)
	}
	excludeFile := filepath.Join(dir, "excludes.txt")
	if err := os.WriteFile(excludeFile, []byte("*.tmp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dropDir := filepath.Join(dir, "conf.d")
	if err := os.MkdirAll(dropDir, 0o755); err != nil {
		t.Fatal(err)
	}

	writeCfg := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Valid config with valid CA cert, valid exclude file, and short stale lock age warning.
	validCfg := writeCfg("valid.toml", `
[repository]
restic_binary = "/bin/sh"
uri = "local:/tmp/repo"
password_file = "`+filepath.ToSlash(passFile)+`"
ca_cert_file = "`+filepath.ToSlash(goodCA)+`"

[runtime]
dropin_dir = "`+filepath.ToSlash(dropDir)+`"

[backup]
targets = ["/etc"]
exclude_files = ["`+filepath.ToSlash(excludeFile)+`"]

[backup.profiles.nas]
targets = ["/mnt/nas"]
exclude_files = ["`+filepath.ToSlash(excludeFile)+`"]

[maintenance.stale_locks]
exclusive_max_age = "15m"
shared_max_age = "20m"

[[hooks.pre]]
name = "ok-pre"
command = "/bin/sh"
`)
	var out, errBuf bytes.Buffer
	code := run([]string{"--config", validCfg, "validate"}, nil, &out, &errBuf)
	if code != 0 || !strings.Contains(out.String(), "Configuration is valid") {
		t.Fatalf("validate failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "WARNING:") || !strings.Contains(errBuf.String(), "30m") {
		t.Fatalf("expected 30m stale lock warning on stderr, got %q", errBuf.String())
	}

	// Empty secret file must fail validate.
	emptyPass := filepath.Join(dir, "empty_pass")
	if err := os.WriteFile(emptyPass, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	emptySecretCfg := writeCfg("empty-secret.toml", `
[repository]
restic_binary = "/bin/sh"
uri = "local:/tmp/repo"
password_file = "`+filepath.ToSlash(emptyPass)+`"
`)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", emptySecretCfg, "validate"}, nil, &out, &errBuf); code != 1 || !strings.Contains(errBuf.String(), "is empty") {
		t.Fatalf("expected empty secret rejection, code=%d err=%q", code, errBuf.String())
	}

	// Whitespace-only uri_file must fail validate.
	wsURI := filepath.Join(dir, "ws_uri")
	if err := os.WriteFile(wsURI, []byte("   \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wsURICfg := writeCfg("ws-uri.toml", `
[repository]
restic_binary = "/bin/sh"
uri_file = "`+filepath.ToSlash(wsURI)+`"
password_file = "`+filepath.ToSlash(passFile)+`"
`)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", wsURICfg, "validate"}, nil, &out, &errBuf); code != 1 || !strings.Contains(errBuf.String(), "is empty") {
		t.Fatalf("expected whitespace uri_file rejection, code=%d err=%q", code, errBuf.String())
	}

	// Group/world-writable 0777 dropin_dir must fail both CLI validate and direct runValidate.
	badDropDir := filepath.Join(dir, "bad-conf.d")
	if err := os.MkdirAll(badDropDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(badDropDir, 0o777); err != nil {
		t.Fatal(err)
	}
	badDropCfg := writeCfg("bad-dropin.toml", `
[repository]
restic_binary = "/bin/sh"
uri = "local:/tmp/repo"
password_file = "`+filepath.ToSlash(passFile)+`"

[runtime]
dropin_dir = "`+filepath.ToSlash(badDropDir)+`"
`)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", badDropCfg, "validate"}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("expected 0777 dropin_dir rejection via CLI, code=%d err=%q", code, errBuf.String())
	}
	parsedBadDrop, err := config.Parse([]byte(`
[repository]
restic_binary = "/bin/sh"
uri = "local:/tmp/repo"
password_file = "`+filepath.ToSlash(passFile)+`"
[runtime]
dropin_dir = "`+filepath.ToSlash(badDropDir)+`"
`), "linux")
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := runValidate(parsedBadDrop, &out, &errBuf); code != 1 {
		t.Fatalf("expected 0777 dropin_dir rejection via direct runValidate, code=%d err=%q", code, errBuf.String())
	}

	// Symlinked dropin_dir must fail both CLI validate and direct runValidate.
	symlinkDropDir := filepath.Join(dir, "link-conf.d")
	if err := os.Symlink(dropDir, symlinkDropDir); err != nil {
		t.Fatal(err)
	}
	symlinkDropCfg := writeCfg("symlink-dropin.toml", `
[repository]
restic_binary = "/bin/sh"
uri = "local:/tmp/repo"
password_file = "`+filepath.ToSlash(passFile)+`"

[runtime]
dropin_dir = "`+filepath.ToSlash(symlinkDropDir)+`"
`)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", symlinkDropCfg, "validate"}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("expected symlink dropin_dir rejection via CLI, code=%d err=%q", code, errBuf.String())
	}
	parsedSymDrop, err := config.Parse([]byte(`
[repository]
restic_binary = "/bin/sh"
uri = "local:/tmp/repo"
password_file = "`+filepath.ToSlash(passFile)+`"
[runtime]
dropin_dir = "`+filepath.ToSlash(symlinkDropDir)+`"
`), "linux")
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := runValidate(parsedSymDrop, &out, &errBuf); code != 1 {
		t.Fatalf("expected symlink dropin_dir rejection via direct runValidate, code=%d err=%q", code, errBuf.String())
	}

	// Invalid CA PEMs across repository, telemetry, hooks, and enabled mirrors must all be reported.
	opnKey := filepath.Join(dir, "opn_key")
	opnSec := filepath.Join(dir, "opn_sec")
	if err := os.WriteFile(opnKey, []byte("k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(opnSec, []byte("s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	allBadCACfg := writeCfg("all-bad-ca.toml", `
[repository]
restic_binary = "/bin/sh"
uri = "local:/tmp/repo"
password_file = "`+filepath.ToSlash(passFile)+`"
ca_cert_file = "`+filepath.ToSlash(badCA)+`"

[telemetry.metrics]
enabled = true
endpoint = "https://metrics.example.com/api/v1/import/prometheus"
ca_cert_file = "`+filepath.ToSlash(badCA)+`"

[telemetry.logs]
enabled = true
endpoint = "https://logs.example.com/insert/jsonline"
ca_cert_file = "`+filepath.ToSlash(badCA)+`"

[hooks.opnsense]
enabled = true
host = "fw.example.com"
key_file = "`+filepath.ToSlash(opnKey)+`"
secret_file = "`+filepath.ToSlash(opnSec)+`"
ca_cert_file = "`+filepath.ToSlash(badCA)+`"

[hooks.victoriametrics]
enabled = true
endpoint = "https://vm.example.com"
ca_cert_file = "`+filepath.ToSlash(badCA)+`"

[hooks.victorialogs]
enabled = true
endpoint = "https://vl.example.com"
ca_cert_file = "`+filepath.ToSlash(badCA)+`"

[mirrors.offsite]
enabled = true
type = "rclone"
binary = "/bin/sh"
source = "/tmp/src"
destination = "remote:dst"
ca_cert_file = "`+filepath.ToSlash(badCA)+`"
`)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", allBadCACfg, "validate"}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("expected bad CA PEM rejections, code=%d err=%q", code, errBuf.String())
	}
	for _, field := range []string{
		"repository.ca_cert_file",
		"telemetry.metrics.ca_cert_file",
		"telemetry.logs.ca_cert_file",
		"hooks.opnsense.ca_cert_file",
		"hooks.victoriametrics.ca_cert_file",
		"hooks.victorialogs.ca_cert_file",
		"mirrors.offsite.ca_cert_file",
	} {
		if !strings.Contains(errBuf.String(), field) {
			t.Errorf("expected %q error in stderr, got:\n%s", field, errBuf.String())
		}
	}

	// Missing binaries across hooks and enabled mirrors must all be reported.
	missingBinsCfg := writeCfg("missing-bins.toml", `
[repository]
restic_binary = "/bin/sh"
uri = "local:/tmp/repo"
password_file = "`+filepath.ToSlash(passFile)+`"

[[hooks.sqlite]]
name = "appdb"
source_db = "/tmp/app.db"
backup_dir = "/tmp/db-out"
file_prefix = "app-"
sqlite_binary = "/nonexistent/sqlite-bin-xyz"

[hooks.proxmox]
enabled = true
dump_vm_configs = true
sqlite_binary = "/nonexistent/pve-sqlite-xyz"
qm_binary = "/nonexistent/pve-qm-xyz"

[hooks.victoriametrics]
enabled = true
podman_container = "vm-ctr"
podman_binary = "/nonexistent/vm-podman-xyz"

[hooks.victorialogs]
enabled = true
podman_pod = "vl-pod"
podman_binary = "/nonexistent/vl-podman-xyz"

[[hooks.pre]]
name = "missing-pre"
command = "/nonexistent/custom-pre-xyz"

[[hooks.post]]
name = "missing-post"
command = "/nonexistent/custom-post-xyz"

[mirrors.cloud]
enabled = true
type = "rclone"
binary = "/nonexistent/rclone-bin-xyz"
source = "/tmp/src"
destination = "remote:dst"
`)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", missingBinsCfg, "validate"}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("expected missing binaries rejection, code=%d err=%q", code, errBuf.String())
	}
	for _, want := range []string{
		"sqlite binary",
		"proxmox sqlite binary",
		"proxmox qm binary",
		"victoriametrics podman binary",
		"victorialogs podman binary",
		"pre hook missing-pre binary",
		"post hook missing-post binary",
		"mirror cloud binary",
	} {
		if !strings.Contains(errBuf.String(), want) {
			t.Errorf("expected %q error in stderr, got:\n%s", want, errBuf.String())
		}
	}

	// Missing, directory, empty, and unreadable exclude_files must fail validate.
	unreadableExclude := filepath.Join(dir, "unreadable.exclude")
	if err := os.WriteFile(unreadableExclude, []byte("*.log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unreadableExclude, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(unreadableExclude, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("restore permissions on %q: %v", unreadableExclude, err)
		}
	})

	badExcludesCfg := writeCfg("bad-excludes.toml", `
[repository]
restic_binary = "/bin/sh"
uri = "local:/tmp/repo"
password_file = "`+filepath.ToSlash(passFile)+`"

[backup]
targets = ["/etc"]
exclude_files = ["", "`+filepath.ToSlash(filepath.Join(dir, "missing.exclude"))+`", "`+filepath.ToSlash(dropDir)+`"]

[backup.profiles.nas]
targets = ["/mnt/nas"]
exclude_files = ["`+filepath.ToSlash(unreadableExclude)+`"]
`)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", badExcludesCfg, "validate"}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("expected exclude_files rejection, code=%d err=%q", code, errBuf.String())
	}
	for _, want := range []string{
		"backup.exclude_files contains an empty path",
		"missing.exclude",
		"must be a regular file",
	} {
		if !strings.Contains(errBuf.String(), want) {
			t.Errorf("expected %q in stderr, got:\n%s", want, errBuf.String())
		}
	}
	if os.Geteuid() != 0 && !strings.Contains(errBuf.String(), "backup.profiles.nas.exclude_files") {
		t.Errorf("expected unreadable profile exclude file error for non-root, got:\n%s", errBuf.String())
	}
}

func TestCLIValidateRejectsFIFOExcludeFilePromptly(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because mkfifo creates Unix named pipes only.
		t.Skip("FIFO exclude file test is Unix-only")
	}

	dir := t.TempDir()
	passFile := filepath.Join(dir, "repo_pass")
	if err := os.WriteFile(passFile, []byte("pw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(dir, "exclude.fifo")
	if out, err := exec.Command("mkfifo", fifoPath).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo %q failed: %v (%s)", fifoPath, err, strings.TrimSpace(string(out)))
	}

	cfgPath := filepath.Join(dir, "fifo-exclude.toml")
	cfgBody := `
[repository]
restic_binary = "/bin/sh"
uri = "local:/tmp/repo"
password_file = "` + filepath.ToSlash(passFile) + `"

[backup]
targets = ["/etc"]
exclude_files = ["` + filepath.ToSlash(fifoPath) + `"]
`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	type result struct {
		code   int
		stdout string
		stderr string
	}
	done := make(chan result, 1)
	go func() {
		var out, errBuf bytes.Buffer
		code := run([]string{"--config", cfgPath, "validate"}, nil, &out, &errBuf)
		done <- result{code: code, stdout: out.String(), stderr: errBuf.String()}
	}()

	select {
	case res := <-done:
		if res.code != 1 {
			t.Fatalf("expected FIFO exclude file rejection with code 1, got %d (out=%q err=%q)", res.code, res.stdout, res.stderr)
		}
		if !strings.Contains(res.stderr, "backup.exclude_files") || !strings.Contains(res.stderr, "must be a regular file") {
			t.Fatalf("expected regular-file error for FIFO exclude file, got %q", res.stderr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("validate blocked on FIFO exclude file")
	}
}

func TestRunValidateRejectsChownOnWindows(t *testing.T) {
	dir := t.TempDir()
	passFile := filepath.Join(dir, "pass")
	if err := os.WriteFile(passFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	uid := 1000
	cfg := &config.Config{
		Repository: config.RepositoryConfig{
			ResticBinary:             exe,
			URI:                      "local:/tmp/repo",
			PasswordFile:             passFile,
			AllowInsecureSecretPerms: true,
		},
		Runtime: config.RuntimeConfig{
			Hostname: "win-host",
			LogDir:   filepath.Join(dir, "logs"),
			LockDir:  filepath.Join(dir, "locks"),
		},
		Backup: config.BackupConfig{
			Targets: []string{dir},
			PostChown: config.ChownConfig{
				Enabled: true,
				Path:    "/srv/repo",
				UID:     &uid,
			},
			Profiles: map[string]config.BackupProfile{
				"nas": {
					Targets: []string{dir},
					PostChown: config.ChownConfig{
						Enabled: true,
						Path:    "/srv/repo",
						UID:     &uid,
					},
				},
			},
		},
		Maintenance: config.MaintenanceConfig{
			Chown: config.ChownConfig{
				Enabled: true,
				Path:    "/srv/repo",
				UID:     &uid,
			},
			StaleLocks: config.StaleLocksConfig{
				ExclusiveMaxAge: config.Duration{Duration: time.Hour},
				SharedMaxAge:    config.Duration{Duration: time.Hour},
			},
		},
	}

	var out, errBuf bytes.Buffer
	if code := runValidateForOS(cfg, "windows", &out, &errBuf); code != 1 {
		t.Fatalf("expected Windows chown validation failure, code=%d err=%q", code, errBuf.String())
	}
	for _, want := range []string{
		"maintenance.chown cannot run on Windows",
		"backup.post_chown cannot run on Windows",
		"backup.profiles.nas.post_chown cannot run on Windows",
	} {
		if !strings.Contains(errBuf.String(), want) {
			t.Errorf("expected %q in stderr, got:\n%s", want, errBuf.String())
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := runValidateForOS(cfg, "linux", &out, &errBuf); code != 0 {
		t.Fatalf("expected Linux chown validation success, code=%d err=%q", code, errBuf.String())
	}
}

func TestCLIInspectHumanJSONProfileAndErrors(t *testing.T) {
	dir := t.TempDir()
	dropDir := filepath.Join(dir, "conf.d")
	if err := os.MkdirAll(dropDir, 0o755); err != nil {
		t.Fatal(err)
	}
	inspectCfg := filepath.Join(dir, "inspect.toml")
	inspectContent := `
[repository]
restic_binary = "/bin/sh"
uri = "local:/tmp/repo"
password_file = "/root/unreadable-by-non-root"

[runtime]
hostname = "node-1"
dropin_dir = "` + filepath.ToSlash(dropDir) + `"

[backup]
targets = ["/etc"]

[backup.profiles.nas]
targets = ["/mnt/nas"]
run_hooks = false
`
	if err := os.WriteFile(inspectCfg, []byte(inspectContent), 0o644); err != nil {
		t.Fatal(err)
	}
	dropFile := filepath.Join(dropDir, "10-svc.toml")
	if err := os.WriteFile(dropFile, []byte("[backup]\ntargets = [\"/var/lib/svc\"]\n[[hooks.pre]]\nname = \"svc-snap\"\ncommand = \"/bin/true\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	// Human report for default profile includes Run hooks: true and global hooks.
	if code := run([]string{"--config", inspectCfg, "inspect"}, nil, &out, &errBuf); code != 0 ||
		!strings.Contains(out.String(), "Run hooks: true") ||
		!strings.Contains(out.String(), "/var/lib/svc") ||
		!strings.Contains(out.String(), "svc-snap") {
		t.Fatalf("inspect human failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// Human report for profile with run_hooks = false displays Run hooks: false and omits global hooks.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", inspectCfg, "inspect", "--profile", "nas"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("inspect --profile nas failed: code=%d err=%q", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Profile: nas") ||
		!strings.Contains(out.String(), "Run hooks: false") ||
		!strings.Contains(out.String(), "/mnt/nas") ||
		!strings.Contains(out.String(), "(none)") ||
		strings.Contains(out.String(), "svc-snap") {
		t.Fatalf("unexpected profile human inspect output: %q", out.String())
	}

	// JSON report with --profile.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", inspectCfg, "inspect", "--profile", "nas", "--json"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("inspect --profile nas --json failed: code=%d err=%q", code, errBuf.String())
	}
	var report config.InspectReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode inspect JSON: %v (raw=%q)", err, out.String())
	}
	if report.Profile != "nas" || report.RunHooks || len(report.Hooks) != 0 || !report.HasTarget("/mnt/nas") {
		t.Fatalf("unexpected profile report: %+v", report)
	}

	// Assertion flags pass in both human and JSON modes.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", inspectCfg, "inspect", "--has-target", "/var/lib/svc", "--has-hook", "svc-snap", "--has-dropin", "10-svc.toml"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("inspect assertions failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", inspectCfg, "inspect", "--json", "--has-target", "/var/lib/svc"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("inspect --json --has-target failed: code=%d err=%q", code, errBuf.String())
	}
	var jsonReport config.InspectReport
	if err := json.Unmarshal(out.Bytes(), &jsonReport); err != nil || !jsonReport.HasTarget("/var/lib/svc") {
		t.Fatalf("unexpected JSON output for --json --has-target: err=%v raw=%q", err, out.String())
	}

	// Assertion failures, unknown profile, and unreadable config return exit code 1.
	failCases := []struct {
		argv    []string
		wantErr string
	}{
		{argv: []string{"--config", inspectCfg, "inspect", "--profile", "nas", "--has-hook", "svc-snap"}, wantErr: "MISSING:"},
		{argv: []string{"--config", inspectCfg, "inspect", "--has-target", "/missing/path"}, wantErr: "MISSING:"},
		{argv: []string{"--config", inspectCfg, "inspect", "--has-dropin", "99-missing.toml"}, wantErr: "MISSING:"},
		{argv: []string{"--config", inspectCfg, "inspect", "--profile", "does-not-exist"}, wantErr: "unknown backup profile"},
		{argv: []string{"--config", filepath.Join(dir, "missing.toml"), "inspect"}, wantErr: "ERROR:"},
	}
	for _, tc := range failCases {
		out.Reset()
		errBuf.Reset()
		if code := run(tc.argv, nil, &out, &errBuf); code != 1 || !strings.Contains(errBuf.String(), tc.wantErr) {
			t.Errorf("argv %v returned code=%d err=%q, want code=1 containing %q", tc.argv, code, errBuf.String(), tc.wantErr)
		}
	}
}

func TestCLICheckFlagValidationAndDispatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because this test invokes a POSIX shell stub.
		t.Skip("shell script CLI test is Unix-only")
	}
	dir := t.TempDir()
	argsLog := filepath.Join(dir, "args.log")
	fakeRestic := writeExecutableScript(t, dir, "fake-restic", `
echo "$*" >> "`+argsLog+`"
echo "fake-output $*"
exit 0
`)
	cfgPath, _, _, _ := writeBasicCLIConfig(t, dir, fakeRestic)

	invalidCheckArgs := [][]string{
		{"--config", cfgPath, "check", "--count", "0"},
		{"--config", cfgPath, "check", "--count", "-1"},
		{"--config", cfgPath, "check", "--count", "5", "--count", "7"},
		{"--config", cfgPath, "check", "--subset", ""},
		{"--config", cfgPath, "check", "--subset", "   "},
		{"--config", cfgPath, "check", "--subset", "", "--count", "5"},
		{"--config", cfgPath, "check", "--subset", "1/7", "--subset", "2/7"},
		{"--config", cfgPath, "check", "--subset", "1/7", "--count", "7"},
		{"--config", cfgPath, "check", "--subset", "1/7", "--count", "0"},
		{"--config", cfgPath, "check", "--subset", "1/7", "--shards", "1,2"},
		{"--config", cfgPath, "check", "--subset", "8/7"},
		{"--config", cfgPath, "check", "--subset", "bad"},
		{"--config", cfgPath, "check", "--shards", ""},
		{"--config", cfgPath, "check", "--shards", "   "},
		{"--config", cfgPath, "check", "--shards", "1,2", "--shards", "3,4"},
		{"--config", cfgPath, "check", "--shards", "1,2,1"},
		{"--config", cfgPath, "check", "--shards", "1,9"},
		{"--config", cfgPath, "check", "--shards", "1,abc"},
		{"--config", cfgPath, "check", "1/7"},
		{"--config", cfgPath, "check", "extra", "--subset", "2/5"},
		{"--config", cfgPath, "check", "--subset", "2/5", "extra", "--", "--with-cache"},
	}
	var out, errBuf bytes.Buffer
	for _, argv := range invalidCheckArgs {
		out.Reset()
		errBuf.Reset()
		if code := run(argv, nil, &out, &errBuf); code != 2 {
			t.Errorf("argv %v returned code=%d, want 2 (err=%q)", argv, code, errBuf.String())
		}
	}
	if _, err := os.Stat(argsLog); err == nil {
		t.Fatalf("fake-restic ran during invalid check flag tests")
	}

	// Valid --subset with extra restic args after "--".
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", cfgPath, "check", "--subset", "2/5", "--", "--with-cache"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("check --subset failed: code=%d err=%q", code, errBuf.String())
	}

	// Valid --shards with --count runs both shards.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", cfgPath, "check", "--shards", "1,3", "--count", "5"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("check --shards failed: code=%d err=%q", code, errBuf.String())
	}

	// Valid standalone --count with extra restic args after "--".
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", cfgPath, "check", "--count", "4", "--", "--read-data"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("check --count failed: code=%d err=%q", code, errBuf.String())
	}

	recorded, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	text := string(recorded)
	for _, want := range []string{
		"--read-data-subset 2/5 --with-cache",
		"--read-data-subset 1/5",
		"--read-data-subset 3/5",
		"/4 --read-data",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("expected %q in recorded restic args, got:\n%s", want, text)
		}
	}
}

func TestCLIQuietSelfUpdate(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because this test invokes a POSIX shell stub.
		t.Skip("shell script CLI test is Unix-only")
	}
	dir := t.TempDir()
	fakeRestic := writeExecutableScript(t, dir, "fake-restic", `
if [ "$1" = "version" ]; then
  echo "restic 0.17.3"
else
  echo "fake-output $*"
fi
exit 0
`)
	cfgPath, _, logDir, _ := writeBasicCLIConfig(t, dir, fakeRestic)

	var out, errBuf bytes.Buffer
	if code := run([]string{"--config", cfgPath, "--quiet", "self-update"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("quiet self-update failed: code=%d err=%q", code, errBuf.String())
	}
	if out.Len() != 0 {
		t.Fatalf("expected empty console stdout with --quiet, got %q", out.String())
	}
	suLog, err := os.ReadFile(filepath.Join(logDir, "self-update_stdout.log"))
	if err != nil || !strings.Contains(string(suLog), "fake-output self-update") {
		t.Fatalf("expected self-update log file to receive output, err=%v content=%q", err, string(suLog))
	}
}

func TestCLIResticPassthrough(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because this test invokes a POSIX shell stub.
		t.Skip("shell script CLI test is Unix-only")
	}
	dir := t.TempDir()
	fakeRestic := writeExecutableScript(t, dir, "fake-restic", `
echo "fake-output $*"
exit 0
`)
	cfgPath, _, _, _ := writeBasicCLIConfig(t, dir, fakeRestic)

	var out, errBuf bytes.Buffer
	if code := run([]string{"--config", cfgPath, "restic", "--", "snapshots", "--compact"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("restic passthrough failed: code=%d err=%q", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "fake-output snapshots --compact") {
		t.Fatalf("unexpected passthrough stdout: %q", out.String())
	}
}

func TestCLISubcommandDispatchEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because this test invokes POSIX shell stubs.
		t.Skip("shell script CLI test is Unix-only")
	}
	dir := t.TempDir()
	resticLog := filepath.Join(dir, "restic.log")
	mirrorLog := filepath.Join(dir, "mirror.log")

	var (
		metricsMu   sync.Mutex
		metricsBody strings.Builder
	)
	metricsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		metricsMu.Lock()
		metricsBody.Write(body)
		metricsMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer metricsSrv.Close()

	snapTime := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)
	staleLockTime := time.Now().UTC().Add(-12 * time.Hour).Format(time.RFC3339)
	fakeRestic := writeExecutableScript(t, dir, "fake-restic", `
echo "$*" >> "`+resticLog+`"
while [ $# -gt 0 ]; do
  case "$1" in
    --*) shift ;;
    *) break ;;
  esac
done
case "$1" in
  version)
    echo "restic 0.17.3"
    ;;
  snapshots)
    echo '[{"hostname":"node-a","time":"`+snapTime+`"}]'
    ;;
  list)
    if [ "$2" = "locks" ]; then
      echo "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    fi
    ;;
  cat)
    if [ "$2" = "lock" ]; then
      echo '{"time":"`+staleLockTime+`","exclusive":true,"hostname":"node-a","username":"root","pid":123}'
    fi
    ;;
  *)
    echo "ran $*"
    ;;
esac
exit 0
`)
	fakeRclone := writeExecutableScript(t, dir, "fake-rclone", `
echo "$*" >> "`+mirrorLog+`"
exit 0
`)
	passFile := filepath.Join(dir, "pass")
	if err := os.WriteFile(passFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nasDir := filepath.Join(dir, "nas-data")
	if err := os.MkdirAll(nasDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nasDir, "sample.txt"), []byte("data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.toml")
	cfgBody := `
[repository]
restic_binary = "` + filepath.ToSlash(fakeRestic) + `"
uri = "local:/tmp/repo"
password_file = "` + filepath.ToSlash(passFile) + `"

[runtime]
hostname = "node-a"
log_dir = "` + filepath.ToSlash(filepath.Join(dir, "logs")) + `"
lock_dir = "` + filepath.ToSlash(filepath.Join(dir, "locks")) + `"
dropin_dir = "` + filepath.ToSlash(filepath.Join(dir, "conf.d")) + `"

[telemetry.metrics]
enabled = true
endpoint = "` + metricsSrv.URL + `"
timeout = "2s"

[backup]
targets = ["` + filepath.ToSlash(dir) + `"]

[backup.profiles.nas]
targets = ["` + filepath.ToSlash(nasDir) + `"]
run_hooks = false

[maintenance.check]
subset_count = 7

[mirrors.primary]
enabled = true
type = "rclone"
binary = "` + filepath.ToSlash(fakeRclone) + `"
source = "/tmp/src-a"
destination = "remote:dst-a"

[mirrors.secondary]
enabled = true
type = "rclone"
binary = "` + filepath.ToSlash(fakeRclone) + `"
source = "/tmp/src-b"
destination = "remote:dst-b"
`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	// 1. backup (default)
	if code := run([]string{"--config", cfgPath, "backup"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("backup failed: code=%d err=%q", code, errBuf.String())
	}
	// 2. backup --profile nas
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", cfgPath, "backup", "--profile", "nas"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("backup --profile nas failed: code=%d err=%q", code, errBuf.String())
	}
	// 3. mirror (all enabled)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", cfgPath, "mirror"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("mirror (all) failed: code=%d err=%q", code, errBuf.String())
	}
	// 4. mirror --target primary
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", cfgPath, "mirror", "--target", "primary"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("mirror --target primary failed: code=%d err=%q", code, errBuf.String())
	}
	// 5. daily (backup + forget + check + mirrors)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", cfgPath, "daily"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("daily failed: code=%d err=%q", code, errBuf.String())
	}
	// 6. export-metrics
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", cfgPath, "export-metrics"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("export-metrics failed: code=%d err=%q", code, errBuf.String())
	}
	// 7. unlock-stale
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", cfgPath, "unlock-stale"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("unlock-stale failed: code=%d err=%q", code, errBuf.String())
	}

	resticRaw, err := os.ReadFile(resticLog)
	if err != nil {
		t.Fatal(err)
	}
	resticText := string(resticRaw)
	for _, want := range []string{
		"backup",
		filepath.ToSlash(nasDir),
		"forget",
		"check",
		"--json snapshots",
		"list locks",
		"cat lock -- aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"unlock",
	} {
		if !strings.Contains(resticText, want) {
			t.Errorf("expected %q in restic invocations, got:\n%s", want, resticText)
		}
	}

	mirrorRaw, err := os.ReadFile(mirrorLog)
	if err != nil {
		t.Fatal(err)
	}
	mirrorText := string(mirrorRaw)
	if !strings.Contains(mirrorText, "remote:dst-a") || !strings.Contains(mirrorText, "remote:dst-b") {
		t.Errorf("expected both mirrors to run, got:\n%s", mirrorText)
	}

	metricsMu.Lock()
	pushedMetrics := metricsBody.String()
	metricsMu.Unlock()
	for _, metric := range []string{"restic_last_snap", "restic_lock_count", "restic_status"} {
		if !strings.Contains(pushedMetrics, metric) {
			t.Errorf("expected metric %q pushed to VictoriaMetrics server, got:\n%s", metric, pushedMetrics)
		}
	}
}

func TestBuildServiceRejectsBadTelemetryCACerts(t *testing.T) {
	dir := t.TempDir()
	passFile := filepath.Join(dir, "pass")
	if err := os.WriteFile(passFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	badCA := filepath.Join(dir, "bad-ca.pem")
	if err := os.WriteFile(badCA, []byte("invalid pem"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		telemetry string
		wantErr   string
	}{
		{
			name: "bad metrics CA",
			telemetry: `
[telemetry.metrics]
enabled = true
endpoint = "https://metrics.example.com/api/v1/import/prometheus"
ca_cert_file = "` + filepath.ToSlash(badCA) + `"
`,
			wantErr: "metrics HTTP client",
		},
		{
			name: "bad logs CA",
			telemetry: `
[telemetry.logs]
enabled = true
endpoint = "https://logs.example.com/insert/jsonline"
ca_cert_file = "` + filepath.ToSlash(badCA) + `"
`,
			wantErr: "logs HTTP client",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".toml")
			body := `
[repository]
restic_binary = "/bin/sh"
uri = "local:/tmp/repo"
password_file = "` + filepath.ToSlash(passFile) + `"
` + tc.telemetry
			if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			var out, errBuf bytes.Buffer
			if code := run([]string{"--config", cfgPath, "forget"}, nil, &out, &errBuf); code != 1 || !strings.Contains(errBuf.String(), tc.wantErr) {
				t.Fatalf("got code=%d err=%q, want code=1 containing %q", code, errBuf.String(), tc.wantErr)
			}
		})
	}
}

func TestFinishCoercionAndSignalExitCodes(t *testing.T) {
	var errBuf bytes.Buffer
	if code := finish(0, errors.New("boom"), nil, &errBuf); code != 1 {
		t.Fatalf("finish(0, err, nil) = %d, want 1", code)
	}
	if !strings.Contains(errBuf.String(), "ERROR: boom") {
		t.Fatalf("expected error message on stderr, got %q", errBuf.String())
	}

	errBuf.Reset()
	if code := finish(6, errors.New("lock timeout"), nil, &errBuf); code != 6 {
		t.Fatalf("finish(6, err, nil) = %d, want 6", code)
	}

	errBuf.Reset()
	if code := finish(0, nil, nil, &errBuf); code != 0 || errBuf.Len() != 0 {
		t.Fatalf("finish(0, nil, nil) = %d err=%q, want 0 and empty stderr", code, errBuf.String())
	}
}

func TestCLIQuietSuppressesVictoriaLogsErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because this test invokes a POSIX shell stub.
		t.Skip("shell script CLI test is Unix-only")
	}

	dir := t.TempDir()
	doneMarker := filepath.Join(dir, "done.marker")

	var (
		reqCount   atomic.Int64
		handlerMu  sync.Mutex
		handlerErr error
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := reqCount.Add(1)
		if n == 1 {
			http.Error(w, "simulated logs outage", http.StatusInternalServerError)
			return
		}
		// Batch 1 has already invoked onError before batch 2 starts.
		if err := os.WriteFile(doneMarker, []byte("ok\n"), 0o600); err != nil {
			handlerMu.Lock()
			if handlerErr == nil {
				handlerErr = err
			}
			handlerMu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	fakeRestic := writeExecutableScript(t, dir, "fake-restic", `
echo "line-1"
echo "line-2"
i=0
while [ ! -f "`+doneMarker+`" ] && [ "$i" -lt 200 ]; do
  sleep 0.01
  i=$((i + 1))
done
if [ ! -f "`+doneMarker+`" ]; then
  echo "timed out waiting for logs marker" >&2
  exit 1
fi
exit 0
`)
	passFile := filepath.Join(dir, "pass")
	if err := os.WriteFile(passFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.toml")
	cfgBody := `
[repository]
restic_binary = "` + filepath.ToSlash(fakeRestic) + `"
uri = "local:/tmp/repo"
password_file = "` + filepath.ToSlash(passFile) + `"

[runtime]
log_dir = "` + filepath.ToSlash(filepath.Join(dir, "logs")) + `"
lock_dir = "` + filepath.ToSlash(filepath.Join(dir, "locks")) + `"

[telemetry.logs]
enabled = true
endpoint = "` + srv.URL + `"
batch_size = 1
flush_interval = "50ms"
timeout = "2s"
`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	// Without --quiet, background VictoriaLogs shipping errors print to stderr.
	var out, errBuf bytes.Buffer
	if code := run([]string{"--config", cfgPath, "forget"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("forget without --quiet failed: code=%d err=%q", code, errBuf.String())
	}
	handlerMu.Lock()
	hErr := handlerErr
	handlerMu.Unlock()
	if hErr != nil {
		t.Fatalf("HTTP handler write error: %v", hErr)
	}
	if reqCount.Load() < 2 {
		t.Fatalf("expected at least 2 log shipping requests, got %d", reqCount.Load())
	}
	if !strings.Contains(errBuf.String(), "[logs] shipping error:") {
		t.Fatalf("expected VictoriaLogs shipping error on stderr without --quiet, got %q", errBuf.String())
	}

	// With --quiet, background VictoriaLogs shipping errors stay silent on stderr.
	reqCount.Store(0)
	if err := os.Remove(doneMarker); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", cfgPath, "--quiet", "forget"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("forget with --quiet failed: code=%d err=%q", code, errBuf.String())
	}
	handlerMu.Lock()
	hErr = handlerErr
	handlerMu.Unlock()
	if hErr != nil {
		t.Fatalf("HTTP handler write error in --quiet run: %v", hErr)
	}
	if reqCount.Load() < 2 {
		t.Fatalf("expected at least 2 log shipping requests in --quiet run, got %d", reqCount.Load())
	}
	if out.Len() != 0 || errBuf.Len() != 0 {
		t.Fatalf("expected empty stdout and stderr with --quiet, got out=%q err=%q", out.String(), errBuf.String())
	}
}

func TestCompiledBinaryCLI(t *testing.T) {
	binDir := t.TempDir()
	binName := "restic-ops"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(binDir, binName)
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	runBin := func(args ...string) (int, string, string) {
		t.Helper()
		cmd := exec.Command(binPath, args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		if err == nil {
			return 0, stdout.String(), stderr.String()
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), stdout.String(), stderr.String()
		}
		t.Fatalf("run %v failed: %v", args, err)
		return -1, "", ""
	}

	if code, out, errOut := runBin("--version"); code != 0 || !strings.Contains(out, "restic-ops") {
		t.Fatalf("--version failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if code, out, errOut := runBin("help"); code != 0 || !strings.Contains(out, "Usage: restic-ops") {
		t.Fatalf("help failed: code=%d out=%q err=%q", code, out, errOut)
	}
	for _, invalid := range [][]string{{"--bogus"}, {"--version", "extra"}, {"check", "1/7"}} {
		if code, _, errOut := runBin(invalid...); code != 2 {
			t.Errorf("invalid args %v returned code=%d, want 2 (err=%q)", invalid, code, errOut)
		}
	}

	if code, out, errOut := runBin("init-config", "--template", "client"); code != 0 {
		t.Fatalf("init-config failed: code=%d err=%q", code, errOut)
	} else if _, err := config.Parse([]byte(out), "linux"); err != nil {
		t.Fatalf("compiled init-config produced invalid TOML: %v", err)
	}

	workDir := t.TempDir()
	cfgPath, _, _, _ := writeBasicCLIConfig(t, workDir, binPath)
	if code, out, errOut := runBin("--config", cfgPath, "validate"); code != 0 || !strings.Contains(out, "Configuration is valid") {
		t.Fatalf("validate failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if code, out, errOut := runBin("--config", cfgPath, "inspect", "--json"); code != 0 {
		t.Fatalf("inspect --json failed: code=%d err=%q", code, errOut)
	} else {
		var rep config.InspectReport
		if err := json.Unmarshal([]byte(out), &rep); err != nil || rep.Hostname != "test-host" {
			t.Fatalf("unexpected inspect JSON: err=%v rep=%+v raw=%q", err, rep, out)
		}
	}
}

func TestValidateWarnsWhenAutoUpdateUnsupported(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because this test invokes a POSIX shell stub.
		t.Skip("POSIX shell stub required")
	}

	dir := t.TempDir()
	passFile := filepath.Join(dir, "pass")
	if err := os.WriteFile(passFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	unsupportedRestic := writeExecutableScript(t, dir, "restic-distro", `
if [ "${1:-}" = "self-update" ]; then
  echo 'unknown command "self-update" for "restic"' >&2
  exit 1
fi
exit 0
`)
	supportedRestic := writeExecutableScript(t, dir, "restic-upstream", `
if [ "${1:-}" = "self-update" ] && [ "${2:-}" = "--help" ]; then
  echo "Update the restic binary"
  exit 0
fi
exit 0
`)

	writeCfg := func(name, resticBin string) string {
		p := filepath.Join(dir, name)
		body := `
[repository]
restic_binary = "` + filepath.ToSlash(resticBin) + `"
uri = "local:/tmp/repo"
password_file = "` + filepath.ToSlash(passFile) + `"
auto_update = true

[backup]
targets = ["` + filepath.ToSlash(dir) + `"]
`
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	var out, errBuf bytes.Buffer
	if code := run([]string{"--config", writeCfg("distro.toml", unsupportedRestic), "validate"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("validate failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "does not include self-update") {
		t.Fatalf("expected self-update warning for distro binary, got stderr=%q", errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", writeCfg("upstream.toml", supportedRestic), "validate"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("validate failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	if strings.Contains(errBuf.String(), "does not include self-update") {
		t.Fatalf("unexpected self-update warning for upstream binary, got stderr=%q", errBuf.String())
	}
}

func TestToolsCommandAndValidateManagedBinaries(t *testing.T) {
	dir := t.TempDir()
	passFile := filepath.Join(dir, "pass")
	if err := os.WriteFile(passFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	toolsDir := filepath.Join(dir, "managed-bin")

	managedCfg := filepath.Join(dir, "managed.toml")
	body := `
[repository]
uri = "local:/tmp/repo"
password_file = "` + filepath.ToSlash(passFile) + `"

[tools]
managed = true
dir = "` + filepath.ToSlash(toolsDir) + `"
auto_update = true
update_interval = "24h"

[backup]
targets = ["` + filepath.ToSlash(dir) + `"]

[mirrors.offsite]
enabled = true
type = "rclone"
source = "/tmp/repo"
destination = "b2:bucket"
`
	if err := os.WriteFile(managedCfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	// Validate succeeds even before managed binaries are downloaded.
	var out, errBuf bytes.Buffer
	if code := run([]string{"--config", managedCfg, "validate"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("validate failed for uninstalled managed tools: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "does not exist yet") || !strings.Contains(out.String(), "Configuration is valid") {
		t.Fatalf("unexpected validate output: %q", out.String())
	}

	// `tools status` and `tools status --json` work without invoking upstream downloads.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", managedCfg, "tools", "status"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("tools status failed: code=%d err=%q", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Managed tools: true") || !strings.Contains(out.String(), "- restic: missing") || !strings.Contains(out.String(), "- rclone: missing") {
		t.Fatalf("unexpected tools status output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", managedCfg, "tools", "status", "--json"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("tools status --json failed: code=%d err=%q", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"tool": "restic"`) || !strings.Contains(out.String(), `"tool": "rclone"`) {
		t.Fatalf("unexpected tools status JSON: %q", out.String())
	}

	// Usage and invalid arguments return exit code 0 for help flags and 2 for invalid options.
	for _, helpArg := range []string{"-h", "-help", "--help"} {
		out.Reset()
		errBuf.Reset()
		if code := run([]string{"tools", helpArg}, nil, &out, &errBuf); code != 0 {
			t.Fatalf("tools %s returned %d, want 0", helpArg, code)
		}
	}
	for _, badArgs := range [][]string{
		{"tools"},
		{"tools", "unknown"},
		{"tools", "sync", "--tool", "invalid"},
		{"tools", "update", "extra"},
	} {
		out.Reset()
		errBuf.Reset()
		if code := run(badArgs, nil, &out, &errBuf); code != 2 {
			t.Errorf("args %v returned %d, want 2 (err=%q)", badArgs, code, errBuf.String())
		}
	}

	// `tools sync` rejects unmanaged config cleanly.
	unmanagedCfg := filepath.Join(dir, "unmanaged.toml")
	if err := os.WriteFile(unmanagedCfg, []byte(`
[repository]
uri = "local:/tmp/repo"
password_file = "`+filepath.ToSlash(passFile)+`"

[backup]
targets = ["`+filepath.ToSlash(dir)+`"]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", unmanagedCfg, "tools", "sync"}, nil, &out, &errBuf); code != 1 {
		t.Fatalf("expected exit 1 for tools sync when unmanaged, got %d (err=%q)", code, errBuf.String())
	}
}

func TestValidateRejectsSymlinkManagedPathsAndToolsStatusTimestamps(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because symlink creation requires elevated privileges.
		t.Skip("symlink test requires unix permissions")
	}

	dir := t.TempDir()
	passFile := filepath.Join(dir, "pass")
	if err := os.WriteFile(passFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("validate rejects dangling symlink managed binary", func(t *testing.T) {
		toolsDir := filepath.Join(dir, "bin-dangling")
		if err := os.MkdirAll(toolsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(dir, "does-not-exist"), filepath.Join(toolsDir, "restic")); err != nil {
			t.Fatal(err)
		}

		cfgPath := filepath.Join(dir, "dangling.toml")
		body := `
[repository]
uri = "local:/tmp/repo"
password_file = "` + filepath.ToSlash(passFile) + `"

[tools]
managed = true
dir = "` + filepath.ToSlash(toolsDir) + `"

[backup]
targets = ["` + filepath.ToSlash(dir) + `"]
`
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		var out, errBuf bytes.Buffer
		if code := run([]string{"--config", cfgPath, "validate"}, nil, &out, &errBuf); code != 1 {
			t.Fatalf("expected validate to fail on dangling symlink binary, got code=%d out=%q err=%q", code, out.String(), errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "must not be a symbolic link") {
			t.Fatalf("expected symlink error on stderr, got %q", errBuf.String())
		}
	})

	t.Run("validate rejects symlink tools.dir", func(t *testing.T) {
		realDir := filepath.Join(dir, "real-tools")
		if err := os.MkdirAll(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(dir, "link-tools")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			name    string
			cfgName string
			dirVal  string
		}{
			{
				name:    "without trailing slash",
				cfgName: "linkdir.toml",
				dirVal:  filepath.ToSlash(linkDir),
			},
			{
				name:    "with trailing slash",
				cfgName: "linkdir-slash.toml",
				dirVal:  filepath.ToSlash(linkDir) + "/",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfgPath := filepath.Join(dir, tc.cfgName)
				body := `
[repository]
uri = "local:/tmp/repo"
password_file = "` + filepath.ToSlash(passFile) + `"

[tools]
managed = true
dir = "` + tc.dirVal + `"

[backup]
targets = ["` + filepath.ToSlash(dir) + `"]
`
				if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}

				var out, errBuf bytes.Buffer
				if code := run([]string{"--config", cfgPath, "validate"}, nil, &out, &errBuf); code != 1 {
					t.Fatalf("expected validate to fail on symlink tools.dir (%s), got code=%d out=%q err=%q", tc.dirVal, code, out.String(), errBuf.String())
				}
				if !strings.Contains(errBuf.String(), "tools.dir") || !strings.Contains(errBuf.String(), "must not be a symbolic link") {
					t.Fatalf("expected tools.dir symlink error on stderr (%s), got %q", tc.dirVal, errBuf.String())
				}
			})
		}
	})

	t.Run("tools status prints installed version and cooldown timestamps", func(t *testing.T) {
		toolsDir := filepath.Join(dir, "installed-tools")
		if err := os.MkdirAll(toolsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		resticBin := filepath.Join(toolsDir, "restic")
		if err := os.WriteFile(resticBin, []byte("#!/bin/sh\necho restic 0.18.0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		stateJSON := `{
  "tools": {
    "restic": {
      "version": "0.18.0",
      "checked_at": "2026-12-01T10:00:00Z",
      "updated_at": "2026-12-01T10:00:00Z"
    }
  }
}
`
		if err := os.WriteFile(filepath.Join(toolsDir, ".state.json"), []byte(stateJSON), 0o644); err != nil {
			t.Fatal(err)
		}

		cfgPath := filepath.Join(dir, "installed.toml")
		body := `
[repository]
uri = "local:/tmp/repo"
password_file = "` + filepath.ToSlash(passFile) + `"

[tools]
managed = true
dir = "` + filepath.ToSlash(toolsDir) + `"
auto_update = true
update_interval = "24h"

[backup]
targets = ["` + filepath.ToSlash(dir) + `"]
`
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		var out, errBuf bytes.Buffer
		if code := run([]string{"--config", cfgPath, "tools", "status"}, nil, &out, &errBuf); code != 0 {
			t.Fatalf("tools status failed: code=%d err=%q", code, errBuf.String())
		}
		got := out.String()
		for _, want := range []string{
			"- restic: installed (version=0.18.0",
			"checked=2026-12-01T10:00:00Z",
			"next_check=2026-12-02T10:00:00Z",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("expected %q in tools status output, got:\n%s", want, got)
			}
		}
	})
}

type failFirstWriteWriter struct {
	failed bool
	err    error
	buf    bytes.Buffer
}

func (w *failFirstWriteWriter) Write(p []byte) (int, error) {
	if !w.failed {
		w.failed = true
		return 0, w.err
	}
	return w.buf.Write(p)
}

func TestCheckToolsDirModeAndValidateManagedNoteStdoutError(t *testing.T) {
	t.Run("checkToolsDirMode rejects NTFS junctions and non-directories", func(t *testing.T) {
		cases := []struct {
			name    string
			mode    os.FileMode
			wantErr string
		}{
			{name: "regular directory", mode: os.ModeDir | 0o755},
			{name: "NTFS directory junction", mode: os.ModeDir | os.ModeIrregular | 0o755, wantErr: "must not be a symbolic link or junction"},
			{name: "symbolic link", mode: os.ModeSymlink | 0o777, wantErr: "must not be a symbolic link"},
			{name: "regular file", mode: 0o644, wantErr: "is not a directory"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := checkToolsDirMode("/tmp/tools", tc.mode)
				if tc.wantErr == "" {
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got err=%v want substring %q", err, tc.wantErr)
				}
			})
		}
	})

	t.Run("validate returns exit 1 when managed binary NOTE stdout write fails", func(t *testing.T) {
		dir := t.TempDir()
		passFile := filepath.Join(dir, "pass")
		if err := os.WriteFile(passFile, []byte("secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		toolsDir := filepath.Join(dir, "empty-tools")
		if err := os.MkdirAll(toolsDir, 0o755); err != nil {
			t.Fatal(err)
		}

		cfgPath := filepath.Join(dir, "managed-missing.toml")
		body := `
[repository]
uri = "local:/tmp/repo"
password_file = "` + filepath.ToSlash(passFile) + `"

[tools]
managed = true
dir = "` + filepath.ToSlash(toolsDir) + `"

[backup]
targets = ["` + filepath.ToSlash(dir) + `"]
`
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		out := &failFirstWriteWriter{err: errors.New("stdout closed")}
		var errBuf bytes.Buffer
		if code := run([]string{"--config", cfgPath, "validate"}, nil, out, &errBuf); code != 1 {
			t.Fatalf("expected exit 1 on NOTE stdout write failure, got code=%d out=%q err=%q", code, out.buf.String(), errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "stdout closed") {
			t.Fatalf("expected stdout write error on stderr, got %q", errBuf.String())
		}
		if strings.Contains(out.buf.String(), "Configuration is valid") {
			t.Fatalf("expected validate not to print valid summary after stdout write failure, got %q", out.buf.String())
		}
	})
}

func TestCompletionCommand(t *testing.T) {
	t.Run("completion bash prints script", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := run([]string{"completion", "bash"}, nil, &out, &errBuf); code != 0 {
			t.Fatalf("completion bash failed: code=%d err=%q", code, errBuf.String())
		}
		if !strings.Contains(out.String(), "_restic_ops()") || !strings.Contains(out.String(), "complete -F _restic_ops restic-ops") {
			t.Fatalf("unexpected completion bash output: %q", out.String())
		}
		if errBuf.Len() != 0 {
			t.Fatalf("unexpected stderr: %q", errBuf.String())
		}
	})

	t.Run("completion help exits 0", func(t *testing.T) {
		for _, args := range [][]string{
			{"completion", "--help"},
			{"completion", "-h"},
			{"completion", "bash", "--help"},
		} {
			var out, errBuf bytes.Buffer
			if code := run(args, nil, &out, &errBuf); code != 0 {
				t.Fatalf("run(%v) = %d, want 0 (err=%q)", args, code, errBuf.String())
			}
		}
	})

	t.Run("completion invalid args exit 2", func(t *testing.T) {
		for _, args := range [][]string{
			{"completion"},
			{"completion", "zsh"},
			{"completion", "bash", "extra"},
			{"completion", "bash", "--bogus"},
		} {
			var out, errBuf bytes.Buffer
			if code := run(args, nil, &out, &errBuf); code != 2 {
				t.Fatalf("run(%v) = %d, want 2 (out=%q err=%q)", args, code, out.String(), errBuf.String())
			}
		}
	})

	t.Run("completion bash stdout write error returns exit 1", func(t *testing.T) {
		var errBuf bytes.Buffer
		if code := run([]string{"completion", "bash"}, nil, failWriter{err: errors.New("broken pipe")}, &errBuf); code != 1 {
			t.Fatalf("expected exit 1 on stdout error, got %d", code)
		}
	})
}

func TestDynamicCompleteCommand(t *testing.T) {
	dir := t.TempDir()
	dropInDir := filepath.Join(dir, "conf.d")
	if err := os.MkdirAll(dropInDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dropInFile := filepath.Join(dropInDir, "10-app.toml")
	dropInBody := `
[backup]
targets = ["/srv/app"]

[[hooks.pre]]
name = "app-dump"
command = "/bin/true"
`
	if err := os.WriteFile(dropInFile, []byte(dropInBody), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "config.toml")
	cfgBody := `
[repository]
uri = "local:/tmp/repo"
password_file = "/nonexistent/secret-not-read"

[runtime]
hostname = "test-host"
dropin_dir = "` + filepath.ToSlash(dropInDir) + `"

[backup]
targets = ["/etc", "/var/lib/data"]

[backup.profiles.nas]
targets = ["/mnt/nas"]
run_hooks = false

[backup.profiles.photos]
targets = ["/mnt/photos"]
run_hooks = true

[mirrors.b2]
enabled = true
type = "rclone"
source = "/srv/repo"
destination = "b2:bucket"

[mirrors.disabled-mirror]
enabled = false
type = "rclone"
source = "/srv/repo"
destination = "s3:bucket"
`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "profiles",
			args: []string{"--config", cfgPath, "__complete", "profiles"},
			want: "nas\nphotos\n",
		},
		{
			name: "enabled mirrors only",
			args: []string{"--config", cfgPath, "__complete", "mirrors"},
			want: "b2\n",
		},
		{
			name: "default targets include dropin",
			args: []string{"--config", cfgPath, "__complete", "targets"},
			want: "/etc\n/srv/app\n/var/lib/data\n",
		},
		{
			name: "profile targets",
			args: []string{"--config", cfgPath, "__complete", "targets", "nas"},
			want: "/mnt/nas\n",
		},
		{
			name: "default hooks",
			args: []string{"--config", cfgPath, "__complete", "hooks"},
			want: "app-dump\n",
		},
		{
			name: "profile hooks skipped when run_hooks is false",
			args: []string{"--config", cfgPath, "__complete", "hooks", "nas"},
			want: "",
		},
		{
			name: "profile hooks included when run_hooks is true",
			args: []string{"--config", cfgPath, "__complete", "hooks", "photos"},
			want: "app-dump\n",
		},
		{
			name: "dropins",
			args: []string{"--config", cfgPath, "__complete", "dropins"},
			want: "10-app.toml\n",
		},
		{
			name: "unknown kind prints nothing",
			args: []string{"--config", cfgPath, "__complete", "unknown"},
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			if code := run(tc.args, nil, &out, &errBuf); code != 0 {
				t.Fatalf("run(%v) = %d, want 0 (err=%q)", tc.args, code, errBuf.String())
			}
			if out.String() != tc.want {
				t.Fatalf("run(%v) stdout = %q, want %q", tc.args, out.String(), tc.want)
			}
		})
	}

	t.Run("missing config exits 1 quietly", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := run([]string{"--config", filepath.Join(dir, "missing.toml"), "__complete", "profiles"}, nil, &out, &errBuf); code != 1 {
			t.Fatalf("expected exit 1 for missing config, got %d", code)
		}
		if out.Len() != 0 || errBuf.Len() != 0 {
			t.Fatalf("expected silent failure, got out=%q err=%q", out.String(), errBuf.String())
		}
	})

	t.Run("invalid arity exits 2", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := run([]string{"--config", cfgPath, "__complete"}, nil, &out, &errBuf); code != 2 {
			t.Fatalf("expected exit 2 for missing kind, got %d", code)
		}
		if code := run([]string{"--config", cfgPath, "__complete", "a", "b", "c"}, nil, &out, &errBuf); code != 2 {
			t.Fatalf("expected exit 2 for too many args, got %d", code)
		}
	})
}

func TestUpdateCommand(t *testing.T) {
	t.Run("update help exits 0", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := run([]string{"update", "--help"}, nil, &out, &errBuf); code != 0 {
			t.Fatalf("update --help = %d, want 0 (err=%q)", code, errBuf.String())
		}
	})

	t.Run("update rejects positional args and duplicate --force", func(t *testing.T) {
		for _, args := range [][]string{
			{"update", "extra"},
			{"update", "--force", "--force"},
		} {
			var out, errBuf bytes.Buffer
			if code := run(args, nil, &out, &errBuf); code != 2 {
				t.Fatalf("run(%v) = %d, want 2 (err=%q)", args, code, errBuf.String())
			}
		}
	})

	t.Run("update reports not configured when self-update.toml is absent", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Unix-only self-update metadata test")
		}
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.toml")
		var out, errBuf bytes.Buffer
		if code := run([]string{"--config", cfgPath, "update"}, nil, &out, &errBuf); code != 1 {
			t.Fatalf("expected exit 1, got %d (out=%q err=%q)", code, out.String(), errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "Self-update is not configured") {
			t.Fatalf("expected not configured message, got %q", errBuf.String())
		}
	})
}
