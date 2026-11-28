package config

import (
	"fmt"
	"path/filepath"
	"strings"
)

// ReadSecretFile checks file permissions when enforcePerm is true and returns the trimmed secret.
func ReadSecretFile(path string, enforcePerm bool) (string, error) {
	cleaned := filepath.Clean(path)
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
