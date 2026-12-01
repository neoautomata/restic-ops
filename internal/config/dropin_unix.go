//go:build unix

package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

type dropInDirHandle struct {
	root    *os.Root
	dirPath string
}

// CheckDropInDirPerm rejects missing paths, symbolic links, non-directories, and writable directories.
// When root runs this check, it also rejects directories that root does not own.
func CheckDropInDirPerm(dir string) error {
	f, _, err := openCheckedDropInDir(dir)
	if err != nil {
		return err
	}
	return f.Close()
}

func openDropInDir(dir string) (*dropInDirHandle, error) {
	f, dirInfo, err := openCheckedDropInDir(dir)
	if err != nil {
		return nil, err
	}
	cleaned := f.Name()
	defer func() {
		_ = f.Close() // Close the temporary descriptor after os.OpenRoot binds the directory handle.
	}()

	root, err := os.OpenRoot(cleaned)
	if err != nil {
		return nil, fmt.Errorf("open drop-in directory %q: %w", cleaned, err)
	}
	rinfo, err := root.Stat(".")
	if err != nil {
		_ = root.Close() // Close the root handle before returning the stat error.
		return nil, fmt.Errorf("stat drop-in directory %q: %w", cleaned, err)
	}
	if !os.SameFile(dirInfo, rinfo) {
		_ = root.Close() // Close the root handle before returning the race detection error.
		return nil, fmt.Errorf("drop-in directory %q changed during open", cleaned)
	}
	if rinfo.Mode().Perm()&0o022 != 0 {
		_ = root.Close() // Close the root handle before returning the permission error.
		return nil, fmt.Errorf("drop-in directory %q is group-writable or world-writable (%04o). Run chmod 755 %q", cleaned, rinfo.Mode().Perm(), cleaned)
	}
	if err := checkOwner(rinfo, os.Geteuid(), "drop-in directory", cleaned); err != nil {
		_ = root.Close() // Close the root handle before returning the ownership error.
		return nil, err
	}
	return &dropInDirHandle{root: root, dirPath: cleaned}, nil
}

func (h *dropInDirHandle) ReadDir() ([]os.DirEntry, error) {
	f, err := h.root.Open(".")
	if err != nil {
		return nil, fmt.Errorf("open drop-in directory %q: %w", h.dirPath, err)
	}
	defer func() {
		_ = f.Close() // Read-only handle close errors do not affect directory entries.
	}()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, fmt.Errorf("read drop-in directory %q: %w", h.dirPath, err)
	}
	return entries, nil
}

func (h *dropInDirHandle) ReadFile(name string) ([]byte, error) {
	fullPath := filepath.Join(h.dirPath, name)
	linfo, err := h.root.Lstat(name)
	if err != nil {
		return nil, fmt.Errorf("stat drop-in file %q: %w", fullPath, err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("drop-in file %q must not be a symbolic link", fullPath)
	}
	if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("drop-in file %q is not a regular file", fullPath)
	}
	f, err := h.root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("drop-in file %q must not be a symbolic link: %w", fullPath, err)
		}
		return nil, fmt.Errorf("open drop-in file %q: %w", fullPath, err)
	}
	defer func() {
		_ = f.Close() // Read-only handle close errors do not affect the read data.
	}()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat drop-in file %q: %w", fullPath, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("drop-in file %q is not a regular file", fullPath)
	}
	if !os.SameFile(linfo, info) {
		return nil, fmt.Errorf("drop-in file %q changed during open", fullPath)
	}
	if err := checkDropInFileInfo(info, fullPath); err != nil {
		return nil, err
	}
	if info.Size() > maxConfigFileBytes {
		return nil, fmt.Errorf("drop-in file %q exceeds maximum size of %d bytes", fullPath, maxConfigFileBytes)
	}
	return readBoundedFile(f, maxConfigFileBytes, "drop-in file", fullPath)
}

func (h *dropInDirHandle) Close() error {
	return h.root.Close()
}

// openCheckedDropInDir opens dir with O_DIRECTORY and O_NOFOLLOW and checks
// permissions and ownership on the open descriptor to prevent TOCTOU races.
func openCheckedDropInDir(dir string) (*os.File, os.FileInfo, error) {
	cleaned, err := cleanRequiredPath(dir, "drop-in directory")
	if err != nil {
		return nil, nil, err
	}
	f, err := os.OpenFile(cleaned, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, nil, fmt.Errorf("drop-in directory %q must not be a symbolic link: %w", cleaned, err)
		}
		if errors.Is(err, syscall.ENOTDIR) {
			// Linux returns ENOTDIR for O_DIRECTORY|O_NOFOLLOW on a symbolic link.
			if linfo, lerr := os.Lstat(cleaned); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
				return nil, nil, fmt.Errorf("drop-in directory %q must not be a symbolic link: %w", cleaned, err)
			}
			return nil, nil, fmt.Errorf("drop-in path %q is not a directory: %w", cleaned, err)
		}
		return nil, nil, fmt.Errorf("open drop-in directory %q: %w", cleaned, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close() // Close the handle before returning the stat error.
		return nil, nil, fmt.Errorf("stat drop-in directory %q: %w", cleaned, err)
	}
	if !info.IsDir() {
		_ = f.Close() // Close the handle before returning the directory type error.
		return nil, nil, fmt.Errorf("drop-in path %q is not a directory", cleaned)
	}
	if info.Mode().Perm()&0o022 != 0 {
		_ = f.Close() // Close the handle before returning the permission error.
		return nil, nil, fmt.Errorf("drop-in directory %q is group-writable or world-writable (%04o). Run chmod 755 %q", cleaned, info.Mode().Perm(), cleaned)
	}
	if err := checkOwner(info, os.Geteuid(), "drop-in directory", cleaned); err != nil {
		_ = f.Close() // Close the handle before returning the ownership error.
		return nil, nil, err
	}
	return f, info, nil
}

// CheckDropInFilePerm allows world-readable drop-in files so non-root users can inspect config.
// It rejects symbolic links, non-regular files, writable files, and untrusted owners.
func CheckDropInFilePerm(path string) error {
	f, err := openCheckedDropInFile(path)
	if err != nil {
		return err
	}
	return f.Close()
}

func openCheckedDropInFile(path string) (*os.File, error) {
	f, info, err := openRegularNoFollow(path, "drop-in file")
	if err != nil {
		return nil, err
	}
	cleaned := f.Name()
	if err := checkDropInFileInfo(info, cleaned); err != nil {
		_ = f.Close() // Close the handle before returning the drop-in check error.
		return nil, err
	}
	return f, nil
}

func checkDropInFileInfo(info os.FileInfo, path string) error {
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("drop-in file %q is group-writable or world-writable (%04o). Run chmod 644 %q", path, info.Mode().Perm(), path)
	}
	return checkOwner(info, os.Geteuid(), "drop-in file", path)
}
