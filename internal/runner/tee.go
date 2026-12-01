package runner

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/neoautomata/restic-ops/internal/telemetry"
)

// StreamOutputs routes stdout and stderr to log files, a log shipper, and optional console writers.
type StreamOutputs struct {
	Stdout io.Writer
	Stderr io.Writer

	outFanOut *fanOutWriter
	errFanOut *fanOutWriter
	closers   []io.Closer
	closeOnce sync.Once
	closeErr  error
}

// NewSyncWriter wraps w with a mutex so concurrent writes serialize safely.
// It returns nil when w is nil.
func NewSyncWriter(w io.Writer) io.Writer {
	if w == nil {
		return nil
	}
	if sw, ok := w.(*syncWriter); ok {
		return sw
	}
	return &syncWriter{w: w}
}

// NewStreamOutputs opens operation log files and attaches optional remote log shipping.
func NewStreamOutputs(logDir, operation string, shipper telemetry.LogShipper, consoleOut, consoleErr io.Writer) (*StreamOutputs, error) {
	if strings.TrimSpace(logDir) == "" {
		return nil, errors.New("log directory is empty")
	}
	safeOp, err := sanitizeOperationName(operation)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(logDir, 0o750); err != nil {
		return nil, fmt.Errorf("create log directory %q: %w", logDir, err)
	}

	outPath := filepath.Join(logDir, safeOp+"_stdout.log")
	errPath := filepath.Join(logDir, safeOp+"_stderr.log")

	outFile, err := openLogFile(outPath)
	if err != nil {
		return nil, fmt.Errorf("open stdout log %q: %w", outPath, err)
	}
	errFile, err := openLogFile(errPath)
	if err != nil {
		// Ignore close error because the stderr open error takes precedence.
		_ = outFile.Close()
		return nil, fmt.Errorf("open stderr log %q: %w", errPath, err)
	}

	outSinks := []sinkTarget{{name: "stdout log file", writer: outFile}}
	errSinks := []sinkTarget{{name: "stderr log file", writer: errFile}}
	closers := []io.Closer{outFile, errFile}

	if shipper != nil {
		if shipOut := shipper.Writer(safeOp, "stdout"); shipOut != nil {
			outSinks = append(outSinks, sinkTarget{name: "stdout log shipper", writer: shipOut})
			closers = append(closers, shipOut)
		}
		if shipErr := shipper.Writer(safeOp, "stderr"); shipErr != nil {
			errSinks = append(errSinks, sinkTarget{name: "stderr log shipper", writer: shipErr})
			closers = append(closers, shipErr)
		}
	}
	if consoleOut != nil {
		outSinks = append(outSinks, sinkTarget{name: "stdout console", writer: consoleOut, isConsole: true})
	}
	if consoleErr != nil {
		errSinks = append(errSinks, sinkTarget{name: "stderr console", writer: consoleErr, isConsole: true})
	}

	outFanOut := &fanOutWriter{sinks: outSinks}
	errFanOut := &fanOutWriter{sinks: errSinks}

	return &StreamOutputs{
		Stdout:    outFanOut,
		Stderr:    errFanOut,
		outFanOut: outFanOut,
		errFanOut: errFanOut,
		closers:   closers,
	}, nil
}

// Close stops writes, flushes log shippers, closes log files, and returns non-console sink errors.
func (s *StreamOutputs) Close() error {
	s.closeOnce.Do(func() {
		var errs []error
		if s.outFanOut != nil {
			errs = append(errs, s.outFanOut.markClosedAndDrainErrors()...)
		}
		if s.errFanOut != nil {
			errs = append(errs, s.errFanOut.markClosedAndDrainErrors()...)
		}
		// Close shippers before local files in reverse registration order.
		for i := len(s.closers) - 1; i >= 0; i-- {
			if err := s.closers[i].Close(); err != nil {
				errs = append(errs, err)
			}
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

type sinkTarget struct {
	name      string
	writer    io.Writer
	isConsole bool
	disabled  bool
	firstErr  error
}

type fanOutWriter struct {
	mu     sync.Mutex
	closed bool
	sinks  []sinkTarget
}

func (f *fanOutWriter) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, errors.New("stream output is closed")
	}

	for i := range f.sinks {
		s := &f.sinks[i]
		if s.disabled {
			continue
		}
		n, err := s.writer.Write(p)
		if err == nil && n != len(p) {
			err = io.ErrShortWrite
		}
		if err != nil {
			if s.isConsole {
				// Disable broken console writers after the first error to skip repeated write errors.
				// Console errors never stop log file or shipper writes.
				s.disabled = true
				continue
			}
			if s.firstErr == nil {
				s.firstErr = fmt.Errorf("write %s: %w", s.name, err)
			}
		}
	}
	return len(p), nil
}

func (f *fanOutWriter) markClosedAndDrainErrors() []error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true

	var errs []error
	for i := range f.sinks {
		if f.sinks[i].firstErr != nil {
			errs = append(errs, f.sinks[i].firstErr)
		}
	}
	return errs
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func sanitizeOperationName(name string) (string, error) {
	if name == "" {
		return "", errors.New("operation name is empty")
	}
	if strings.Trim(name, ".") == "" {
		return "", fmt.Errorf("operation name %q is invalid", name)
	}
	if strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return "", fmt.Errorf("operation name %q must not end with a dot or space", name)
	}
	for _, r := range name {
		valid := (r >= 'a' && r <= 'z') ||
			(r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.'
		if !valid {
			return "", fmt.Errorf("operation name %q contains invalid character %q", name, r)
		}
	}
	base := name
	if idx := strings.IndexByte(base, '.'); idx >= 0 {
		base = base[:idx]
	}
	if isWindowsReservedName(base) {
		return "", fmt.Errorf("operation name %q uses a reserved device name", name)
	}
	return name, nil
}

func isWindowsReservedName(base string) bool {
	switch strings.ToUpper(base) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}
