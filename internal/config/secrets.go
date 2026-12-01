package config

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	maxSecretFileBytes = 1 << 20  // 1 MiB
	maxConfigFileBytes = 10 << 20 // 10 MiB
)

// ReadSecretFile checks file permissions when enforcePerm is true and returns the trimmed secret.
func ReadSecretFile(path string, enforcePerm bool) (string, error) {
	cleaned, err := cleanRequiredPath(path, "secret file")
	if err != nil {
		return "", err
	}
	data, err := readSecretFilePlatform(cleaned, enforcePerm)
	if err != nil {
		return "", err
	}
	val := strings.TrimRight(string(data), "\r\n")
	if val == "" {
		return "", fmt.Errorf("secret file %q is empty", cleaned)
	}
	return val, nil
}

func cleanRequiredPath(raw, kind string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%s path is empty", kind)
	}
	return filepath.Clean(trimmed), nil
}

func readBoundedFile(f *os.File, limit int64, kind, path string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read %s %q: %w", kind, path, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s %q exceeds maximum size of %d bytes", kind, path, limit)
	}
	return data, nil
}
