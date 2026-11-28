//go:build windows

package config

import (
	"fmt"
	"io"
	"os"
)

// CheckDropInDirPerm verifies that a drop-in path exists and is a directory on Windows.
func CheckDropInDirPerm(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("stat drop-in directory %q: %w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("drop-in directory %q must not be a symbolic link", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("drop-in path %q is not a directory", dir)
	}
	return nil
}

func openAndReadDropInDir(dir string) ([]os.DirEntry, error) {
	if err := CheckDropInDirPerm(dir); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read drop-in directory %q: %w", dir, err)
	}
	return entries, nil
}

// CheckDropInFilePerm verifies that a drop-in file exists and is a regular file on Windows.
func CheckDropInFilePerm(path string) error {
	f, err := openRegularNoSymlink(path, "drop-in file")
	if err != nil {
		return err
	}
	return f.Close()
}

func readDropInFile(path string) ([]byte, error) {
	f, err := openRegularNoSymlink(path, "drop-in file")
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
