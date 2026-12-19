package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const defaultDownloadTimeout = 2 * time.Minute

// ErrUnsafePath reports that a managed tools directory, binary, or state file is not safe.
var ErrUnsafePath = errors.New("managed tools path is not safe")

func isSupportedTool(tool string) bool {
	switch tool {
	case "restic", "rclone", "mc":
		return true
	default:
		return false
	}
}

func withinCooldown(checkedAt, now time.Time, interval time.Duration) bool {
	if interval <= 0 || checkedAt.IsZero() {
		return false
	}
	// Treat backward clock skew as an expired cooldown so updates do not stall.
	if checkedAt.After(now) {
		return false
	}
	return now.Before(checkedAt.Add(interval))
}

// Action describes what Ensure did for one managed tool.
type Action string

const (
	ActionInstalled Action = "installed"
	ActionUpdated   Action = "updated"
	ActionUpToDate  Action = "up_to_date"
	ActionCooldown  Action = "cooldown"
	ActionPresent   Action = "present"
)

// EnsureResult describes the outcome of ensuring one managed tool.
type EnsureResult struct {
	Tool            string
	Path            string
	Action          Action
	Version         string
	PreviousVersion string
}

// StatusEntry describes the local state of one managed tool.
type StatusEntry struct {
	Tool        string    `json:"tool"`
	Path        string    `json:"path"`
	Installed   bool      `json:"installed"`
	Version     string    `json:"version,omitempty"`
	SHA256      string    `json:"sha256,omitempty"`
	CheckedAt   time.Time `json:"checked_at,omitempty"`
	UpdatedAt   time.Time `json:"updated_at,omitempty"`
	NextCheckAt time.Time `json:"next_check_at,omitempty"`
}

// Manager downloads, verifies, and updates managed restic, rclone, and mc binaries.
type Manager struct {
	Dir               string
	GOOS              string
	GOARCH            string
	Timeout           time.Duration
	Now               func() time.Time
	HTTPClient        *http.Client
	Endpoints         Endpoints
	ExtraAllowedHosts []string
}

// NewManager creates a Manager targeting dir with the specified request timeout.
func NewManager(dir string, timeout time.Duration) *Manager {
	if timeout <= 0 {
		timeout = defaultDownloadTimeout
	}
	return &Manager{
		Dir:     dir,
		GOOS:    runtime.GOOS,
		GOARCH:  runtime.GOARCH,
		Timeout: timeout,
		Now:     time.Now,
	}
}

func (m *Manager) goos() string {
	if m.GOOS != "" {
		return m.GOOS
	}
	return runtime.GOOS
}

func (m *Manager) goarch() string {
	if m.GOARCH != "" {
		return m.GOARCH
	}
	return runtime.GOARCH
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) timeout() time.Duration {
	if m.Timeout > 0 {
		return m.Timeout
	}
	return defaultDownloadTimeout
}

func (m *Manager) effectiveEndpoints() Endpoints {
	def := defaultEndpoints()
	ep := m.Endpoints
	if ep.ResticAPI == "" {
		ep.ResticAPI = def.ResticAPI
	}
	if ep.ResticDownload == "" {
		ep.ResticDownload = def.ResticDownload
	}
	if ep.Rclone == "" {
		ep.Rclone = def.Rclone
	}
	if ep.MC == "" {
		ep.MC = def.MC
	}
	return ep
}

// BinaryPath returns the destination executable path for tool inside m.Dir.
func (m *Manager) BinaryPath(tool string) string {
	if !isSupportedTool(tool) {
		return ""
	}
	return filepath.Join(m.Dir, binaryFilename(tool, m.goos()))
}

// Status returns the local installation and cooldown state for tool without network calls.
func (m *Manager) Status(tool string, interval time.Duration) StatusEntry {
	if !isSupportedTool(tool) {
		return StatusEntry{Tool: tool}
	}
	dir := filepath.Clean(m.Dir)
	dirInfo, dirErr := os.Lstat(dir)
	dirSafe := dirErr == nil && isRegularDirMode(dirInfo.Mode())

	binPath := m.BinaryPath(tool)
	info, err := os.Lstat(binPath)
	installed := dirSafe && err == nil && info.Mode().IsRegular()

	st := stateFile{Tools: make(map[string]ToolState)}
	if dirSafe {
		var stErr error
		st, stErr = loadState(dir)
		if stErr != nil {
			// Use empty state when Status cannot read the state file. Status is read-only.
			st = stateFile{Tools: make(map[string]ToolState)}
		}
	}
	ts := st.Tools[tool]

	entry := StatusEntry{
		Tool:      tool,
		Path:      binPath,
		Installed: installed,
		Version:   ts.Version,
		SHA256:    ts.SHA256,
		CheckedAt: ts.CheckedAt,
		UpdatedAt: ts.UpdatedAt,
	}
	if installed && !ts.CheckedAt.IsZero() && interval > 0 {
		entry.NextCheckAt = ts.CheckedAt.Add(interval)
	}
	return entry
}

// NeedsWork reports whether tool is missing or due for an update check.
func (m *Manager) NeedsWork(tool string, autoUpdate bool, interval time.Duration, forceUpdate bool) bool {
	if !isSupportedTool(tool) {
		return false
	}
	dir := filepath.Clean(m.Dir)
	dirInfo, err := os.Lstat(dir)
	if err != nil || !isRegularDirMode(dirInfo.Mode()) {
		return true
	}
	binPath := m.BinaryPath(tool)
	info, err := os.Lstat(binPath)
	if err != nil || !info.Mode().IsRegular() {
		return true
	}
	if forceUpdate {
		return true
	}
	if !autoUpdate {
		return false
	}
	if interval <= 0 {
		return true
	}
	st, err := loadState(m.Dir)
	if err != nil {
		return true
	}
	ts, ok := st.Tools[tool]
	if !ok {
		return true
	}
	return !withinCooldown(ts.CheckedAt, m.now().UTC(), interval)
}

// Ensure installs tool when missing. It updates tool when autoUpdate is true and interval expires.
func (m *Manager) Ensure(ctx context.Context, tool string, autoUpdate bool, interval time.Duration, forceUpdate bool) (EnsureResult, error) {
	if !isSupportedTool(tool) {
		return EnsureResult{}, fmt.Errorf("unsupported managed tool %q (expected restic, rclone, or mc)", tool)
	}
	if strings.TrimSpace(m.Dir) == "" {
		return EnsureResult{}, errors.New("managed tools directory is empty")
	}
	if err := ensureSafeDir(m.Dir); err != nil {
		return EnsureResult{}, err
	}

	binPath := m.BinaryPath(tool)
	installed, err := checkSafeBinaryDest(binPath)
	if err != nil {
		return EnsureResult{}, err
	}

	st, err := loadState(m.Dir)
	if err != nil {
		return EnsureResult{}, err
	}
	prev := st.Tools[tool]
	now := m.now().UTC()

	if installed && !forceUpdate {
		if !autoUpdate {
			return EnsureResult{
				Tool:    tool,
				Path:    binPath,
				Action:  ActionPresent,
				Version: prev.Version,
			}, nil
		}
		if withinCooldown(prev.CheckedAt, now, interval) {
			return EnsureResult{
				Tool:    tool,
				Path:    binPath,
				Action:  ActionCooldown,
				Version: prev.Version,
			}, nil
		}
	}

	spec, err := m.resolveRelease(ctx, tool)
	if err != nil {
		return EnsureResult{}, err
	}

	// Check the binary hash on disk before skipping a download.
	if installed {
		upToDate := false
		localHash, hashErr := fileSHA256(binPath)
		if hashErr == nil {
			if spec.Format == formatRaw && spec.ExpectedSHA256 != "" {
				upToDate = strings.EqualFold(localHash, spec.ExpectedSHA256)
			} else if prev.Version != "" && prev.Version == spec.Version && prev.SHA256 != "" {
				upToDate = strings.EqualFold(localHash, prev.SHA256)
			}
		}
		if upToDate {
			prev.Version = spec.Version
			prev.SHA256 = localHash
			prev.CheckedAt = now
			if err := updateToolState(m.Dir, tool, prev); err != nil {
				return EnsureResult{}, fmt.Errorf("save tools state: %w", err)
			}
			return EnsureResult{
				Tool:    tool,
				Path:    binPath,
				Action:  ActionUpToDate,
				Version: spec.Version,
			}, nil
		}
	}

	expectedSHA := spec.ExpectedSHA256
	if expectedSHA == "" {
		sumData, err := m.fetchBytes(ctx, spec.ChecksumURL, spec.AllowedHosts, maxMetadataBytes, "")
		if err != nil {
			return EnsureResult{}, fmt.Errorf("download %s checksums: %w", tool, err)
		}
		expectedSHA, err = parseSHA256Sum(sumData, spec.AssetName)
		if err != nil {
			return EnsureResult{}, fmt.Errorf("parse %s checksums: %w", tool, err)
		}
	}

	installedSHA, err := m.downloadVerifyAndInstall(ctx, spec, expectedSHA, binPath)
	if err != nil {
		return EnsureResult{}, err
	}

	action := ActionInstalled
	if installed {
		action = ActionUpdated
	}
	nextState := ToolState{
		Version:   spec.Version,
		SHA256:    installedSHA,
		CheckedAt: now,
		UpdatedAt: now,
	}
	if err := updateToolState(m.Dir, tool, nextState); err != nil {
		return EnsureResult{}, fmt.Errorf("save tools state: %w", err)
	}
	return EnsureResult{
		Tool:            tool,
		Path:            binPath,
		Action:          action,
		Version:         spec.Version,
		PreviousVersion: prev.Version,
	}, nil
}

func (m *Manager) downloadVerifyAndInstall(ctx context.Context, spec releaseSpec, expectedSHA, destPath string) (string, error) {
	u, err := url.Parse(spec.DownloadURL)
	if err != nil {
		return "", fmt.Errorf("parse %s download URL: %w", spec.Tool, err)
	}
	hostSet := m.allowedHostSet(spec.AllowedHosts)
	if err := validateDownloadURL(u, hostSet); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, spec.DownloadURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "restic-ops")

	resp, err := m.clientForHosts(spec.AllowedHosts).Do(req)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", spec.Tool, err)
	}
	defer func() {
		_ = resp.Body.Close() // The function already read the response body or failed, so close errors cannot affect the payload.
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256)) // Ignore read error when formatting HTTP error snippet.
		return "", fmt.Errorf("download %s failed with HTTP %d: %s", spec.Tool, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}

	dlFile, err := os.CreateTemp(m.Dir, "."+spec.Tool+".dl.*")
	if err != nil {
		return "", fmt.Errorf("create download temp file for %s: %w", spec.Tool, err)
	}
	dlPath := dlFile.Name()
	keepDL := false
	defer func() {
		if !keepDL {
			_ = os.Remove(dlPath) // Ignore best-effort cleanup error on temporary download file.
		}
	}()

	hasher := sha256.New()
	if _, err := copyBounded(io.MultiWriter(dlFile, hasher), resp.Body, maxDownloadBytes); err != nil {
		_ = dlFile.Close() // Ignore close error after download failure.
		return "", fmt.Errorf("download %s payload: %w", spec.Tool, err)
	}
	if spec.Format == formatRaw {
		if err := dlFile.Chmod(0o755); err != nil {
			_ = dlFile.Close() // Ignore close error after chmod failure.
			return "", fmt.Errorf("chmod %s download file: %w", spec.Tool, err)
		}
		if err := dlFile.Sync(); err != nil {
			_ = dlFile.Close() // Ignore close error after sync failure.
			return "", fmt.Errorf("sync %s download file: %w", spec.Tool, err)
		}
	}
	if err := dlFile.Close(); err != nil {
		return "", fmt.Errorf("close %s download file: %w", spec.Tool, err)
	}

	gotSHA := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(gotSHA, expectedSHA) {
		return "", fmt.Errorf("%s SHA-256 does not match: got %s, want %s", spec.Tool, gotSHA, expectedSHA)
	}

	if spec.Format == formatRaw {
		if err := finalizeTempBinary(dlPath, destPath); err != nil {
			return "", fmt.Errorf("install %s binary: %w", spec.Tool, err)
		}
		keepDL = true
		return gotSHA, nil
	}

	binTmp, err := os.CreateTemp(m.Dir, "."+spec.Tool+".bin.*")
	if err != nil {
		return "", fmt.Errorf("create extracted temp file for %s: %w", spec.Tool, err)
	}
	binTmpPath := binTmp.Name()
	keepBin := false
	defer func() {
		if !keepBin {
			_ = os.Remove(binTmpPath) // Ignore best-effort cleanup error on temporary binary file.
		}
	}()

	binHash := sha256.New()
	outWriter := io.MultiWriter(binTmp, binHash)

	switch spec.Format {
	case formatBZ2:
		src, err := os.Open(dlPath)
		if err != nil {
			_ = binTmp.Close() // Ignore close error after archive open failure.
			return "", fmt.Errorf("open %s archive: %w", spec.Tool, err)
		}
		exErr := extractBzip2(src, outWriter, maxExtractedBytes)
		_ = src.Close() // Ignore close error on read-only archive file.
		if exErr != nil {
			_ = binTmp.Close() // Ignore close error after extraction failure.
			return "", exErr
		}
	case formatZip:
		if err := extractZipBinary(dlPath, spec.Tool, spec.BinaryName, outWriter, maxExtractedBytes); err != nil {
			_ = binTmp.Close() // Ignore close error after extraction failure.
			return "", err
		}
	default:
		_ = binTmp.Close() // Ignore close error for unsupported archive format.
		return "", fmt.Errorf("unsupported archive format %q for %s", spec.Format, spec.Tool)
	}

	if err := binTmp.Chmod(0o755); err != nil {
		_ = binTmp.Close() // Ignore close error after chmod failure.
		return "", fmt.Errorf("chmod %s binary: %w", spec.Tool, err)
	}
	if err := binTmp.Sync(); err != nil {
		_ = binTmp.Close() // Ignore close error after sync failure.
		return "", fmt.Errorf("sync %s binary: %w", spec.Tool, err)
	}
	if err := binTmp.Close(); err != nil {
		return "", fmt.Errorf("close %s binary: %w", spec.Tool, err)
	}
	if err := finalizeTempBinary(binTmpPath, destPath); err != nil {
		return "", fmt.Errorf("install %s binary: %w", spec.Tool, err)
	}
	keepBin = true
	return hex.EncodeToString(binHash.Sum(nil)), nil
}

func finalizeTempBinary(tmpPath, destPath string) error {
	if _, err := checkSafeBinaryDest(destPath); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return err
	}
	syncDir(filepath.Dir(destPath))
	return nil
}

func isRegularDirMode(mode os.FileMode) bool {
	return mode&os.ModeType == os.ModeDir
}

func checkSafeDirMode(dir string, mode os.FileMode) error {
	if mode&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: managed tools directory %q must not be a symbolic link", ErrUnsafePath, dir)
	}
	if mode&os.ModeType != os.ModeDir {
		if mode.IsDir() {
			return fmt.Errorf("%w: managed tools directory %q must not be a symbolic link or junction", ErrUnsafePath, dir)
		}
		return fmt.Errorf("%w: managed tools path %q is not a directory", ErrUnsafePath, dir)
	}
	return nil
}

func ensureSafeDir(dir string) error {
	dir = filepath.Clean(dir)
	info, err := os.Lstat(dir)
	if err == nil {
		return checkSafeDirMode(dir, info.Mode())
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect managed tools directory %q: %w", dir, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create managed tools directory %q: %w", dir, err)
	}
	return nil
}

func checkSafeBinaryDest(destPath string) (bool, error) {
	info, err := os.Lstat(destPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("inspect %q: %w", destPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%w: managed binary path %q must not be a symbolic link", ErrUnsafePath, destPath)
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%w: managed binary path %q must be a regular file", ErrUnsafePath, destPath)
	}
	return true, nil
}
