//go:build windows

package tools

import (
	"fmt"
	"os"
)

func openRegularReadOnlyNoFollow(p string) (*os.File, error) {
	info, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: state file %q must not be a symbolic link", ErrUnsafePath, p)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: state file %q must be a regular file", ErrUnsafePath, p)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	finfo, err := f.Stat()
	if err != nil {
		_ = f.Close() // Ignore close error after stat failure on read-only file.
		return nil, err
	}
	if !finfo.Mode().IsRegular() {
		_ = f.Close() // Ignore close error after rejecting non-regular file.
		return nil, fmt.Errorf("%w: state file %q must be a regular file", ErrUnsafePath, p)
	}
	return f, nil
}
