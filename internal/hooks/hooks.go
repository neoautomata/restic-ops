package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// PreState records which pre-backup hooks started or succeeded during RunPreTracked.
type PreState struct {
	SQLiteCount            int
	ProxmoxSucceeded       bool
	OPNsenseSucceeded      bool
	VictoriaMetricsStarted bool
	VictoriaLogsStarted    bool
	CustomPreStarted       bool
	AllPreSucceeded        bool
}

// AnyStarted reports whether any pre-backup hook started or succeeded.
func (s PreState) AnyStarted() bool {
	return s.SQLiteCount > 0 ||
		s.ProxmoxSucceeded ||
		s.OPNsenseSucceeded ||
		s.VictoriaMetricsStarted ||
		s.VictoriaLogsStarted ||
		s.CustomPreStarted
}

// AllPreState returns a PreState that enables post-backup cleanup for every configured hook.
func AllPreState(cfg config.HooksConfig) PreState {
	return PreState{
		SQLiteCount:            len(cfg.SQLite),
		ProxmoxSucceeded:       cfg.Proxmox.Enabled,
		OPNsenseSucceeded:      cfg.OPNsense.Enabled,
		VictoriaMetricsStarted: cfg.VictoriaMetrics.Enabled,
		VictoriaLogsStarted:    cfg.VictoriaLogs.Enabled,
		CustomPreStarted:       len(cfg.Pre) > 0,
		AllPreSucceeded:        true,
	}
}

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
	_, err := m.RunPreTracked(ctx, cfg, stdout, stderr)
	return err
}

// RunPreTracked runs all enabled pre-backup modules and custom pre-hooks and returns their progress state.
func (m *Manager) RunPreTracked(ctx context.Context, cfg config.HooksConfig, stdout, stderr io.Writer) (PreState, error) {
	stdout = safeWriter(stdout)
	stderr = safeWriter(stderr)
	var state PreState

	for _, s := range cfg.SQLite {
		label := hookLabel(s.Name, s.SourceDB)
		err := m.runHookScope("pre", "sqlite:"+label, stdout, stderr, func(out, errOut io.Writer) error {
			return m.runSQLiteBackup(ctx, s, out, errOut)
		})
		if err != nil {
			return state, fmt.Errorf("sqlite pre-hook %q: %w", label, err)
		}
		state.SQLiteCount++
	}
	if cfg.Proxmox.Enabled {
		err := m.runHookScope("pre", "proxmox", stdout, stderr, func(out, errOut io.Writer) error {
			return m.runProxmoxPre(ctx, cfg.Proxmox, out, errOut)
		})
		if err != nil {
			return state, fmt.Errorf("proxmox pre-hook: %w", err)
		}
		state.ProxmoxSucceeded = true
	}
	if cfg.OPNsense.Enabled {
		err := m.runHookScope("pre", "opnsense", stdout, stderr, func(out, _ io.Writer) error {
			return m.runOPNsensePre(ctx, cfg.OPNsense, out)
		})
		if err != nil {
			return state, fmt.Errorf("opnsense pre-hook: %w", err)
		}
		state.OPNsenseSucceeded = true
	}
	if cfg.VictoriaMetrics.Enabled {
		if err := validateVMetricsConfig(cfg.VictoriaMetrics); err != nil {
			return state, fmt.Errorf("victoriametrics pre-hook: %w", err)
		}
		state.VictoriaMetricsStarted = true
		err := m.runHookScope("pre", "victoriametrics", stdout, stderr, func(out, errOut io.Writer) error {
			return m.runVMetricsPre(ctx, cfg.VictoriaMetrics, out, errOut)
		})
		if err != nil {
			return state, fmt.Errorf("victoriametrics pre-hook: %w", err)
		}
	}
	if cfg.VictoriaLogs.Enabled {
		if err := validateVLogsConfig(cfg.VictoriaLogs); err != nil {
			return state, fmt.Errorf("victorialogs pre-hook: %w", err)
		}
		state.VictoriaLogsStarted = true
		err := m.runHookScope("pre", "victorialogs", stdout, stderr, func(out, errOut io.Writer) error {
			return m.runVLogsPre(ctx, cfg.VictoriaLogs, out, errOut)
		})
		if err != nil {
			return state, fmt.Errorf("victorialogs pre-hook: %w", err)
		}
	}
	for _, h := range cfg.Pre {
		state.CustomPreStarted = true
		label := hookLabel(h.Name, h.Command)
		err := m.runHookScope("pre", "custom:"+label, stdout, stderr, func(out, errOut io.Writer) error {
			return m.runCustomHook(ctx, "pre", h, out, errOut)
		})
		if err != nil {
			return state, err
		}
	}
	state.AllPreSucceeded = true
	return state, nil
}

// RunPost runs all enabled post-backup modules and custom post-hooks.
// It runs every configured post-hook even if an earlier hook fails.
func (m *Manager) RunPost(ctx context.Context, cfg config.HooksConfig, stdout, stderr io.Writer) error {
	return m.RunPostTracked(ctx, cfg, AllPreState(cfg), stdout, stderr)
}

// RunPostTracked runs post-backup cleanup only for modules recorded in state.
// It runs every selected post-hook even if an earlier hook fails.
func (m *Manager) RunPostTracked(ctx context.Context, cfg config.HooksConfig, state PreState, stdout, stderr io.Writer) error {
	stdout = safeWriter(stdout)
	stderr = safeWriter(stderr)
	var errs []error

	if state.AllPreSucceeded || state.CustomPreStarted {
		for _, h := range cfg.Post {
			label := hookLabel(h.Name, h.Command)
			err := m.runHookScope("post", "custom:"+label, stdout, stderr, func(out, errOut io.Writer) error {
				return m.runCustomHook(ctx, "post", h, out, errOut)
			})
			if err != nil {
				errs = append(errs, err)
			}
		}
	}
	if cfg.VictoriaLogs.Enabled && state.VictoriaLogsStarted {
		err := m.runHookScope("post", "victorialogs", stdout, stderr, func(out, errOut io.Writer) error {
			return m.runVLogsPost(ctx, cfg.VictoriaLogs, out, errOut)
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("victorialogs post-hook: %w", err))
		}
	}
	if cfg.VictoriaMetrics.Enabled && state.VictoriaMetricsStarted {
		err := m.runHookScope("post", "victoriametrics", stdout, stderr, func(out, errOut io.Writer) error {
			return m.runVMetricsPost(ctx, cfg.VictoriaMetrics, out, errOut)
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("victoriametrics post-hook: %w", err))
		}
	}
	if cfg.OPNsense.Enabled && state.OPNsenseSucceeded {
		err := m.runHookScope("post", "opnsense", stdout, stderr, func(out, _ io.Writer) error {
			return m.runOPNsensePost(cfg.OPNsense, out)
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("opnsense post-hook: %w", err))
		}
	}
	if cfg.Proxmox.Enabled && state.ProxmoxSucceeded {
		err := m.runHookScope("post", "proxmox", stdout, stderr, func(out, _ io.Writer) error {
			return m.runProxmoxPost(cfg.Proxmox, out)
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("proxmox post-hook: %w", err))
		}
	}
	sqliteLimit := state.SQLiteCount
	if sqliteLimit > len(cfg.SQLite) {
		sqliteLimit = len(cfg.SQLite)
	}
	for i := 0; i < sqliteLimit; i++ {
		s := cfg.SQLite[i]
		label := hookLabel(s.Name, s.SourceDB)
		err := m.runHookScope("post", "sqlite:"+label, stdout, stderr, func(out, _ io.Writer) error {
			return m.pruneSQLiteBackups(s, out)
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("sqlite post-hook %q: %w", label, err))
		}
	}

	return errors.Join(errs...)
}

func (m *Manager) runHookScope(phase, name string, stdout, stderr io.Writer, fn func(out, errOut io.Writer) error) error {
	tag := fmt.Sprintf("hook:%s:%s", phase, name)
	outScope := newHookStreamWriter(stdout, fmt.Sprintf("=== [%s] begin ===\n", tag), false)
	errScope := newHookStreamWriter(stderr, fmt.Sprintf("=== [%s] stderr begin ===\n", tag), true)

	outScope.WriteHeader()
	err := fn(outScope, errScope)

	status := "ok"
	if err != nil {
		status = "failed"
	}
	outScope.Finish(fmt.Sprintf("=== [%s] end (%s) ===\n", tag, status))
	errScope.Finish(fmt.Sprintf("=== [%s] stderr end (%s) ===\n", tag, status))
	return err
}

// hookStreamWriter frames hook output with begin and end markers.
// In lazy mode, it emits markers only when the hook writes at least one byte.
type hookStreamWriter struct {
	mu            sync.Mutex
	w             io.Writer
	header        string
	lazy          bool
	headerWritten bool
	wroteBody     bool
	lastByte      byte
}

func newHookStreamWriter(w io.Writer, header string, lazy bool) *hookStreamWriter {
	return &hookStreamWriter{
		w:        safeWriter(w),
		header:   header,
		lazy:     lazy,
		lastByte: '\n',
	}
}

func (h *hookStreamWriter) WriteHeader() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.headerWritten {
		return
	}
	h.headerWritten = true
	// Diagnostic hook boundary markers are best-effort and must not abort hook execution.
	_, _ = io.WriteString(h.w, h.header)
	if len(h.header) > 0 {
		h.lastByte = h.header[len(h.header)-1]
	}
}

func (h *hookStreamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.headerWritten {
		h.headerWritten = true
		// Diagnostic hook boundary markers are best-effort and must not abort hook execution.
		_, _ = io.WriteString(h.w, h.header)
	}
	n, err := h.w.Write(p)
	if n > 0 {
		h.wroteBody = true
		h.lastByte = p[n-1]
	}
	return n, err
}

func (h *hookStreamWriter) Finish(footer string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lazy && !h.wroteBody {
		return
	}
	if !h.headerWritten {
		h.headerWritten = true
		_, _ = io.WriteString(h.w, h.header)
		if len(h.header) > 0 {
			h.lastByte = h.header[len(h.header)-1]
		}
	}
	if h.wroteBody && h.lastByte != '\n' {
		_, _ = io.WriteString(h.w, "\n")
	}
	_, _ = io.WriteString(h.w, footer)
}

func (m *Manager) runCustomHook(ctx context.Context, phase string, h config.CustomHookConfig, stdout, stderr io.Writer) error {
	stdout = safeWriter(stdout)
	stderr = safeWriter(stderr)

	label := hookLabel(h.Name, h.Command)
	writeLogLine(stdout, "[hook:%s] running %s\n", phase, label)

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

// PruneOldFiles deletes regular files in dir that match prefix and suffix and are older than retentionDays.
// It does not recurse into subdirectories or follow symlinks.
func PruneOldFiles(dir, prefix, suffix string, retentionDays int, now time.Time, stdout io.Writer) (int, error) {
	if strings.TrimSpace(dir) == "" {
		return 0, errors.New("prune directory is empty")
	}
	if strings.ContainsRune(dir, 0) {
		return 0, errors.New("prune directory contains a null byte")
	}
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
	deleted := 0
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
				errs = append(errs, fmt.Errorf("delete %q: %w", fullPath, err))
				continue
			}
			deleted++
			writeLogLine(stdout, "[prune] deleted %s\n", fullPath)
		}
	}
	return deleted, errors.Join(errs...)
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

func noRedirectHTTPClient(base *http.Client, hookName string) *http.Client {
	var client http.Client
	if base != nil {
		// Copy the client so the redirect check does not mutate a shared factory client.
		client = *base
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return fmt.Errorf("%s hook rejects HTTP redirects", hookName)
	}
	return &client
}

func (m *Manager) doHTTPRead(ctx context.Context, hookName, method, targetURL, caCert string, insecure bool, timeout config.Duration, maxBytes int64) ([]byte, error) {
	baseClient, err := m.httpFactory(caCert, insecure, timeout.Duration)
	if err != nil {
		return nil, err
	}
	httpClient := noRedirectHTTPClient(baseClient, hookName)
	req, err := http.NewRequestWithContext(ctx, method, targetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request %q: %w", targetURL, err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call %q: %w", targetURL, err)
	}
	defer func() {
		// Ignore close error because the function already read or failed on the response body.
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Error body reading is best-effort for diagnostic context.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return nil, fmt.Errorf("%s returned status %d: %s", targetURL, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read response from %q: %w", targetURL, err)
	}
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("%s response exceeds %d bytes", targetURL, maxBytes)
	}
	return body, nil
}

func (m *Manager) doSimpleHTTP(ctx context.Context, hookName, method, targetURL, caCert string, insecure bool, timeout config.Duration) error {
	baseClient, err := m.httpFactory(caCert, insecure, timeout.Duration)
	if err != nil {
		return err
	}
	httpClient := noRedirectHTTPClient(baseClient, hookName)
	req, err := http.NewRequestWithContext(ctx, method, targetURL, nil)
	if err != nil {
		return fmt.Errorf("create request %q: %w", targetURL, err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("call %q: %w", targetURL, err)
	}
	defer func() {
		// Ignore close error because the function already read or failed on the response body.
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Error body reading is best-effort for diagnostic context.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return fmt.Errorf("%s returned status %d: %s", targetURL, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	// Draining the response body allows HTTP connection reuse.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	return nil
}

func decodeSingleJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON token")
		}
		return fmt.Errorf("unexpected trailing data: %w", err)
	}
	return nil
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
	closed := false
	defer func() {
		if !closed {
			// Closing the temp file on an error path is best-effort cleanup.
			_ = tmpFile.Close()
		}
		if cleanup {
			// Deleting a temporary file on failure is best-effort cleanup.
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(perm); err != nil {
		return fmt.Errorf("set permissions on temp file %q: %w", tmpPath, err)
	}
	if _, err := tmpFile.Write(data); err != nil {
		return fmt.Errorf("write temp file %q: %w", tmpPath, err)
	}
	if err := tmpFile.Sync(); err != nil {
		return fmt.Errorf("sync temp file %q: %w", tmpPath, err)
	}
	closed = true
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file %q: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return fmt.Errorf("rename temp file to %q: %w", finalPath, err)
	}
	cleanup = false
	return syncDir(cleanDir)
}

func validateFilenameFragment(field, val string) error {
	if strings.ContainsAny(val, `/\`) || strings.Contains(val, "..") {
		return fmt.Errorf("%s contains invalid path characters", field)
	}
	for _, r := range val {
		if unicode.IsControl(r) {
			return fmt.Errorf("%s contains invalid path characters", field)
		}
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
	if u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(raw, "?#") {
		return fmt.Errorf("%s must not include userinfo, query, or fragment", field)
	}
	return nil
}

type limitedBuffer struct {
	buf      bytes.Buffer
	limit    int
	exceeded bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	remaining := l.limit - l.buf.Len()
	if len(p) > remaining {
		if remaining > 0 {
			// bytes.Buffer.Write never returns an error.
			_, _ = l.buf.Write(p[:remaining])
		}
		l.exceeded = true
		return len(p), nil
	}
	return l.buf.Write(p)
}

func writeLogLine(w io.Writer, format string, args ...any) {
	if w == nil {
		return
	}
	// Diagnostic hook logs are best-effort and must not abort backup execution.
	_, _ = fmt.Fprintf(w, format, args...)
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
