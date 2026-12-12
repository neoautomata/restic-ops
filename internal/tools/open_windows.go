//go:build windows

package tools

import (
	"fmt"
	"os"
)

func openRegularReadOnlyNoFollow(p string) (*os.File, error) {
	return openRegularReadOnlyNoFollowKind(p, "state file")
}

func openRegularReadOnlyNoFollowKind(p, kind string) (*os.File, error) {
	info, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s %q must not be a symbolic link", ErrUnsafePath, kind, p)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s %q must be a regular file", ErrUnsafePath, kind, p)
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
		return nil, fmt.Errorf("%w: %s %q must be a regular file", ErrUnsafePath, kind, p)
	}
	if !os.SameFile(info, finfo) {
		_ = f.Close() // Ignore close error after rejecting changed file.
		return nil, fmt.Errorf("%w: %s %q changed during open", ErrUnsafePath, kind, p)
	}
	return f, nil
}
