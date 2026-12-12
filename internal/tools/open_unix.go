//go:build !windows

package tools

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func openRegularReadOnlyNoFollow(p string) (*os.File, error) {
	return openRegularReadOnlyNoFollowKind(p, "state file")
}

func openRegularReadOnlyNoFollowKind(p, kind string) (*os.File, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%w: %s %q must not be a symbolic link", ErrUnsafePath, kind, p)
		}
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close() // Ignore close error after stat failure on read-only file.
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close() // Ignore close error after rejecting non-regular file.
		return nil, fmt.Errorf("%w: %s %q must be a regular file", ErrUnsafePath, kind, p)
	}
	return f, nil
}
