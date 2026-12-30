package selfupdate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// StateFileName stores cooldown timestamps for automatic restic-ops self-updates.
const StateFileName = ".self-update-state.json"

const maxStateBytes = 64 * 1024

// State records the last automatic self-update check and update timestamps.
type State struct {
	VCS       string    `json:"vcs,omitempty"`
	Revision  string    `json:"revision,omitempty"`
	CheckedAt time.Time `json:"checked_at,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// StatePath returns the cooldown state file path inside dir.
func StatePath(dir string) string {
	return filepath.Join(dir, StateFileName)
}

// NeedsCheck reports whether an automatic self-update check is due at now.
func NeedsCheck(st State, now time.Time, interval time.Duration, force bool) bool {
	if force || interval <= 0 || st.CheckedAt.IsZero() {
		return true
	}
	return now.Sub(st.CheckedAt) >= interval
}

// LoadState reads the JSON cooldown state at path. Missing or corrupt files return a zero State.
// Symlinks and non-regular files fail closed.
func LoadState(path string) (State, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return State{}, nil
		}
		return State{}, fmt.Errorf("inspect self-update state %q: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return State{}, fmt.Errorf("self-update state %q must be a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return State{}, nil
		}
		return State{}, err
	}
	defer func() {
		_ = f.Close()
	}()
	raw, err := io.ReadAll(io.LimitReader(f, maxStateBytes+1))
	if err != nil || len(raw) > maxStateBytes {
		return State{}, nil
	}
	var st State
	if err := json.Unmarshal(raw, &st); err != nil {
		return State{}, nil
	}
	return st, nil
}

// SaveState writes st atomically to path, rejecting symlink or non-regular destinations.
func SaveState(path string, st State) error {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("self-update state %q must be a regular file", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}

	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, StateFileName+".tmp.*")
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
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
