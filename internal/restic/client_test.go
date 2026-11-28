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

func TestClientRunEnvAndUnsetEnv(t *testing.T) {
	dir := t.TempDir()
	pwFile := writeSecret(t, dir, "password", "super-secret-password\n", 0o600)
	uriFile := writeSecret(t, dir, "uri", "  s3:https://s3.example.com/bucket  \n", 0o600)
	akFile := writeSecret(t, dir, "s3_ak", "AKIAEXAMPLE\n", 0o600)
	skFile := writeSecret(t, dir, "s3_sk", "SECRETEXAMPLE\n", 0o600)

	sr := &stubRunner{}
	client := NewClient(config.RepositoryConfig{
		ResticBinary:    "/usr/bin/restic",
		URIFile:         uriFile,
		PasswordFile:    pwFile,
		S3AccessKeyFile: akFile,
		S3SecretKeyFile: skFile,
		CACertFile:      "/etc/ssl/ca.pem",
	}, sr)

	code, err := client.Run(context.Background(), []string{"snapshots"}, nil, &bytes.Buffer{}, &bytes.Buffer{})
	if err != nil || code != 0 {
		t.Fatalf("Run failed: code=%d err=%v", code, err)
	}
	if len(sr.calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(sr.calls))
	}
	spec := sr.calls[0]
	if spec.Name != "/usr/bin/restic" {
		t.Fatalf("unexpected binary %q", spec.Name)
	}
	wantArgs := []string{"--cacert=/etc/ssl/ca.pem", "snapshots"}
	if !reflect.DeepEqual(spec.Args, wantArgs) {
		t.Fatalf("args got %v want %v", spec.Args, wantArgs)
	}
	wantEnv := map[string]string{
		"RESTIC_REPOSITORY":     "s3:https://s3.example.com/bucket",
		"RESTIC_PASSWORD_FILE":  filepath.Clean(pwFile),
		"AWS_ACCESS_KEY_ID":     "AKIAEXAMPLE",
		"AWS_SECRET_ACCESS_KEY": "SECRETEXAMPLE",
	}
	if !reflect.DeepEqual(spec.Env, wantEnv) {
		t.Fatalf("env got %v want %v", spec.Env, wantEnv)
	}
	if _, leaked := spec.Env["RESTIC_PASSWORD"]; leaked {
		t.Fatalf("password value must not appear in Env")
	}
	if !reflect.DeepEqual(spec.UnsetEnv, resticUnsetEnv) {
		t.Fatalf("unsetEnv got %v want %v", spec.UnsetEnv, resticUnsetEnv)
	}
	if len(spec.UnsetEnv) != 14 {
		t.Fatalf("expected 14 unset env vars, got %d: %v", len(spec.UnsetEnv), spec.UnsetEnv)
	}
	unsetSet := make(map[string]bool, len(spec.UnsetEnv))
	for _, k := range spec.UnsetEnv {
		unsetSet[k] = true
	}
	for _, required := range []string{"RESTIC_CACERT", "RESTIC_TLS_CLIENT_CERT"} {
		if !unsetSet[required] {
			t.Fatalf("expected %s in UnsetEnv, got %v", required, spec.UnsetEnv)
		}
	}
	if unsetSet["RESTIC_CACHE_DIR"] {
		t.Fatalf("RESTIC_CACHE_DIR must not be in UnsetEnv")
	}
}

func TestClientLoadEnvSecretValidation(t *testing.T) {
	dir := t.TempDir()
	goodPW := writeSecret(t, dir, "good_pw", "secret\n", 0o600)
	emptyPW := writeSecret(t, dir, "empty_pw", "\n", 0o600)
	badPermPW := writeSecret(t, dir, "bad_perm_pw", "secret\n", 0o644)
	badPermURI := writeSecret(t, dir, "bad_perm_uri", "local:/repo\n", 0o644)
	whitespaceURI := writeSecret(t, dir, "ws_uri", "   \n", 0o600)
	goodAK := writeSecret(t, dir, "ak", "ak\n", 0o600)
	symlinkPW := filepath.Join(dir, "pw_link")
	if err := os.Symlink(goodPW, symlinkPW); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		repo     config.RepositoryConfig
		unixOnly bool
		wantErr  bool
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
			name:    "missing s3 access key file",
			repo:    config.RepositoryConfig{URI: "/repo", PasswordFile: goodPW, S3AccessKeyFile: filepath.Join(dir, "missing_ak"), S3SecretKeyFile: goodAK},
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
				t.Skip("unix permission mode check")
			}
			c := NewClient(tc.repo, &stubRunner{})
			_, err := c.Run(context.Background(), []string{"version"}, nil, nil, nil)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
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
}

func TestClientSnapshotsLocksAndUnlock(t *testing.T) {
	dir := t.TempDir()
	pwFile := writeSecret(t, dir, "pw", "secret\n", 0o600)
	repo := config.RepositoryConfig{
		ResticBinary: "restic",
		URI:          "/srv/repo",
		PasswordFile: pwFile,
	}

	t.Run("ListSnapshotsJSON", func(t *testing.T) {
		sr := &stubRunner{
			fn: func(_ int, spec runner.CommandSpec) (int, error) {
				_, _ = spec.Stdout.Write([]byte(`[]`))
				return 0, nil
			},
		}
		c := NewClient(repo, sr)
		out, err := c.ListSnapshotsJSON(context.Background(), &bytes.Buffer{})
		if err != nil || string(out) != "[]" {
			t.Fatalf("got out=%q err=%v", string(out), err)
		}
		wantArgs := []string{"--json", "snapshots", "--latest", "1", "--group-by", "host"}
		if !reflect.DeepEqual(sr.calls[0].Args, wantArgs) {
			t.Fatalf("args got %v want %v", sr.calls[0].Args, wantArgs)
		}
	})

	t.Run("ListSnapshotsJSON error and non-zero", func(t *testing.T) {
		cErr := NewClient(repo, &stubRunner{fn: func(_ int, _ runner.CommandSpec) (int, error) { return 1, errors.New("boom") }})
		if _, err := cErr.ListSnapshotsJSON(context.Background(), nil); err == nil {
			t.Fatalf("expected error on runner failure")
		}
		cCode := NewClient(repo, &stubRunner{fn: func(_ int, _ runner.CommandSpec) (int, error) { return 2, nil }})
		if _, err := cCode.ListSnapshotsJSON(context.Background(), nil); err == nil {
			t.Fatalf("expected error on non-zero exit code")
		}
	})

	t.Run("ListLockIDs", func(t *testing.T) {
		sr := &stubRunner{
			fn: func(_ int, spec runner.CommandSpec) (int, error) {
				_, _ = spec.Stdout.Write([]byte("abcdef12\n34567890\n"))
				return 0, nil
			},
		}
		c := NewClient(repo, sr)
		ids, err := c.ListLockIDs(context.Background(), nil)
		if err != nil {
			t.Fatalf("ListLockIDs failed: %v", err)
		}
		if !reflect.DeepEqual(ids, []string{"abcdef12", "34567890"}) {
			t.Fatalf("got %v", ids)
		}
	})

	t.Run("ListLockIDs error and non-zero", func(t *testing.T) {
		cErr := NewClient(repo, &stubRunner{fn: func(_ int, _ runner.CommandSpec) (int, error) { return 1, errors.New("boom") }})
		if _, err := cErr.ListLockIDs(context.Background(), nil); err == nil {
			t.Fatalf("expected runner error")
		}
		cCode := NewClient(repo, &stubRunner{fn: func(_ int, _ runner.CommandSpec) (int, error) { return 3, nil }})
		if _, err := cCode.ListLockIDs(context.Background(), nil); err == nil {
			t.Fatalf("expected non-zero exit error")
		}
	})

	t.Run("InspectLock validates hex and uses -- separator", func(t *testing.T) {
		sr := &stubRunner{
			fn: func(_ int, spec runner.CommandSpec) (int, error) {
				_, _ = spec.Stdout.Write([]byte(`{"time":"2026-11-27T10:00:00Z","exclusive":true,"hostname":"h1","username":"root","pid":7}`))
				return 0, nil
			},
		}
		c := NewClient(repo, sr)

		if _, err := c.InspectLock(context.Background(), "--help", nil); err == nil {
			t.Fatalf("expected error for non-hex lock ID")
		}
		if len(sr.calls) != 0 {
			t.Fatalf("invalid lock ID must not invoke runner")
		}

		info, err := c.InspectLock(context.Background(), "deadbeef", nil)
		if err != nil {
			t.Fatalf("InspectLock failed: %v", err)
		}
		if info.ID != "deadbeef" || !info.Exclusive || info.Hostname != "h1" {
			t.Fatalf("unexpected lock info: %+v", info)
		}
		wantArgs := []string{"--no-lock", "cat", "lock", "--", "deadbeef"}
		if !reflect.DeepEqual(sr.calls[0].Args, wantArgs) {
			t.Fatalf("args got %v want %v", sr.calls[0].Args, wantArgs)
		}
	})

	t.Run("InspectLock error and non-zero", func(t *testing.T) {
		cErr := NewClient(repo, &stubRunner{fn: func(_ int, _ runner.CommandSpec) (int, error) { return 1, errors.New("fail") }})
		if _, err := cErr.InspectLock(context.Background(), "deadbeef", nil); err == nil {
			t.Fatalf("expected error")
		}
		cCode := NewClient(repo, &stubRunner{fn: func(_ int, _ runner.CommandSpec) (int, error) { return 2, nil }})
		if _, err := cCode.InspectLock(context.Background(), "deadbeef", nil); err == nil {
			t.Fatalf("expected error on non-zero code")
		}
	})

	t.Run("Unlock", func(t *testing.T) {
		sr := &stubRunner{}
		c := NewClient(repo, sr)
		code, err := c.Unlock(context.Background(), &bytes.Buffer{}, &bytes.Buffer{})
		if err != nil || code != 0 {
			t.Fatalf("Unlock failed: code=%d err=%v", code, err)
		}
		wantArgs := []string{"--no-lock", "unlock"}
		if !reflect.DeepEqual(sr.calls[0].Args, wantArgs) {
			t.Fatalf("args got %v want %v", sr.calls[0].Args, wantArgs)
		}
	})
}

func TestClientVersionAndSelfUpdate(t *testing.T) {
	// Deliberately omit PasswordFile and URI to confirm Version and SelfUpdate do not load credentials.
	repo := config.RepositoryConfig{ResticBinary: "/usr/bin/restic"}

	t.Run("Version success", func(t *testing.T) {
		sr := &stubRunner{
			fn: func(_ int, spec runner.CommandSpec) (int, error) {
				_, _ = spec.Stdout.Write([]byte("restic 0.17.3 compiled with go1.23.3 on linux/amd64\n"))
				return 0, nil
			},
		}
		c := NewClient(repo, sr)
		ver, err := c.Version(context.Background(), nil)
		if err != nil || ver != "0.17.3" {
			t.Fatalf("got ver=%q err=%v", ver, err)
		}
		if !reflect.DeepEqual(sr.calls[0].UnsetEnv, resticUnsetEnv) {
			t.Fatalf("Version must set UnsetEnv, got %v", sr.calls[0].UnsetEnv)
		}
	})

	t.Run("Version rejects error string", func(t *testing.T) {
		sr := &stubRunner{
			fn: func(_ int, spec runner.CommandSpec) (int, error) {
				_, _ = spec.Stdout.Write([]byte("Error: missing binary\n"))
				return 0, nil
			},
		}
		c := NewClient(repo, sr)
		if _, err := c.Version(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "invalid version") {
			t.Fatalf("expected invalid version error, got %v", err)
		}
	})

	t.Run("Version runner error and non-zero code", func(t *testing.T) {
		cErr := NewClient(repo, &stubRunner{fn: func(_ int, _ runner.CommandSpec) (int, error) { return 1, errors.New("exec fail") }})
		if _, err := cErr.Version(context.Background(), nil); err == nil {
			t.Fatalf("expected error")
		}
		cCode := NewClient(repo, &stubRunner{fn: func(_ int, _ runner.CommandSpec) (int, error) { return 2, nil }})
		if _, err := cCode.Version(context.Background(), nil); err == nil {
			t.Fatalf("expected error on non-zero code")
		}
	})

	t.Run("SelfUpdate", func(t *testing.T) {
		sr := &stubRunner{}
		c := NewClient(repo, sr)
		code, err := c.SelfUpdate(context.Background(), &bytes.Buffer{}, &bytes.Buffer{})
		if err != nil || code != 0 {
			t.Fatalf("SelfUpdate failed: code=%d err=%v", code, err)
		}
		if !reflect.DeepEqual(sr.calls[0].Args, []string{"self-update"}) {
			t.Fatalf("args got %v", sr.calls[0].Args)
		}
		if !reflect.DeepEqual(sr.calls[0].UnsetEnv, resticUnsetEnv) {
			t.Fatalf("SelfUpdate must set UnsetEnv, got %v", sr.calls[0].UnsetEnv)
		}
	})
}
