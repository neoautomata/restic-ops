//go:build unix

package selfupdate

import (
	"fmt"
	"io"
	"os"
	"syscall"
)

const maxMetadataBytes = 64 * 1024

func readMetadataFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = f.Close()
	}()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("self-update metadata %q must be a regular file", path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("self-update metadata %q is group-writable or world-writable (%04o). Run chmod 644 %q", path, info.Mode().Perm(), path)
	}
	if os.Geteuid() == 0 {
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid != 0 {
			return nil, fmt.Errorf("self-update metadata %q must be owned by root (uid 0, got %d)", path, st.Uid)
		}
	}
	if info.Size() > maxMetadataBytes {
		return nil, fmt.Errorf("self-update metadata %q exceeds maximum size of %d bytes", path, maxMetadataBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxMetadataBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxMetadataBytes {
		return nil, fmt.Errorf("self-update metadata %q exceeds maximum size of %d bytes", path, maxMetadataBytes)
	}
	return data, nil
}
