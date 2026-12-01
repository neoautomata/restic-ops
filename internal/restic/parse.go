package restic

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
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

// HostSnapshot stores the newest snapshot timestamp for one host.
type HostSnapshot struct {
	Hostname string
	Time     time.Time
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
	record := func(host string, ts time.Time) {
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
		hs := HostSnapshot{Hostname: h, Time: ts}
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
