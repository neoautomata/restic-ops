//go:build windows

package config

import (
	"fmt"
	"io"
	"os"
)

// CheckSecretFilePerm verifies that a secret file exists and is a regular file on Windows.
// Windows enforces secret confidentiality through NTFS ACLs configured by install.ps1.
func CheckSecretFilePerm(path string) error {
	f, err := openRegularNoSymlink(path, "secret file")
	if err != nil {
		return err
	}
	return f.Close()
}

func readSecretFilePlatform(path string, _ bool) ([]byte, error) {
	f, err := openRegularNoSymlink(path, "secret file")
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

func openRegularNoSymlink(path, kind string) (*os.File, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("stat %s %q: %w", kind, path, err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s %q must not be a symbolic link", kind, path)
	}
	if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%s %q is not a regular file", kind, path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s %q: %w", kind, path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat %s %q: %w", kind, path, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%s %q is not a regular file", kind, path)
	}
	return f, nil
}
