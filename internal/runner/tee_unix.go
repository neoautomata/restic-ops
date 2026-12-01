//go:build unix

package runner

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// openLogFile opens or creates a regular log file without following symbolic links.
func openLogFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o640)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("log file %q must not be a symbolic link: %w", path, err)
		}
		if errors.Is(err, syscall.ENXIO) {
			return nil, fmt.Errorf("log file %q is not a regular file: %w", path, err)
		}
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		// Ignore close error because the stat error takes precedence.
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		// Ignore close error because the non-regular file error takes precedence.
		_ = f.Close()
		return nil, fmt.Errorf("log file %q is not a regular file", path)
	}
	return f, nil
}
