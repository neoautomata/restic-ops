package hooks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/neoautomata/restic-ops/internal/config"
)

const maxVMetricsResponseBytes = 1024 * 1024

type vmetricsSnapshotResponse struct {
	Status   string `json:"status"`
	Snapshot string `json:"snapshot"`
	Msg      string `json:"msg"`
}

func (m *Manager) runVMetricsPre(ctx context.Context, cfg config.VMetricsHookConfig, stdout, stderr io.Writer) error {
	if err := validateHTTPURL("hooks.victoriametrics.endpoint", cfg.Endpoint); err != nil {
		return err
	}
	targetURL := strings.TrimRight(cfg.Endpoint, "/") + "/snapshot/create"
	writeLogLine(stdout, "[hook:victoriametrics] creating snapshot via %s\n", targetURL)

	var body []byte
	if cfg.PodmanContainer != "" {
		if cfg.CACertFile != "" || cfg.InsecureTLS {
			return errors.New("hooks.victoriametrics cannot use ca_cert_file or insecure_tls with podman_container")
		}
		if err := validatePodmanToken("hooks.victoriametrics.podman_container", cfg.PodmanContainer); err != nil {
			return err
		}
		buf := limitedBuffer{limit: maxVMetricsResponseBytes}
		// Omit -it flags so non-interactive schedulers do not fail when allocating a TTY.
		args := []string{"exec", cfg.PodmanContainer, "wget", "-O", "-", "--post-data=", "--", targetURL}
		code, err := m.runPodmanCommand(ctx, cfg.Timeout.Duration, cfg.PodmanBinary, args, &buf, stderr)
		if err != nil {
			return fmt.Errorf("podman exec snapshot create failed (exit %d): %w", code, err)
		}
		if buf.exceeded {
			return fmt.Errorf("%s response exceeds %d bytes", targetURL, maxVMetricsResponseBytes)
		}
		body = buf.buf.Bytes()
	} else {
		var err error
		body, err = m.doHTTPRead(ctx, "VictoriaMetrics", http.MethodPost, targetURL, cfg.CACertFile, cfg.InsecureTLS, cfg.Timeout, maxVMetricsResponseBytes)
		if err != nil {
			return err
		}
	}

	return validateVMetricsResponse(body, true)
}

func (m *Manager) runVMetricsPost(ctx context.Context, cfg config.VMetricsHookConfig, stdout, stderr io.Writer) error {
	if err := validateHTTPURL("hooks.victoriametrics.endpoint", cfg.Endpoint); err != nil {
		return err
	}
	targetURL := strings.TrimRight(cfg.Endpoint, "/") + "/snapshot/delete_all"
	writeLogLine(stdout, "[hook:victoriametrics] deleting snapshots via %s\n", targetURL)

	var body []byte
	if cfg.PodmanContainer != "" {
		if cfg.CACertFile != "" || cfg.InsecureTLS {
			return errors.New("hooks.victoriametrics cannot use ca_cert_file or insecure_tls with podman_container")
		}
		if err := validatePodmanToken("hooks.victoriametrics.podman_container", cfg.PodmanContainer); err != nil {
			return err
		}
		buf := limitedBuffer{limit: maxVMetricsResponseBytes}
		args := []string{"exec", cfg.PodmanContainer, "wget", "-O", "-", "--post-data=", "--", targetURL}
		code, err := m.runPodmanCommand(ctx, cfg.Timeout.Duration, cfg.PodmanBinary, args, &buf, stderr)
		if err != nil {
			return fmt.Errorf("podman exec snapshot delete_all failed (exit %d): %w", code, err)
		}
		if buf.exceeded {
			return fmt.Errorf("%s response exceeds %d bytes", targetURL, maxVMetricsResponseBytes)
		}
		body = buf.buf.Bytes()
	} else {
		var err error
		body, err = m.doHTTPRead(ctx, "VictoriaMetrics", http.MethodPost, targetURL, cfg.CACertFile, cfg.InsecureTLS, cfg.Timeout, maxVMetricsResponseBytes)
		if err != nil {
			return err
		}
	}

	return validateVMetricsResponse(body, false)
}

func validateVMetricsResponse(raw []byte, requireSnapshot bool) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("VictoriaMetrics snapshot response is empty")
	}
	var resp vmetricsSnapshotResponse
	if err := decodeSingleJSON(trimmed, &resp); err != nil {
		return fmt.Errorf("parse VictoriaMetrics snapshot response JSON: %w", err)
	}
	if resp.Status != "ok" {
		msg := strings.TrimSpace(resp.Msg)
		if msg != "" {
			return fmt.Errorf("VictoriaMetrics snapshot returned status %q: %s", resp.Status, msg)
		}
		return fmt.Errorf("VictoriaMetrics snapshot returned status %q instead of ok", resp.Status)
	}
	if requireSnapshot && strings.TrimSpace(resp.Snapshot) == "" {
		return errors.New("VictoriaMetrics snapshot response is missing a snapshot ID")
	}
	return nil
}
