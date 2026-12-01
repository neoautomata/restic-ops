package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

const stateFilename = ".state.json"

// ToolState records version, hash, and check timestamps for one managed binary.
type ToolState struct {
	Version   string    `json:"version,omitempty"`
	SHA256    string    `json:"sha256,omitempty"`
	CheckedAt time.Time `json:"checked_at,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

type stateFile struct {
	Tools map[string]ToolState `json:"tools"`
}

func loadState(dir string) (stateFile, error) {
	st := stateFile{Tools: make(map[string]ToolState)}
	p := filepath.Join(dir, stateFilename)
	info, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return st, nil
		}
		return st, fmt.Errorf("inspect state file %q: %w", p, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return st, fmt.Errorf("%w: state file %q must not be a symbolic link", ErrUnsafePath, p)
	}
	if !info.Mode().IsRegular() {
		return st, fmt.Errorf("%w: state file %q must be a regular file", ErrUnsafePath, p)
	}

	f, err := openRegularReadOnlyNoFollow(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return st, nil
		}
		return st, err
	}
	defer func() {
		_ = f.Close() // Ignore close error on read-only state file.
	}()

	raw, err := io.ReadAll(io.LimitReader(f, maxMetadataBytes+1))
	if err != nil {
		return st, nil
	}
	if int64(len(raw)) > maxMetadataBytes {
		return st, nil
	}
	var parsed stateFile
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Tools == nil {
		return st, nil
	}
	return parsed, nil
}

func saveState(dir string, st stateFile) error {
	if st.Tools == nil {
		st.Tools = make(map[string]ToolState)
	}
	p := filepath.Join(dir, stateFilename)
	if info, err := os.Lstat(p); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: state file %q must not be a symbolic link", ErrUnsafePath, p)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: state file %q must be a regular file", ErrUnsafePath, p)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".state.json.tmp.*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath) // Ignore best-effort cleanup error on temporary state file.
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close() // Ignore close error after write failure.
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close() // Ignore close error after chmod failure.
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close() // Ignore close error after sync failure.
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, p); err != nil {
		return err
	}
	cleanup = false
	syncDir(dir)
	return nil
}

func updateToolState(dir, tool string, entry ToolState) error {
	st, err := loadState(dir)
	if err != nil {
		return err
	}
	st.Tools[tool] = entry
	return saveState(dir, st)
}

// syncDir flushes directory metadata after atomic renames.
// Windows does not support fsync on directory handles, so this returns without action there.
func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()  // Ignore directory fsync error on filesystems that do not support it.
	_ = d.Close() // Ignore close error on read-only directory handle.
}
