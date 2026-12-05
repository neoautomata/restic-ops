package telemetry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

const (
	maxResponseDrainBytes = 64 * 1024
	metricsJobLabel       = "restic-ops"
)

// MetricsClient pushes Prometheus scalar metrics to a remote endpoint.
type MetricsClient interface {
	Push(ctx context.Context, name string, value float64, labels map[string]string) error
}

// NopMetricsClient discards all metrics.
type NopMetricsClient struct{}

// Push ignores the sample and returns nil.
func (NopMetricsClient) Push(context.Context, string, float64, map[string]string) error {
	return nil
}

// VictoriaMetricsClient sends Prometheus text exposition lines over HTTP POST.
type VictoriaMetricsClient struct {
	endpoint string
	hostname string
	http     *http.Client
}

// NewVictoriaMetricsClient creates a VictoriaMetrics client for endpoint.
func NewVictoriaMetricsClient(endpoint, hostname string, httpClient *http.Client) (*VictoriaMetricsClient, error) {
	u, err := validateEndpointURL(endpoint, "metrics")
	if err != nil {
		return nil, err
	}
	if httpClient == nil {
		return nil, errors.New("HTTP client must not be nil")
	}
	return &VictoriaMetricsClient{
		endpoint: u.String(),
		hostname: hostname,
		http:     httpClient,
	}, nil
}

// Push formats one metric sample and posts it to VictoriaMetrics.
func (c *VictoriaMetricsClient) Push(ctx context.Context, name string, value float64, labels map[string]string) error {
	merged := make(map[string]string, len(labels)+2)
	merged["job"] = metricsJobLabel
	if c.hostname != "" {
		merged["host"] = c.hostname
	}
	for k, v := range labels {
		merged[k] = v
	}

	line, err := FormatPrometheusLine(name, value, merged)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, strings.NewReader(line+"\n"))
	if err != nil {
		return fmt.Errorf("create metrics request: %w", err)
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("send metric %q: %w", name, err)
	}
	defer func() {
		// Ignore close error after reading or draining the response body.
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Ignore read error because the HTTP status error takes precedence.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("metrics endpoint returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	// Ignore drain error because the server already accepted the metric with 2xx status.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseDrainBytes))
	return nil
}

// FormatPrometheusLine builds one Prometheus text sample with sorted escaped labels.
func FormatPrometheusLine(name string, value float64, labels map[string]string) (string, error) {
	if !isValidMetricName(name) {
		return "", fmt.Errorf("invalid metric name %q", name)
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return "", fmt.Errorf("metric %q value must be finite", name)
	}

	valStr := strconv.FormatFloat(value, 'f', -1, 64)
	if len(labels) == 0 {
		return fmt.Sprintf("%s %s", name, valStr), nil
	}

	keys := make([]string, 0, len(labels))
	for k := range labels {
		if !isValidLabelName(k) {
			return "", fmt.Errorf("invalid label name %q", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	b.WriteString(name)
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteString(`="`)
		b.WriteString(escapeLabelValue(labels[k]))
		b.WriteByte('"')
	}
	b.WriteString("} ")
	b.WriteString(valStr)
	return b.String(), nil
}

func validateEndpointURL(raw, kind string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%s endpoint is empty", kind)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		// Omit raw URL text because it may contain embedded credentials.
		var urlErr *url.Error
		if errors.As(err, &urlErr) && urlErr.Err != nil {
			return nil, fmt.Errorf("parse %s endpoint: %w", kind, urlErr.Err)
		}
		return nil, fmt.Errorf("parse %s endpoint: %w", kind, err)
	}
	safeURL := redactEndpointURL(u)
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%s endpoint %q must use http or https scheme", kind, safeURL)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%s endpoint %q must not include credentials", kind, safeURL)
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("%s endpoint %q has no host", kind, safeURL)
	}
	if u.Fragment != "" || strings.Contains(trimmed, "#") {
		return nil, fmt.Errorf("%s endpoint %q must not include a fragment", kind, safeURL)
	}
	return u, nil
}

func redactEndpointURL(u *url.URL) string {
	if u.User == nil {
		return u.Redacted()
	}
	clone := *u
	clone.User = nil
	return clone.Redacted()
}

func escapeLabelValue(v string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return r.Replace(v)
}

func isValidMetricName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		alpha := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || r == ':'
		digit := r >= '0' && r <= '9'
		if i == 0 && !alpha {
			return false
		}
		if !alpha && !digit {
			return false
		}
	}
	return true
}

func isValidLabelName(s string) bool {
	if s == "" || strings.HasPrefix(s, "__") {
		return false
	}
	for i, r := range s {
		alpha := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_'
		digit := r >= '0' && r <= '9'
		if i == 0 && !alpha {
			return false
		}
		if !alpha && !digit {
			return false
		}
	}
	return true
}
