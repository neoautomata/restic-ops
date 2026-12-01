//go:build unix

package config

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

type stubFileInfo struct {
	sys any
}

func (s stubFileInfo) Name() string       { return "stub" }
func (s stubFileInfo) Size() int64        { return 1 }
func (s stubFileInfo) Mode() os.FileMode  { return 0o600 }
func (s stubFileInfo) ModTime() time.Time { return time.Time{} }
func (s stubFileInfo) IsDir() bool        { return false }
func (s stubFileInfo) Sys() any           { return s.sys }

func TestCheckOwnerPolicy(t *testing.T) {
	tests := []struct {
		name    string
		info    os.FileInfo
		euid    int
		wantErr string
	}{
		{
			name: "root process accepts root-owned file",
			info: stubFileInfo{sys: &syscall.Stat_t{Uid: 0}},
			euid: 0,
		},
		{
			name:    "root process rejects non-root file",
			info:    stubFileInfo{sys: &syscall.Stat_t{Uid: 1000}},
			euid:    0,
			wantErr: "must be owned by root",
		},
		{
			name: "non-root process accepts own file",
			info: stubFileInfo{sys: &syscall.Stat_t{Uid: 1000}},
			euid: 1000,
		},
		{
			name: "non-root process accepts root-owned file",
			info: stubFileInfo{sys: &syscall.Stat_t{Uid: 0}},
			euid: 1000,
		},
		{
			name:    "non-root process rejects third-party user file",
			info:    stubFileInfo{sys: &syscall.Stat_t{Uid: 2000}},
			euid:    1000,
			wantErr: "expected root or uid 1000",
		},
		{
			name:    "missing syscall.Stat_t fails closed",
			info:    stubFileInfo{sys: nil},
			euid:    1000,
			wantErr: "cannot check owner",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkOwner(tc.info, tc.euid, "secret file", "/etc/restic/secrets/pass")
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("checkOwner returned unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("checkOwner error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestOpenRegularNoFollowRejectsFIFOAndTrailingSlashSymlink(t *testing.T) {
	dir := t.TempDir()

	fifo := filepath.Join(dir, "pipe.toml")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	if err := CheckSecretFilePerm(fifo); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected non-regular file rejection for FIFO secret, got %v", err)
	}
	if err := CheckDropInFilePerm(fifo); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected non-regular file rejection for FIFO drop-in, got %v", err)
	}
	if _, err := Load(fifo); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected non-regular file rejection for FIFO config, got %v", err)
	}

	realDir := filepath.Join(dir, "real_conf.d")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(dir, "link_conf.d")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	if err := CheckDropInDirPerm(linkDir + "/"); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("expected trailing-slash symlink rejection in CheckDropInDirPerm, got %v", err)
	}

	realFile := filepath.Join(dir, "secret")
	if err := os.WriteFile(realFile, []byte("pw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkFile := filepath.Join(dir, "secret_link")
	if err := os.Symlink(realFile, linkFile); err != nil {
		t.Fatal(err)
	}
	if err := CheckSecretFilePerm(linkFile + "/"); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("expected trailing-slash symlink rejection in CheckSecretFilePerm, got %v", err)
	}
	if err := CheckDropInFilePerm(linkFile + "/"); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("expected trailing-slash symlink rejection in CheckDropInFilePerm, got %v", err)
	}
}

func TestShortHostnameAndEffectiveNonNegativeInt(t *testing.T) {
	hostCases := []struct {
		in   string
		want string
	}{
		{in: "web01.example.internal", want: "web01"},
		{in: "web01", want: "web01"},
		{in: "  web01.example.internal  ", want: "web01"},
		{in: "", want: "unknown"},
		{in: "   \t\n ", want: "unknown"},
	}
	for _, tc := range hostCases {
		if got := shortHostname(tc.in); got != tc.want {
			t.Errorf("shortHostname(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	intCases := []struct {
		name string
		in   *int
		want int
	}{
		{name: "nil returns 0", in: nil, want: 0},
		{name: "negative clamps to 0", in: IntPtr(-5), want: 0},
		{name: "zero stays 0", in: IntPtr(0), want: 0},
		{name: "positive preserved", in: IntPtr(14), want: 14},
	}
	for _, tc := range intCases {
		if got := effectiveNonNegativeInt(tc.in); got != tc.want {
			t.Errorf("%s: effectiveNonNegativeInt = %d, want %d", tc.name, got, tc.want)
		}
	}
}
