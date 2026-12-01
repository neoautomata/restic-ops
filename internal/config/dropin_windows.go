//go:build windows

package config

import (
	"fmt"
	"os"
	"path/filepath"
)

type dropInDirHandle struct {
	root    *os.Root
	dirPath string
}

// CheckDropInDirPerm checks that a drop-in path exists and is a regular directory on Windows.
func CheckDropInDirPerm(dir string) error {
	cleaned, err := cleanRequiredPath(dir, "drop-in directory")
	if err != nil {
		return err
	}
	_, err = checkDropInDirLstat(cleaned)
	return err
}

func checkDropInDirLstat(cleaned string) (os.FileInfo, error) {
	info, err := os.Lstat(cleaned)
	if err != nil {
		return nil, fmt.Errorf("stat drop-in directory %q: %w", cleaned, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("drop-in directory %q must not be a symbolic link", cleaned)
	}
	if info.Mode()&os.ModeType != os.ModeDir {
		if info.IsDir() {
			return nil, fmt.Errorf("drop-in directory %q must not be a symbolic link or junction", cleaned)
		}
		return nil, fmt.Errorf("drop-in path %q is not a directory", cleaned)
	}
	return info, nil
}

func openDropInDir(dir string) (*dropInDirHandle, error) {
	cleaned, err := cleanRequiredPath(dir, "drop-in directory")
	if err != nil {
		return nil, err
	}
	linfo, err := checkDropInDirLstat(cleaned)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(cleaned)
	if err != nil {
		return nil, fmt.Errorf("open drop-in directory %q: %w", cleaned, err)
	}
	rinfo, err := root.Stat(".")
	if err != nil {
		_ = root.Close() // Close the root handle before returning the stat error.
		return nil, fmt.Errorf("stat drop-in directory %q: %w", cleaned, err)
	}
	if !os.SameFile(linfo, rinfo) {
		_ = root.Close() // Close the root handle before returning the race detection error.
		return nil, fmt.Errorf("drop-in directory %q changed during open", cleaned)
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
	f, err := h.root.Open(name)
	if err != nil {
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
	if info.Size() > maxConfigFileBytes {
		return nil, fmt.Errorf("drop-in file %q exceeds maximum size of %d bytes", fullPath, maxConfigFileBytes)
	}
	return readBoundedFile(f, maxConfigFileBytes, "drop-in file", fullPath)
}

func (h *dropInDirHandle) Close() error {
	return h.root.Close()
}

// CheckDropInFilePerm checks that a drop-in file exists and is a regular file on Windows.
func CheckDropInFilePerm(path string) error {
	f, _, err := openRegularNoSymlink(path, "drop-in file")
	if err != nil {
		return err
	}
	return f.Close()
}
