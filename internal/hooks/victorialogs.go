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
	"strings"

	"github.com/neoautomata/restic-ops/internal/config"
)

const maxVLogsListBytes = 4 * 1024 * 1024

func (m *Manager) runVLogsPre(ctx context.Context, cfg config.VLogsHookConfig, stdout, stderr io.Writer) error {
	if err := validateHTTPURL("hooks.victorialogs.endpoint", cfg.Endpoint); err != nil {
		return err
	}
	targetURL := strings.TrimRight(cfg.Endpoint, "/") + "/internal/partition/snapshot/create"
	_, _ = fmt.Fprintf(stdout, "[hook:victorialogs] creating snapshot via %s\n", targetURL)

	if cfg.PodmanPod != "" {
		if cfg.CACertFile != "" || cfg.InsecureTLS {
			return errors.New("hooks.victorialogs cannot use ca_cert_file or insecure_tls with podman_pod")
		}
		if err := validatePodmanToken("hooks.victorialogs.podman_pod", cfg.PodmanPod); err != nil {
			return err
		}
		if err := validatePodmanToken("hooks.victorialogs.helper_image", cfg.HelperImage); err != nil {
			return err
		}
		args := []string{"run", "--rm", "--pod", cfg.PodmanPod, cfg.HelperImage, "wget", "-q", "-O", "-", "--post-data=", "--", targetURL}
		code, err := m.runPodmanCommand(ctx, cfg.Timeout.Duration, cfg.PodmanBinary, args, stdout, stderr)
		if err != nil {
			return fmt.Errorf("podman run snapshot create failed (exit %d): %w", code, err)
		}
		return nil
	}

	return m.doSimpleHTTP(ctx, http.MethodPost, targetURL, cfg.CACertFile, cfg.InsecureTLS, cfg.Timeout)
}

func (m *Manager) runVLogsPost(ctx context.Context, cfg config.VLogsHookConfig, stdout, stderr io.Writer) error {
	if err := validateHTTPURL("hooks.victorialogs.endpoint", cfg.Endpoint); err != nil {
		return err
	}
	base := strings.TrimRight(cfg.Endpoint, "/")
	listURL := base + "/internal/partition/snapshot/list"
	_, _ = fmt.Fprintf(stdout, "[hook:victorialogs] listing snapshots via %s\n", listURL)

	var rawList []byte
	if cfg.PodmanPod != "" {
		if cfg.CACertFile != "" || cfg.InsecureTLS {
			return errors.New("hooks.victorialogs cannot use ca_cert_file or insecure_tls with podman_pod")
		}
		if err := validatePodmanToken("hooks.victorialogs.podman_pod", cfg.PodmanPod); err != nil {
			return err
		}
		if err := validatePodmanToken("hooks.victorialogs.helper_image", cfg.HelperImage); err != nil {
			return err
		}
		buf := limitedBuffer{limit: maxVLogsListBytes}
		args := []string{"run", "--rm", "--pod", cfg.PodmanPod, cfg.HelperImage, "wget", "-q", "-O", "-", "--", listURL}
		code, err := m.runPodmanCommand(ctx, cfg.Timeout.Duration, cfg.PodmanBinary, args, &buf, stderr)
		if err != nil {
			return fmt.Errorf("podman run snapshot list failed (exit %d): %w", code, err)
		}
		if buf.exceeded {
			return fmt.Errorf("%s response exceeds %d bytes", listURL, maxVLogsListBytes)
		}
		rawList = buf.buf.Bytes()
	} else {
		var err error
		rawList, err = m.doHTTPRead(ctx, http.MethodGet, listURL, cfg.CACertFile, cfg.InsecureTLS, cfg.Timeout)
		if err != nil {
			return err
		}
	}

	paths, err := ParseVLogsSnapshotList(rawList)
	if err != nil {
		return err
	}

	var errs []error
	for _, snapPath := range paths {
		if strings.TrimSpace(snapPath) == "" {
			continue
		}
		delURL := base + "/internal/partition/snapshot/delete?path=" + url.QueryEscape(snapPath)
		_, _ = fmt.Fprintf(stdout, "[hook:victorialogs] deleting snapshot %s\n", snapPath)

		if cfg.PodmanPod != "" {
			args := []string{"run", "--rm", "--pod", cfg.PodmanPod, cfg.HelperImage, "wget", "-q", "-O", "-", "--post-data=", "--", delURL}
			code, err := m.runPodmanCommand(ctx, cfg.Timeout.Duration, cfg.PodmanBinary, args, stdout, stderr)
			if err != nil {
				errs = append(errs, fmt.Errorf("delete snapshot %q (exit %d): %w", snapPath, code, err))
			}
		} else {
			if err := m.doSimpleHTTP(ctx, http.MethodPost, delURL, cfg.CACertFile, cfg.InsecureTLS, cfg.Timeout); err != nil {
				errs = append(errs, fmt.Errorf("delete snapshot %q: %w", snapPath, err))
			}
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) doHTTPRead(ctx context.Context, method, targetURL, caCert string, insecure bool, timeout config.Duration) ([]byte, error) {
	httpClient, err := m.httpFactory(caCert, insecure, timeout.Duration)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request %q: %w", targetURL, err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call %q: %w", targetURL, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return nil, fmt.Errorf("%s returned status %d: %s", targetURL, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxVLogsListBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read response from %q: %w", targetURL, err)
	}
	if len(body) > maxVLogsListBytes {
		return nil, fmt.Errorf("%s response exceeds %d bytes", targetURL, maxVLogsListBytes)
	}
	return body, nil
}

// ParseVLogsSnapshotList parses the JSON array of snapshot paths from VictoriaLogs.
func ParseVLogsSnapshotList(raw []byte) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var paths []string
	if err := json.Unmarshal(trimmed, &paths); err != nil {
		return nil, fmt.Errorf("parse VictoriaLogs snapshot list JSON: %w", err)
	}
	return paths, nil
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
			_, _ = l.buf.Write(p[:remaining])
		}
		l.exceeded = true
		return len(p), nil
	}
	return l.buf.Write(p)
}
