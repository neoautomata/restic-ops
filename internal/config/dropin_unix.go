//go:build unix

package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
)

// CheckDropInDirPerm rejects missing paths, symbolic links, non-directories,
// group-writable or world-writable directories, and non-root directories when run as root.
func CheckDropInDirPerm(dir string) error {
	f, err := openCheckedDropInDir(dir)
	if err != nil {
		return err
	}
	return f.Close()
}

func openAndReadDropInDir(dir string) ([]os.DirEntry, error) {
	f, err := openCheckedDropInDir(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, fmt.Errorf("read drop-in directory %q: %w", dir, err)
	}
	return entries, nil
}

// openCheckedDropInDir opens dir with O_DIRECTORY and O_NOFOLLOW and validates
// permissions and ownership on the open descriptor to prevent TOCTOU races.
func openCheckedDropInDir(dir string) (*os.File, error) {
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("drop-in directory %q must not be a symbolic link: %w", dir, err)
		}
		if errors.Is(err, syscall.ENOTDIR) {
			// Linux returns ENOTDIR for O_DIRECTORY|O_NOFOLLOW on a symbolic link.
			if linfo, lerr := os.Lstat(dir); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("drop-in directory %q must not be a symbolic link: %w", dir, err)
			}
			return nil, fmt.Errorf("drop-in path %q is not a directory: %w", dir, err)
		}
		return nil, fmt.Errorf("open drop-in directory %q: %w", dir, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat drop-in directory %q: %w", dir, err)
	}
	if !info.IsDir() {
		_ = f.Close()
		return nil, fmt.Errorf("drop-in path %q is not a directory", dir)
	}
	if info.Mode().Perm()&0o022 != 0 {
		_ = f.Close()
		return nil, fmt.Errorf("drop-in directory %q is group-writable or world-writable (%04o). Run chmod 755 %q", dir, info.Mode().Perm(), dir)
	}
	if err := checkOwner(info, os.Geteuid(), "drop-in directory", dir); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// CheckDropInFilePerm allows world-readable drop-in files so non-root users can inspect config.
// It rejects symbolic links, non-regular files, group-writable or world-writable files,
// and non-root files when run as root.
func CheckDropInFilePerm(path string) error {
	f, err := openCheckedDropInFile(path)
	if err != nil {
		return err
	}
	return f.Close()
}

func readDropInFile(path string) ([]byte, error) {
	f, err := openCheckedDropInFile(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read drop-in %q: %w", path, err)
	}
	return data, nil
}

func openCheckedDropInFile(path string) (*os.File, error) {
	f, info, err := openRegularNoFollow(path, "drop-in file")
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o022 != 0 {
		_ = f.Close()
		return nil, fmt.Errorf("drop-in file %q is group-writable or world-writable (%04o). Run chmod 644 %q", path, info.Mode().Perm(), path)
	}
	if err := checkOwner(info, os.Geteuid(), "drop-in file", path); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
