package restic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

// SnapshotInfo holds metadata for one restic snapshot.
type SnapshotInfo struct {
	ID       string    `json:"id"`
	ShortID  string    `json:"short_id"`
	Hostname string    `json:"hostname"`
	Time     time.Time `json:"time"`
	Paths    []string  `json:"paths,omitempty"`
	Tags     []string  `json:"tags,omitempty"`
}

// StatsSummary holds decoded output from restic stats --json.
type StatsSummary struct {
	TotalSize             uint64 `json:"total_size"`
	TotalUncompressedSize uint64 `json:"total_uncompressed_size,omitempty"`
	TotalFileCount        uint64 `json:"total_file_count"`
	SnapshotsCount        int    `json:"snapshots_count"`
}

// LSNode holds one node entry streamed from restic ls --json.
type LSNode struct {
	StructType string `json:"struct_type"`
	Type       string `json:"type"`
	Path       string `json:"path"`
	Size       uint64 `json:"size"`
}

type rawSnapshotFull struct {
	ID        string            `json:"id"`
	ShortID   string            `json:"short_id"`
	Hostname  string            `json:"hostname"`
	Time      time.Time         `json:"time"`
	Paths     []string          `json:"paths"`
	Tags      []string          `json:"tags"`
	GroupKey  *snapshotGroupKey `json:"group_key"`
	Snapshots []json.RawMessage `json:"snapshots"`
}

// ParseSnapshots decodes flat or grouped JSON from restic snapshots --json.
func ParseSnapshots(raw []byte) ([]SnapshotInfo, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}

	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, fmt.Errorf("parse restic snapshots JSON: %w", err)
	}
	if len(items) == 0 {
		return nil, nil
	}

	var out []SnapshotInfo
	decodeOne := func(rawSnap []byte, fallbackHost string) (SnapshotInfo, error) {
		var s SnapshotInfo
		if err := json.Unmarshal(rawSnap, &s); err != nil {
			return SnapshotInfo{}, fmt.Errorf("parse restic snapshot JSON: %w", err)
		}
		s.ID = strings.TrimSpace(s.ID)
		s.ShortID = strings.TrimSpace(s.ShortID)
		if s.ShortID == "" && s.ID != "" {
			if len(s.ID) > 8 {
				s.ShortID = s.ID[:8]
			} else {
				s.ShortID = s.ID
			}
		}
		if s.ID == "" {
			s.ID = s.ShortID
		}
		s.Hostname = strings.TrimSpace(s.Hostname)
		if s.Hostname == "" {
			s.Hostname = strings.TrimSpace(fallbackHost)
		}
		if s.Hostname == "" {
			return SnapshotInfo{}, errors.New("parse restic snapshot JSON: missing hostname")
		}
		if s.ID == "" {
			return SnapshotInfo{}, errors.New("parse restic snapshot JSON: missing snapshot ID")
		}
		if s.Time.IsZero() {
			return SnapshotInfo{}, errors.New("parse restic snapshot JSON: missing timestamp")
		}
		return s, nil
	}

	for i, item := range items {
		trimmedItem := bytes.TrimSpace(item)
		if len(trimmedItem) == 0 || bytes.Equal(trimmedItem, []byte("null")) {
			return nil, fmt.Errorf("parse restic snapshots JSON: entry %d is null", i)
		}
		var entry rawSnapshotFull
		if err := json.Unmarshal(trimmedItem, &entry); err != nil {
			return nil, fmt.Errorf("parse restic snapshots JSON: %w", err)
		}
		if entry.GroupKey != nil || len(entry.Snapshots) > 0 {
			fallbackHost := ""
			if entry.GroupKey != nil {
				fallbackHost = entry.GroupKey.Hostname
			}
			for _, rawSnap := range entry.Snapshots {
				s, err := decodeOne(rawSnap, fallbackHost)
				if err != nil {
					return nil, err
				}
				out = append(out, s)
			}
			continue
		}
		s, err := decodeOne(trimmedItem, "")
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// ParseStats decodes JSON output from restic stats --json.
func ParseStats(raw []byte) (StatsSummary, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return StatsSummary{}, errors.New("parse restic stats JSON: output is empty")
	}
	var summary StatsSummary
	if err := json.Unmarshal(trimmed, &summary); err != nil {
		return StatsSummary{}, fmt.Errorf("parse restic stats JSON: %w", err)
	}
	return summary, nil
}

// Snapshots lists snapshots from the repository, optionally filtered by hosts.
func (c *Client) Snapshots(ctx context.Context, hosts []string, stderr io.Writer) ([]SnapshotInfo, error) {
	args := []string{"--json", "snapshots"}
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if h != "" {
			args = append(args, "--host", h)
		}
	}
	out, code, err := c.Capture(ctx, args, stderr)
	if err != nil {
		return nil, fmt.Errorf("list restic snapshots: %w", err)
	}
	if code != 0 {
		return nil, fmt.Errorf("list restic snapshots: restic exited with code %d", code)
	}
	return ParseSnapshots(out)
}

// Stats runs restic stats --json for the requested mode, optional host, and optional snapshot ID.
// Restic rejects --host when an explicit snapshot ID (other than "latest") is given, so --host is omitted in that case.
func (c *Client) Stats(ctx context.Context, mode, host, snapshotID string, stderr io.Writer) (StatsSummary, error) {
	args := []string{"--json", "stats", "--mode", mode}
	snap := strings.TrimSpace(snapshotID)
	h := strings.TrimSpace(host)
	if h != "" && (snap == "" || snap == "latest") {
		args = append(args, "--host", h)
	}
	if snap != "" {
		args = append(args, snap)
	}
	out, code, err := c.Capture(ctx, args, stderr)
	if err != nil {
		return StatsSummary{}, fmt.Errorf("run restic stats (%s): %w", mode, err)
	}
	if code != 0 {
		return StatsSummary{}, fmt.Errorf("run restic stats (%s): restic exited with code %d", mode, code)
	}
	return ParseStats(out)
}

// StreamLS runs restic ls --json for snapshotID and invokes onNode for each node entry without buffering all output.
func (c *Client) StreamLS(ctx context.Context, snapshotID string, stderr io.Writer, onNode func(LSNode) error) error {
	snap := strings.TrimSpace(snapshotID)
	if snap == "" {
		return errors.New("stream restic ls: snapshot ID must not be empty")
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	lw := &lsLineWriter{
		onNode: onNode,
		cancel: cancel,
	}
	code, err := c.Run(runCtx, []string{"--json", "ls", "--", snap}, nil, lw, stderr)
	if lw.err != nil {
		return lw.err
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			return fmt.Errorf("run restic ls for %s: %w", snap, ctxErr)
		}
		return fmt.Errorf("run restic ls for %s: %w", snap, err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("run restic ls for %s: %w", snap, ctxErr)
	}
	if code != 0 {
		return fmt.Errorf("run restic ls for %s: restic exited with code %d", snap, code)
	}
	if flushErr := lw.Flush(); flushErr != nil {
		return flushErr
	}
	return nil
}

type lsLineWriter struct {
	buf    bytes.Buffer
	onNode func(LSNode) error
	cancel context.CancelFunc
	err    error
}

func (w *lsLineWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return len(p), nil
	}
	w.buf.Write(p)
	for {
		data := w.buf.Bytes()
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			break
		}
		line := bytes.TrimSpace(data[:idx])
		w.buf.Next(idx + 1)
		if len(line) == 0 {
			continue
		}
		if err := w.handleLine(line); err != nil {
			w.err = err
			if w.cancel != nil {
				w.cancel()
			}
			break
		}
	}
	return len(p), nil
}

func (w *lsLineWriter) Flush() error {
	if w.err != nil {
		return w.err
	}
	line := bytes.TrimSpace(w.buf.Bytes())
	w.buf.Reset()
	if len(line) == 0 {
		return nil
	}
	return w.handleLine(line)
}

func (w *lsLineWriter) handleLine(line []byte) error {
	var node LSNode
	if err := json.Unmarshal(line, &node); err != nil {
		return fmt.Errorf("parse restic ls JSON line: %w", err)
	}
	if node.StructType != "" && node.StructType != "node" {
		return nil
	}
	if node.Path == "" {
		return nil
	}
	if w.onNode != nil {
		return w.onNode(node)
	}
	return nil
}

// ParseByteSize parses a non-negative byte size string such as "1GiB", "500MB", "2G", or "1048576".
func ParseByteSize(raw string) (uint64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("byte size must not be empty")
	}

	splitIdx := 0
	for splitIdx < len(s) {
		ch := s[splitIdx]
		if (ch >= '0' && ch <= '9') || ch == '.' {
			splitIdx++
			continue
		}
		break
	}
	if splitIdx == 0 {
		return 0, fmt.Errorf("invalid byte size %q", raw)
	}

	numStr := s[:splitIdx]
	unitStr := strings.ToLower(strings.TrimSpace(s[splitIdx:]))

	val, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
		return 0, fmt.Errorf("invalid byte size %q", raw)
	}

	var mult float64
	switch unitStr {
	case "", "b":
		mult = 1
	case "k", "kb":
		mult = 1e3
	case "m", "mb":
		mult = 1e6
	case "g", "gb":
		mult = 1e9
	case "t", "tb":
		mult = 1e12
	case "p", "pb":
		mult = 1e15
	case "ki", "kib":
		mult = 1024
	case "mi", "mib":
		mult = 1024 * 1024
	case "gi", "gib":
		mult = 1024 * 1024 * 1024
	case "ti", "tib":
		mult = 1024 * 1024 * 1024 * 1024
	case "pi", "pib":
		mult = 1024 * 1024 * 1024 * 1024 * 1024
	default:
		return 0, fmt.Errorf("unknown byte size unit %q in %q", unitStr, raw)
	}

	bytesVal := val * mult
	rounded := math.Round(bytesVal)
	if math.IsNaN(rounded) || math.IsInf(rounded, 0) || rounded >= math.Ldexp(1, 64) {
		return 0, fmt.Errorf("byte size %q exceeds maximum uint64", raw)
	}
	return uint64(rounded), nil
}

// FormatBytes formats a byte count using binary IEC units.
func FormatBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	div := uint64(unit)
	exp := 0
	for v := n / unit; v >= unit && exp < len(units)-1; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %s", float64(n)/float64(div), units[exp])
}

// DirPrefix returns the parent directory prefix of filePath truncated to depth segments.
func DirPrefix(filePath string, depth int) string {
	if depth < 1 {
		depth = 1
	}
	normalized := strings.ReplaceAll(strings.TrimSpace(filePath), "\\", "/")
	if normalized == "" || normalized == "/" {
		return "/"
	}
	hasLeadingSlash := strings.HasPrefix(normalized, "/")
	parts := strings.Split(normalized, "/")
	clean := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			clean = append(clean, p)
		}
	}
	if len(clean) <= 1 {
		if hasLeadingSlash {
			return "/"
		}
		return "."
	}
	dirParts := clean[:len(clean)-1]
	if len(dirParts) > depth {
		dirParts = dirParts[:depth]
	}
	joined := strings.Join(dirParts, "/")
	if hasLeadingSlash {
		return "/" + joined
	}
	return joined
}
