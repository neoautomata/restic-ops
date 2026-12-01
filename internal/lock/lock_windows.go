//go:build windows

package lock

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

var (
	modKernel32      = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = modKernel32.NewProc("LockFileEx")
	procUnlockFileEx = modKernel32.NewProc("UnlockFileEx")
)

const (
	lockfileFailImmediately = 0x00000001
	lockfileExclusiveLock   = 0x00000002
	errLockViolation        = syscall.Errno(33)
)

// openLockFile opens or creates a regular lock file and rejects existing symbolic links.
func openLockFile(path string) (*os.File, error) {
	var existing os.FileInfo
	if linfo, err := os.Lstat(path); err == nil {
		if linfo.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("lock file %q must not be a symbolic link", path)
		}
		if !linfo.Mode().IsRegular() {
			return nil, fmt.Errorf("lock file %q is not a regular file", path)
		}
		existing = linfo
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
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
		return nil, fmt.Errorf("lock file %q is not a regular file", path)
	}
	if existing != nil && !os.SameFile(existing, info) {
		// Ignore close error because the file mismatch error takes precedence.
		_ = f.Close()
		return nil, fmt.Errorf("lock file %q changed during open", path)
	}
	return f, nil
}

func tryLockFile(f *os.File, exclusive bool) (bool, error) {
	flags := uintptr(lockfileFailImmediately)
	if exclusive {
		flags |= uintptr(lockfileExclusiveLock)
	}
	var ol syscall.Overlapped
	r1, _, err := procLockFileEx.Call(
		f.Fd(),
		flags,
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 != 0 {
		return true, nil
	}
	if errors.Is(err, errLockViolation) {
		return false, nil
	}
	return false, err
}

func unlockFile(f *os.File) error {
	var ol syscall.Overlapped
	r1, _, err := procUnlockFileEx.Call(
		f.Fd(),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 != 0 {
		return nil
	}
	return err
}
