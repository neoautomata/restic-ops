//go:build windows

package config

import (
	"fmt"
	"os"
)

// CheckSecretFilePerm checks that a secret file exists and is a regular file on Windows.
// Windows enforces secret confidentiality through NTFS ACLs that install.ps1 sets.
func CheckSecretFilePerm(path string) error {
	f, _, err := openRegularNoSymlink(path, "secret file")
	if err != nil {
		return err
	}
	return f.Close()
}

func readSecretFilePlatform(path string, _ bool) ([]byte, error) {
	f, info, err := openRegularNoSymlink(path, "secret file")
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
	f, info, err := openRegularNoSymlink(path, "config file")
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = f.Close() // Read-only handle close errors do not affect the read data.
	}()
	cleaned := f.Name()
	if info.Size() > maxConfigFileBytes {
		return nil, fmt.Errorf("config file %q exceeds maximum size of %d bytes", cleaned, maxConfigFileBytes)
	}
	return readBoundedFile(f, maxConfigFileBytes, "config file", cleaned)
}

func openRegularNoSymlink(path, kind string) (*os.File, os.FileInfo, error) {
	cleaned, err := cleanRequiredPath(path, kind)
	if err != nil {
		return nil, nil, err
	}
	linfo, err := os.Lstat(cleaned)
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s %q: %w", kind, cleaned, err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, nil, fmt.Errorf("%s %q must not be a symbolic link", kind, cleaned)
	}
	if !linfo.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s %q is not a regular file", kind, cleaned)
	}
	f, err := os.Open(cleaned)
	if err != nil {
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
	if !os.SameFile(linfo, info) {
		_ = f.Close() // Close the handle before returning the race detection error.
		return nil, nil, fmt.Errorf("%s %q changed during open", kind, cleaned)
	}
	return f, info, nil
}
