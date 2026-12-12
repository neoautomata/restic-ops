package hooks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/neoautomata/restic-ops/internal/config"
)

const maxVLogsListBytes = 4 * 1024 * 1024

func validateVLogsConfig(cfg config.VLogsHookConfig) error {
	if err := validateHTTPURL("hooks.victorialogs.endpoint", cfg.Endpoint); err != nil {
		return err
	}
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
	}
	return nil
}

func (m *Manager) runVLogsPre(ctx context.Context, cfg config.VLogsHookConfig, stdout, stderr io.Writer) error {
	if err := validateVLogsConfig(cfg); err != nil {
		return err
	}
	targetURL := strings.TrimRight(cfg.Endpoint, "/") + "/internal/partition/snapshot/create"
	writeLogLine(stdout, "[hook:victorialogs] creating snapshot via %s\n", targetURL)

	var body []byte
	if cfg.PodmanPod != "" {
		buf := limitedBuffer{limit: maxVLogsListBytes}
		args := []string{"run", "--rm", "--pod", cfg.PodmanPod, cfg.HelperImage, "wget", "-O", "-", "--post-data=", "--", targetURL}
		code, err := m.runPodmanCommand(ctx, cfg.Timeout.Duration, cfg.PodmanBinary, args, &buf, stderr)
		if err != nil {
			return fmt.Errorf("podman run snapshot create failed (exit %d): %w", code, err)
		}
		if buf.exceeded {
			return fmt.Errorf("%s response exceeds %d bytes", targetURL, maxVLogsListBytes)
		}
		body = buf.buf.Bytes()
	} else {
		var err error
		body, err = m.doHTTPRead(ctx, "VictoriaLogs", http.MethodPost, targetURL, cfg.CACertFile, cfg.InsecureTLS, cfg.Timeout, maxVLogsListBytes)
		if err != nil {
			return err
		}
	}

	_, err := ParseVLogsSnapshotList(body)
	return err
}

func (m *Manager) runVLogsPost(ctx context.Context, cfg config.VLogsHookConfig, stdout, stderr io.Writer) error {
	if err := validateVLogsConfig(cfg); err != nil {
		return err
	}
	base := strings.TrimRight(cfg.Endpoint, "/")
	listURL := base + "/internal/partition/snapshot/list"
	writeLogLine(stdout, "[hook:victorialogs] listing snapshots via %s\n", listURL)

	var (
		httpClient *http.Client
		rawList    []byte
	)
	if cfg.PodmanPod != "" {
		buf := limitedBuffer{limit: maxVLogsListBytes}
		args := []string{"run", "--rm", "--pod", cfg.PodmanPod, cfg.HelperImage, "wget", "-O", "-", "--post-data=", "--", listURL}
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
		httpClient, err = m.newHookHTTPClient("VictoriaLogs", cfg.CACertFile, cfg.InsecureTLS, cfg.Timeout)
		if err != nil {
			return err
		}
		defer httpClient.CloseIdleConnections()

		rawList, err = doHTTPRequestWithClient(ctx, httpClient, http.MethodPost, listURL, maxVLogsListBytes, nil)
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
		writeLogLine(stdout, "[hook:victorialogs] deleting snapshot %s\n", snapPath)

		if cfg.PodmanPod != "" {
			args := []string{"run", "--rm", "--pod", cfg.PodmanPod, cfg.HelperImage, "wget", "-O", "-", "--post-data=", "--", delURL}
			code, err := m.runPodmanCommand(ctx, cfg.Timeout.Duration, cfg.PodmanBinary, args, stdout, stderr)
			if err != nil {
				errs = append(errs, fmt.Errorf("delete snapshot %q (exit %d): %w", snapPath, code, err))
			}
		} else {
			if _, err := doHTTPRequestWithClient(ctx, httpClient, http.MethodPost, delURL, 0, nil); err != nil {
				errs = append(errs, fmt.Errorf("delete snapshot %q: %w", snapPath, err))
			}
		}
	}
	return errors.Join(errs...)
}

// ParseVLogsSnapshotList parses the JSON array of snapshot paths from VictoriaLogs.
func ParseVLogsSnapshotList(raw []byte) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("VictoriaLogs snapshot list response is empty")
	}
	var paths []string
	if err := decodeSingleJSON(trimmed, &paths); err != nil {
		return nil, fmt.Errorf("parse VictoriaLogs snapshot list JSON: %w", err)
	}
	return paths, nil
}
