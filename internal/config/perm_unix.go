//go:build unix

package config

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// CheckSecretFilePerm rejects missing paths, symbolic links, non-regular files, and insecure permissions.
// When root runs this check, it also rejects files that root does not own.
func CheckSecretFilePerm(path string) error {
	f, _, err := openCheckedSecretFile(path, true)
	if err != nil {
		return err
	}
	return f.Close()
}

func readSecretFilePlatform(path string, enforcePerm bool) ([]byte, error) {
	f, info, err := openCheckedSecretFile(path, enforcePerm)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = f.Close() // Read-only handle close errors do not affect the read data.
	}()
	cleaned := f.Name()
	if info.Size() > maxSecretFileBytes {
		return nil, fmt.Errorf("secret file %q exceeds maximum size of %d bytes", cleaned, maxSecretFileBytes)
	}
	return readBoundedFile(f, maxSecretFileBytes, "secret file", cleaned)
}

func readConfigFile(path string) ([]byte, error) {
	f, info, err := openRegularNoFollow(path, "config file")
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = f.Close() // Read-only handle close errors do not affect the read data.
	}()
	cleaned := f.Name()
	if info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("config file %q is group-writable or world-writable (%04o). Run chmod 644 %q", cleaned, info.Mode().Perm(), cleaned)
	}
	if err := checkOwner(info, os.Geteuid(), "config file", cleaned); err != nil {
		return nil, err
	}
	if info.Size() > maxConfigFileBytes {
		return nil, fmt.Errorf("config file %q exceeds maximum size of %d bytes", cleaned, maxConfigFileBytes)
	}
	return readBoundedFile(f, maxConfigFileBytes, "config file", cleaned)
}

func openCheckedSecretFile(path string, enforcePerm bool) (*os.File, os.FileInfo, error) {
	f, info, err := openRegularNoFollow(path, "secret file")
	if err != nil {
		return nil, nil, err
	}
	cleaned := f.Name()
	if enforcePerm {
		if info.Mode().Perm()&0o077 != 0 {
			_ = f.Close() // Close the handle before returning the permission error.
			return nil, nil, fmt.Errorf("secret file %q has insecure permissions %04o. Run chmod 600 %q", cleaned, info.Mode().Perm(), cleaned)
		}
		if err := checkOwner(info, os.Geteuid(), "secret file", cleaned); err != nil {
			_ = f.Close() // Close the handle before returning the ownership error.
			return nil, nil, err
		}
	}
	return f, info, nil
}

// openRegularNoFollow opens path with O_NOFOLLOW and O_NONBLOCK to prevent
// symbolic link traversal, FIFO hangs, and time-of-check to time-of-use races.
func openRegularNoFollow(path, kind string) (*os.File, os.FileInfo, error) {
	cleaned, err := cleanRequiredPath(path, kind)
	if err != nil {
		return nil, nil, err
	}
	f, err := os.OpenFile(cleaned, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, nil, fmt.Errorf("%s %q must not be a symbolic link: %w", kind, cleaned, err)
		}
		return nil, nil, fmt.Errorf("open %s %q: %w", kind, cleaned, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close() // Close the handle before returning the stat error.
		return nil, nil, fmt.Errorf("stat %s %q: %w", kind, cleaned, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close() // Close the handle before returning the file type error.
		return nil, nil, fmt.Errorf("%s %q is not a regular file", kind, cleaned)
	}
	return f, info, nil
}

func checkOwner(info os.FileInfo, euid int, kind, path string) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot check owner of %s %q", kind, path)
	}
	if euid == 0 {
		if stat.Uid != 0 {
			return fmt.Errorf("%s %q must be owned by root (uid 0), got uid %d", kind, path, stat.Uid)
		}
		return nil
	}
	if stat.Uid != 0 && int64(stat.Uid) != int64(euid) {
		return fmt.Errorf("%s %q has owner uid %d, expected root or uid %d", kind, path, stat.Uid, euid)
	}
	return nil
}
