package hooks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/neoautomata/restic-ops/internal/config"
)

func (m *Manager) runVMetricsPre(ctx context.Context, cfg config.VMetricsHookConfig, stdout, stderr io.Writer) error {
	if err := validateHTTPURL("hooks.victoriametrics.endpoint", cfg.Endpoint); err != nil {
		return err
	}
	targetURL := strings.TrimRight(cfg.Endpoint, "/") + "/snapshot/create"
	_, _ = fmt.Fprintf(stdout, "[hook:victoriametrics] creating snapshot via %s\n", targetURL)

	if cfg.PodmanContainer != "" {
		if cfg.CACertFile != "" || cfg.InsecureTLS {
			return errors.New("hooks.victoriametrics cannot use ca_cert_file or insecure_tls with podman_container")
		}
		if err := validatePodmanToken("hooks.victoriametrics.podman_container", cfg.PodmanContainer); err != nil {
			return err
		}
		// Omit -it flags so non-interactive schedulers do not fail on TTY allocation.
		args := []string{"exec", cfg.PodmanContainer, "wget", "-q", "-O", "/dev/null", "--post-data=", "--", targetURL}
		code, err := m.runPodmanCommand(ctx, cfg.Timeout.Duration, cfg.PodmanBinary, args, stdout, stderr)
		if err != nil {
			return fmt.Errorf("podman exec snapshot create failed (exit %d): %w", code, err)
		}
		return nil
	}

	return m.doSimpleHTTP(ctx, http.MethodPost, targetURL, cfg.CACertFile, cfg.InsecureTLS, cfg.Timeout)
}

func (m *Manager) runVMetricsPost(ctx context.Context, cfg config.VMetricsHookConfig, stdout, stderr io.Writer) error {
	if err := validateHTTPURL("hooks.victoriametrics.endpoint", cfg.Endpoint); err != nil {
		return err
	}
	targetURL := strings.TrimRight(cfg.Endpoint, "/") + "/snapshot/delete_all"
	_, _ = fmt.Fprintf(stdout, "[hook:victoriametrics] deleting snapshots via %s\n", targetURL)

	if cfg.PodmanContainer != "" {
		if cfg.CACertFile != "" || cfg.InsecureTLS {
			return errors.New("hooks.victoriametrics cannot use ca_cert_file or insecure_tls with podman_container")
		}
		if err := validatePodmanToken("hooks.victoriametrics.podman_container", cfg.PodmanContainer); err != nil {
			return err
		}
		args := []string{"exec", cfg.PodmanContainer, "wget", "-q", "-O", "/dev/null", "--post-data=", "--", targetURL}
		code, err := m.runPodmanCommand(ctx, cfg.Timeout.Duration, cfg.PodmanBinary, args, stdout, stderr)
		if err != nil {
			return fmt.Errorf("podman exec snapshot delete_all failed (exit %d): %w", code, err)
		}
		return nil
	}

	return m.doSimpleHTTP(ctx, http.MethodPost, targetURL, cfg.CACertFile, cfg.InsecureTLS, cfg.Timeout)
}

func (m *Manager) doSimpleHTTP(ctx context.Context, method, targetURL, caCert string, insecure bool, timeout config.Duration) error {
	httpClient, err := m.httpFactory(caCert, insecure, timeout.Duration)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, nil)
	if err != nil {
		return fmt.Errorf("create request %q: %w", targetURL, err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("call %q: %w", targetURL, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return fmt.Errorf("%s returned status %d: %s", targetURL, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	return nil
}
