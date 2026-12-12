package restic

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

func writeSecret(t *testing.T, dir, name, content string, perm os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, perm); err != nil {
		t.Fatal(err)
	}
	return p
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

func parseEnvDump(raw string) map[string]string {
	out := make(map[string]string)
	for _, line := range strings.Split(raw, "\n") {
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		out[line[:idx]] = line[idx+1:]
	}
	return out
}

func TestClientRunSubprocessEnvIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because the test executes a POSIX shell stub.
		t.Skip("POSIX shell stub required")
	}

	dir := t.TempDir()
	pwFile := writeSecret(t, dir, "password", "super-secret-password\n", 0o600)
	uriFile := writeSecret(t, dir, "uri", "  s3:https://s3.example.com/bucket  \n", 0o600)
	akFile := writeSecret(t, dir, "s3_ak", "AKIAEXAMPLE\n", 0o600)
	skFile := writeSecret(t, dir, "s3_sk", "SECRETEXAMPLE\n", 0o600)

	dumpPath := filepath.Join(dir, "child.env")
	argsPath := filepath.Join(dir, "child.args")
	script := writeExecutableScript(t, dir, "fake-restic.sh", `#!/bin/sh
set -eu
printf '%s\n' "$@" > "$TEST_ARGS_FILE"
env > "$TEST_ENV_FILE"
if [ "${1:-}" = "version" ]; then
  printf 'restic 0.17.3 compiled with go1.23.3 on linux/amd64\n'
fi
`)

	polluted := map[string]string{
		"RESTIC_REPOSITORY":           "leaked-repo",
		"RESTIC_REPOSITORY_FILE":      "/leaked/repo",
		"RESTIC_PASSWORD":             "leaked-password",
		"RESTIC_PASSWORD_FILE":        "/leaked/password",
		"RESTIC_PASSWORD_COMMAND":     "echo leaked",
		"RESTIC_CACERT":               "/leaked/ca.pem",
		"RESTIC_TLS_CLIENT_CERT":      "/leaked/client.pem",
		"RESTIC_REST_USERNAME":        "leaked-user",
		"RESTIC_REST_PASSWORD":        "leaked-rest-pw",
		"RESTIC_HOST":                 "leaked-host",
		"AWS_ACCESS_KEY_ID":           "leaked-ak",
		"AWS_SECRET_ACCESS_KEY":       "leaked-sk",
		"AWS_SESSION_TOKEN":           "leaked-token",
		"AWS_PROFILE":                 "leaked-profile",
		"AWS_SHARED_CREDENTIALS_FILE": "/leaked/creds",
		"AWS_CONFIG_FILE":             "/leaked/config",
		"AWS_ENDPOINT_URL":            "https://leaked.example",
		"AWS_ENDPOINT_URL_S3":         "https://leaked-s3.example",
		"AWS_DEFAULT_REGION":          "leaked-region-1",
		"AWS_REGION":                  "leaked-region-2",
		"AWS_CA_BUNDLE":               "/leaked/aws-ca.pem",
	}
	for k, v := range polluted {
		t.Setenv(k, v)
	}
	t.Setenv("RESTIC_CACHE_DIR", "/tmp/preserved-restic-cache")
	t.Setenv("TEST_ENV_FILE", dumpPath)
	t.Setenv("TEST_ARGS_FILE", argsPath)

	readChildEnv := func(t *testing.T) map[string]string {
		t.Helper()
		raw, err := os.ReadFile(dumpPath)
		if err != nil {
			t.Fatalf("read child env dump: %v", err)
		}
		return parseEnvDump(string(raw))
	}

	assertStripped := func(t *testing.T, childEnv map[string]string, allowed map[string]bool) {
		t.Helper()
		for k := range polluted {
			if allowed[k] {
				continue
			}
			if val, exists := childEnv[k]; exists {
				t.Fatalf("ambient variable %s=%q leaked into child process", k, val)
			}
		}
		if got := childEnv["RESTIC_CACHE_DIR"]; got != "/tmp/preserved-restic-cache" {
			t.Fatalf("RESTIC_CACHE_DIR got %q want /tmp/preserved-restic-cache", got)
		}
	}

	t.Run("Run with S3 keys and TLS flag", func(t *testing.T) {
		client := NewClient(config.RepositoryConfig{
			ResticBinary:    script,
			URIFile:         "  " + uriFile + "  ",
			PasswordFile:    "  " + pwFile + "  ",
			S3AccessKeyFile: "  " + akFile + "  ",
			S3SecretKeyFile: "  " + skFile + "  ",
			CACertFile:      "/etc/ssl/ca.pem",
		}, runner.ExecRunner{})

		code, err := client.Run(context.Background(), []string{"snapshots"}, nil, &bytes.Buffer{}, &bytes.Buffer{})
		if err != nil || code != 0 {
			t.Fatalf("Run failed: code=%d err=%v", code, err)
		}

		argsRaw, err := os.ReadFile(argsPath)
		if err != nil {
			t.Fatalf("read child args: %v", err)
		}
		gotArgs := strings.Split(strings.TrimSpace(string(argsRaw)), "\n")
		wantArgs := []string{"--cacert=/etc/ssl/ca.pem", "snapshots"}
		if !reflect.DeepEqual(gotArgs, wantArgs) {
			t.Fatalf("args got %v want %v", gotArgs, wantArgs)
		}

		childEnv := readChildEnv(t)
		assertStripped(t, childEnv, map[string]bool{
			"RESTIC_REPOSITORY":     true,
			"RESTIC_PASSWORD_FILE":  true,
			"AWS_ACCESS_KEY_ID":     true,
			"AWS_SECRET_ACCESS_KEY": true,
		})
		if childEnv["RESTIC_REPOSITORY"] != "s3:https://s3.example.com/bucket" {
			t.Fatalf("RESTIC_REPOSITORY got %q", childEnv["RESTIC_REPOSITORY"])
		}
		if childEnv["RESTIC_PASSWORD_FILE"] != filepath.Clean(pwFile) {
			t.Fatalf("RESTIC_PASSWORD_FILE got %q want %q", childEnv["RESTIC_PASSWORD_FILE"], filepath.Clean(pwFile))
		}
		if childEnv["AWS_ACCESS_KEY_ID"] != "AKIAEXAMPLE" || childEnv["AWS_SECRET_ACCESS_KEY"] != "SECRETEXAMPLE" {
			t.Fatalf("unexpected AWS keys: ak=%q sk=%q", childEnv["AWS_ACCESS_KEY_ID"], childEnv["AWS_SECRET_ACCESS_KEY"])
		}
	})

	t.Run("Run without S3 keys strips ambient AWS keys", func(t *testing.T) {
		client := NewClient(config.RepositoryConfig{
			ResticBinary: script,
			URI:          "/srv/repo",
			PasswordFile: pwFile,
		}, runner.ExecRunner{})

		code, err := client.Run(context.Background(), []string{"stats"}, nil, &bytes.Buffer{}, &bytes.Buffer{})
		if err != nil || code != 0 {
			t.Fatalf("Run failed: code=%d err=%v", code, err)
		}
		childEnv := readChildEnv(t)
		assertStripped(t, childEnv, map[string]bool{
			"RESTIC_REPOSITORY":    true,
			"RESTIC_PASSWORD_FILE": true,
		})
		if childEnv["RESTIC_REPOSITORY"] != "/srv/repo" {
			t.Fatalf("RESTIC_REPOSITORY got %q", childEnv["RESTIC_REPOSITORY"])
		}
	})

	t.Run("Version strips ambient secrets without loading credentials", func(t *testing.T) {
		client := NewClient(config.RepositoryConfig{ResticBinary: script}, runner.ExecRunner{})
		ver, err := client.Version(context.Background(), &bytes.Buffer{})
		if err != nil || ver != "0.17.3" {
			t.Fatalf("Version got ver=%q err=%v", ver, err)
		}
		assertStripped(t, readChildEnv(t), nil)
	})

	t.Run("SelfUpdate strips ambient secrets without loading credentials", func(t *testing.T) {
		client := NewClient(config.RepositoryConfig{ResticBinary: script}, runner.ExecRunner{})
		code, err := client.SelfUpdate(context.Background(), &bytes.Buffer{}, &bytes.Buffer{})
		if err != nil || code != 0 {
			t.Fatalf("SelfUpdate got code=%d err=%v", code, err)
		}
		assertStripped(t, readChildEnv(t), nil)
	})
}

func TestClientSubprocessCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because the test executes a POSIX shell stub.
		t.Skip("POSIX shell stub required")
	}

	dir := t.TempDir()
	pwFile := writeSecret(t, dir, "pw", "secret\n", 0o600)
	invokedMarker := filepath.Join(dir, "invoked")

	script := writeExecutableScript(t, dir, "restic-stub.sh", `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$TEST_INVOKED_FILE"
if [ -n "${FAKE_RESTIC_EXIT:-}" ]; then
  printf 'simulated failure\n' >&2
  exit "$FAKE_RESTIC_EXIT"
fi
case "$*" in
  "--json snapshots --group-by host")
    printf '[{"group_key":{"hostname":"alpha"},"snapshots":[{"hostname":"alpha","time":"2026-11-27T02:00:00Z"}]}]\n'
    ;;
  "--quiet --no-lock list locks")
    printf 'abcdef12\n34567890\n'
    ;;
  "--no-lock cat lock -- deadbeef")
    printf '{"time":"2026-11-27T10:00:00Z","exclusive":true,"hostname":"h1","username":"root","pid":7}\n'
    ;;
  "--no-lock unlock")
    printf 'removed locks\n'
    ;;
  "version")
    if [ -n "${FAKE_RESTIC_VERSION_OUT:-}" ]; then
      printf '%s\n' "$FAKE_RESTIC_VERSION_OUT"
    else
      printf 'restic 0.17.3 compiled with go1.23.3 on linux/amd64\n'
    fi
    ;;
  "self-update")
    printf 'updated restic\n'
    ;;
  *)
    printf 'unexpected args: %s\n' "$*" >&2
    exit 99
    ;;
esac
`)

	t.Setenv("TEST_INVOKED_FILE", invokedMarker)
	repo := config.RepositoryConfig{
		ResticBinary: script,
		URI:          "/srv/repo",
		PasswordFile: pwFile,
	}
	client := NewClient(repo, runner.ExecRunner{})
	noCredClient := NewClient(config.RepositoryConfig{ResticBinary: script}, runner.ExecRunner{})

	t.Run("InspectLock rejects non-hex ID before invoking subprocess", func(t *testing.T) {
		if _, err := client.InspectLock(context.Background(), "--help", nil); err == nil {
			t.Fatalf("expected error for non-hex lock ID")
		}
		if _, err := os.Stat(invokedMarker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("invalid lock ID must not invoke subprocess, stat err=%v", err)
		}
	})

	t.Run("happy paths across all commands", func(t *testing.T) {
		rawSnaps, err := client.ListSnapshotsJSON(context.Background(), &bytes.Buffer{})
		if err != nil {
			t.Fatalf("ListSnapshotsJSON failed: %v", err)
		}
		kept, skipped, err := ParseLatestSnapshots(rawSnaps, time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC), 24*time.Hour)
		if err != nil || len(kept) != 1 || kept[0].Hostname != "alpha" || len(skipped) != 0 {
			t.Fatalf("parsed snapshots got kept=%+v skipped=%+v err=%v", kept, skipped, err)
		}

		ids, err := client.ListLockIDs(context.Background(), &bytes.Buffer{})
		if err != nil || !reflect.DeepEqual(ids, []string{"abcdef12", "34567890"}) {
			t.Fatalf("ListLockIDs got ids=%v err=%v", ids, err)
		}

		info, err := client.InspectLock(context.Background(), "deadbeef", &bytes.Buffer{})
		if err != nil || info.ID != "deadbeef" || !info.Exclusive || info.Hostname != "h1" || info.PID != 7 {
			t.Fatalf("InspectLock got %+v err=%v", info, err)
		}

		var unlockOut bytes.Buffer
		code, err := client.Unlock(context.Background(), &unlockOut, &bytes.Buffer{})
		if err != nil || code != 0 || !strings.Contains(unlockOut.String(), "removed locks") {
			t.Fatalf("Unlock got code=%d out=%q err=%v", code, unlockOut.String(), err)
		}

		ver, err := noCredClient.Version(context.Background(), &bytes.Buffer{})
		if err != nil || ver != "0.17.3" {
			t.Fatalf("Version got ver=%q err=%v", ver, err)
		}

		var updateOut bytes.Buffer
		code, err = noCredClient.SelfUpdate(context.Background(), &updateOut, &bytes.Buffer{})
		if err != nil || code != 0 || !strings.Contains(updateOut.String(), "updated restic") {
			t.Fatalf("SelfUpdate got code=%d out=%q err=%v", code, updateOut.String(), err)
		}
	})

	t.Run("non-zero subprocess exit propagates errors", func(t *testing.T) {
		t.Setenv("FAKE_RESTIC_EXIT", "2")
		var stderr bytes.Buffer
		if _, err := client.ListSnapshotsJSON(context.Background(), &stderr); err == nil {
			t.Fatalf("expected error on non-zero ListSnapshotsJSON")
		}
		if _, err := client.ListLockIDs(context.Background(), &stderr); err == nil {
			t.Fatalf("expected error on non-zero ListLockIDs")
		}
		if _, err := client.InspectLock(context.Background(), "deadbeef", &stderr); err == nil {
			t.Fatalf("expected error on non-zero InspectLock")
		}
		if _, err := noCredClient.Version(context.Background(), &stderr); err == nil {
			t.Fatalf("expected error on non-zero Version")
		}
		if code, err := noCredClient.SelfUpdate(context.Background(), &bytes.Buffer{}, &stderr); code != 2 || err == nil {
			t.Fatalf("expected exit 2 error on SelfUpdate, got code=%d err=%v", code, err)
		}
		if !strings.Contains(stderr.String(), "simulated failure") {
			t.Fatalf("expected stderr streaming, got %q", stderr.String())
		}
	})

	t.Run("Version rejects non-version output", func(t *testing.T) {
		t.Setenv("FAKE_RESTIC_VERSION_OUT", "Error: missing binary")
		if _, err := noCredClient.Version(context.Background(), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "invalid version") {
			t.Fatalf("expected invalid version error, got %v", err)
		}
	})
}

func TestClientCommandErrors(t *testing.T) {
	dir := t.TempDir()
	pwFile := writeSecret(t, dir, "pw", "secret\n", 0o600)
	repo := config.RepositoryConfig{
		ResticBinary: "restic",
		URI:          "/srv/repo",
		PasswordFile: pwFile,
	}

	runnerCases := []struct {
		name string
		code int
		err  error
	}{
		{name: "runner error", code: 1, err: errors.New("exec boom")},
		{name: "non-zero exit without error", code: 2, err: nil},
	}

	for _, rc := range runnerCases {
		t.Run(rc.name, func(t *testing.T) {
			sr := &stubRunner{
				fn: func(_ int, _ runner.CommandSpec) (int, error) {
					return rc.code, rc.err
				},
			}
			c := NewClient(repo, sr)
			if _, err := c.ListSnapshotsJSON(context.Background(), nil); err == nil {
				t.Fatalf("ListSnapshotsJSON expected error")
			}
			if _, err := c.ListLockIDs(context.Background(), nil); err == nil {
				t.Fatalf("ListLockIDs expected error")
			}
			if _, err := c.InspectLock(context.Background(), "deadbeef", nil); err == nil {
				t.Fatalf("InspectLock expected error")
			}
			if _, err := c.Version(context.Background(), nil); err == nil {
				t.Fatalf("Version expected error")
			}
		})
	}
}

func TestClientLoadEnvSecretValidation(t *testing.T) {
	dir := t.TempDir()
	goodPW := writeSecret(t, dir, "good_pw", "secret\n", 0o600)
	emptyPW := writeSecret(t, dir, "empty_pw", "\n", 0o600)
	badPermPW := writeSecret(t, dir, "bad_perm_pw", "secret\n", 0o644)
	badPermURI := writeSecret(t, dir, "bad_perm_uri", "local:/repo\n", 0o644)
	whitespaceURI := writeSecret(t, dir, "ws_uri", "   \n", 0o600)
	goodAK := writeSecret(t, dir, "ak", "ak-val\n", 0o600)
	goodSK := writeSecret(t, dir, "sk", "sk-val\n", 0o600)
	badPermAK := writeSecret(t, dir, "bad_perm_ak", "ak-val\n", 0o644)
	badPermSK := writeSecret(t, dir, "bad_perm_sk", "sk-val\n", 0o644)

	symlinkPW := filepath.Join(dir, "pw_link")
	if err := os.Symlink(goodPW, symlinkPW); err != nil {
		t.Fatal(err)
	}
	symlinkAK := filepath.Join(dir, "ak_link")
	if err := os.Symlink(goodAK, symlinkAK); err != nil {
		t.Fatal(err)
	}
	symlinkSK := filepath.Join(dir, "sk_link")
	if err := os.Symlink(goodSK, symlinkSK); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		repo     config.RepositoryConfig
		unixOnly bool
		wantErr  bool
		checkEnv func(t *testing.T, env map[string]string)
	}{
		{
			name:    "missing password path",
			repo:    config.RepositoryConfig{URI: "/repo"},
			wantErr: true,
		},
		{
			name:    "empty password file rejected",
			repo:    config.RepositoryConfig{URI: "/repo", PasswordFile: emptyPW},
			wantErr: true,
		},
		{
			name:    "symlink password file rejected",
			repo:    config.RepositoryConfig{URI: "/repo", PasswordFile: symlinkPW},
			wantErr: true,
		},
		{
			name:    "symlink password file rejected even with AllowInsecureSecretPerms",
			repo:    config.RepositoryConfig{URI: "/repo", PasswordFile: symlinkPW, AllowInsecureSecretPerms: true},
			wantErr: true,
		},
		{
			name:    "directory password file rejected",
			repo:    config.RepositoryConfig{URI: "/repo", PasswordFile: dir},
			wantErr: true,
		},
		{
			name:     "insecure password perms rejected",
			repo:     config.RepositoryConfig{URI: "/repo", PasswordFile: badPermPW},
			unixOnly: true,
			wantErr:  true,
		},
		{
			name:     "insecure uri file perms rejected",
			repo:     config.RepositoryConfig{URIFile: badPermURI, PasswordFile: goodPW},
			unixOnly: true,
			wantErr:  true,
		},
		{
			name:    "insecure uri file perms allowed when configured",
			repo:    config.RepositoryConfig{URIFile: badPermURI, PasswordFile: badPermPW, AllowInsecureSecretPerms: true},
			wantErr: false,
		},
		{
			name:    "whitespace only uri file rejected",
			repo:    config.RepositoryConfig{URIFile: whitespaceURI, PasswordFile: goodPW},
			wantErr: true,
		},
		{
			name:    "missing both uri and uri_file",
			repo:    config.RepositoryConfig{PasswordFile: goodPW},
			wantErr: true,
		},
		{
			name:    "only s3 access key set",
			repo:    config.RepositoryConfig{URI: "/repo", PasswordFile: goodPW, S3AccessKeyFile: goodAK},
			wantErr: true,
		},
		{
			name:    "only s3 secret key set",
			repo:    config.RepositoryConfig{URI: "/repo", PasswordFile: goodPW, S3SecretKeyFile: goodSK},
			wantErr: true,
		},
		{
			name:    "whitespace only s3 paths treated as unset",
			repo:    config.RepositoryConfig{URI: "/repo", PasswordFile: goodPW, S3AccessKeyFile: "   ", S3SecretKeyFile: "\t\n"},
			wantErr: false,
			checkEnv: func(t *testing.T, env map[string]string) {
				t.Helper()
				if _, ok := env["AWS_ACCESS_KEY_ID"]; ok {
					t.Fatalf("AWS_ACCESS_KEY_ID should not be set for whitespace-only paths")
				}
				if _, ok := env["AWS_SECRET_ACCESS_KEY"]; ok {
					t.Fatalf("AWS_SECRET_ACCESS_KEY should not be set for whitespace-only paths")
				}
			},
		},
		{
			name:    "valid access key with whitespace only secret key rejected",
			repo:    config.RepositoryConfig{URI: "/repo", PasswordFile: goodPW, S3AccessKeyFile: goodAK, S3SecretKeyFile: "   "},
			wantErr: true,
		},
		{
			name:    "whitespace padded s3 key paths trimmed and loaded",
			repo:    config.RepositoryConfig{URI: "/repo", PasswordFile: goodPW, S3AccessKeyFile: "  " + goodAK + "  ", S3SecretKeyFile: "\t" + goodSK + "\n"},
			wantErr: false,
			checkEnv: func(t *testing.T, env map[string]string) {
				t.Helper()
				if env["AWS_ACCESS_KEY_ID"] != "ak-val" || env["AWS_SECRET_ACCESS_KEY"] != "sk-val" {
					t.Fatalf("unexpected AWS env: %+v", env)
				}
			},
		},
		{
			name:     "insecure s3 access key perms rejected",
			repo:     config.RepositoryConfig{URI: "/repo", PasswordFile: goodPW, S3AccessKeyFile: badPermAK, S3SecretKeyFile: goodSK},
			unixOnly: true,
			wantErr:  true,
		},
		{
			name:     "insecure s3 secret key perms rejected",
			repo:     config.RepositoryConfig{URI: "/repo", PasswordFile: goodPW, S3AccessKeyFile: goodAK, S3SecretKeyFile: badPermSK},
			unixOnly: true,
			wantErr:  true,
		},
		{
			name:    "symlink s3 access key rejected even with AllowInsecureSecretPerms",
			repo:    config.RepositoryConfig{URI: "/repo", PasswordFile: goodPW, S3AccessKeyFile: symlinkAK, S3SecretKeyFile: goodSK, AllowInsecureSecretPerms: true},
			wantErr: true,
		},
		{
			name:    "symlink s3 secret key rejected even with AllowInsecureSecretPerms",
			repo:    config.RepositoryConfig{URI: "/repo", PasswordFile: goodPW, S3AccessKeyFile: goodAK, S3SecretKeyFile: symlinkSK, AllowInsecureSecretPerms: true},
			wantErr: true,
		},
		{
			name:    "missing s3 access key file",
			repo:    config.RepositoryConfig{URI: "/repo", PasswordFile: goodPW, S3AccessKeyFile: filepath.Join(dir, "missing_ak"), S3SecretKeyFile: goodSK},
			wantErr: true,
		},
		{
			name:    "missing s3 secret key file",
			repo:    config.RepositoryConfig{URI: "/repo", PasswordFile: goodPW, S3AccessKeyFile: goodAK, S3SecretKeyFile: filepath.Join(dir, "missing")},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unixOnly && runtime.GOOS == "windows" {
				// Skip on Windows because POSIX file permission modes do not apply.
				t.Skip("unix permission mode check")
			}
			sr := &stubRunner{}
			c := NewClient(tc.repo, sr)
			_, err := c.Run(context.Background(), []string{"version"}, nil, nil, nil)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if !tc.wantErr && tc.checkEnv != nil {
				tc.checkEnv(t, sr.calls[0].Env)
			}
		})
	}
}

func TestClientNilRunner(t *testing.T) {
	c := NewClient(config.RepositoryConfig{ResticBinary: "restic"}, nil)
	if code, err := c.Run(context.Background(), []string{"snapshots"}, nil, nil, nil); code != 1 || err == nil {
		t.Fatalf("expected error on nil runner Run, got code=%d err=%v", code, err)
	}
	if _, err := c.Version(context.Background(), nil); err == nil {
		t.Fatalf("expected error on nil runner Version")
	}
	if code, err := c.SelfUpdate(context.Background(), nil, nil); code != 1 || err == nil {
		t.Fatalf("expected error on nil runner SelfUpdate, got code=%d err=%v", code, err)
	}
	if _, err := c.SupportsSelfUpdate(context.Background()); err == nil {
		t.Fatalf("expected error on nil runner SupportsSelfUpdate")
	}
}

type failingWriter struct {
	err error
}

func (w failingWriter) Write(_ []byte) (int, error) {
	return 0, w.err
}

func TestClientRemoteAddress(t *testing.T) {
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(key, "")
	}

	dir := t.TempDir()
	uriFile := writeSecret(t, dir, "repo.uri", "rest:https://backup.example.com/repo\n", 0o600)
	emptyURIFile := writeSecret(t, dir, "empty.uri", "   \n", 0o600)

	t.Run("inline remote URI", func(t *testing.T) {
		c := NewClient(config.RepositoryConfig{
			URI: "s3:HTTPS://truenas.example.com:9000/restic",
		}, &stubRunner{})
		addr, remote, err := c.RemoteAddress()
		if err != nil || !remote || addr != "truenas.example.com:9000" {
			t.Fatalf("RemoteAddress got (%q, %t, %v), want (truenas.example.com:9000, true, nil)", addr, remote, err)
		}
	})

	t.Run("URIFile remote URI", func(t *testing.T) {
		c := NewClient(config.RepositoryConfig{
			URIFile: uriFile,
		}, &stubRunner{})
		addr, remote, err := c.RemoteAddress()
		if err != nil || !remote || addr != "backup.example.com:443" {
			t.Fatalf("RemoteAddress got (%q, %t, %v), want (backup.example.com:443, true, nil)", addr, remote, err)
		}
	})

	t.Run("local URI returns false", func(t *testing.T) {
		c := NewClient(config.RepositoryConfig{
			URI: "/srv/restic",
		}, &stubRunner{})
		addr, remote, err := c.RemoteAddress()
		if err != nil || remote || addr != "" {
			t.Fatalf("RemoteAddress got (%q, %t, %v), want (\"\", false, nil)", addr, remote, err)
		}
	})

	t.Run("empty URI and URIFile returns error", func(t *testing.T) {
		c := NewClient(config.RepositoryConfig{}, &stubRunner{})
		if _, _, err := c.RemoteAddress(); err == nil {
			t.Fatalf("expected error for empty URI and URIFile")
		}
	})

	t.Run("missing URIFile returns error", func(t *testing.T) {
		c := NewClient(config.RepositoryConfig{
			URIFile: filepath.Join(dir, "missing.uri"),
		}, &stubRunner{})
		if _, _, err := c.RemoteAddress(); err == nil {
			t.Fatalf("expected error for missing URIFile")
		}
	})

	t.Run("empty URIFile returns error", func(t *testing.T) {
		c := NewClient(config.RepositoryConfig{
			URIFile: emptyURIFile,
		}, &stubRunner{})
		if _, _, err := c.RemoteAddress(); err == nil {
			t.Fatalf("expected error for empty URIFile")
		}
	})
}

func TestClientSelfUpdateUnsupportedDetection(t *testing.T) {
	t.Run("limitedBuffer caps stored bytes and reports full write length", func(t *testing.T) {
		b := &limitedBuffer{max: 8}
		n, err := b.Write([]byte("1234567890"))
		if err != nil || n != 10 {
			t.Fatalf("Write got n=%d err=%v, want 10, nil", n, err)
		}
		if b.String() != "12345678" {
			t.Fatalf("buffer = %q, want 12345678", b.String())
		}
	})

	t.Run("SelfUpdate classifies unknown command stderr and streams stderr", func(t *testing.T) {
		sr := &stubRunner{
			fn: func(_ int, spec runner.CommandSpec) (int, error) {
				if _, err := spec.Stderr.Write([]byte(`unknown command "self-update" for "restic"` + "\n")); err != nil {
					t.Errorf("write stderr: %v", err)
				}
				return 1, errors.New("exit status 1")
			},
		}
		c := NewClient(config.RepositoryConfig{ResticBinary: "restic"}, sr)
		var stderr bytes.Buffer
		code, err := c.SelfUpdate(context.Background(), &bytes.Buffer{}, &stderr)
		if code != 1 || !errors.Is(err, ErrSelfUpdateUnsupported) {
			t.Fatalf("got code=%d err=%v, want code=1 ErrSelfUpdateUnsupported", code, err)
		}
		if !strings.Contains(stderr.String(), `unknown command "self-update"`) {
			t.Fatalf("expected stderr to be streamed, got %q", stderr.String())
		}
	})

	t.Run("SelfUpdate classifies unknown command even when caller stderr writer fails", func(t *testing.T) {
		sr := &stubRunner{
			fn: func(_ int, spec runner.CommandSpec) (int, error) {
				if _, err := spec.Stderr.Write([]byte(`unknown command "self-update" for "restic"` + "\n")); err == nil {
					t.Errorf("expected failing caller writer error")
				}
				return 1, errors.New("exit status 1")
			},
		}
		c := NewClient(config.RepositoryConfig{ResticBinary: "restic"}, sr)
		code, err := c.SelfUpdate(context.Background(), &bytes.Buffer{}, failingWriter{err: errors.New("broken pipe")})
		if code != 1 || !errors.Is(err, ErrSelfUpdateUnsupported) {
			t.Fatalf("got code=%d err=%v, want code=1 ErrSelfUpdateUnsupported", code, err)
		}
	})

	t.Run("SelfUpdate classifies unknown command on stdout", func(t *testing.T) {
		sr := &stubRunner{
			fn: func(_ int, spec runner.CommandSpec) (int, error) {
				if _, err := spec.Stdout.Write([]byte(`unknown command "self-update" for "restic"` + "\n")); err != nil {
					t.Errorf("write stdout: %v", err)
				}
				return 1, nil
			},
		}
		c := NewClient(config.RepositoryConfig{ResticBinary: "restic"}, sr)
		var stdout bytes.Buffer
		code, err := c.SelfUpdate(context.Background(), &stdout, &bytes.Buffer{})
		if code != 1 || !errors.Is(err, ErrSelfUpdateUnsupported) {
			t.Fatalf("got code=%d err=%v, want code=1 ErrSelfUpdateUnsupported", code, err)
		}
		if !strings.Contains(stdout.String(), `unknown command "self-update"`) {
			t.Fatalf("expected stdout to be streamed, got %q", stdout.String())
		}
	})

	t.Run("SupportsSelfUpdate handles supported, unsupported, and error results", func(t *testing.T) {
		supported := NewClient(config.RepositoryConfig{ResticBinary: "restic"}, &stubRunner{
			fn: func(_ int, spec runner.CommandSpec) (int, error) {
				if !reflect.DeepEqual(spec.Args, []string{"self-update", "--help"}) {
					t.Fatalf("unexpected args %v", spec.Args)
				}
				return 0, nil
			},
		})
		if ok, err := supported.SupportsSelfUpdate(context.Background()); err != nil || !ok {
			t.Fatalf("supported got (%t, %v), want (true, nil)", ok, err)
		}

		unsupported := NewClient(config.RepositoryConfig{ResticBinary: "restic"}, &stubRunner{
			fn: func(_ int, spec runner.CommandSpec) (int, error) {
				if _, err := spec.Stderr.Write([]byte(`unknown command "self-update" for "restic"` + "\n")); err != nil {
					t.Errorf("write stderr: %v", err)
				}
				return 1, errors.New("exit status 1")
			},
		})
		if ok, err := unsupported.SupportsSelfUpdate(context.Background()); err != nil || ok {
			t.Fatalf("unsupported got (%t, %v), want (false, nil)", ok, err)
		}

		otherErr := NewClient(config.RepositoryConfig{ResticBinary: "restic"}, &stubRunner{
			fn: func(_ int, _ runner.CommandSpec) (int, error) {
				return 1, errors.New("permission denied")
			},
		})
		if ok, err := otherErr.SupportsSelfUpdate(context.Background()); err == nil || ok {
			t.Fatalf("otherErr got (%t, %v), want (false, err)", ok, err)
		}
	})
}
