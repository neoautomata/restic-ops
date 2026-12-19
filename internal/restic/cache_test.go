package restic

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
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

	t.Run("safe temp fallback creates and reuses private dir and avoids symlink, wrong mode, and wrong owner", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			// Skip on Windows because POSIX mode bits and UID ownership checks do not apply.
			t.Skip("POSIX mode and ownership checks required")
		}

		euid := os.Geteuid()
		if euid == 0 {
			// Use darwin so euid 0 exercises the temp fallback instead of defaultUnixRootCacheDir.
			euid = 0
		}
		goos := "linux"
		if euid == 0 {
			goos = "darwin"
		}
		newDeps := func(tmp string, uid int) cacheDetectDeps {
			return cacheDetectDeps{
				goos:    goos,
				getenv:  func(string) string { return "" },
				geteuid: func() int { return uid },
				currentUser: func() (*user.User, error) {
					return nil, errors.New("passwd unavailable")
				},
				tempDir: func() string { return tmp },
			}
		}

		assertPrivateDir := func(t *testing.T, got, tmp, forbidden string, uid int) {
			t.Helper()
			if got == "" {
				t.Fatalf("expected non-empty fallback cache dir")
			}
			if got == forbidden {
				t.Fatalf("fallback must avoid unsafe predictable path %q", forbidden)
			}
			if filepath.Dir(got) != tmp {
				t.Fatalf("fallback %q must reside under %q", got, tmp)
			}
			wantPrefix := fmt.Sprintf("restic-ops-cache-%d-", uid)
			if !strings.HasPrefix(filepath.Base(got), wantPrefix) {
				t.Fatalf("fallback base %q missing prefix %q", filepath.Base(got), wantPrefix)
			}
			info, err := os.Lstat(got)
			if err != nil {
				t.Fatalf("lstat fallback %q: %v", got, err)
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				t.Fatalf("fallback %q must be a real directory, got mode %v", got, info.Mode())
			}
			if info.Mode().Perm()&0o077 != 0 {
				t.Fatalf("fallback %q must be private (0700), got mode %o", got, info.Mode().Perm())
			}
		}

		t.Run("creates and reuses safe predictable directory", func(t *testing.T) {
			tmp := t.TempDir()
			want := filepath.Join(tmp, fmt.Sprintf("restic-ops-cache-%d", euid))

			first := detectCacheDirWithDeps("", newDeps(tmp, euid))
			if first != want {
				t.Fatalf("first fallback = %q, want %q", first, want)
			}
			info, err := os.Lstat(first)
			if err != nil {
				t.Fatalf("lstat %q: %v", first, err)
			}
			if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
				t.Fatalf("expected private directory, got mode %v", info.Mode())
			}

			second := detectCacheDirWithDeps("", newDeps(tmp, euid))
			if second != want {
				t.Fatalf("second fallback = %q, want %q", second, want)
			}
		})

		t.Run("rejects pre-created symlink", func(t *testing.T) {
			tmp := t.TempDir()
			target := filepath.Join(tmp, "attacker-dir")
			if err := os.Mkdir(target, 0o700); err != nil {
				t.Fatal(err)
			}
			predictable := filepath.Join(tmp, fmt.Sprintf("restic-ops-cache-%d", euid))
			if err := os.Symlink(target, predictable); err != nil {
				t.Fatal(err)
			}

			got := detectCacheDirWithDeps("", newDeps(tmp, euid))
			assertPrivateDir(t, got, tmp, predictable, euid)
		})

		t.Run("rejects pre-created group or world accessible directory", func(t *testing.T) {
			for _, badMode := range []os.FileMode{0o755, 0o770, 0o701} {
				tmp := t.TempDir()
				predictable := filepath.Join(tmp, fmt.Sprintf("restic-ops-cache-%d", euid))
				if err := os.Mkdir(predictable, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(predictable, badMode); err != nil {
					t.Fatal(err)
				}

				got := detectCacheDirWithDeps("", newDeps(tmp, euid))
				assertPrivateDir(t, got, tmp, predictable, euid)
			}
		})

		t.Run("rejects pre-created regular file", func(t *testing.T) {
			tmp := t.TempDir()
			predictable := filepath.Join(tmp, fmt.Sprintf("restic-ops-cache-%d", euid))
			if err := os.WriteFile(predictable, []byte("not-a-dir"), 0o600); err != nil {
				t.Fatal(err)
			}

			got := detectCacheDirWithDeps("", newDeps(tmp, euid))
			assertPrivateDir(t, got, tmp, predictable, euid)
		})

		t.Run("rejects directory owned by different UID", func(t *testing.T) {
			tmp := t.TempDir()
			otherUID := euid + 1
			predictable := filepath.Join(tmp, fmt.Sprintf("restic-ops-cache-%d", otherUID))
			if err := os.Mkdir(predictable, 0o700); err != nil {
				t.Fatal(err)
			}

			got := detectCacheDirWithDeps("", newDeps(tmp, otherUID))
			assertPrivateDir(t, got, tmp, predictable, otherUID)
		})
	})
}

func TestClientSubprocessCacheDirInjection(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because the test executes a POSIX shell stub.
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

func TestIsRegularDirModeRejectsJunctions(t *testing.T) {
	cases := []struct {
		name string
		mode os.FileMode
		want bool
	}{
		{name: "regular directory", mode: os.ModeDir | 0o700, want: true},
		{name: "NTFS directory junction", mode: os.ModeDir | os.ModeIrregular | 0o755, want: false},
		{name: "symbolic link", mode: os.ModeSymlink | 0o777, want: false},
		{name: "regular file", mode: 0o600, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRegularDirMode(tc.mode); got != tc.want {
				t.Fatalf("isRegularDirMode(%v) = %v, want %v", tc.mode, got, tc.want)
			}
		})
	}
}
