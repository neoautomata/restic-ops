//go:build windows

package runner

import (
	"errors"
	"fmt"
	"os"
)

// openLogFile opens or creates a regular log file and rejects existing symbolic links.
func openLogFile(path string) (*os.File, error) {
	var existing os.FileInfo
	if linfo, err := os.Lstat(path); err == nil {
		if linfo.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("log file %q must not be a symbolic link", path)
		}
		if !linfo.Mode().IsRegular() {
			return nil, fmt.Errorf("log file %q is not a regular file", path)
		}
		existing = linfo
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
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
	if existing != nil && !os.SameFile(existing, info) {
		// Ignore close error because the file mismatch error takes precedence.
		_ = f.Close()
		return nil, fmt.Errorf("log file %q changed during open", path)
	}
	return f, nil
}
