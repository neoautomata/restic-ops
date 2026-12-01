package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

func loadState(dir string) stateFile {
	st := stateFile{Tools: make(map[string]ToolState)}
	p := filepath.Join(dir, stateFilename)
	info, err := os.Lstat(p)
	if err != nil || !info.Mode().IsRegular() {
		return st
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return st
	}
	var parsed stateFile
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Tools == nil {
		return st
	}
	return parsed
}

func saveState(dir string, st stateFile) error {
	if st.Tools == nil {
		st.Tools = make(map[string]ToolState)
	}
	p := filepath.Join(dir, stateFilename)
	if info, err := os.Lstat(p); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("state file %q must not be a symbolic link", p)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("state file %q must be a regular file", p)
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
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, p); err != nil {
		return err
	}
	cleanup = false
	return nil
}
