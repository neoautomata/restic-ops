//go:build unix

package restic

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// prepareTempCacheDir creates or verifies a private cache directory under tmpDir.
// It falls back to a random 0700 directory when the predictable path is unsafe.
func prepareTempCacheDir(tmpDir string, euid int) string {
	predictable := filepath.Join(tmpDir, fmt.Sprintf("restic-ops-cache-%d", euid))
	err := os.Mkdir(predictable, 0o700)
	if err == nil {
		// Enforce 0700 in case process umask or parent directory bits altered permissions.
		if chmodErr := os.Chmod(predictable, 0o700); chmodErr == nil && isSafeOwnedDir(predictable, euid) {
			return predictable
		}
	} else if errors.Is(err, os.ErrExist) {
		if isSafeOwnedDir(predictable, euid) {
			return predictable
		}
	}

	privateDir, mkErr := os.MkdirTemp(tmpDir, fmt.Sprintf("restic-ops-cache-%d-", euid))
	if mkErr != nil {
		return ""
	}
	return privateDir
}

func isSafeOwnedDir(path string, euid int) bool {
	if euid < 0 {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	if info.Mode().Perm()&0o077 != 0 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return uint64(st.Uid) == uint64(euid)
}
