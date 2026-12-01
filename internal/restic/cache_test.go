package restic

import (
	"bytes"
	"context"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/runner"
)

func TestResolveCacheDir(t *testing.T) {
	tests := []struct {
		name string
		env  cacheEnv
		want string
	}{
		{
			name: "configured cache_dir overrides ambient RESTIC_CACHE_DIR",
			env: cacheEnv{
				goos:           "linux",
				configuredDir:  "  /var/cache/custom//restic  ",
				resticCacheDir: "/tmp/ambient",
				home:           "/root",
				euid:           0,
			},
			want: filepath.Clean("/var/cache/custom/restic"),
		},
		{
			name: "ambient RESTIC_CACHE_DIR preserved when config empty",
			env: cacheEnv{
				goos:           "linux",
				resticCacheDir: "/var/cache/systemd-restic",
				euid:           0,
			},
			want: "",
		},
		{
			name: "linux preserves XDG_CACHE_HOME",
			env: cacheEnv{
				goos:         "linux",
				xdgCacheHome: "/home/alice/.cache",
				euid:         1000,
			},
			want: "",
		},
		{
			name: "linux preserves HOME",
			env: cacheEnv{
				goos: "linux",
				home: "/root",
				euid: 0,
			},
			want: "",
		},
		{
			name: "linux root fallback uses /var/cache/restic-ops when HOME and XDG_CACHE_HOME absent",
			env: cacheEnv{
				goos:       "linux",
				euid:       0,
				passwdHome: "/root",
				tempDir:    "/tmp",
			},
			want: defaultUnixRootCacheDir,
		},
		{
			name: "linux non-root fallback uses passwd home cache dir",
			env: cacheEnv{
				goos:       "linux",
				euid:       1000,
				passwdHome: "/home/alice",
				tempDir:    "/tmp",
			},
			want: filepath.Join("/home/alice", ".cache", "restic"),
		},
		{
			name: "linux non-root fallback uses tempDir when passwd home absent",
			env: cacheEnv{
				goos:    "linux",
				euid:    1000,
				tempDir: "/tmp",
			},
			want: filepath.Join("/tmp", "restic-ops-cache-1000"),
		},
		{
			name: "darwin preserves HOME",
			env: cacheEnv{
				goos: "darwin",
				home: "/Users/alice",
				euid: 501,
			},
			want: "",
		},
		{
			name: "darwin fallback uses Library Caches when HOME absent",
			env: cacheEnv{
				goos:       "darwin",
				euid:       501,
				passwdHome: "/Users/alice",
				tempDir:    "/tmp",
			},
			want: filepath.Join("/Users/alice", "Library", "Caches", "restic"),
		},
		{
			name: "darwin fallback uses tempDir when passwd home absent",
			env: cacheEnv{
				goos:    "darwin",
				euid:    0,
				tempDir: "/tmp",
			},
			want: filepath.Join("/tmp", "restic-ops-cache-0"),
		},
		{
			name: "windows preserves LocalAppData",
			env: cacheEnv{
				goos:         "windows",
				localAppData: `C:\Users\Alice\AppData\Local`,
			},
			want: "",
		},
		{
			name: "windows fallback uses tempDir when LocalAppData absent",
			env: cacheEnv{
				goos:    "windows",
				tempDir: `C:\Windows\Temp`,
			},
			want: filepath.Join(`C:\Windows\Temp`, "restic-ops-cache"),
		},
		{
			name: "empty fallback when nothing available",
			env: cacheEnv{
				goos: "linux",
				euid: 1000,
			},
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveCacheDir(tc.env); got != tc.want {
				t.Errorf("resolveCacheDir(%+v) = %q, want %q", tc.env, got, tc.want)
			}
		})
	}
}

func TestDetectCacheDirWithDeps(t *testing.T) {
	t.Run("darwin root resolves passwd home Library Caches", func(t *testing.T) {
		currentUserCalled := false
		got := detectCacheDirWithDeps("", cacheDetectDeps{
			goos:    "darwin",
			getenv:  func(string) string { return "" },
			geteuid: func() int { return 0 },
			currentUser: func() (*user.User, error) {
				currentUserCalled = true
				return &user.User{HomeDir: "/var/root"}, nil
			},
			tempDir: func() string { return "/tmp" },
		})
		if !currentUserCalled {
			t.Fatalf("expected user.Current to be called for darwin root")
		}
		want := filepath.Join("/var/root", "Library", "Caches", "restic")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("linux root skips user.Current and uses defaultUnixRootCacheDir", func(t *testing.T) {
		currentUserCalled := false
		got := detectCacheDirWithDeps("", cacheDetectDeps{
			goos:    "linux",
			getenv:  func(string) string { return "" },
			geteuid: func() int { return 0 },
			currentUser: func() (*user.User, error) {
				currentUserCalled = true
				return &user.User{HomeDir: "/root"}, nil
			},
			tempDir: func() string { return "/tmp" },
		})
		if currentUserCalled {
			t.Fatalf("expected user.Current to be skipped for linux root")
		}
		if got != defaultUnixRootCacheDir {
			t.Fatalf("got %q, want %q", got, defaultUnixRootCacheDir)
		}
	})
}

func TestClientSubprocessCacheDirInjection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub required")
	}

	dir := t.TempDir()
	pwFile := writeSecret(t, dir, "password", "secret\n", 0o600)
	dumpPath := filepath.Join(dir, "child.env")
	script := writeExecutableScript(t, dir, "fake-restic.sh", `#!/bin/sh
set -eu
env > "$TEST_ENV_FILE"
`)
	t.Setenv("TEST_ENV_FILE", dumpPath)

	t.Run("configured cache_dir overrides ambient RESTIC_CACHE_DIR", func(t *testing.T) {
		t.Setenv("RESTIC_CACHE_DIR", "/tmp/ambient-cache")
		customCache := filepath.Join(dir, "explicit-cache")
		client := NewClient(config.RepositoryConfig{
			ResticBinary: script,
			URI:          "/srv/repo",
			PasswordFile: pwFile,
		}, runner.ExecRunner{}).WithCacheDir(customCache)

		code, err := client.Run(context.Background(), []string{"snapshots"}, nil, &bytes.Buffer{}, &bytes.Buffer{})
		if err != nil || code != 0 {
			t.Fatalf("Run failed: code=%d err=%v", code, err)
		}
		raw, err := os.ReadFile(dumpPath)
		if err != nil {
			t.Fatal(err)
		}
		got := parseEnvDump(string(raw))["RESTIC_CACHE_DIR"]
		if got != customCache {
			t.Fatalf("RESTIC_CACHE_DIR = %q, want %q", got, customCache)
		}
	})

	t.Run("missing HOME, XDG_CACHE_HOME, and RESTIC_CACHE_DIR injects fallback", func(t *testing.T) {
		t.Setenv("RESTIC_CACHE_DIR", "")
		t.Setenv("XDG_CACHE_HOME", "")
		t.Setenv("HOME", "")

		client := NewClient(config.RepositoryConfig{
			ResticBinary: script,
			URI:          "/srv/repo",
			PasswordFile: pwFile,
		}, runner.ExecRunner{})

		code, err := client.Run(context.Background(), []string{"snapshots"}, nil, &bytes.Buffer{}, &bytes.Buffer{})
		if err != nil || code != 0 {
			t.Fatalf("Run failed: code=%d err=%v", code, err)
		}
		raw, err := os.ReadFile(dumpPath)
		if err != nil {
			t.Fatal(err)
		}
		got := parseEnvDump(string(raw))["RESTIC_CACHE_DIR"]
		if got == "" {
			t.Fatalf("expected fallback RESTIC_CACHE_DIR to be injected when HOME and XDG_CACHE_HOME are empty")
		}
		if os.Geteuid() == 0 && got != defaultUnixRootCacheDir {
			t.Fatalf("root fallback RESTIC_CACHE_DIR = %q, want %q", got, defaultUnixRootCacheDir)
		}
	})

	t.Run("whitespace-only ambient RESTIC_CACHE_DIR is unset when HOME is present", func(t *testing.T) {
		t.Setenv("RESTIC_CACHE_DIR", "   ")
		t.Setenv("HOME", dir)
		t.Setenv("XDG_CACHE_HOME", "")

		client := NewClient(config.RepositoryConfig{
			ResticBinary: script,
			URI:          "/srv/repo",
			PasswordFile: pwFile,
		}, runner.ExecRunner{})

		code, err := client.Run(context.Background(), []string{"snapshots"}, nil, &bytes.Buffer{}, &bytes.Buffer{})
		if err != nil || code != 0 {
			t.Fatalf("Run failed: code=%d err=%v", code, err)
		}
		raw, err := os.ReadFile(dumpPath)
		if err != nil {
			t.Fatal(err)
		}
		childEnv := parseEnvDump(string(raw))
		if val, exists := childEnv["RESTIC_CACHE_DIR"]; exists {
			t.Fatalf("expected whitespace-only RESTIC_CACHE_DIR to be unset, got %q", val)
		}
	})

	t.Run("whitespace-only ambient RESTIC_CACHE_DIR is overridden with fallback when HOME is empty", func(t *testing.T) {
		t.Setenv("RESTIC_CACHE_DIR", " \t ")
		t.Setenv("HOME", "")
		t.Setenv("XDG_CACHE_HOME", "")

		client := NewClient(config.RepositoryConfig{
			ResticBinary: script,
			URI:          "/srv/repo",
			PasswordFile: pwFile,
		}, runner.ExecRunner{})

		code, err := client.Run(context.Background(), []string{"snapshots"}, nil, &bytes.Buffer{}, &bytes.Buffer{})
		if err != nil || code != 0 {
			t.Fatalf("Run failed: code=%d err=%v", code, err)
		}
		raw, err := os.ReadFile(dumpPath)
		if err != nil {
			t.Fatal(err)
		}
		got := parseEnvDump(string(raw))["RESTIC_CACHE_DIR"]
		if got == "" || got == " \t " {
			t.Fatalf("expected non-blank fallback RESTIC_CACHE_DIR, got %q", got)
		}
	})
}
