//go:build unix

package ops

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/neoautomata/restic-ops/internal/config"
)

func evalTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	return resolved
}

func TestChownRecursiveValidation(t *testing.T) {
	dir := evalTempDir(t)
	uid := os.Getuid()
	gid := os.Getgid()

	// Create leaf and intermediate symbolic links.
	realDir := filepath.Join(dir, "real")
	if err := os.MkdirAll(filepath.Join(realDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	leafLink := filepath.Join(dir, "leaf-link")
	if err := os.Symlink(realDir, leafLink); err != nil {
		t.Fatal(err)
	}
	intermediatePath := filepath.Join(leafLink, "sub")

	tests := []struct {
		name    string
		cfg     config.ChownConfig
		wantErr string
	}{
		{
			name: "disabled skips all validation",
			cfg:  config.ChownConfig{Enabled: false, Path: "/"},
		},
		{
			name:    "empty path rejected",
			cfg:     config.ChownConfig{Enabled: true, Path: "   ", UID: config.IntPtr(uid)},
			wantErr: "empty",
		},
		{
			name:    "null byte path rejected",
			cfg:     config.ChownConfig{Enabled: true, Path: "/tmp/a\x00b", UID: config.IntPtr(uid)},
			wantErr: "null byte",
		},
		{
			name:    "filesystem root rejected",
			cfg:     config.ChownConfig{Enabled: true, Path: "/", UID: config.IntPtr(uid)},
			wantErr: "unsafe path",
		},
		{
			name:    "relative path rejected",
			cfg:     config.ChownConfig{Enabled: true, Path: "relative/path", UID: config.IntPtr(uid)},
			wantErr: "unsafe path",
		},
		{
			name:    "nil uid and gid rejected",
			cfg:     config.ChownConfig{Enabled: true, Path: realDir},
			wantErr: "at least 0",
		},
		{
			name:    "both uid and gid -1 rejected",
			cfg:     config.ChownConfig{Enabled: true, Path: realDir, UID: config.IntPtr(-1), GID: config.IntPtr(-1)},
			wantErr: "at least 0",
		},
		{
			name:    "uid less than -1 rejected",
			cfg:     config.ChownConfig{Enabled: true, Path: realDir, UID: config.IntPtr(-2), GID: config.IntPtr(gid)},
			wantErr: "at least -1",
		},
		{
			name:    "gid less than -1 rejected",
			cfg:     config.ChownConfig{Enabled: true, Path: realDir, UID: config.IntPtr(uid), GID: config.IntPtr(-2)},
			wantErr: "at least -1",
		},
		{
			name:    "missing path rejected",
			cfg:     config.ChownConfig{Enabled: true, Path: filepath.Join(dir, "missing"), UID: config.IntPtr(uid)},
			wantErr: "stat chown root",
		},
		{
			name:    "leaf symlink rejected",
			cfg:     config.ChownConfig{Enabled: true, Path: leafLink, UID: config.IntPtr(uid)},
			wantErr: "symbolic link",
		},
		{
			name:    "intermediate symlink rejected",
			cfg:     config.ChownConfig{Enabled: true, Path: intermediatePath, UID: config.IntPtr(uid)},
			wantErr: "symbolic link component",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ChownRecursive(context.Background(), tc.cfg, nil)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected nil error, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %q", tc.wantErr, err.Error())
			}
		})
	}
}

func TestChownRecursiveTreeAndSymlinksNotFollowed(t *testing.T) {
	dir := evalTempDir(t)
	uid := os.Getuid()
	gid := os.Getgid()

	outsideDir := filepath.Join(dir, "outside")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}

	repoDir := filepath.Join(dir, "repo")
	subDir := filepath.Join(repoDir, "data", "00")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "pack"), []byte("packdata"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink to external file, symlink to external directory, and dangling symlink inside tree.
	if err := os.Symlink(outsideFile, filepath.Join(repoDir, "link-file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(repoDir, "link-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "does-not-exist"), filepath.Join(repoDir, "dangling-link")); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err := ChownRecursive(context.Background(), config.ChownConfig{
		Enabled: true,
		Path:    repoDir,
		UID:     config.IntPtr(uid),
		GID:     nil, // -1 unchanged
	}, &out)
	if err != nil {
		t.Fatalf("ChownRecursive failed: %v", err)
	}
	// Expect exactly 7 entries: ".", "data", "data/00", "data/00/pack", "link-file", "link-dir", "dangling-link".
	// Must NOT traverse into outsideDir (which would add outside/secret.txt -> 8 entries).
	if !strings.Contains(out.String(), "updated ownership on 7 entries") {
		t.Fatalf("expected 7 entries updated (without traversing symlink dir), got %q", out.String())
	}
	if !strings.Contains(out.String(), "gid=-1") {
		t.Fatalf("expected gid=-1 for nil GID, got %q", out.String())
	}

	// Also verify GID-only (nil UID -> -1) on a single regular file.
	singleFile := filepath.Join(dir, "single.dat")
	if err := os.WriteFile(singleFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err = ChownRecursive(context.Background(), config.ChownConfig{
		Enabled: true,
		Path:    singleFile,
		UID:     nil,
		GID:     config.IntPtr(gid),
	}, &out)
	if err != nil {
		t.Fatalf("ChownRecursive single file failed: %v", err)
	}
	if !strings.Contains(out.String(), "updated ownership on 1 entries") || !strings.Contains(out.String(), "uid=-1") {
		t.Fatalf("unexpected single file output: %q", out.String())
	}
}

func TestChownRecursiveZeroUIDGIDIsNotTreatedAsUnchanged(t *testing.T) {
	dir := evalTempDir(t)
	target := filepath.Join(dir, "repo")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err := ChownRecursive(context.Background(), config.ChownConfig{
		Enabled: true,
		Path:    target,
		UID:     config.IntPtr(0),
		GID:     config.IntPtr(0),
	}, &out)

	if os.Geteuid() == 0 {
		if err != nil {
			t.Fatalf("expected root chown 0:0 to succeed, got %v", err)
		}
		if !strings.Contains(out.String(), "uid=0 gid=0") {
			t.Fatalf("expected uid=0 gid=0 in output, got %q", out.String())
		}
		return
	}

	// Non-root user must get EPERM when attempting lchown(0, 0), proving 0 was passed and not rewritten to -1.
	if err == nil {
		t.Fatalf("expected permission error for non-root lchown to uid=0 gid=0")
	}
	if !errors.Is(err, os.ErrPermission) && !errors.Is(err, syscall.EPERM) {
		t.Fatalf("expected EPERM for non-root lchown 0:0, got %v", err)
	}
}

func TestChownRecursiveContextCanceled(t *testing.T) {
	dir := evalTempDir(t)
	target := filepath.Join(dir, "repo")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := ChownRecursive(ctx, config.ChownConfig{
		Enabled: true,
		Path:    target,
		UID:     config.IntPtr(os.Getuid()),
		GID:     config.IntPtr(os.Getgid()),
	}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

type countdownCancelContext struct {
	context.Context
	remaining int
}

func (c *countdownCancelContext) Err() error {
	if c.remaining > 0 {
		c.remaining--
		return nil
	}
	return context.Canceled
}

func TestChownRecursiveMidWalkCancelAndUnreadableSubdir(t *testing.T) {
	t.Run("mid-walk cancellation stops traversal cleanly", func(t *testing.T) {
		dir := evalTempDir(t)
		repoDir := filepath.Join(dir, "repo")
		if err := os.MkdirAll(filepath.Join(repoDir, "a"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"a/1.dat", "a/2.dat", "a/3.dat"} {
			if err := os.WriteFile(filepath.Join(repoDir, name), []byte("data"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		// Allow the pre-walk check and the first two entries, then cancel mid-walk.
		ctx := &countdownCancelContext{Context: context.Background(), remaining: 3}
		var out bytes.Buffer
		err := ChownRecursive(ctx, config.ChownConfig{
			Enabled: true,
			Path:    repoDir,
			UID:     config.IntPtr(os.Getuid()),
			GID:     config.IntPtr(os.Getgid()),
		}, &out)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled during walk, got %v", err)
		}
		if out.Len() != 0 {
			t.Fatalf("expected no completion log after mid-walk cancellation, got %q", out.String())
		}
	})

	t.Run("unreadable subdirectory returns permission error cleanly", func(t *testing.T) {
		if os.Geteuid() == 0 {
			// Skip when running as root because root bypasses directory read permission checks.
			t.Skip("root bypasses directory read permission checks")
		}
		dir := evalTempDir(t)
		repoDir := filepath.Join(dir, "repo")
		blocked := filepath.Join(repoDir, "blocked")
		if err := os.MkdirAll(blocked, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(blocked, "secret"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(blocked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			// Ignore chmod error because t.TempDir reports any remaining cleanup failure.
			_ = os.Chmod(blocked, 0o755)
		})

		err := ChownRecursive(context.Background(), config.ChownConfig{
			Enabled: true,
			Path:    repoDir,
			UID:     config.IntPtr(os.Getuid()),
			GID:     config.IntPtr(os.Getgid()),
		}, nil)
		if err == nil {
			t.Fatalf("expected permission error for unreadable subdirectory")
		}
		if !errors.Is(err, os.ErrPermission) && !errors.Is(err, syscall.EACCES) {
			t.Fatalf("expected permission error, got %v", err)
		}
	})
}
