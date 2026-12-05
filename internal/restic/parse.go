package restic

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Snapshot holds the hostname and timestamp fields from restic snapshot JSON.
type Snapshot struct {
	Hostname string    `json:"hostname"`
	Time     time.Time `json:"time"`
}

type snapshotGroupKey struct {
	Hostname string `json:"hostname"`
}

type rawSnapshotEntry struct {
	Hostname  string            `json:"hostname"`
	Time      time.Time         `json:"time"`
	GroupKey  *snapshotGroupKey `json:"group_key"`
	Snapshots []json.RawMessage `json:"snapshots"`
}

// HostSnapshot stores the newest snapshot timestamp and total snapshot count for one host.
type HostSnapshot struct {
	Hostname string
	Time     time.Time
	Count    int
}

// LockInfo holds lock metadata from restic cat lock JSON.
type LockInfo struct {
	ID        string    `json:"-"`
	Time      time.Time `json:"time"`
	Exclusive bool      `json:"exclusive"`
	Hostname  string    `json:"hostname"`
	Username  string    `json:"username"`
	PID       int       `json:"pid"`
}

// StaleLock pairs a lock with its computed age.
type StaleLock struct {
	Lock LockInfo
	Age  time.Duration
}

// ParseLatestSnapshots decodes flat or grouped snapshot JSON from restic and selects the newest snapshot per host.
// Hosts older than maxAge go to skipped when maxAge is positive.
func ParseLatestSnapshots(raw []byte, now time.Time, maxAge time.Duration) (kept []HostSnapshot, skipped []HostSnapshot, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil, nil
	}

	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, nil, fmt.Errorf("parse restic snapshots JSON: %w", err)
	}
	if len(items) == 0 {
		return nil, nil, nil
	}

	latestByHost := make(map[string]time.Time)
	countByHost := make(map[string]int)
	record := func(host string, ts time.Time) {
		countByHost[host]++
		if prev, ok := latestByHost[host]; !ok || ts.After(prev) {
			latestByHost[host] = ts
		}
	}

	for i, item := range items {
		trimmedItem := bytes.TrimSpace(item)
		if len(trimmedItem) == 0 || bytes.Equal(trimmedItem, []byte("null")) {
			return nil, nil, fmt.Errorf("parse restic snapshots JSON: entry %d is null", i)
		}
		var entry rawSnapshotEntry
		if err := json.Unmarshal(trimmedItem, &entry); err != nil {
			return nil, nil, fmt.Errorf("parse restic snapshots JSON: %w", err)
		}
		if entry.GroupKey != nil || len(entry.Snapshots) > 0 {
			if len(entry.Snapshots) == 0 {
				return nil, nil, fmt.Errorf("parse restic snapshots JSON: group %d has no snapshots", i)
			}
			for j, rawSnap := range entry.Snapshots {
				trimmedSnap := bytes.TrimSpace(rawSnap)
				if len(trimmedSnap) == 0 || bytes.Equal(trimmedSnap, []byte("null")) {
					return nil, nil, fmt.Errorf("parse restic snapshots JSON: group %d snapshot %d is null", i, j)
				}
				var s Snapshot
				if err := json.Unmarshal(trimmedSnap, &s); err != nil {
					return nil, nil, fmt.Errorf("parse restic snapshots JSON: %w", err)
				}
				host := strings.TrimSpace(s.Hostname)
				if host == "" && entry.GroupKey != nil {
					host = strings.TrimSpace(entry.GroupKey.Hostname)
				}
				if host == "" {
					return nil, nil, fmt.Errorf("parse restic snapshots JSON: group %d snapshot %d has no hostname", i, j)
				}
				if s.Time.IsZero() {
					return nil, nil, fmt.Errorf("parse restic snapshots JSON: group %d snapshot %d has no timestamp", i, j)
				}
				record(host, s.Time)
			}
			continue
		}
		host := strings.TrimSpace(entry.Hostname)
		if host == "" {
			return nil, nil, fmt.Errorf("parse restic snapshots JSON: entry %d has no hostname", i)
		}
		if entry.Time.IsZero() {
			return nil, nil, fmt.Errorf("parse restic snapshots JSON: entry %d has no timestamp", i)
		}
		record(host, entry.Time)
	}

	hosts := make([]string, 0, len(latestByHost))
	for h := range latestByHost {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)

	cutoff := now.Add(-maxAge)
	for _, h := range hosts {
		ts := latestByHost[h]
		hs := HostSnapshot{Hostname: h, Time: ts, Count: countByHost[h]}
		if maxAge > 0 && ts.Before(cutoff) {
			skipped = append(skipped, hs)
		} else {
			kept = append(kept, hs)
		}
	}
	return kept, skipped, nil
}

// ParseLockIDs parses hexadecimal lock IDs from restic list locks output.
// It accepts plain lines, JSON lines, or a JSON string array.
func ParseLockIDs(raw []byte) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}

	if trimmed[0] == '[' {
		var rawIDs []*string
		if err := json.Unmarshal(trimmed, &rawIDs); err != nil {
			return nil, fmt.Errorf("parse JSON array of lock IDs: %w", err)
		}
		ids := make([]string, 0, len(rawIDs))
		for i, ptr := range rawIDs {
			if ptr == nil {
				return nil, fmt.Errorf("parse JSON array of lock IDs: entry %d is null", i)
			}
			ids = append(ids, *ptr)
		}
		return validateLockIDs(ids)
	}

	var ids []string
	scanner := bufio.NewScanner(bytes.NewReader(trimmed))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, `"`) {
			var s string
			if err := json.Unmarshal([]byte(line), &s); err != nil {
				return nil, fmt.Errorf("parse JSON line for lock ID %q: %w", line, err)
			}
			line = strings.TrimSpace(s)
		}
		if !isHexID(line) {
			return nil, fmt.Errorf("invalid lock ID %q: lock ID must be hexadecimal", line)
		}
		ids = append(ids, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan lock IDs: %w", err)
	}
	return ids, nil
}

func validateLockIDs(ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if !isHexID(id) {
			return nil, fmt.Errorf("invalid lock ID %q: lock ID must be hexadecimal", raw)
		}
		out = append(out, id)
	}
	return out, nil
}

func isHexID(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

// ParseLockInfo decodes one lock JSON document from restic cat lock.
func ParseLockInfo(id string, raw []byte) (LockInfo, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return LockInfo{}, fmt.Errorf("parse lock %q JSON: empty payload", id)
	}
	var info LockInfo
	if err := json.Unmarshal(trimmed, &info); err != nil {
		return LockInfo{}, fmt.Errorf("parse lock %q JSON: %w", id, err)
	}
	if info.Time.IsZero() {
		return LockInfo{}, fmt.Errorf("parse lock %q JSON: missing lock time", id)
	}
	info.ID = id
	return info, nil
}

// EvaluateStaleLocks returns locks whose age meets or exceeds the configured positive threshold.
func EvaluateStaleLocks(locks []LockInfo, now time.Time, exclusiveMaxAge, sharedMaxAge time.Duration) []StaleLock {
	var stale []StaleLock
	for _, l := range locks {
		if l.Time.IsZero() {
			continue
		}
		threshold := sharedMaxAge
		if l.Exclusive {
			threshold = exclusiveMaxAge
		}
		if threshold <= 0 {
			continue
		}
		age := now.Sub(l.Time)
		if age >= threshold {
			stale = append(stale, StaleLock{Lock: l, Age: age})
		}
	}
	return stale
}

// ParseVersion extracts the version token from restic version output.
// It returns an empty string when no valid version token exists.
func ParseVersion(raw []byte) string {
	line := strings.TrimSpace(string(raw))
	if idx := strings.IndexAny(line, "\r\n"); idx >= 0 {
		line = strings.TrimSpace(line[:idx])
	}
	if line == "" {
		return ""
	}
	fields := strings.Fields(line)
	token := fields[0]
	if len(fields) >= 2 && strings.EqualFold(fields[0], "restic") {
		token = fields[1]
	}
	if !isVersionToken(token) {
		return ""
	}
	return token
}

func isVersionToken(s string) bool {
	if len(s) == 0 {
		return false
	}
	if s[0] >= '0' && s[0] <= '9' {
		return true
	}
	return len(s) >= 2 && s[0] == 'v' && s[1] >= '0' && s[1] <= '9'
}

// LockSummary aggregates active lock counts and oldest lock ages by lock type.
type LockSummary struct {
	SharedCount           int
	ExclusiveCount        int
	OldestSharedAgeSec    float64
	OldestExclusiveAgeSec float64
}

// SummarizeLocks counts shared and exclusive locks and computes the oldest lock age for each type.
func SummarizeLocks(locks []LockInfo, now time.Time) LockSummary {
	var summary LockSummary
	for _, l := range locks {
		ageSec := 0.0
		if !l.Time.IsZero() {
			ageSec = now.Sub(l.Time).Seconds()
			if ageSec < 0 {
				ageSec = 0
			}
		}
		if l.Exclusive {
			summary.ExclusiveCount++
			if ageSec > summary.OldestExclusiveAgeSec {
				summary.OldestExclusiveAgeSec = ageSec
			}
		} else {
			summary.SharedCount++
			if ageSec > summary.OldestSharedAgeSec {
				summary.OldestSharedAgeSec = ageSec
			}
		}
	}
	return summary
}

// BackupSummary stores file and byte statistics from one restic backup summary.
type BackupSummary struct {
	FilesNew     float64
	FilesChanged float64
	FilesTotal   float64
	BytesAdded   float64
	BytesTotal   float64

	hasFiles      bool
	hasBytesAdded bool
	hasBytesTotal bool
}

func (s BackupSummary) valid() bool {
	return s.hasFiles || s.hasBytesAdded || s.hasBytesTotal
}

// ParseBackupSummary extracts backup file and byte statistics from restic backup stdout.
// It supports both human-readable restic summary lines and restic --json summary records.
func ParseBackupSummary(raw []byte) (BackupSummary, bool) {
	var state BackupSummary
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 8*1024), 1024*1024)
	for scanner.Scan() {
		parseBackupSummaryLine(scanner.Text(), &state)
	}
	return state, state.valid()
}

const maxSummaryLineBytes = 8 * 1024

// BackupSummaryObserver forwards stdout writes while incrementally parsing restic backup summary lines.
type BackupSummaryObserver struct {
	mu      sync.Mutex
	w       io.Writer
	lineBuf bytes.Buffer
	tooLong bool
	state   BackupSummary
}

// NewBackupSummaryObserver wraps w so writes pass through unchanged while summary metrics are extracted.
func NewBackupSummaryObserver(w io.Writer) *BackupSummaryObserver {
	if w == nil {
		w = io.Discard
	}
	return &BackupSummaryObserver{w: w}
}

// Write forwards p to the wrapped writer and scans complete lines for restic summary data.
func (o *BackupSummaryObserver) Write(p []byte) (int, error) {
	n, err := o.w.Write(p)
	if n > 0 {
		o.mu.Lock()
		o.consumeLocked(p[:n])
		o.mu.Unlock()
	}
	return n, err
}

// Summary flushes any trailing line and returns the parsed backup statistics when present.
func (o *BackupSummaryObserver) Summary() (BackupSummary, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.tooLong && o.lineBuf.Len() > 0 {
		parseBackupSummaryLine(o.lineBuf.String(), &o.state)
	}
	o.lineBuf.Reset()
	o.tooLong = false
	return o.state, o.state.valid()
}

func (o *BackupSummaryObserver) consumeLocked(data []byte) {
	for len(data) > 0 {
		nl := bytes.IndexByte(data, '\n')
		if nl >= 0 {
			chunk := data[:nl]
			if !o.tooLong {
				if o.lineBuf.Len()+len(chunk) <= maxSummaryLineBytes {
					o.lineBuf.Write(chunk)
					parseBackupSummaryLine(o.lineBuf.String(), &o.state)
				}
			}
			o.lineBuf.Reset()
			o.tooLong = false
			data = data[nl+1:]
			continue
		}
		if !o.tooLong {
			if o.lineBuf.Len()+len(data) > maxSummaryLineBytes {
				o.tooLong = true
				o.lineBuf.Reset()
			} else {
				o.lineBuf.Write(data)
			}
		}
		return
	}
}

type jsonBackupSummary struct {
	MessageType         string  `json:"message_type"`
	FilesNew            float64 `json:"files_new"`
	FilesChanged        float64 `json:"files_changed"`
	FilesUnmodified     float64 `json:"files_unmodified"`
	TotalFilesProcessed float64 `json:"total_files_processed"`
	DataAdded           float64 `json:"data_added"`
	TotalBytesProcessed float64 `json:"total_bytes_processed"`
}

func parseBackupSummaryLine(raw string, dst *BackupSummary) {
	line := strings.TrimSpace(raw)
	if line == "" {
		return
	}
	if strings.HasPrefix(line, "{") {
		var rec jsonBackupSummary
		if err := json.Unmarshal([]byte(line), &rec); err == nil && rec.MessageType == "summary" {
			dst.FilesNew = rec.FilesNew
			dst.FilesChanged = rec.FilesChanged
			if rec.TotalFilesProcessed > 0 {
				dst.FilesTotal = rec.TotalFilesProcessed
			} else {
				dst.FilesTotal = rec.FilesNew + rec.FilesChanged + rec.FilesUnmodified
			}
			dst.BytesAdded = rec.DataAdded
			dst.BytesTotal = rec.TotalBytesProcessed
			dst.hasFiles = true
			dst.hasBytesAdded = true
			dst.hasBytesTotal = true
		}
		return
	}

	// Example: "Files:           3 new,     2 changed,   120 unmodified"
	if rest, ok := strings.CutPrefix(line, "Files:"); ok {
		parts := strings.Split(rest, ",")
		var filesNew, filesChanged, filesUnmodified float64
		var gotNew, gotChanged, gotUnmodified bool
		for _, part := range parts {
			fields := strings.Fields(part)
			if len(fields) != 2 {
				continue
			}
			val, err := strconv.ParseFloat(fields[0], 64)
			if err != nil || val < 0 || math.IsNaN(val) || math.IsInf(val, 0) {
				continue
			}
			switch fields[1] {
			case "new":
				filesNew = val
				gotNew = true
			case "changed":
				filesChanged = val
				gotChanged = true
			case "unmodified":
				filesUnmodified = val
				gotUnmodified = true
			}
		}
		if gotNew && gotChanged && gotUnmodified {
			dst.FilesNew = filesNew
			dst.FilesChanged = filesChanged
			dst.FilesTotal = filesNew + filesChanged + filesUnmodified
			dst.hasFiles = true
		}
		return
	}

	// Example: "Added to the repository: 1.234 MiB (512.000 KiB stored)"
	// Older restic: "Added to the repo: 1.234 MiB"
	for _, prefix := range []string{"Added to the repository:", "Added to the repo:"} {
		if rest, ok := strings.CutPrefix(line, prefix); ok {
			fields := strings.Fields(rest)
			if len(fields) >= 2 {
				if b, ok := parseHumanBytes(fields[0], fields[1]); ok {
					dst.BytesAdded = b
					dst.hasBytesAdded = true
				}
			}
			return
		}
	}

	// Example: "processed 125 files, 45.678 MiB in 0:02"
	if rest, ok := strings.CutPrefix(line, "processed "); ok {
		beforeComma, afterComma, hasComma := strings.Cut(rest, ",")
		if !hasComma {
			return
		}
		leftFields := strings.Fields(beforeComma)
		if len(leftFields) == 2 && (leftFields[1] == "files" || leftFields[1] == "file") {
			if filesTotal, err := strconv.ParseFloat(leftFields[0], 64); err == nil && filesTotal >= 0 && !dst.hasFiles {
				dst.FilesTotal = filesTotal
				dst.hasFiles = true
			}
		}
		rightFields := strings.Fields(afterComma)
		if len(rightFields) >= 2 {
			if b, ok := parseHumanBytes(rightFields[0], rightFields[1]); ok {
				dst.BytesTotal = b
				dst.hasBytesTotal = true
			}
		}
	}
}

func parseHumanBytes(numStr, unit string) (float64, bool) {
	val, err := strconv.ParseFloat(numStr, 64)
	if err != nil || val < 0 || math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, false
	}
	var mult float64
	switch unit {
	case "B":
		mult = 1
	case "KiB":
		mult = 1024
	case "MiB":
		mult = 1024 * 1024
	case "GiB":
		mult = 1024 * 1024 * 1024
	case "TiB":
		mult = 1024 * 1024 * 1024 * 1024
	case "PiB":
		mult = 1024 * 1024 * 1024 * 1024 * 1024
	case "kB", "KB":
		mult = 1e3
	case "MB":
		mult = 1e6
	case "GB":
		mult = 1e9
	case "TB":
		mult = 1e12
	case "PB":
		mult = 1e15
	default:
		return 0, false
	}
	return math.Round(val * mult), true
}
