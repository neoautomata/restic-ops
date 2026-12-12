package tools

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isLowerHex := c >= 'a' && c <= 'f'
		isUpperHex := c >= 'A' && c <= 'F'
		if !isDigit && !isLowerHex && !isUpperHex {
			return false
		}
	}
	return true
}

// parseSHA256Sum finds the expected lowercase SHA-256 hex digest for assetName in a SHA256SUMS file.
func parseSHA256Sum(data []byte, assetName string) (string, error) {
	want := strings.TrimSpace(assetName)
	if want == "" {
		return "", errors.New("asset name is empty")
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		digest := fields[0]
		name := strings.TrimPrefix(fields[1], "*")
		name = strings.TrimPrefix(name, "./")
		if name == want || path.Base(name) == want {
			if !isSHA256Hex(digest) {
				return "", fmt.Errorf("invalid SHA-256 digest for %q", want)
			}
			return strings.ToLower(digest), nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("scan checksums: %w", err)
	}
	return "", fmt.Errorf("checksum entry for %q not found", want)
}

// parseSingleSHA256Sum parses a single-entry checksum file such as mc.sha256sum.
func parseSingleSHA256Sum(data []byte) (digest, label string, err error) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if !isSHA256Hex(fields[0]) {
			return "", "", fmt.Errorf("invalid SHA-256 digest %q", fields[0])
		}
		var lbl string
		if len(fields) >= 2 {
			lbl = strings.TrimPrefix(fields[1], "*")
		}
		return strings.ToLower(fields[0]), lbl, nil
	}
	if err := scanner.Err(); err != nil {
		return "", "", fmt.Errorf("scan checksum file: %w", err)
	}
	return "", "", errors.New("checksum file is empty")
}

func fileSHA256(p string) (string, error) {
	f, err := openRegularReadOnlyNoFollowKind(p, "binary")
	if err != nil {
		return "", err
	}
	defer func() {
		_ = f.Close() // Ignore close error on read-only file.
	}()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
