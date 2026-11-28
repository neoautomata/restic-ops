//go:build unix

package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
)

// CheckSecretFilePerm rejects missing paths, symbolic links, non-regular files,
// group-accessible or world-accessible files, and non-root files when run as root.
func CheckSecretFilePerm(path string) error {
	f, err := openCheckedSecretFile(path, true)
	if err != nil {
		return err
	}
	return f.Close()
}

func readSecretFilePlatform(path string, enforcePerm bool) ([]byte, error) {
	f, err := openCheckedSecretFile(path, enforcePerm)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read secret file %q: %w", path, err)
	}
	return data, nil
}

func openCheckedSecretFile(path string, enforcePerm bool) (*os.File, error) {
	f, info, err := openRegularNoFollow(path, "secret file")
	if err != nil {
		return nil, err
	}
	if enforcePerm {
		if info.Mode().Perm()&0o077 != 0 {
			_ = f.Close()
			return nil, fmt.Errorf("secret file %q has insecure permissions %04o. Run chmod 600 %q", path, info.Mode().Perm(), path)
		}
		if err := checkOwner(info, os.Geteuid(), "secret file", path); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return f, nil
}

// openRegularNoFollow opens path with O_NOFOLLOW and O_NONBLOCK to prevent
// symbolic link traversal, FIFO hangs, and time-of-check to time-of-use races.
func openRegularNoFollow(path, kind string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, nil, fmt.Errorf("%s %q must not be a symbolic link: %w", kind, path, err)
		}
		return nil, nil, fmt.Errorf("open %s %q: %w", kind, path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("stat %s %q: %w", kind, path, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%s %q is not a regular file", kind, path)
	}
	return f, info, nil
}

func checkOwner(info os.FileInfo, euid int, kind, path string) error {
	if euid != 0 {
		return nil
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot verify owner of %s %q", kind, path)
	}
	if stat.Uid != 0 {
		return fmt.Errorf("%s %q must be owned by root (uid 0), got uid %d", kind, path, stat.Uid)
	}
	return nil
}
