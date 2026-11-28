package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	maxLineBytes         = 64 * 1024
	defaultLogsBatchSize = 50
	defaultLogsFlush     = 2 * time.Second
	defaultLogsQueueSize = 64
	minShutdownTimeout   = 5 * time.Second
)

// LogShipper creates line-oriented log writers tagged with operation and stream labels.
type LogShipper interface {
	Writer(operation, stream string) io.WriteCloser
}

// NopLogShipper returns a writer that discards all log bytes.
type NopLogShipper struct{}

// Writer returns a no-op WriteCloser.
func (NopLogShipper) Writer(string, string) io.WriteCloser {
	return nopWriteCloser{}
}

type nopWriteCloser struct{}

func (nopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriteCloser) Close() error                { return nil }

// VictoriaLogsClient ships batched JSON-line records to VictoriaLogs.
type VictoriaLogsClient struct {
	insertURL     string
	hostname      string
	http          *http.Client
	batchSize     int
	flushInterval time.Duration
	queueSize     int
	closeTimeout  time.Duration
	onError       func(error)
}

// NewVictoriaLogsClient creates a batched VictoriaLogs shipper for endpoint.
func NewVictoriaLogsClient(endpoint, hostname string, httpClient *http.Client, batchSize int, flushInterval time.Duration, onError func(error)) (*VictoriaLogsClient, error) {
	insertURL, err := buildLogsURL(endpoint)
	if err != nil {
		return nil, err
	}
	if httpClient == nil {
		return nil, errors.New("http client must not be nil")
	}
	if batchSize <= 0 {
		batchSize = defaultLogsBatchSize
	}
	if flushInterval <= 0 {
		flushInterval = defaultLogsFlush
	}
	return &VictoriaLogsClient{
		insertURL:     insertURL,
		hostname:      hostname,
		http:          httpClient,
		batchSize:     batchSize,
		flushInterval: flushInterval,
		queueSize:     defaultLogsQueueSize,
		onError:       onError,
	}, nil
}

// Writer opens a batched writer for one operation and stream.
func (c *VictoriaLogsClient) Writer(operation, stream string) io.WriteCloser {
	qSize := c.queueSize
	if qSize <= 0 {
		qSize = defaultLogsQueueSize
	}
	baseCtx, cancelBase := context.WithCancel(context.Background())
	w := &logStreamWriter{
		client:     c,
		operation:  operation,
		stream:     stream,
		queue:      make(chan [][]byte, qSize),
		baseCtx:    baseCtx,
		cancelBase: cancelBase,
		stopped:    make(chan struct{}),
	}
	go w.runLoop()
	return w
}

func (c *VictoriaLogsClient) requestTimeout() time.Duration {
	if c.http != nil && c.http.Timeout > 0 {
		return c.http.Timeout
	}
	return defaultHTTPTimeout
}

func (c *VictoriaLogsClient) shutdownTimeout() time.Duration {
	if c.closeTimeout > 0 {
		return c.closeTimeout
	}
	t := c.requestTimeout()
	if t < minShutdownTimeout {
		return minShutdownTimeout
	}
	return t
}

type logRecord struct {
	Time      string `json:"_time"`
	Host      string `json:"host"`
	Operation string `json:"operation"`
	Stream    string `json:"stream"`
	Message   string `json:"message"`
}

type logStreamWriter struct {
	client    *VictoriaLogsClient
	operation string
	stream    string

	mu           sync.Mutex
	partial      bytes.Buffer
	batch        [][]byte
	finalBatches [][][]byte
	closed       bool
	dropReported bool

	queue      chan [][]byte
	baseCtx    context.Context
	cancelBase context.CancelFunc
	stopped    chan struct{}

	drainErr  error
	closeOnce sync.Once
	closeErr  error
}

func (w *logStreamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return 0, errors.New("log writer is closed")
	}

	reportDrop := false
	remaining := p
	for len(remaining) > 0 {
		nl := bytes.IndexByte(remaining, '\n')
		if nl >= 0 {
			if w.appendPartialChunksLocked(remaining[:nl]) {
				reportDrop = true
			}
			if w.flushPartialLineLocked() {
				reportDrop = true
			}
			remaining = remaining[nl+1:]
			continue
		}
		if w.appendPartialChunksLocked(remaining) {
			reportDrop = true
		}
		remaining = nil
	}
	w.mu.Unlock()

	if reportDrop {
		w.reportError(errors.New("logs queue is full: dropped log batch"))
	}
	return len(p), nil
}

func (w *logStreamWriter) Close() error {
	w.closeOnce.Do(func() {
		defer w.cancelBase()

		shutdownCtx, cancel := context.WithTimeout(context.Background(), w.client.shutdownTimeout())
		defer cancel()
		stopCancel := context.AfterFunc(shutdownCtx, w.cancelBase)
		defer stopCancel()

		w.mu.Lock()
		w.closed = true
		if rem := strings.TrimRight(w.partial.String(), "\r\n"); rem != "" {
			if encoded, err := w.encodeLine(rem); err == nil {
				w.batch = append(w.batch, encoded)
			}
		}
		w.partial.Reset()
		if len(w.batch) > 0 {
			w.finalBatches = chunkBatches(w.batch, w.client.batchSize)
			w.batch = nil
		}
		close(w.queue)
		w.mu.Unlock()

		<-w.stopped
		w.closeErr = w.drainErr
	})
	return w.closeErr
}

func (w *logStreamWriter) appendPartialChunksLocked(data []byte) bool {
	reportDrop := false
	for len(data) > 0 {
		space := maxLineBytes - w.partial.Len()
		if len(data) < space {
			w.partial.Write(data)
			return reportDrop
		}
		w.partial.Write(data[:space])
		data = data[space:]
		if w.flushPartialLineLocked() {
			reportDrop = true
		}
	}
	return reportDrop
}

func (w *logStreamWriter) flushPartialLineLocked() bool {
	line := strings.TrimRight(w.partial.String(), "\r")
	w.partial.Reset()
	if line == "" {
		return false
	}
	encoded, err := w.encodeLine(line)
	if err != nil {
		return false
	}
	w.batch = append(w.batch, encoded)
	if len(w.batch) < w.client.batchSize {
		return false
	}
	chunk := w.batch
	w.batch = nil
	return w.enqueueLocked(chunk)
}

func (w *logStreamWriter) enqueueLocked(chunk [][]byte) bool {
	select {
	case w.queue <- chunk:
		w.dropReported = false
		return false
	default:
		if !w.dropReported {
			w.dropReported = true
			return true
		}
		return false
	}
}

func (w *logStreamWriter) flushPartialBatchToQueue() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || len(w.batch) == 0 {
		return
	}
	select {
	case w.queue <- w.batch:
		w.batch = nil
		w.dropReported = false
	default:
		// The queue is full. Keep the partial batch until the next flush or Close.
	}
}

func (w *logStreamWriter) isClosed() bool {
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()
	return closed
}

func (w *logStreamWriter) runLoop() {
	defer close(w.stopped)
	ticker := time.NewTicker(w.client.flushInterval)
	defer ticker.Stop()

	var drainErrs []error
	for {
		select {
		case batch, ok := <-w.queue:
			if !ok {
				w.mu.Lock()
				finals := w.finalBatches
				w.finalBatches = nil
				w.mu.Unlock()

				for _, fb := range finals {
					if err := w.baseCtx.Err(); err != nil {
						drainErrs = append(drainErrs, fmt.Errorf("drain logs timed out: %w", err))
						break
					}
					if err := w.postBatch(fb); err != nil {
						drainErrs = append(drainErrs, err)
					}
				}
				w.drainErr = errors.Join(drainErrs...)
				return
			}
			if err := w.baseCtx.Err(); err != nil {
				drainErrs = append(drainErrs, fmt.Errorf("drain logs timed out: %w", err))
				w.drainErr = errors.Join(drainErrs...)
				return
			}
			if err := w.postBatch(batch); err != nil {
				if w.isClosed() {
					drainErrs = append(drainErrs, err)
				} else {
					w.reportError(err)
				}
			}
		case <-ticker.C:
			w.flushPartialBatchToQueue()
		}
	}
}

func (w *logStreamWriter) encodeLine(line string) ([]byte, error) {
	rec := logRecord{
		Time:      time.Now().UTC().Format(time.RFC3339Nano),
		Host:      w.client.hostname,
		Operation: w.operation,
		Stream:    w.stream,
		Message:   line,
	}
	return json.Marshal(rec)
}

func (w *logStreamWriter) reportError(err error) {
	if err != nil && w.client.onError != nil {
		w.client.onError(err)
	}
}

func (w *logStreamWriter) postBatch(lines [][]byte) error {
	var payload bytes.Buffer
	for _, line := range lines {
		payload.Write(line)
		payload.WriteByte('\n')
	}

	ctx, cancel := context.WithTimeout(w.baseCtx, w.client.requestTimeout())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.client.insertURL, &payload)
	if err != nil {
		return fmt.Errorf("create logs request: %w", err)
	}
	req.Header.Set("Content-Type", "application/stream+json")

	resp, err := w.client.http.Do(req)
	if err != nil {
		return fmt.Errorf("post logs batch: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("logs endpoint returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseDrainBytes))
	return nil
}

func chunkBatches(lines [][]byte, maxSize int) [][][]byte {
	if len(lines) == 0 {
		return nil
	}
	if maxSize <= 0 {
		maxSize = defaultLogsBatchSize
	}
	var out [][][]byte
	for len(lines) > 0 {
		n := len(lines)
		if n > maxSize {
			n = maxSize
		}
		out = append(out, lines[:n])
		lines = lines[n:]
	}
	return out
}

func buildLogsURL(base string) (string, error) {
	u, err := validateEndpointURL(base, "logs")
	if err != nil {
		return "", err
	}
	q := u.Query()
	if q.Get("_stream_fields") == "" {
		q.Set("_stream_fields", "host,operation,stream")
	}
	if q.Get("_msg_field") == "" {
		q.Set("_msg_field", "message")
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}
