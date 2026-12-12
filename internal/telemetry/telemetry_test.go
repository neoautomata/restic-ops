package telemetry

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func TestNopTelemetryContract(t *testing.T) {
	var mc MetricsClient = NopMetricsClient{}
	if err := mc.Push(context.Background(), "bad-name", math.NaN(), nil); err != nil {
		t.Fatalf("NopMetricsClient.Push returned error: %v", err)
	}
	var ls LogShipper = NopLogShipper{}
	w := ls.Writer("backup", "stdout")
	if n, err := w.Write([]byte("discard")); err != nil || n != 7 {
		t.Fatalf("NopLogShipper.Write got n=%d err=%v", n, err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("NopLogShipper.Close returned error: %v", err)
	}
}

func TestNewHTTPClient(t *testing.T) {
	t.Run("default timeout cloned transport and TLS min version", func(t *testing.T) {
		c, err := NewHTTPClient("", false, 0)
		if err != nil {
			t.Fatalf("NewHTTPClient failed: %v", err)
		}
		if c.Timeout != defaultHTTPTimeout {
			t.Fatalf("got timeout %v, want %v", c.Timeout, defaultHTTPTimeout)
		}
		tr, ok := c.Transport.(*http.Transport)
		if !ok || tr == nil {
			t.Fatalf("expected *http.Transport, got %T", c.Transport)
		}
		if tr == http.DefaultTransport {
			t.Fatal("expected cloned transport, got http.DefaultTransport directly")
		}
		if tr.Proxy == nil {
			t.Fatal("expected cloned transport to preserve Proxy")
		}
		if tr.TLSClientConfig == nil || tr.TLSClientConfig.InsecureSkipVerify {
			t.Fatalf("unexpected TLS config: %+v", tr.TLSClientConfig)
		}
		if tr.TLSClientConfig.MinVersion != tls.VersionTLS12 {
			t.Fatalf("got TLS MinVersion %#x, want TLS 1.2 (%#x)", tr.TLSClientConfig.MinVersion, tls.VersionTLS12)
		}
	})

	t.Run("fallback transport configures explicit timeouts and HTTP2", func(t *testing.T) {
		tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
		tr := newTransport(nil, tlsCfg)
		if tr.Proxy == nil {
			t.Fatal("expected fallback transport Proxy to be set")
		}
		if !tr.ForceAttemptHTTP2 {
			t.Fatal("expected fallback transport ForceAttemptHTTP2 to be true")
		}
		if tr.TLSHandshakeTimeout <= 0 || tr.IdleConnTimeout <= 0 || tr.ExpectContinueTimeout <= 0 || tr.ResponseHeaderTimeout <= 0 {
			t.Fatalf("expected positive fallback timeouts, got %+v", tr)
		}
		if tr.TLSClientConfig != tlsCfg {
			t.Fatal("expected fallback transport to use provided TLS config")
		}
	})

	t.Run("rejects TLS versions below 1.2", func(t *testing.T) {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		srv.TLS = &tls.Config{
			MinVersion: tls.VersionTLS10,
			MaxVersion: tls.VersionTLS11,
		}
		srv.StartTLS()
		defer srv.Close()

		c, err := NewHTTPClient("", true, 2*time.Second)
		if err != nil {
			t.Fatalf("NewHTTPClient failed: %v", err)
		}
		resp, err := c.Get(srv.URL)
		if err == nil {
			// Ignore close error on an unexpected response before failing the test.
			_ = resp.Body.Close()
			t.Fatal("expected handshake failure against TLS 1.1 server")
		}
	})

	t.Run("blocks 302 307 and HTTPS downgrade redirects", func(t *testing.T) {
		var targetHits atomic.Int64
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			targetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()

		for _, code := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
			statusCode := code
			redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+"/leaked", statusCode)
			}))

			c, err := NewHTTPClient("", false, 2*time.Second)
			if err != nil {
				redirectSrv.Close()
				t.Fatalf("NewHTTPClient failed: %v", err)
			}
			resp, err := c.Get(redirectSrv.URL)
			redirectSrv.Close()
			if resp != nil {
				// Ignore close error on the rejected redirect response body.
				_ = resp.Body.Close()
			}
			if err == nil || !strings.Contains(err.Error(), "rejects redirects") {
				t.Fatalf("status %d: expected redirect rejection, got err=%v", statusCode, err)
			}
		}

		// HTTPS -> HTTP downgrade redirect must also be rejected.
		tlsRedirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/downgrade", http.StatusFound)
		}))
		defer tlsRedirect.Close()

		caFile := filepath.Join(t.TempDir(), "redirect-ca.pem")
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsRedirect.Certificate().Raw})
		if err := os.WriteFile(caFile, certPEM, 0o600); err != nil {
			t.Fatal(err)
		}
		caClient, err := NewHTTPClient(caFile, false, 2*time.Second)
		if err != nil {
			t.Fatalf("NewHTTPClient with custom CA failed: %v", err)
		}
		resp, err := caClient.Get(tlsRedirect.URL)
		if resp != nil {
			// Ignore close error on the rejected redirect response body.
			_ = resp.Body.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "rejects redirects") {
			t.Fatalf("HTTPS downgrade redirect: expected rejection, got err=%v", err)
		}
		if hits := targetHits.Load(); hits != 0 {
			t.Fatalf("redirect target received %d requests, want 0", hits)
		}
	})

	t.Run("insecure TLS bypass", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		c, err := NewHTTPClient("", true, 2*time.Second)
		if err != nil {
			t.Fatalf("NewHTTPClient failed: %v", err)
		}
		resp, err := c.Get(srv.URL)
		if err != nil {
			t.Fatalf("insecure GET failed: %v", err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatalf("close response body: %v", err)
		}
	})

	t.Run("contradictory CA and insecure TLS rejected", func(t *testing.T) {
		if _, err := NewHTTPClient("/tmp/ca.pem", true, time.Second); err == nil {
			t.Fatal("expected error when both CA cert file and insecure TLS are set")
		}
	})

	t.Run("missing CA file", func(t *testing.T) {
		if _, err := NewHTTPClient(filepath.Join(t.TempDir(), "missing.pem"), false, time.Second); err == nil {
			t.Fatal("expected error for missing CA file")
		}
	})

	t.Run("invalid PEM content", func(t *testing.T) {
		badCA := filepath.Join(t.TempDir(), "bad.pem")
		if err := os.WriteFile(badCA, []byte("not a pem cert"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewHTTPClient(badCA, false, time.Second); err == nil {
			t.Fatal("expected error for invalid PEM certificate")
		}
	})

	t.Run("directory CA path rejected", func(t *testing.T) {
		caDir := t.TempDir()
		_, err := NewHTTPClient(caDir, false, time.Second)
		if err == nil {
			t.Fatal("expected error for directory CA path")
		}
		if runtime.GOOS != "windows" && !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular file error for directory, got %v", err)
		}
	})

	t.Run("oversized CA file rejected", func(t *testing.T) {
		hugeCA := filepath.Join(t.TempDir(), "huge.pem")
		if err := os.WriteFile(hugeCA, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(hugeCA, maxCACertBytes+1); err != nil {
			t.Fatal(err)
		}
		_, err := NewHTTPClient(hugeCA, false, time.Second)
		if err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected oversized CA file error, got %v", err)
		}
	})

	t.Run("FIFO CA path rejected without blocking", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			// Skip FIFO test on Windows because Windows does not support POSIX named pipes.
			t.Skip("POSIX FIFOs are not supported on Windows")
		}
		fifoPath := filepath.Join(t.TempDir(), "ca.fifo")
		if out, err := exec.Command("mkfifo", fifoPath).CombinedOutput(); err != nil {
			t.Fatalf("mkfifo failed: %v (%s)", err, string(out))
		}
		start := time.Now()
		_, err := NewHTTPClient(fifoPath, false, time.Second)
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular file error for FIFO, got %v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("NewHTTPClient blocked on FIFO for %v", elapsed)
		}
	})

	t.Run("symlink to valid regular CA PEM succeeds", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			// Skip symlink test on Windows because unprivileged accounts cannot create symbolic links.
			t.Skip("symlinks require elevated privileges on Windows")
		}
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		dir := t.TempDir()
		realCA := filepath.Join(dir, "real-ca.pem")
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
		if err := os.WriteFile(realCA, certPEM, 0o600); err != nil {
			t.Fatal(err)
		}
		linkCA := filepath.Join(dir, "ca-certificates.crt")
		if err := os.Symlink(realCA, linkCA); err != nil {
			t.Fatal(err)
		}

		c, err := NewHTTPClient(linkCA, false, 2*time.Second)
		if err != nil {
			t.Fatalf("NewHTTPClient with symlink CA failed: %v", err)
		}
		resp, err := c.Get(srv.URL)
		if err != nil {
			t.Fatalf("HTTPS GET with symlink CA failed: %v", err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatalf("close response body: %v", err)
		}
	})
}

func TestFormatPrometheusLine(t *testing.T) {
	tests := []struct {
		name    string
		metric  string
		value   float64
		labels  map[string]string
		want    string
		wantErr bool
	}{
		{
			name:   "sorted labels with integer timestamp",
			metric: "restic_start",
			value:  1730000000,
			labels: map[string]string{"operation": "backup", "job": "host1"},
			want:   `restic_start{job="host1",operation="backup"} 1730000000`,
		},
		{
			name:   "escaped quotes backslashes and newlines",
			metric: "restic_version_info",
			value:  1,
			labels: map[string]string{"version": "0.17.3\"beta\\1\nx"},
			want:   `restic_version_info{version="0.17.3\"beta\\1\nx"} 1`,
		},
		{
			name:   "colon allowed in metric name",
			metric: "restic:backup:duration_seconds",
			value:  12.5,
			want:   "restic:backup:duration_seconds 12.5",
		},
		{
			name:   "no labels",
			metric: "restic_lock_count",
			value:  0,
			want:   "restic_lock_count 0",
		},
		{
			name:    "empty metric name",
			metric:  "",
			value:   1,
			wantErr: true,
		},
		{
			name:    "invalid metric name",
			metric:  "1bad-name",
			value:   1,
			wantErr: true,
		},
		{
			name:    "empty label name",
			metric:  "valid_metric",
			value:   1,
			labels:  map[string]string{"": "x"},
			wantErr: true,
		},
		{
			name:    "invalid label name",
			metric:  "valid_metric",
			value:   1,
			labels:  map[string]string{"bad-label": "x"},
			wantErr: true,
		},
		{
			name:   "single leading underscore label allowed",
			metric: "valid_metric",
			value:  1,
			labels: map[string]string{"_custom": "ok"},
			want:   `valid_metric{_custom="ok"} 1`,
		},
		{
			name:    "reserved __name__ label rejected",
			metric:  "valid_metric",
			value:   1,
			labels:  map[string]string{"__name__": "override"},
			wantErr: true,
		},
		{
			name:    "reserved double underscore prefix label rejected",
			metric:  "valid_metric",
			value:   1,
			labels:  map[string]string{"__meta_host": "node1"},
			wantErr: true,
		},
		{
			name:    "reserved bare double underscore label rejected",
			metric:  "valid_metric",
			value:   1,
			labels:  map[string]string{"__": "x"},
			wantErr: true,
		},
		{
			name:    "NaN rejected",
			metric:  "valid_metric",
			value:   math.NaN(),
			wantErr: true,
		},
		{
			name:    "positive Inf rejected",
			metric:  "valid_metric",
			value:   math.Inf(1),
			wantErr: true,
		},
		{
			name:    "negative Inf rejected",
			metric:  "valid_metric",
			value:   math.Inf(-1),
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := FormatPrometheusLine(tc.metric, tc.value, tc.labels)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

func TestVictoriaMetricsClientValidationAndErrors(t *testing.T) {
	hc := &http.Client{Timeout: time.Second}
	badEndpoints := []string{
		"",
		"   ",
		"ftp://metrics.example.internal/import",
		"https:///no-host",
		"http://:8428/api/v1/import/prometheus",
		"http://[::1",
		"metrics.example.internal/import",
		"https://metrics.example.internal/import#frag",
		"https://metrics.example.internal/import#",
	}
	for _, ep := range badEndpoints {
		if _, err := NewVictoriaMetricsClient(ep, "node1", hc); err == nil {
			t.Errorf("NewVictoriaMetricsClient(%q) expected error, got nil", ep)
		}
	}

	// Embedded credentials must fail closed and never appear in the returned error message.
	credEndpoints := []struct {
		raw     string
		secrets []string
	}{
		{
			raw:     "https://secretuser:supersecretpass@metrics.example.internal/import",
			secrets: []string{"secretuser", "supersecretpass"},
		},
		{
			raw:     "https://bearertoken@metrics.example.internal/import",
			secrets: []string{"bearertoken"},
		},
		{
			raw:     "http://secretuser:supersecretpass@[::1",
			secrets: []string{"secretuser", "supersecretpass"},
		},
	}
	for _, tc := range credEndpoints {
		_, err := NewVictoriaMetricsClient(tc.raw, "node1", hc)
		if err == nil {
			t.Errorf("NewVictoriaMetricsClient(%q) expected error, got nil", tc.raw)
			continue
		}
		for _, secret := range tc.secrets {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error leaked credential %q: %v", secret, err)
			}
		}
	}

	if _, err := NewVictoriaMetricsClient("https://metrics.example.internal/import", "node1", nil); err == nil {
		t.Fatal("expected error for nil HTTP client")
	}

	var reqCount atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reqCount.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		if _, err := w.Write([]byte("backend overloaded")); err != nil {
			t.Errorf("write error response: %v", err)
		}
	}))
	defer srv.Close()

	client, err := NewVictoriaMetricsClient("  "+srv.URL+"/api/v1/import/prometheus  ", "node1", srv.Client())
	if err != nil {
		t.Fatalf("NewVictoriaMetricsClient failed: %v", err)
	}

	// Invalid metric name and reserved label must fail before making any HTTP request.
	if err := client.Push(context.Background(), "1bad-metric", 1, nil); err == nil {
		t.Fatal("expected error for invalid metric name")
	}
	if err := client.Push(context.Background(), "valid_metric", 1, map[string]string{"__name__": "x"}); err == nil {
		t.Fatal("expected error for reserved __name__ label")
	}
	if got := reqCount.Load(); got != 0 {
		t.Fatalf("invalid samples sent %d HTTP requests, want 0", got)
	}

	if err := client.Push(context.Background(), "restic_status", 0, nil); err == nil || !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("expected HTTP 500 error, got %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := client.Push(ctx, "restic_status", 0, nil); err == nil {
		t.Fatal("expected error for canceled context")
	}
}

func TestVictoriaMetricsClientLabelBehavior(t *testing.T) {
	received := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read metrics body: %v", err)
		}
		received <- string(body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	// Empty hostname must still emit job="restic-ops" and omit host.
	noHostClient, err := NewVictoriaMetricsClient(srv.URL+"/api/v1/import/prometheus", "", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if err := noHostClient.Push(context.Background(), "restic_status", 1, map[string]string{"operation": "backup"}); err != nil {
		t.Fatalf("push without hostname failed: %v", err)
	}
	if got := <-received; got != "restic_status{job=\"restic-ops\",operation=\"backup\"} 1\n" {
		t.Fatalf("got %q, want job=\"restic-ops\" without host label", got)
	}

	// Caller host and job labels must override defaults.
	hostClient, err := NewVictoriaMetricsClient(srv.URL+"/api/v1/import/prometheus", "default-host", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if err := hostClient.Push(context.Background(), "restic_last_snap", 1234, map[string]string{"host": "snap-host", "operation": "last-snap-export"}); err != nil {
		t.Fatalf("push with caller host override failed: %v", err)
	}
	if got := <-received; got != "restic_last_snap{host=\"snap-host\",job=\"restic-ops\",operation=\"last-snap-export\"} 1234\n" {
		t.Fatalf("got %q, want caller host override with job=\"restic-ops\"", got)
	}
	if err := hostClient.Push(context.Background(), "restic_status", 2, map[string]string{"job": "custom-job", "operation": "check"}); err != nil {
		t.Fatalf("push with caller job override failed: %v", err)
	}
	if got := <-received; got != "restic_status{host=\"default-host\",job=\"custom-job\",operation=\"check\"} 2\n" {
		t.Fatalf("got %q, want caller job override with default host", got)
	}
}

func TestVictoriaMetricsClientPushAndCustomCA(t *testing.T) {
	received := make(chan string, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read TLS metrics body: %v", err)
		}
		received <- string(body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	// Write server certificate as a custom CA file.
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	// Client without CA must fail TLS verification.
	strictHTTP, err := NewHTTPClient("", false, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	strictClient, err := NewVictoriaMetricsClient(srv.URL+"/api/v1/import/prometheus", "node1", strictHTTP)
	if err != nil {
		t.Fatal(err)
	}
	if err := strictClient.Push(context.Background(), "restic_status", 0, map[string]string{"operation": "backup"}); err == nil {
		t.Fatalf("expected TLS verification failure without custom CA")
	}

	// Client with custom CA succeeds.
	caHTTP, err := NewHTTPClient(caFile, false, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	caClient, err := NewVictoriaMetricsClient(srv.URL+"/api/v1/import/prometheus", "node1", caHTTP)
	if err != nil {
		t.Fatal(err)
	}
	if err := caClient.Push(context.Background(), "restic_status", 0, map[string]string{"operation": "backup"}); err != nil {
		t.Fatalf("push with custom CA failed: %v", err)
	}
	want := "restic_status{host=\"node1\",job=\"restic-ops\",operation=\"backup\"} 0\n"
	if got := <-received; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestVictoriaLogsClientValidationAndQueryPreservation(t *testing.T) {
	hc := &http.Client{Timeout: time.Second}
	for _, ep := range []string{
		"",
		"   ",
		"ftp://logs.example/insert",
		"https:///insert",
		"http://:9428/insert/jsonline",
		"://bad",
		"https://logs.example/insert#frag",
		"https://logs.example/insert#",
	} {
		if _, err := NewVictoriaLogsClient(ep, "host1", hc, 10, time.Second, nil); err == nil {
			t.Errorf("NewVictoriaLogsClient(%q) expected error, got nil", ep)
		}
	}
	if _, err := NewVictoriaLogsClient("https://user:secretpass@logs.example/insert", "host1", hc, 10, time.Second, nil); err == nil || strings.Contains(err.Error(), "secretpass") || strings.Contains(err.Error(), "user") {
		t.Fatalf("expected credential rejection without leak, got %v", err)
	}
	if _, err := NewVictoriaLogsClient("https://logs.example/insert", "host1", nil, 10, time.Second, nil); err == nil {
		t.Fatal("expected error for nil HTTP client")
	}

	// Non-positive batchSize, flushInterval, and httpClient.Timeout must use defaults.
	defaultClient, err := NewVictoriaLogsClient("https://logs.example/insert", "host1", &http.Client{}, 0, 0, nil)
	if err != nil {
		t.Fatalf("NewVictoriaLogsClient with defaults failed: %v", err)
	}
	if defaultClient.batchSize != defaultLogsBatchSize {
		t.Fatalf("got batchSize %d, want %d", defaultClient.batchSize, defaultLogsBatchSize)
	}
	if defaultClient.flushInterval != defaultLogsFlush {
		t.Fatalf("got flushInterval %v, want %v", defaultClient.flushInterval, defaultLogsFlush)
	}
	if got := defaultClient.requestTimeout(); got != defaultHTTPTimeout {
		t.Fatalf("got requestTimeout %v, want %v", got, defaultHTTPTimeout)
	}
	if got := defaultClient.shutdownTimeout(); got < minShutdownTimeout {
		t.Fatalf("got shutdownTimeout %v, want >= %v", got, minShutdownTimeout)
	}

	gotQueryCh := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQueryCh <- r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client, err := NewVictoriaLogsClient("  "+srv.URL+"/insert/jsonline?tenant=prod&_msg_field=custom_msg  ", "host1", srv.Client(), 10, time.Hour, nil)
	if err != nil {
		t.Fatalf("NewVictoriaLogsClient failed: %v", err)
	}
	w := client.Writer("backup", "stdout")
	if _, err := w.Write([]byte("hello\n")); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	gotQuery := <-gotQueryCh
	if !strings.Contains(gotQuery, "tenant=prod") {
		t.Fatalf("existing query param lost in %q", gotQuery)
	}
	if !strings.Contains(gotQuery, "_msg_field=custom_msg") {
		t.Fatalf("custom _msg_field overwritten in %q", gotQuery)
	}
	if !strings.Contains(gotQuery, "_stream_fields=host%2Coperation%2Cstream") {
		t.Fatalf("missing default _stream_fields in %q", gotQuery)
	}
}

func TestVictoriaLogsClientBatchingTimeAndFlushOnClose(t *testing.T) {
	var mu sync.Mutex
	var records []logRecord
	var batchSizes []int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("_stream_fields") != "host,operation,stream" {
			t.Errorf("unexpected _stream_fields: %q", r.URL.Query().Get("_stream_fields"))
		}
		if r.URL.Query().Get("_msg_field") != "message" {
			t.Errorf("unexpected _msg_field: %q", r.URL.Query().Get("_msg_field"))
		}
		var batch []logRecord
		scanner := bufio.NewScanner(r.Body)
		for scanner.Scan() {
			var rec logRecord
			if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
				t.Errorf("unmarshal log line: %v", err)
			}
			batch = append(batch, rec)
		}
		mu.Lock()
		batchSizes = append(batchSizes, len(batch))
		records = append(records, batch...)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client, err := NewVictoriaLogsClient(srv.URL+"/insert/jsonline", "host1", srv.Client(), 2, time.Hour, func(err error) {
		t.Errorf("unexpected log error: %v", err)
	})
	if err != nil {
		t.Fatal(err)
	}

	wOut := client.Writer("backup", "stdout")
	wErr := client.Writer("backup", "stderr")

	// Write 3 lines + empty line + trailing line without newline.
	if _, err := wOut.Write([]byte("line 1\n\nline \"2\"\npartial tail")); err != nil {
		t.Fatalf("write stdout: %v", err)
	}
	if _, err := wErr.Write([]byte("err line\r\n")); err != nil {
		t.Fatalf("write stderr: %v", err)
	}

	if err := wOut.Close(); err != nil {
		t.Fatalf("close stdout writer: %v", err)
	}
	// Double Close must stay safe and return nil.
	if err := wOut.Close(); err != nil {
		t.Fatalf("second close stdout writer: %v", err)
	}
	// Write after Close must return an error.
	if _, err := wOut.Write([]byte("after close\n")); err == nil {
		t.Fatal("expected error on Write after Close")
	}
	if err := wErr.Close(); err != nil {
		t.Fatalf("close stderr writer: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(records) != 4 {
		t.Fatalf("expected 4 non-empty log records, got %d: %+v", len(records), records)
	}
	for _, sz := range batchSizes {
		if sz > 2 {
			t.Fatalf("batch size %d exceeded limit 2", sz)
		}
	}

	seen := map[string]bool{}
	for _, rec := range records {
		if rec.Host != "host1" || rec.Operation != "backup" {
			t.Fatalf("unexpected record metadata: %+v", rec)
		}
		if _, err := time.Parse(time.RFC3339Nano, rec.Time); err != nil {
			t.Fatalf("invalid RFC3339Nano _time %q: %v", rec.Time, err)
		}
		seen[rec.Stream+":"+rec.Message] = true
	}
	for _, expect := range []string{"stdout:line 1", `stdout:line "2"`, "stdout:partial tail", "stderr:err line"} {
		if !seen[expect] {
			t.Errorf("missing expected record %q in %+v", expect, records)
		}
	}
}

func TestVictoriaLogsClientOrderedChunkingAndOversizedLineCap(t *testing.T) {
	var mu sync.Mutex
	var messages []string
	var maxBatchSeen int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scanner := bufio.NewScanner(r.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 256*1024)
		var batch []string
		for scanner.Scan() {
			var rec logRecord
			if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
				t.Errorf("unmarshal record: %v", err)
			}
			batch = append(batch, rec.Message)
		}
		if err := scanner.Err(); err != nil {
			t.Errorf("scan body: %v", err)
		}
		mu.Lock()
		if len(batch) > maxBatchSeen {
			maxBatchSeen = len(batch)
		}
		messages = append(messages, batch...)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client, err := NewVictoriaLogsClient(srv.URL+"/insert/jsonline", "host1", srv.Client(), 3, time.Hour, func(err error) {
		t.Errorf("unexpected error: %v", err)
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify strict FIFO order and chunk cap of 3 across 11 lines written in one call.
	w := client.Writer("backup", "stdout")
	var buf bytes.Buffer
	for i := 0; i < 11; i++ {
		if _, err := fmt.Fprintf(&buf, "msg-%02d\n", i); err != nil {
			t.Fatalf("format test line: %v", err)
		}
	}
	if _, err := w.Write(buf.Bytes()); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	mu.Lock()
	if maxBatchSeen > 3 {
		t.Fatalf("maxBatchSeen=%d exceeds batchSize=3", maxBatchSeen)
	}
	if len(messages) != 11 {
		t.Fatalf("got %d messages, want 11", len(messages))
	}
	for i := 0; i < 11; i++ {
		want := fmt.Sprintf("msg-%02d", i)
		if messages[i] != want {
			t.Fatalf("message[%d] = %q, want %q (FIFO order broken)", i, messages[i], want)
		}
	}
	messages = nil
	mu.Unlock()

	// Verify partial-line buffering caps at maxLineBytes on non-newline / CR streams.
	wBig := client.Writer("backup", "stdout")
	payload := append(bytes.Repeat([]byte("a"), maxLineBytes), bytes.Repeat([]byte("b"), 1024)...)
	payload = append(payload, '\r')
	if _, err := wBig.Write(payload); err != nil {
		t.Fatalf("oversized Write failed: %v", err)
	}
	if err := wBig.Close(); err != nil {
		t.Fatalf("Close oversized writer failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(messages) != 2 {
		t.Fatalf("expected 2 split chunks for oversized line, got %d", len(messages))
	}
	if len(messages[0]) != maxLineBytes || len(messages[1]) != 1024 {
		t.Fatalf("unexpected chunk lengths: %d and %d", len(messages[0]), len(messages[1]))
	}
}

func TestVictoriaLogsClientPeriodicFlushTicker(t *testing.T) {
	received := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scanner := bufio.NewScanner(r.Body)
		for scanner.Scan() {
			var rec logRecord
			if err := json.Unmarshal(scanner.Bytes(), &rec); err == nil {
				received <- rec.Message
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client, err := NewVictoriaLogsClient(srv.URL+"/insert/jsonline", "host1", srv.Client(), 50, 25*time.Millisecond, func(err error) {
		t.Errorf("unexpected error: %v", err)
	})
	if err != nil {
		t.Fatal(err)
	}

	w := client.Writer("check", "stdout")
	if _, err := w.Write([]byte("tick-line\n")); err != nil {
		t.Fatal(err)
	}

	select {
	case msg := <-received:
		if msg != "tick-line" {
			t.Fatalf("got %q, want %q", msg, "tick-line")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("periodic flush ticker did not deliver buffered line")
	}

	if err := w.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestVictoriaLogsClientNonBlockingWriteOnSlowServerAndBoundedQueue(t *testing.T) {
	blockCh := make(chan struct{})
	var unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(blockCh) }) }
	firstReq := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case firstReq <- struct{}{}:
		default:
		}
		<-blockCh
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	defer unblock()

	var dropErrCount atomic.Int64
	client, err := NewVictoriaLogsClient(srv.URL+"/insert/jsonline", "host1", srv.Client(), 1, time.Hour, func(err error) {
		if strings.Contains(err.Error(), "queue is full") {
			dropErrCount.Add(1)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	client.queueSize = 2
	client.closeTimeout = 150 * time.Millisecond

	w := client.Writer("backup", "stdout")

	// Trigger first request and wait until server holds it.
	if _, err := w.Write([]byte("req-1\n")); err != nil {
		t.Fatalf("first Write failed: %v", err)
	}
	select {
	case <-firstReq:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not receive first request")
	}

	// Write many batches while the server blocks. Write must never block on HTTP I/O.
	start := time.Now()
	for i := 0; i < 20; i++ {
		if _, err := fmt.Fprintf(w, "burst-%d\n", i); err != nil {
			t.Fatalf("Write failed: %v", err)
		}
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("Write blocked for %v on slow server", elapsed)
	}
	if got := dropErrCount.Load(); got != 1 {
		t.Fatalf("expected drop callback once per overflow burst, got %d", got)
	}

	// Close must abort within bounded closeTimeout when server remains stuck.
	closeStart := time.Now()
	closeErr := w.Close()
	closeElapsed := time.Since(closeStart)
	unblock()

	if closeErr == nil {
		t.Fatal("expected Close error when server stalled past closeTimeout")
	}
	if closeElapsed > time.Second {
		t.Fatalf("Close exceeded bounded shutdown timeout: %v", closeElapsed)
	}
}

func TestVictoriaLogsClientConcurrentWrites(t *testing.T) {
	var total atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scanner := bufio.NewScanner(r.Body)
		for scanner.Scan() {
			total.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client, err := NewVictoriaLogsClient(srv.URL+"/insert/jsonline", "host1", srv.Client(), 4, 20*time.Millisecond, func(err error) {
		t.Errorf("unexpected error: %v", err)
	})
	if err != nil {
		t.Fatal(err)
	}

	w := client.Writer("backup", "stdout")
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				if _, err := fmt.Fprintf(w, "worker-%d-line-%d\n", id, i); err != nil {
					t.Errorf("worker %d write %d failed: %v", id, i, err)
				}
			}
		}(g)
	}
	wg.Wait()

	if err := w.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if got := total.Load(); got != 80 {
		t.Fatalf("got %d shipped records, want 80", got)
	}
}

func TestVictoriaLogsClientHTTP500AndCustomCA(t *testing.T) {
	t.Run("HTTP 500 during streaming invokes onError", func(t *testing.T) {
		errCh := make(chan error, 4)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			if _, err := w.Write([]byte("ingest overloaded")); err != nil {
				t.Errorf("write 500 body: %v", err)
			}
		}))
		defer srv.Close()

		client, err := NewVictoriaLogsClient(srv.URL+"/insert/jsonline", "host1", srv.Client(), 1, time.Hour, func(err error) {
			errCh <- err
		})
		if err != nil {
			t.Fatal(err)
		}
		w := client.Writer("backup", "stdout")
		if _, err := w.Write([]byte("streaming-fail\n")); err != nil {
			t.Fatalf("Write failed: %v", err)
		}

		select {
		case gotErr := <-errCh:
			if !strings.Contains(gotErr.Error(), "status 500") {
				t.Fatalf("expected status 500 error in onError, got %v", gotErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("onError did not receive streaming HTTP 500 error")
		}
		if err := w.Close(); err != nil {
			t.Fatalf("expected clean Close with no pending final batches, got %v", err)
		}
	})

	t.Run("HTTP 500 during Close returns error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			if _, err := w.Write([]byte("shutdown error")); err != nil {
				t.Errorf("write 500 body: %v", err)
			}
		}))
		defer srv.Close()

		client, err := NewVictoriaLogsClient(srv.URL+"/insert/jsonline", "host1", srv.Client(), 50, time.Hour, nil)
		if err != nil {
			t.Fatal(err)
		}
		w := client.Writer("backup", "stdout")
		if _, err := w.Write([]byte("final-batch-line\n")); err != nil {
			t.Fatalf("Write failed: %v", err)
		}
		if err := w.Close(); err == nil || !strings.Contains(err.Error(), "status 500") {
			t.Fatalf("expected HTTP 500 error from Close, got %v", err)
		}
	})

	t.Run("custom CA TLS shipping", func(t *testing.T) {
		received := make(chan logRecord, 2)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			scanner := bufio.NewScanner(r.Body)
			for scanner.Scan() {
				var rec logRecord
				if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
					t.Errorf("unmarshal TLS log record: %v", err)
					continue
				}
				received <- rec
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		caFile := filepath.Join(t.TempDir(), "logs-ca.pem")
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
		if err := os.WriteFile(caFile, certPEM, 0o600); err != nil {
			t.Fatal(err)
		}

		// Client without custom CA fails TLS verification on Close.
		strictHTTP, err := NewHTTPClient("", false, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		strictClient, err := NewVictoriaLogsClient(srv.URL+"/insert/jsonline", "node1", strictHTTP, 10, time.Hour, nil)
		if err != nil {
			t.Fatal(err)
		}
		strictW := strictClient.Writer("backup", "stdout")
		if _, err := strictW.Write([]byte("untrusted\n")); err != nil {
			t.Fatalf("Write failed: %v", err)
		}
		if err := strictW.Close(); err == nil {
			t.Fatal("expected TLS verification error without custom CA")
		}

		// Client with custom CA ships logs cleanly over TLS.
		caHTTP, err := NewHTTPClient(caFile, false, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		caClient, err := NewVictoriaLogsClient(srv.URL+"/insert/jsonline", "node1", caHTTP, 10, time.Hour, func(err error) {
			t.Errorf("unexpected TLS shipping error: %v", err)
		})
		if err != nil {
			t.Fatal(err)
		}
		caW := caClient.Writer("backup", "stdout")
		if _, err := caW.Write([]byte("tls-ok\n")); err != nil {
			t.Fatalf("Write failed: %v", err)
		}
		if err := caW.Close(); err != nil {
			t.Fatalf("Close with custom CA failed: %v", err)
		}
		rec := <-received
		if rec.Host != "node1" || rec.Operation != "backup" || rec.Stream != "stdout" || rec.Message != "tls-ok" {
			t.Fatalf("unexpected TLS log record: %+v", rec)
		}
	})
}

func TestVictoriaLogsClientDropReportedResetAndOnErrorSerialization(t *testing.T) {
	t.Run("dropReported resets after queue drains", func(t *testing.T) {
		var mu sync.Mutex
		blockCh := make(chan struct{})
		reqSeen := make(chan struct{}, 16)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			ch := blockCh
			mu.Unlock()
			select {
			case reqSeen <- struct{}{}:
			default:
			}
			<-ch
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		defer func() {
			mu.Lock()
			select {
			case <-blockCh:
			default:
				close(blockCh)
			}
			mu.Unlock()
		}()

		var dropCount atomic.Int64
		client, err := NewVictoriaLogsClient(srv.URL+"/insert/jsonline", "host1", srv.Client(), 1, time.Hour, func(err error) {
			if strings.Contains(err.Error(), "queue is full") {
				dropCount.Add(1)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		client.queueSize = 1

		w := client.Writer("backup", "stdout")
		// First burst overflows queue and reports once.
		if _, err := w.Write([]byte("first-in-flight\n")); err != nil {
			t.Fatal(err)
		}
		<-reqSeen
		for i := 0; i < 5; i++ {
			if _, err := fmt.Fprintf(w, "burst1-%d\n", i); err != nil {
				t.Fatal(err)
			}
		}
		if got := dropCount.Load(); got != 1 {
			t.Fatalf("after first overflow got dropCount=%d, want 1", got)
		}

		// Unblock server and allow the queue to drain, then send a fresh item to reset dropReported.
		mu.Lock()
		close(blockCh)
		mu.Unlock()

		// Write one line after drain so enqueue succeeds and resets dropReported.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			blockCh = make(chan struct{})
			mu.Unlock()
			if _, err := w.Write([]byte("second-in-flight\n")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-reqSeen:
				goto secondBurst
			case <-time.After(50 * time.Millisecond):
				mu.Lock()
				close(blockCh)
				mu.Unlock()
			}
		}
		t.Fatal("server did not receive second in-flight request after drain")

	secondBurst:
		for i := 0; i < 5; i++ {
			if _, err := fmt.Fprintf(w, "burst2-%d\n", i); err != nil {
				t.Fatal(err)
			}
		}
		if got := dropCount.Load(); got != 2 {
			t.Fatalf("after second overflow got dropCount=%d, want 2", got)
		}

		mu.Lock()
		close(blockCh)
		mu.Unlock()
		if err := w.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}
	})

	t.Run("onError callbacks serialize across concurrent writers", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		var inFlight atomic.Int64
		var overlap atomic.Bool
		var totalErrs atomic.Int64
		doneCh := make(chan struct{})
		var doneOnce sync.Once

		client, err := NewVictoriaLogsClient(srv.URL+"/insert/jsonline", "host1", srv.Client(), 1, time.Hour, func(error) {
			if inFlight.Add(1) > 1 {
				overlap.Store(true)
			}
			time.Sleep(5 * time.Millisecond)
			inFlight.Add(-1)
			if totalErrs.Add(1) >= 6 {
				doneOnce.Do(func() { close(doneCh) })
			}
		})
		if err != nil {
			t.Fatal(err)
		}

		wOut := client.Writer("backup", "stdout")
		wErr := client.Writer("backup", "stderr")
		for i := 0; i < 4; i++ {
			if _, err := fmt.Fprintf(wOut, "out-%d\n", i); err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Fprintf(wErr, "err-%d\n", i); err != nil {
				t.Fatal(err)
			}
		}

		select {
		case <-doneCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("expected at least 6 onError calls, got %d", totalErrs.Load())
		}

		// Ignore stdout close error because this test checks callback serialization against a 500 server.
		_ = wOut.Close()
		// Ignore stderr close error because this test checks callback serialization against a 500 server.
		_ = wErr.Close()

		if overlap.Load() {
			t.Fatal("onError ran concurrently across writers")
		}
	})
}

func TestVictoriaLogsClientUTF8LineSplitting(t *testing.T) {
	t.Run("utf8SplitPoint table", func(t *testing.T) {
		tests := []struct {
			name string
			in   []byte
			want int
		}{
			{name: "empty", in: nil, want: 0},
			{name: "ascii", in: []byte("abcdef"), want: 6},
			{name: "complete 2-byte rune", in: []byte("ab\xc3\xa9"), want: 4},
			{name: "split 2-byte rune 1 byte", in: []byte("ab\xc3"), want: 2},
			{name: "complete 3-byte rune", in: []byte("a\xe2\x82\xac"), want: 4},
			{name: "split 3-byte rune 1 byte", in: []byte("ab\xe2"), want: 2},
			{name: "split 3-byte rune 2 bytes", in: []byte("ab\xe2\x82"), want: 2},
			{name: "complete 4-byte rune", in: []byte("a\xf0\x9f\x9a\x80"), want: 5},
			{name: "split 4-byte rune 1 byte", in: []byte("ab\xf0"), want: 2},
			{name: "split 4-byte rune 2 bytes", in: []byte("ab\xf0\x9f"), want: 2},
			{name: "split 4-byte rune 3 bytes", in: []byte("ab\xf0\x9f\x9a"), want: 2},
			{name: "invalid continuation tail makes progress", in: []byte("ab\x80\x80\x80"), want: 5},
			{name: "invalid lead byte makes progress", in: []byte("ab\xff"), want: 3},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				if got := utf8SplitPoint(tc.in); got != tc.want {
					t.Fatalf("utf8SplitPoint(%x) = %d, want %d", tc.in, got, tc.want)
				}
			})
		}
	})

	t.Run("oversized multi-byte UTF-8 lines never split mid-rune", func(t *testing.T) {
		var mu sync.Mutex
		var chunks []string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			scanner := bufio.NewScanner(r.Body)
			scanner.Buffer(make([]byte, 0, 64*1024), 256*1024)
			for scanner.Scan() {
				var rec logRecord
				if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
					t.Errorf("unmarshal record: %v", err)
					continue
				}
				mu.Lock()
				chunks = append(chunks, rec.Message)
				mu.Unlock()
			}
			if err := scanner.Err(); err != nil {
				t.Errorf("scan body: %v", err)
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		client, err := NewVictoriaLogsClient(srv.URL+"/insert/jsonline", "host1", srv.Client(), 4, time.Hour, func(err error) {
			t.Errorf("unexpected error: %v", err)
		})
		if err != nil {
			t.Fatal(err)
		}

		// Test 2-byte, 3-byte, and 4-byte runes crossing the 64 KiB boundary at every byte offset.
		cases := []struct {
			name   string
			prefix string
			runeS  string
		}{
			{name: "2-byte offset 1", prefix: strings.Repeat("a", maxLineBytes-1), runeS: "é"},
			{name: "3-byte offset 1", prefix: strings.Repeat("a", maxLineBytes-1), runeS: "€"},
			{name: "3-byte offset 2", prefix: strings.Repeat("a", maxLineBytes-2), runeS: "€"},
			{name: "4-byte offset 1", prefix: strings.Repeat("a", maxLineBytes-1), runeS: "🚀"},
			{name: "4-byte offset 2", prefix: strings.Repeat("a", maxLineBytes-2), runeS: "🚀"},
			{name: "4-byte offset 3", prefix: strings.Repeat("a", maxLineBytes-3), runeS: "🚀"},
			{name: "all 3-byte runes", prefix: "", runeS: strings.Repeat("€", 25000)},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				mu.Lock()
				chunks = nil
				mu.Unlock()

				original := tc.prefix + tc.runeS + "tail"
				w := client.Writer("backup", "stdout")
				if _, err := w.Write([]byte(original + "\n")); err != nil {
					t.Fatalf("Write failed: %v", err)
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close failed: %v", err)
				}

				mu.Lock()
				gotChunks := append([]string(nil), chunks...)
				mu.Unlock()

				if len(gotChunks) < 2 {
					t.Fatalf("expected at least 2 chunks, got %d", len(gotChunks))
				}
				for i, ch := range gotChunks {
					if len(ch) > maxLineBytes {
						t.Fatalf("chunk[%d] length %d exceeds maxLineBytes %d", i, len(ch), maxLineBytes)
					}
					if !utf8.ValidString(ch) {
						t.Fatalf("chunk[%d] contains invalid UTF-8", i)
					}
					if strings.ContainsRune(ch, utf8.RuneError) {
						t.Fatalf("chunk[%d] contains U+FFFD replacement character", i)
					}
				}
				if joined := strings.Join(gotChunks, ""); joined != original {
					t.Fatalf("joined chunks differ from original (got len %d, want len %d)", len(joined), len(original))
				}
			})
		}
	})
}
