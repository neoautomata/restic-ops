package tools

import (
	"archive/zip"
	"compress/bzip2"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

const (
	maxMetadataBytes  = 1 << 20
	maxDownloadBytes  = 128 << 20
	maxExtractedBytes = 256 << 20
)

func copyBounded(dst io.Writer, src io.Reader, maxBytes int64) (int64, error) {
	n, err := io.Copy(dst, io.LimitReader(src, maxBytes+1))
	if err != nil {
		return n, err
	}
	if n > maxBytes {
		return n, fmt.Errorf("stream exceeds maximum size of %d bytes", maxBytes)
	}
	return n, nil
}

func extractBzip2(src io.Reader, dst io.Writer, maxBytes int64) error {
	br := bzip2.NewReader(src)
	n, err := copyBounded(dst, br, maxBytes)
	if err != nil {
		return fmt.Errorf("decompress bzip2 binary: %w", err)
	}
	if n == 0 {
		return errors.New("decompress bzip2 binary: archive produced empty output")
	}
	return nil
}

func extractZipBinary(zipPath, tool, binaryName string, dst io.Writer, maxBytes int64) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("open zip archive: %w", err)
	}
	defer func() {
		_ = zr.Close() // Ignore close error on read-only zip archive.
	}()

	var match *zip.File
	for _, f := range zr.File {
		if !f.Mode().IsRegular() {
			// Skip directories, symbolic links, and special files inside archives.
			continue
		}
		if !matchesArchiveBinary(f.Name, tool, binaryName) {
			continue
		}
		if match != nil {
			return fmt.Errorf("zip archive contains multiple matching binaries for %s", tool)
		}
		match = f
	}
	if match == nil {
		return fmt.Errorf("zip archive does not contain binary for %s", tool)
	}

	rc, err := match.Open()
	if err != nil {
		return fmt.Errorf("open zip member %q: %w", match.Name, err)
	}
	defer func() {
		_ = rc.Close() // Ignore close error on read-only zip member.
	}()

	n, err := copyBounded(dst, rc, maxBytes)
	if err != nil {
		return fmt.Errorf("extract zip member %q: %w", match.Name, err)
	}
	if n == 0 {
		return fmt.Errorf("extract zip member %q: file is empty", match.Name)
	}
	return nil
}

func matchesArchiveBinary(memberName, tool, binaryName string) bool {
	cleaned := strings.ReplaceAll(memberName, `\`, "/")
	base := path.Base(cleaned)
	if strings.EqualFold(base, binaryName) {
		return true
	}
	// Windows restic zip archives name the binary restic_<ver>_windows_<arch>.exe.
	if tool == "restic" && strings.EqualFold(path.Ext(base), ".exe") && strings.HasPrefix(strings.ToLower(base), "restic_") {
		return true
	}
	return false
}
