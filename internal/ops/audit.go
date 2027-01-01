package ops

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/neoautomata/restic-ops/internal/restic"
)

const (
	// DefaultAuditMinFileSize is the default threshold for audit large-files (1 GiB).
	DefaultAuditMinFileSize uint64 = 1024 * 1024 * 1024
	// DefaultAuditDirDepth is the default path depth for audit usage --by-dir.
	DefaultAuditDirDepth = 2
	// DefaultAuditDirTop is the default number of directories shown by audit usage --by-dir.
	DefaultAuditDirTop = 20
	// DefaultAuditLargeFilesTop is the default maximum number of files shown by audit large-files.
	DefaultAuditLargeFilesTop = 50
)

// AuditUsageOptions controls repository space auditing.
type AuditUsageOptions struct {
	Hosts        []string
	ByDir        bool
	Depth        int
	Top          int
	AllSnapshots bool
}

// HostUsageReport summarizes repository usage for one host.
type HostUsageReport struct {
	Hostname             string    `json:"hostname"`
	SnapshotCount        int       `json:"snapshot_count"`
	RawBytes             uint64    `json:"raw_bytes"`
	RawUncompressedBytes uint64    `json:"raw_uncompressed_bytes,omitempty"`
	LatestRestoreBytes   uint64    `json:"latest_restore_bytes"`
	LatestSnapshotID     string    `json:"latest_snapshot_id"`
	OldestSnapshotTime   time.Time `json:"oldest_snapshot_time"`
	NewestSnapshotTime   time.Time `json:"newest_snapshot_time"`
}

// DirUsageEntry summarizes logical file bytes under one directory prefix for a host.
type DirUsageEntry struct {
	Hostname  string `json:"hostname"`
	Directory string `json:"directory"`
	Bytes     uint64 `json:"bytes"`
	FileCount uint64 `json:"file_count"`
}

// AuditUsageReport contains repository-wide and per-host usage summaries.
type AuditUsageReport struct {
	RepoTotalRawBytes             uint64            `json:"repo_total_raw_bytes"`
	RepoTotalRawUncompressedBytes uint64            `json:"repo_total_raw_uncompressed_bytes,omitempty"`
	RepoTotalSnapshots            int               `json:"repo_total_snapshots"`
	Hosts                         []HostUsageReport `json:"hosts"`
	Directories                   []DirUsageEntry   `json:"directories,omitempty"`
	DirDepth                      int               `json:"dir_depth,omitempty"`
	AllSnapshots                  bool              `json:"all_snapshots,omitempty"`
}

// AuditLargeFilesOptions controls large-file discovery across snapshots.
type AuditLargeFilesOptions struct {
	Hosts        []string
	MinSize      uint64
	Top          int
	AllSnapshots bool
}

// LargeFileEntry describes one deduplicated large file discovered in snapshots.
type LargeFileEntry struct {
	Hostname         string    `json:"hostname"`
	Path             string    `json:"path"`
	Size             uint64    `json:"size"`
	SnapshotCount    int       `json:"snapshot_count"`
	NewestSnapshotID string    `json:"newest_snapshot_id"`
	NewestTime       time.Time `json:"newest_time"`
	OldestTime       time.Time `json:"oldest_time"`
}

// AuditLargeFilesReport contains large files matched across selected snapshots.
type AuditLargeFilesReport struct {
	MinSizeBytes     uint64           `json:"min_size_bytes"`
	AllSnapshots     bool             `json:"all_snapshots"`
	SnapshotsScanned int              `json:"snapshots_scanned"`
	TotalMatches     int              `json:"total_matches"`
	Files            []LargeFileEntry `json:"files"`
}

// AuditUsage inspects per-host repository storage and optional per-directory logical usage.
func (s *Service) AuditUsage(ctx context.Context, opts AuditUsageOptions) (*AuditUsageReport, error) {
	if err := s.ensureManagedRestic(ctx, "audit", s.consoleErr, s.consoleErr); err != nil {
		return nil, err
	}

	depth := opts.Depth
	if opts.ByDir && depth <= 0 {
		depth = DefaultAuditDirDepth
	}
	top := opts.Top
	if opts.ByDir && top < 0 {
		top = DefaultAuditDirTop
	}

	snaps, err := s.restic.Snapshots(ctx, opts.Hosts, s.consoleErr)
	if err != nil {
		return nil, err
	}

	report := &AuditUsageReport{
		AllSnapshots: opts.AllSnapshots,
	}
	if opts.ByDir {
		report.DirDepth = depth
	}

	if len(snaps) == 0 {
		return report, nil
	}

	repoStats, err := s.restic.Stats(ctx, "raw-data", "", "", s.consoleErr)
	if err != nil {
		return nil, err
	}
	report.RepoTotalRawBytes = repoStats.TotalSize
	report.RepoTotalRawUncompressedBytes = repoStats.TotalUncompressedSize
	report.RepoTotalSnapshots = repoStats.SnapshotsCount

	byHost := groupSnapshotsByHost(snaps)
	hosts := make([]string, 0, len(byHost))
	for h := range byHost {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)

	report.Hosts = make([]HostUsageReport, 0, len(hosts))
	for _, host := range hosts {
		hostSnaps := byHost[host]
		oldest := hostSnaps[0]
		newest := hostSnaps[len(hostSnaps)-1]

		rawStats, err := s.restic.Stats(ctx, "raw-data", host, "", s.consoleErr)
		if err != nil {
			return nil, fmt.Errorf("stats raw-data for host %q: %w", host, err)
		}
		restoreStats, err := s.restic.Stats(ctx, "restore-size", host, newest.ID, s.consoleErr)
		if err != nil {
			return nil, fmt.Errorf("stats restore-size for host %q: %w", host, err)
		}

		report.Hosts = append(report.Hosts, HostUsageReport{
			Hostname:             host,
			SnapshotCount:        len(hostSnaps),
			RawBytes:             rawStats.TotalSize,
			RawUncompressedBytes: rawStats.TotalUncompressedSize,
			LatestRestoreBytes:   restoreStats.TotalSize,
			LatestSnapshotID:     newest.ShortID,
			OldestSnapshotTime:   oldest.Time,
			NewestSnapshotTime:   newest.Time,
		})
	}

	sort.Slice(report.Hosts, func(i, j int) bool {
		if report.Hosts[i].RawBytes != report.Hosts[j].RawBytes {
			return report.Hosts[i].RawBytes > report.Hosts[j].RawBytes
		}
		return report.Hosts[i].Hostname < report.Hosts[j].Hostname
	})

	if opts.ByDir {
		dirs, err := s.collectDirUsage(ctx, byHost, hosts, depth, top, opts.AllSnapshots)
		if err != nil {
			return nil, err
		}
		report.Directories = dirs
	}

	return report, nil
}

func (s *Service) collectDirUsage(
	ctx context.Context,
	byHost map[string][]restic.SnapshotInfo,
	hosts []string,
	depth int,
	top int,
	allSnapshots bool,
) ([]DirUsageEntry, error) {
	type dirAcc struct {
		bytes uint64
		count uint64
	}
	var allDirs []DirUsageEntry
	for _, host := range hosts {
		hostSnaps := byHost[host]
		dirTotals := make(map[string]*dirAcc)
		addToDir := func(path string, size uint64) {
			prefix := restic.DirPrefix(path, depth)
			acc, ok := dirTotals[prefix]
			if !ok {
				acc = &dirAcc{}
				dirTotals[prefix] = acc
			}
			acc.bytes += size
			acc.count++
		}

		if allSnapshots {
			// Keep the maximum observed size per file path across snapshots for this host
			// so unchanged files across multiple snapshots are not counted multiple times.
			fileMax := make(map[string]uint64)
			for _, snap := range hostSnaps {
				if err := s.restic.StreamLS(ctx, snap.ID, s.consoleErr, func(node restic.LSNode) error {
					if node.Type != "file" {
						return nil
					}
					if prev, ok := fileMax[node.Path]; !ok || node.Size > prev {
						fileMax[node.Path] = node.Size
					}
					return nil
				}); err != nil {
					return nil, fmt.Errorf("scan snapshot %s for host %q: %w", snap.ShortID, host, err)
				}
			}
			for path, size := range fileMax {
				addToDir(path, size)
			}
		} else {
			latest := hostSnaps[len(hostSnaps)-1]
			if err := s.restic.StreamLS(ctx, latest.ID, s.consoleErr, func(node restic.LSNode) error {
				if node.Type != "file" {
					return nil
				}
				addToDir(node.Path, node.Size)
				return nil
			}); err != nil {
				return nil, fmt.Errorf("scan snapshot %s for host %q: %w", latest.ShortID, host, err)
			}
		}

		for dir, acc := range dirTotals {
			allDirs = append(allDirs, DirUsageEntry{
				Hostname:  host,
				Directory: dir,
				Bytes:     acc.bytes,
				FileCount: acc.count,
			})
		}
	}

	sort.Slice(allDirs, func(i, j int) bool {
		if allDirs[i].Bytes != allDirs[j].Bytes {
			return allDirs[i].Bytes > allDirs[j].Bytes
		}
		if allDirs[i].Hostname != allDirs[j].Hostname {
			return allDirs[i].Hostname < allDirs[j].Hostname
		}
		return allDirs[i].Directory < allDirs[j].Directory
	})
	if top > 0 && len(allDirs) > top {
		allDirs = allDirs[:top]
	}
	return allDirs, nil
}

// AuditLargeFiles scans selected snapshots and returns files at or above opts.MinSize.
func (s *Service) AuditLargeFiles(ctx context.Context, opts AuditLargeFilesOptions) (*AuditLargeFilesReport, error) {
	if err := s.ensureManagedRestic(ctx, "audit", s.consoleErr, s.consoleErr); err != nil {
		return nil, err
	}

	snaps, err := s.restic.Snapshots(ctx, opts.Hosts, s.consoleErr)
	if err != nil {
		return nil, err
	}

	report := &AuditLargeFilesReport{
		MinSizeBytes: opts.MinSize,
		AllSnapshots: opts.AllSnapshots,
	}
	if len(snaps) == 0 {
		return report, nil
	}

	byHost := groupSnapshotsByHost(snaps)
	hosts := make([]string, 0, len(byHost))
	for h := range byHost {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)

	type fileKey struct {
		host string
		path string
		size uint64
	}
	seen := make(map[fileKey]*LargeFileEntry)

	for _, host := range hosts {
		hostSnaps := byHost[host]
		selected := hostSnaps[len(hostSnaps)-1:]
		if opts.AllSnapshots {
			selected = hostSnaps
		}
		for _, snap := range selected {
			report.SnapshotsScanned++
			if err := s.restic.StreamLS(ctx, snap.ID, s.consoleErr, func(node restic.LSNode) error {
				if node.Type != "file" || node.Size < opts.MinSize {
					return nil
				}
				key := fileKey{host: host, path: node.Path, size: node.Size}
				entry, ok := seen[key]
				if !ok {
					seen[key] = &LargeFileEntry{
						Hostname:         host,
						Path:             node.Path,
						Size:             node.Size,
						SnapshotCount:    1,
						NewestSnapshotID: snap.ShortID,
						NewestTime:       snap.Time,
						OldestTime:       snap.Time,
					}
					return nil
				}
				entry.SnapshotCount++
				if snap.Time.After(entry.NewestTime) {
					entry.NewestTime = snap.Time
					entry.NewestSnapshotID = snap.ShortID
				}
				if snap.Time.Before(entry.OldestTime) {
					entry.OldestTime = snap.Time
				}
				return nil
			}); err != nil {
				return nil, fmt.Errorf("scan snapshot %s for host %q: %w", snap.ShortID, host, err)
			}
		}
	}

	files := make([]LargeFileEntry, 0, len(seen))
	for _, entry := range seen {
		files = append(files, *entry)
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].Size != files[j].Size {
			return files[i].Size > files[j].Size
		}
		if files[i].Hostname != files[j].Hostname {
			return files[i].Hostname < files[j].Hostname
		}
		return files[i].Path < files[j].Path
	})

	report.TotalMatches = len(files)
	if opts.Top > 0 && len(files) > opts.Top {
		files = files[:opts.Top]
	}
	report.Files = files
	return report, nil
}

func groupSnapshotsByHost(snaps []restic.SnapshotInfo) map[string][]restic.SnapshotInfo {
	byHost := make(map[string][]restic.SnapshotInfo)
	for _, snap := range snaps {
		host := strings.TrimSpace(snap.Hostname)
		if host == "" {
			continue
		}
		byHost[host] = append(byHost[host], snap)
	}
	for host := range byHost {
		list := byHost[host]
		sort.Slice(list, func(i, j int) bool {
			if !list[i].Time.Equal(list[j].Time) {
				return list[i].Time.Before(list[j].Time)
			}
			return list[i].ID < list[j].ID
		})
		byHost[host] = list
	}
	return byHost
}
