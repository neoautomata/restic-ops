//go:build !unix

package restic

import (
	"errors"
	"os"
	"path/filepath"
)

// prepareTempCacheDir creates or verifies a cache directory under tmpDir.
// It falls back to a random directory when the predictable path is unsafe.
func prepareTempCacheDir(tmpDir string, _ int) string {
	predictable := filepath.Join(tmpDir, "restic-ops-cache")
	err := os.Mkdir(predictable, 0o700)
	if err == nil {
		return predictable
	}
	if errors.Is(err, os.ErrExist) {
		if info, lerr := os.Lstat(predictable); lerr == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			return predictable
		}
	}

	privateDir, mkErr := os.MkdirTemp(tmpDir, "restic-ops-cache-")
	if mkErr != nil {
		return ""
	}
	return privateDir
}
