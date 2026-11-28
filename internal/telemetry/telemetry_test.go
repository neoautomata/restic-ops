package telemetry

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewHTTPClient(t *testing.T) {
	t.Run("default timeout and cloned transport", func(t *testing.T) {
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
		_ = resp.Body.Close()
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
	if err := (NopMetricsClient{}).Push(context.Background(), "bad-name", math.NaN(), nil); err != nil {
		t.Fatalf("NopMetricsClient.Push returned error: %v", err)
	}

	hc := &http.Client{Timeout: time.Second}
	badEndpoints := []string{
		"",
		"   ",
		"ftp://metrics.example.internal/import",
		"https:///no-host",
		"http://[::1",
		"metrics.example.internal/import",
	}
	for _, ep := range badEndpoints {
		if _, err := NewVictoriaMetricsClient(ep, "node1", hc); err == nil {
			t.Errorf("NewVictoriaMetricsClient(%q) expected error, got nil", ep)
		}
	}
	if _, err := NewVictoriaMetricsClient("https://metrics.example.internal/import", "node1", nil); err == nil {
		t.Fatal("expected error for nil http client")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("backend overloaded"))
	}))
	defer srv.Close()

	client, err := NewVictoriaMetricsClient("  "+srv.URL+"/api/v1/import/prometheus  ", "node1", srv.Client())
	if err != nil {
		t.Fatalf("NewVictoriaMetricsClient failed: %v", err)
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

func TestVictoriaMetricsClientPushAndCustomCA(t *testing.T) {
	var received string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received = string(body)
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
	want := "restic_status{job=\"node1\",operation=\"backup\"} 0\n"
	if received != want {
		t.Fatalf("got %q want %q", received, want)
	}
}

func TestVictoriaLogsClientValidationAndQueryPreservation(t *testing.T) {
	nopW := (NopLogShipper{}).Writer("backup", "stdout")
	if n, err := nopW.Write([]byte("ignored")); err != nil || n != 7 {
		t.Fatalf("NopLogShipper.Write got n=%d err=%v", n, err)
	}
	if err := nopW.Close(); err != nil {
		t.Fatalf("NopLogShipper.Close returned error: %v", err)
	}

	hc := &http.Client{Timeout: time.Second}
	for _, ep := range []string{"", "   ", "ftp://logs.example/insert", "https:///insert", "://bad"} {
		if _, err := NewVictoriaLogsClient(ep, "host1", hc, 10, time.Second, nil); err == nil {
			t.Errorf("NewVictoriaLogsClient(%q) expected error, got nil", ep)
		}
	}
	if _, err := NewVictoriaLogsClient("https://logs.example/insert", "host1", nil, 10, time.Second, nil); err == nil {
		t.Fatal("expected error for nil http client")
	}

	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client, err := NewVictoriaLogsClient("  "+srv.URL+"/insert/jsonline?tenant=prod&_msg_field=custom_msg  ", "host1", srv.Client(), 10, time.Hour, nil)
	if err != nil {
		t.Fatalf("NewVictoriaLogsClient failed: %v", err)
	}
	w := client.Writer("backup", "stdout")
	_, _ = w.Write([]byte("hello\n"))
	if err := w.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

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
	_, _ = wOut.Write([]byte("line 1\n\nline \"2\"\npartial tail"))
	_, _ = wErr.Write([]byte("err line\r\n"))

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
		fmt.Fprintf(&buf, "msg-%02d\n", i)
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
	_, _ = w.Write([]byte("req-1\n"))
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
				_, _ = fmt.Fprintf(w, "worker-%d-line-%d\n", id, i)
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
