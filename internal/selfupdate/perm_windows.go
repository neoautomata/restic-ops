//go:build windows

package selfupdate

import (
	"fmt"
	"io"
	"os"
)

const maxMetadataBytes = 64 * 1024

func readMetadataFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("self-update metadata %q must be a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = f.Close()
	}()
	data, err := io.ReadAll(io.LimitReader(f, maxMetadataBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxMetadataBytes {
		return nil, fmt.Errorf("self-update metadata %q exceeds maximum size of %d bytes", path, maxMetadataBytes)
	}
	return data, nil
}
