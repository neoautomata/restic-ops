package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

var validVersionPattern = regexp.MustCompile(`^[0-9]+(\.[0-9A-Za-z-]+)*$`)

const (
	defaultResticAPIBase      = "https://api.github.com"
	defaultResticDownloadBase = "https://github.com"
	defaultRcloneBase         = "https://downloads.rclone.org"
	defaultMCBase             = "https://dl.min.io"

	maxHTTPRedirects = 5
)

// Endpoints configures upstream base URLs for managed tool downloads.
type Endpoints struct {
	ResticAPI      string
	ResticDownload string
	Rclone         string
	MC             string
}

func defaultEndpoints() Endpoints {
	return Endpoints{
		ResticAPI:      defaultResticAPIBase,
		ResticDownload: defaultResticDownloadBase,
		Rclone:         defaultRcloneBase,
		MC:             defaultMCBase,
	}
}

type archiveFormat string

const (
	formatRaw archiveFormat = "raw"
	formatBZ2 archiveFormat = "bz2"
	formatZip archiveFormat = "zip"
)

type releaseSpec struct {
	Tool           string
	Version        string
	DownloadURL    string
	ChecksumURL    string
	AssetName      string
	BinaryName     string
	Format         archiveFormat
	ExpectedSHA256 string
	AllowedHosts   []string
}

func binaryFilename(tool, goos string) string {
	if goos == "windows" {
		return tool + ".exe"
	}
	return tool
}

func mapResticPlatform(goos, goarch string) (string, string, archiveFormat, error) {
	switch goos {
	case "linux", "darwin", "freebsd", "openbsd":
	case "windows":
	default:
		return "", "", "", fmt.Errorf("unsupported OS %q for restic", goos)
	}
	switch goarch {
	case "amd64", "arm64", "386", "arm":
	default:
		return "", "", "", fmt.Errorf("unsupported architecture %q for restic", goarch)
	}
	if goos == "windows" {
		return goos, goarch, formatZip, nil
	}
	return goos, goarch, formatBZ2, nil
}

func mapRclonePlatform(goos, goarch string) (string, string, error) {
	var osName string
	switch goos {
	case "linux", "windows", "freebsd", "openbsd":
		osName = goos
	case "darwin":
		osName = "osx"
	default:
		return "", "", fmt.Errorf("unsupported OS %q for rclone", goos)
	}
	var archName string
	switch goarch {
	case "amd64", "arm64", "386":
		archName = goarch
	case "arm":
		archName = "arm-v7"
	default:
		return "", "", fmt.Errorf("unsupported architecture %q for rclone", goarch)
	}
	return osName, archName, nil
}

func mapMCPlatform(goos, goarch string) (string, string, error) {
	switch goos {
	case "linux", "windows", "darwin":
	default:
		return "", "", fmt.Errorf("unsupported OS %q for mc", goos)
	}
	switch goarch {
	case "amd64", "arm64", "ppc64le", "s390x":
	default:
		return "", "", fmt.Errorf("unsupported architecture %q for mc", goarch)
	}
	return goos, goarch, nil
}

func isValidVersion(ver string) bool {
	if ver == "" || strings.Contains(ver, "..") {
		return false
	}
	return validVersionPattern.MatchString(ver)
}

func parseResticVersionTag(tag string) (string, error) {
	trimmed := strings.TrimSpace(tag)
	ver := strings.TrimPrefix(trimmed, "v")
	if !isValidVersion(ver) {
		return "", fmt.Errorf("invalid restic release tag %q", tag)
	}
	return ver, nil
}

func parseRcloneVersionText(raw []byte) (string, error) {
	fields := strings.Fields(string(raw))
	for _, f := range fields {
		if strings.HasPrefix(f, "v") && len(f) > 1 {
			ver := strings.TrimPrefix(f, "v")
			if isValidVersion(ver) {
				return ver, nil
			}
		}
	}
	return "", fmt.Errorf("invalid rclone version response %q", strings.TrimSpace(string(raw)))
}

func parseMCReleaseVersion(label string) string {
	const marker = "RELEASE."
	if idx := strings.Index(label, marker); idx >= 0 {
		return strings.TrimSpace(label[idx:])
	}
	return strings.TrimSpace(label)
}

func extractHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func appendUniqueHost(hosts []string, host string) []string {
	if host == "" {
		return hosts
	}
	h := strings.ToLower(host)
	for _, existing := range hosts {
		if existing == h {
			return hosts
		}
	}
	return append(hosts, h)
}

func (m *Manager) resolveRelease(ctx context.Context, tool string) (releaseSpec, error) {
	ep := m.effectiveEndpoints()
	switch tool {
	case "restic":
		return m.resolveResticRelease(ctx, ep)
	case "rclone":
		return m.resolveRcloneRelease(ctx, ep)
	case "mc":
		return m.resolveMCRelease(ctx, ep)
	default:
		return releaseSpec{}, fmt.Errorf("unsupported managed tool %q (expected restic, rclone, or mc)", tool)
	}
}

func (m *Manager) resolveResticRelease(ctx context.Context, ep Endpoints) (releaseSpec, error) {
	osName, archName, format, err := mapResticPlatform(m.goos(), m.goarch())
	if err != nil {
		return releaseSpec{}, err
	}

	hosts := []string{
		"objects.githubusercontent.com",
		"release-assets.githubusercontent.com",
	}
	hosts = appendUniqueHost(hosts, extractHost(ep.ResticAPI))
	hosts = appendUniqueHost(hosts, extractHost(ep.ResticDownload))

	metaURL := strings.TrimRight(ep.ResticAPI, "/") + "/repos/restic/restic/releases/latest"
	body, err := m.fetchBytes(ctx, metaURL, hosts, maxMetadataBytes, "application/vnd.github+json")
	if err != nil {
		return releaseSpec{}, fmt.Errorf("query latest restic release: %w", err)
	}
	var payload struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return releaseSpec{}, fmt.Errorf("parse restic release JSON: %w", err)
	}
	ver, err := parseResticVersionTag(payload.TagName)
	if err != nil {
		return releaseSpec{}, err
	}

	ext := ".bz2"
	if format == formatZip {
		ext = ".zip"
	}
	asset := fmt.Sprintf("restic_%s_%s_%s%s", ver, osName, archName, ext)
	base := strings.TrimRight(ep.ResticDownload, "/") + "/restic/restic/releases/download/v" + ver
	return releaseSpec{
		Tool:         "restic",
		Version:      ver,
		DownloadURL:  base + "/" + asset,
		ChecksumURL:  base + "/SHA256SUMS",
		AssetName:    asset,
		BinaryName:   binaryFilename("restic", m.goos()),
		Format:       format,
		AllowedHosts: hosts,
	}, nil
}

func (m *Manager) resolveRcloneRelease(ctx context.Context, ep Endpoints) (releaseSpec, error) {
	osName, archName, err := mapRclonePlatform(m.goos(), m.goarch())
	if err != nil {
		return releaseSpec{}, err
	}

	hosts := appendUniqueHost(nil, extractHost(ep.Rclone))
	verURL := strings.TrimRight(ep.Rclone, "/") + "/version.txt"
	body, err := m.fetchBytes(ctx, verURL, hosts, maxMetadataBytes, "")
	if err != nil {
		return releaseSpec{}, fmt.Errorf("query latest rclone version: %w", err)
	}
	ver, err := parseRcloneVersionText(body)
	if err != nil {
		return releaseSpec{}, err
	}

	asset := fmt.Sprintf("rclone-v%s-%s-%s.zip", ver, osName, archName)
	base := strings.TrimRight(ep.Rclone, "/") + "/v" + ver
	return releaseSpec{
		Tool:         "rclone",
		Version:      ver,
		DownloadURL:  base + "/" + asset,
		ChecksumURL:  base + "/SHA256SUMS",
		AssetName:    asset,
		BinaryName:   binaryFilename("rclone", m.goos()),
		Format:       formatZip,
		AllowedHosts: hosts,
	}, nil
}

func (m *Manager) resolveMCRelease(ctx context.Context, ep Endpoints) (releaseSpec, error) {
	osName, archName, err := mapMCPlatform(m.goos(), m.goarch())
	if err != nil {
		return releaseSpec{}, err
	}

	hosts := appendUniqueHost(nil, extractHost(ep.MC))
	binName := binaryFilename("mc", m.goos())
	base := fmt.Sprintf("%s/client/mc/release/%s-%s", strings.TrimRight(ep.MC, "/"), osName, archName)
	sumURL := base + "/" + binName + ".sha256sum"
	body, err := m.fetchBytes(ctx, sumURL, hosts, maxMetadataBytes, "")
	if err != nil {
		return releaseSpec{}, fmt.Errorf("query latest mc checksum: %w", err)
	}
	digest, label, err := parseSingleSHA256Sum(body)
	if err != nil {
		return releaseSpec{}, fmt.Errorf("parse mc checksum: %w", err)
	}
	ver := parseMCReleaseVersion(label)
	if ver == "" {
		ver = digest[:12]
	}
	return releaseSpec{
		Tool:           "mc",
		Version:        ver,
		DownloadURL:    base + "/" + binName,
		ChecksumURL:    sumURL,
		AssetName:      binName,
		BinaryName:     binName,
		Format:         formatRaw,
		ExpectedSHA256: digest,
		AllowedHosts:   hosts,
	}, nil
}

func (m *Manager) clientForHosts(allowedHosts []string) *http.Client {
	base := m.HTTPClient
	if base == nil {
		base = &http.Client{Timeout: m.timeout()}
	}
	cp := *base
	if cp.Timeout <= 0 {
		cp.Timeout = m.timeout()
	}
	hostSet := make(map[string]bool, len(allowedHosts)+len(m.ExtraAllowedHosts))
	for _, h := range allowedHosts {
		hostSet[strings.ToLower(h)] = true
	}
	for _, h := range m.ExtraAllowedHosts {
		hostSet[strings.ToLower(h)] = true
	}
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxHTTPRedirects {
			return fmt.Errorf("stopped after %d redirects", maxHTTPRedirects)
		}
		if err := validateDownloadURL(req.URL, hostSet); err != nil {
			return err
		}
		return nil
	}
	return &cp
}

func validateDownloadURL(u *url.URL, hostSet map[string]bool) error {
	if u == nil {
		return errors.New("download URL is nil")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("download URL %q must use https", u.Redacted())
	}
	if u.User != nil {
		return fmt.Errorf("download URL %q must not contain credentials", u.Redacted())
	}
	if u.Fragment != "" || u.RawFragment != "" {
		return fmt.Errorf("download URL %q must not contain a fragment", u.Redacted())
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || !hostSet[host] {
		return fmt.Errorf("download host %q is not in allowlist", host)
	}
	return nil
}

func (m *Manager) fetchBytes(ctx context.Context, rawURL string, allowedHosts []string, maxBytes int64, accept string) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse URL: %w", err)
	}
	hostSet := make(map[string]bool, len(allowedHosts)+len(m.ExtraAllowedHosts))
	for _, h := range allowedHosts {
		hostSet[strings.ToLower(h)] = true
	}
	for _, h := range m.ExtraAllowedHosts {
		hostSet[strings.ToLower(h)] = true
	}
	if err := validateDownloadURL(u, hostSet); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "restic-ops")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}

	resp, err := m.clientForHosts(allowedHosts).Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = resp.Body.Close() // The function already read the response body or failed, so close errors cannot affect the payload.
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256)) // Ignore read error when formatting HTTP error snippet.
		return nil, fmt.Errorf("HTTP %d from %s: %s", resp.StatusCode, u.Hostname(), strings.TrimSpace(string(snippet)))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response from %s exceeds maximum size of %d bytes", u.Hostname(), maxBytes)
	}
	return data, nil
}
