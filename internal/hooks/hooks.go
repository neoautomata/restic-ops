package hooks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/runner"
	"github.com/neoautomata/restic-ops/internal/telemetry"
)

const (
	defaultCustomHookTimeout = 5 * time.Minute
	defaultPodmanTimeout     = 60 * time.Second
	maxErrorBodyBytes        = 512
)

// HTTPClientFactory creates an HTTP client for a hook endpoint.
type HTTPClientFactory func(caCertFile string, insecureTLS bool, timeout time.Duration) (*http.Client, error)

// Manager runs built-in and custom pre-backup and post-backup hooks.
type Manager struct {
	runner            runner.Runner
	now               func() time.Time
	enforceSecretPerm bool
	httpFactory       HTTPClientFactory
}

// NewManager creates a Manager with injected dependencies.
func NewManager(r runner.Runner, now func() time.Time, enforceSecretPerm bool, httpFactory HTTPClientFactory) *Manager {
	if r == nil {
		r = runner.ExecRunner{}
	}
	if now == nil {
		now = time.Now
	}
	if httpFactory == nil {
		httpFactory = telemetry.NewHTTPClient
	}
	return &Manager{
		runner:            r,
		now:               now,
		enforceSecretPerm: enforceSecretPerm,
		httpFactory:       httpFactory,
	}
}

// RunPre runs all enabled pre-backup modules and custom pre-hooks.
func (m *Manager) RunPre(ctx context.Context, cfg config.HooksConfig, stdout, stderr io.Writer) error {
	stdout = safeWriter(stdout)
	stderr = safeWriter(stderr)

	for _, s := range cfg.SQLite {
		if err := m.runSQLiteBackup(ctx, s, stdout, stderr); err != nil {
			return fmt.Errorf("sqlite pre-hook %q: %w", hookLabel(s.Name, s.SourceDB), err)
		}
	}
	if cfg.Proxmox.Enabled {
		if err := m.runProxmoxPre(ctx, cfg.Proxmox, stdout, stderr); err != nil {
			return fmt.Errorf("proxmox pre-hook: %w", err)
		}
	}
	if cfg.OPNsense.Enabled {
		if err := m.runOPNsensePre(ctx, cfg.OPNsense, stdout); err != nil {
			return fmt.Errorf("opnsense pre-hook: %w", err)
		}
	}
	if cfg.VictoriaMetrics.Enabled {
		if err := m.runVMetricsPre(ctx, cfg.VictoriaMetrics, stdout, stderr); err != nil {
			return fmt.Errorf("victoriametrics pre-hook: %w", err)
		}
	}
	if cfg.VictoriaLogs.Enabled {
		if err := m.runVLogsPre(ctx, cfg.VictoriaLogs, stdout, stderr); err != nil {
			return fmt.Errorf("victorialogs pre-hook: %w", err)
		}
	}
	for _, h := range cfg.Pre {
		if err := m.runCustomHook(ctx, "pre", h, stdout, stderr); err != nil {
			return err
		}
	}
	return nil
}

// RunPost runs all enabled post-backup modules and custom post-hooks.
// It runs every configured post-hook even if an earlier hook fails.
func (m *Manager) RunPost(ctx context.Context, cfg config.HooksConfig, stdout, stderr io.Writer) error {
	stdout = safeWriter(stdout)
	stderr = safeWriter(stderr)
	var errs []error

	for _, s := range cfg.SQLite {
		if err := m.pruneSQLiteBackups(s, stdout); err != nil {
			errs = append(errs, fmt.Errorf("sqlite post-hook %q: %w", hookLabel(s.Name, s.SourceDB), err))
		}
	}
	if cfg.Proxmox.Enabled {
		if err := m.runProxmoxPost(cfg.Proxmox, stdout); err != nil {
			errs = append(errs, fmt.Errorf("proxmox post-hook: %w", err))
		}
	}
	if cfg.OPNsense.Enabled {
		if err := m.runOPNsensePost(cfg.OPNsense, stdout); err != nil {
			errs = append(errs, fmt.Errorf("opnsense post-hook: %w", err))
		}
	}
	if cfg.VictoriaMetrics.Enabled {
		if err := m.runVMetricsPost(ctx, cfg.VictoriaMetrics, stdout, stderr); err != nil {
			errs = append(errs, fmt.Errorf("victoriametrics post-hook: %w", err))
		}
	}
	if cfg.VictoriaLogs.Enabled {
		if err := m.runVLogsPost(ctx, cfg.VictoriaLogs, stdout, stderr); err != nil {
			errs = append(errs, fmt.Errorf("victorialogs post-hook: %w", err))
		}
	}
	for _, h := range cfg.Post {
		if err := m.runCustomHook(ctx, "post", h, stdout, stderr); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (m *Manager) runCustomHook(ctx context.Context, phase string, h config.CustomHookConfig, stdout, stderr io.Writer) error {
	stdout = safeWriter(stdout)
	stderr = safeWriter(stderr)

	label := hookLabel(h.Name, h.Command)
	_, _ = fmt.Fprintf(stdout, "[hook:%s] running %s\n", phase, label)

	runCtx, cancel := withTimeout(ctx, h.Timeout.Duration, defaultCustomHookTimeout)
	defer cancel()

	code, err := m.runHookCommand(runCtx, runner.CommandSpec{
		Name:   h.Command,
		Args:   h.Args,
		Stdout: stdout,
		Stderr: stderr,
	})
	if err != nil {
		return fmt.Errorf("%s-hook %q failed (exit %d): %w", phase, label, code, err)
	}
	return nil
}

func (m *Manager) runHookCommand(ctx context.Context, spec runner.CommandSpec) (int, error) {
	code, err := m.runner.Run(ctx, spec)
	if err != nil {
		if code == 0 {
			code = 1
		}
		return code, err
	}
	if code != 0 {
		return code, fmt.Errorf("command %q exited with code %d", spec.Name, code)
	}
	return 0, nil
}

// PruneOldFiles removes regular files in dir that match prefix and suffix and are older than retentionDays.
// It does not recurse into subdirectories or follow symlinks.
func PruneOldFiles(dir, prefix, suffix string, retentionDays int, now time.Time, stdout io.Writer) (int, error) {
	if retentionDays <= 0 {
		return 0, nil
	}
	if prefix == "" && suffix == "" {
		return 0, errors.New("prune requires a non-empty prefix or suffix")
	}
	if err := validateFilenameFragment("prune prefix", prefix); err != nil {
		return 0, err
	}
	if err := validateFilenameFragment("prune suffix", suffix); err != nil {
		return 0, err
	}

	cleaned := filepath.Clean(dir)
	entries, err := os.ReadDir(cleaned)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("read directory %q: %w", cleaned, err)
	}

	cutoff := now.AddDate(0, 0, -retentionDays)
	minLen := len(prefix) + len(suffix)
	removed := 0
	var errs []error

	for _, entry := range entries {
		name := entry.Name()
		if len(name) < minLen || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 || entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			errs = append(errs, fmt.Errorf("stat %q: %w", name, err))
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if info.ModTime().Before(cutoff) {
			fullPath := filepath.Join(cleaned, name)
			if err := os.Remove(fullPath); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				errs = append(errs, fmt.Errorf("remove %q: %w", fullPath, err))
				continue
			}
			removed++
			if stdout != nil {
				_, _ = fmt.Fprintf(stdout, "[prune] removed %s\n", fullPath)
			}
		}
	}
	return removed, errors.Join(errs...)
}

func (m *Manager) runPodmanCommand(ctx context.Context, timeout time.Duration, binary string, args []string, stdout, stderr io.Writer) (int, error) {
	if binary == "" {
		binary = "podman"
	}
	runCtx, cancel := withTimeout(ctx, timeout, defaultPodmanTimeout)
	defer cancel()

	return m.runHookCommand(runCtx, runner.CommandSpec{
		Name:   binary,
		Args:   args,
		Stdout: stdout,
		Stderr: stderr,
	})
}

// writeFileAtomic writes data to a temp file in dir, syncs it, and renames it to finalPath.
func writeFileAtomic(dir, finalPath string, data []byte, perm os.FileMode) error {
	cleanDir := filepath.Clean(dir)
	tmpFile, err := os.CreateTemp(cleanDir, ".restic-ops-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file in %q: %w", cleanDir, err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(perm); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("set permissions on temp file %q: %w", tmpPath, err)
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp file %q: %w", tmpPath, err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync temp file %q: %w", tmpPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file %q: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return fmt.Errorf("move temp file to %q: %w", finalPath, err)
	}
	cleanup = false
	return nil
}

func validateFilenameFragment(field, val string) error {
	if strings.ContainsAny(val, `/\`+"\x00") || strings.Contains(val, "..") {
		return fmt.Errorf("%s contains invalid path characters", field)
	}
	return nil
}

func validatePodmanToken(field, val string) error {
	if val == "" {
		return fmt.Errorf("%s is empty", field)
	}
	if strings.HasPrefix(val, "-") {
		return fmt.Errorf("%s must not start with '-'", field)
	}
	for _, r := range val {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("%s must not contain whitespace or control characters", field)
		}
	}
	return nil
}

func validateHTTPURL(field, raw string) error {
	if raw == "" {
		return fmt.Errorf("%s is empty", field)
	}
	for _, r := range raw {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("%s must not contain whitespace or control characters", field)
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s is not a valid URL: %w", field, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s must use the http or https scheme", field)
	}
	if u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("%s must include a host", field)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%s must not include userinfo, query, or fragment", field)
	}
	return nil
}

func withTimeout(ctx context.Context, d, fallback time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		d = fallback
	}
	return context.WithTimeout(ctx, d)
}

func safeWriter(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}

func hookLabel(name, fallback string) string {
	if name != "" {
		return name
	}
	return fallback
}
