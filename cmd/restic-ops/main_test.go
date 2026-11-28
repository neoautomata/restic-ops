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
	"math/big"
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
)

func writeExecutableScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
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

func TestCLIVersionHelpAndStrictSubcommandParsing(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"--version"}, nil, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "restic-ops") {
		t.Fatalf("--version failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"help"}, nil, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "Usage: restic-ops") {
		t.Fatalf("help failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// Create a config whose restic binary writes a sentinel file if executed.
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran.marker")
	fakeBin := "/bin/sh"
	if runtime.GOOS != "windows" {
		fakeBin = writeExecutableScript(t, dir, "fake-restic", "echo ran > \""+marker+"\"\nexit 0\n")
	}
	passFile := filepath.Join(dir, "pass")
	if err := os.WriteFile(passFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.toml")
	cfgBody := `
[repository]
restic_binary = "` + filepath.ToSlash(fakeBin) + `"
uri = "local:/tmp/repo"
password_file = "` + filepath.ToSlash(passFile) + `"

[runtime]
log_dir = "` + filepath.ToSlash(filepath.Join(dir, "logs")) + `"
lock_dir = "` + filepath.ToSlash(filepath.Join(dir, "locks")) + `"

[backup]
targets = ["` + filepath.ToSlash(dir) + `"]
`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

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
	}

	rejectCases := [][]string{
		{},
		{"unknown-cmd"},
		{"help", "extra"},
		{"init-config", "extra"},
		{"validate", "extra"},
		{"inspect", "extra"},
		{"--config", cfgPath, "forget", "--dry-run"},
		{"--config", cfgPath, "forget", "extra"},
		{"--config", cfgPath, "daily", "extra"},
		{"--config", cfgPath, "backup", "nas"},
		{"--config", cfgPath, "mirror", "cloud"},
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

func TestCLIInitConfigOptionsAndDanglingSymlinkRejection(t *testing.T) {
	var out, errBuf bytes.Buffer

	// Stdout with --config-dir rewrites /etc/restic.
	code := run([]string{"init-config", "--template", "client", "--config-dir", "/opt/custom-restic"}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("init-config stdout failed: code=%d err=%q", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "/opt/custom-restic/") {
		t.Fatalf("expected rewritten config dir /opt/custom-restic/ in output, got:\n%s", out.String())
	}

	dir := t.TempDir()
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
	if code := run([]string{"init-config", "--template", "client", "--output", cfgPath}, nil, &out, &errBuf); code == 0 {
		t.Fatalf("expected init-config to refuse overwriting existing file")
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

func TestCLIValidateChecksSecretsDropInCAHooksAndStaleWarning(t *testing.T) {
	if runtime.GOOS == "windows" {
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

	// Valid config with valid CA cert and short stale lock age warning.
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

	// Invalid CA PEM must fail validate.
	badCACfg := writeCfg("bad-ca.toml", `
[repository]
restic_binary = "/bin/sh"
uri = "local:/tmp/repo"
password_file = "`+filepath.ToSlash(passFile)+`"
ca_cert_file = "`+filepath.ToSlash(badCA)+`"
`)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", badCACfg, "validate"}, nil, &out, &errBuf); code != 1 || !strings.Contains(errBuf.String(), "repository.ca_cert_file") {
		t.Fatalf("expected bad CA PEM rejection, code=%d err=%q", code, errBuf.String())
	}

	// Missing custom hook binary must fail validate.
	badHookCfg := writeCfg("bad-hook.toml", `
[repository]
restic_binary = "/bin/sh"
uri = "local:/tmp/repo"
password_file = "`+filepath.ToSlash(passFile)+`"

[[hooks.pre]]
name = "missing-bin"
command = "/nonexistent/custom-hook-binary-xyz"
`)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", badHookCfg, "validate"}, nil, &out, &errBuf); code != 1 || !strings.Contains(errBuf.String(), "pre hook missing-bin") {
		t.Fatalf("expected missing custom hook binary rejection, code=%d err=%q", code, errBuf.String())
	}
}

func TestCLIInspectHumanJSONAndProfile(t *testing.T) {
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

	// Assertion flags pass and fail.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", inspectCfg, "inspect", "--has-target", "/var/lib/svc", "--has-hook", "svc-snap", "--has-dropin", "10-svc.toml"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("inspect assertions failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", inspectCfg, "inspect", "--profile", "nas", "--has-hook", "svc-snap"}, nil, &out, &errBuf); code == 0 {
		t.Fatalf("expected inspect --profile nas --has-hook svc-snap to exit non-zero")
	}
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", inspectCfg, "inspect", "--has-target", "/missing/path"}, nil, &out, &errBuf); code == 0 {
		t.Fatalf("expected inspect --has-target /missing/path to exit non-zero")
	}
}

func TestCLICheckFlagsQuietAndPassthrough(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script CLI test is Unix-only")
	}
	dir := t.TempDir()
	argsLog := filepath.Join(dir, "args.log")
	fakeRestic := writeExecutableScript(t, dir, "fake-restic", `
echo "$*" >> "`+argsLog+`"
if [ "$1" = "version" ]; then
  echo "restic 0.17.3"
else
  echo "fake-output $*"
fi
exit 0
`)
	passFile := filepath.Join(dir, "pass")
	if err := os.WriteFile(passFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	logDir := filepath.Join(dir, "logs")
	cfgPath := filepath.Join(dir, "config.toml")
	cfgBody := `
[repository]
restic_binary = "` + filepath.ToSlash(fakeRestic) + `"
uri = "local:/tmp/repo"
password_file = "` + filepath.ToSlash(passFile) + `"

[runtime]
log_dir = "` + filepath.ToSlash(logDir) + `"
lock_dir = "` + filepath.ToSlash(filepath.Join(dir, "locks")) + `"

[backup]
targets = ["` + filepath.ToSlash(dir) + `"]

[maintenance.check]
subset_count = 7
`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	invalidCheckArgs := [][]string{
		{"--config", cfgPath, "check", "--count", "-1"},
		{"--config", cfgPath, "check", "--subset", "1/7", "--count", "7"},
		{"--config", cfgPath, "check", "--subset", "1/7", "--count", "0"},
		{"--config", cfgPath, "check", "--subset", "1/7", "--shards", "1,2"},
		{"--config", cfgPath, "check", "--subset", "8/7"},
		{"--config", cfgPath, "check", "--subset", "bad"},
		{"--config", cfgPath, "check", "--shards", "1,9"},
		{"--config", cfgPath, "check", "--shards", "1,abc"},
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

	// Valid --shards with --count runs both shards.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", cfgPath, "check", "--shards", "1,3", "--count", "5"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("check --shards failed: code=%d err=%q", code, errBuf.String())
	}
	recorded, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(recorded), "--read-data-subset 1/5") || !strings.Contains(string(recorded), "--read-data-subset 3/5") {
		t.Fatalf("unexpected check args: %q", string(recorded))
	}

	// --quiet suppresses console output while writing to operation log file.
	out.Reset()
	errBuf.Reset()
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

	// restic passthrough strips leading "--" and streams stdout.
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", cfgPath, "restic", "--", "snapshots", "--compact"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("restic passthrough failed: code=%d err=%q", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "fake-output snapshots --compact") {
		t.Fatalf("unexpected passthrough stdout: %q", out.String())
	}
}

func TestCLIQuietSuppressesVictoriaLogsErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script CLI test is Unix-only")
	}

	dir := t.TempDir()
	doneMarker := filepath.Join(dir, "done.marker")

	var reqCount atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := reqCount.Add(1)
		if n == 1 {
			http.Error(w, "simulated logs outage", http.StatusInternalServerError)
			return
		}
		// Batch 1 has already invoked onError before batch 2 starts.
		_ = os.WriteFile(doneMarker, []byte("ok\n"), 0o600)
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
	if reqCount.Load() < 2 {
		t.Fatalf("expected at least 2 log shipping requests, got %d", reqCount.Load())
	}
	if !strings.Contains(errBuf.String(), "[logs] shipping error:") {
		t.Fatalf("expected VictoriaLogs shipping error on stderr without --quiet, got %q", errBuf.String())
	}

	// With --quiet, background VictoriaLogs shipping errors stay silent on stderr.
	reqCount.Store(0)
	_ = os.Remove(doneMarker)
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--config", cfgPath, "--quiet", "forget"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("forget with --quiet failed: code=%d err=%q", code, errBuf.String())
	}
	if reqCount.Load() < 2 {
		t.Fatalf("expected at least 2 log shipping requests in --quiet run, got %d", reqCount.Load())
	}
	if out.Len() != 0 || errBuf.Len() != 0 {
		t.Fatalf("expected empty stdout and stderr with --quiet, got out=%q err=%q", out.String(), errBuf.String())
	}
}
