//go:build unix

package lock

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// openLockFile opens or creates a regular lock file without following symbolic links.
func openLockFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("lock file %q must not be a symbolic link: %w", path, err)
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
		return nil, fmt.Errorf("lock file %q is not a regular file", path)
	}
	return f, nil
}

func tryLockFile(f *os.File, exclusive bool) (bool, error) {
	how := syscall.LOCK_SH | syscall.LOCK_NB
	if exclusive {
		how = syscall.LOCK_EX | syscall.LOCK_NB
	}
	for {
		err := syscall.Flock(int(f.Fd()), how)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return false, nil
		}
		return false, err
	}
}

func unlockFile(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return err
	}
}
