//go:build !windows

package hooks

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// syncDir flushes directory metadata after an atomic rename on Unix filesystems.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open directory %q for sync: %w", dir, err)
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		// Some virtual filesystems do not support fsync on directories.
		if !errors.Is(syncErr, syscall.EINVAL) && !errors.Is(syncErr, syscall.EBADF) && !errors.Is(syncErr, syscall.ENOTSUP) && !errors.Is(syncErr, syscall.EROFS) {
			return fmt.Errorf("sync directory %q: %w", dir, syncErr)
		}
	}
	if closeErr != nil {
		return fmt.Errorf("close directory %q: %w", dir, closeErr)
	}
	return nil
}
