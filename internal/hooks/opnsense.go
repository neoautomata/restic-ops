package hooks

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/neoautomata/restic-ops/internal/config"
)

const maxOPNsenseBytes = 64 * 1024 * 1024

func (m *Manager) runOPNsensePre(ctx context.Context, cfg config.OPNsenseHookConfig, stdout io.Writer) error {
	if strings.TrimSpace(cfg.BackupDir) == "" {
		return errors.New("OPNsense backup_dir is empty")
	}
	if err := validateFilenameFragment("OPNsense file_prefix", cfg.FilePrefix); err != nil {
		return err
	}
	targetURL, err := buildOPNsenseURL(cfg.Host)
	if err != nil {
		return err
	}

	key, err := config.ReadSecretFile(cfg.KeyFile, m.enforceSecretPerm)
	if err != nil {
		return fmt.Errorf("read OPNsense key: %w", err)
	}
	secret, err := config.ReadSecretFile(cfg.SecretFile, m.enforceSecretPerm)
	if err != nil {
		return fmt.Errorf("read OPNsense secret: %w", err)
	}

	baseClient, err := m.httpFactory(cfg.CACertFile, cfg.InsecureTLS, cfg.Timeout.Duration)
	if err != nil {
		return fmt.Errorf("create OPNsense HTTP client: %w", err)
	}
	httpClient := noRedirectHTTPClient(baseClient, "OPNsense")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return fmt.Errorf("create OPNsense request: %w", err)
	}
	req.SetBasicAuth(key, secret)

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("download OPNsense config: %w", err)
	}
	defer func() {
		// Ignore close error because the function already read or failed on the response body.
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Error body reading is best-effort for diagnostic context.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return fmt.Errorf("OPNsense API returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOPNsenseBytes+1))
	if err != nil {
		return fmt.Errorf("read OPNsense config: %w", err)
	}
	if int64(len(body)) > maxOPNsenseBytes {
		return fmt.Errorf("OPNsense config exceeds %d bytes", maxOPNsenseBytes)
	}
	if err := validateXMLDocument(body); err != nil {
		return err
	}

	cleanDir := filepath.Clean(cfg.BackupDir)
	if err := os.MkdirAll(cleanDir, 0o750); err != nil {
		return fmt.Errorf("create OPNsense backup directory %q: %w", cleanDir, err)
	}

	dateStr := m.now().Format("2006-01-02")
	dest := filepath.Join(cleanDir, cfg.FilePrefix+dateStr+".xml")
	if err := writeFileAtomic(cleanDir, dest, body, 0o600); err != nil {
		return fmt.Errorf("save OPNsense config %q: %w", dest, err)
	}

	writeLogLine(stdout, "[hook:opnsense] saved %s\n", dest)
	return nil
}

func (m *Manager) runOPNsensePost(cfg config.OPNsenseHookConfig, stdout io.Writer) error {
	if err := validateFilenameFragment("OPNsense file_prefix", cfg.FilePrefix); err != nil {
		return err
	}
	_, err := PruneOldFiles(cfg.BackupDir, cfg.FilePrefix, ".xml", cfg.EffectiveRetentionDays(), m.now(), stdout)
	return err
}

func buildOPNsenseURL(host string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(host), "/")
	if trimmed == "" {
		return "", errors.New("OPNsense host is empty")
	}
	for _, r := range trimmed {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", errors.New("OPNsense host must not contain whitespace or control characters")
		}
	}

	rawURL := trimmed
	if strings.Contains(trimmed, "://") {
		u, err := url.Parse(trimmed)
		if err != nil {
			return "", fmt.Errorf("parse OPNsense host %q: %w", trimmed, err)
		}
		if u.Scheme != "https" {
			return "", errors.New("OPNsense host must use the https scheme")
		}
		if u.Host == "" || u.Hostname() == "" {
			return "", errors.New("OPNsense host must include a hostname")
		}
		if u.Path != "" && u.Path != "/" {
			return "", errors.New("OPNsense host must not include a path")
		}
		if u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(trimmed, "?#") {
			return "", errors.New("OPNsense host must not include userinfo, query, or fragment")
		}
	} else {
		rawURL = "https://" + trimmed
		u, err := url.Parse(rawURL)
		if err != nil || u.Host == "" || u.Hostname() == "" || (u.Path != "" && u.Path != "/") || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(trimmed, "?#") {
			return "", fmt.Errorf("OPNsense host %q is not a valid hostname or https URL", trimmed)
		}
	}
	return rawURL + "/api/core/backup/download/this", nil
}

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

func validateXMLDocument(data []byte) error {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(data, utf8BOM))
	if len(trimmed) == 0 {
		return errors.New("OPNsense response body is empty")
	}
	dec := xml.NewDecoder(bytes.NewReader(trimmed))
	dec.Strict = true
	depth := 0
	rootCount := 0
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("invalid OPNsense XML: %w", err)
		}
		switch t := tok.(type) {
		case xml.Directive:
			return errors.New("OPNsense XML response must not contain XML directives")
		case xml.StartElement:
			if depth == 0 {
				rootCount++
				if rootCount > 1 {
					return errors.New("OPNsense XML response contains multiple root elements")
				}
				if !strings.EqualFold(t.Name.Local, "opnsense") {
					return fmt.Errorf("OPNsense XML root element is %q instead of opnsense", t.Name.Local)
				}
			}
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(t)) > 0 {
				return errors.New("OPNsense XML response contains unexpected text outside the root element")
			}
		}
	}
	if rootCount == 0 {
		return errors.New("OPNsense XML response has no root element")
	}
	return nil
}
