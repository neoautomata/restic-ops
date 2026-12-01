package restic

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/neoautomata/restic-ops/internal/config"
)

// BackupOptions specifies parameters for one restic backup command.
type BackupOptions struct {
	Targets                []string
	OneFileSystem          bool
	UseVSS                 bool
	ExcludeCaches          bool
	ExcludeCaseInsensitive bool
	Excludes               []string
	ExcludeFiles           []string
	HostOverride           string
	Tags                   []string
}

// ExpandTargets expands target globs, preserves literal paths even when missing, and removes duplicates.
func ExpandTargets(targets []string) ([]string, error) {
	seen := make(map[string]bool)
	var expanded []string
	for _, raw := range targets {
		candidates, empty, _, err := resolveTargetCandidates(raw)
		if empty {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, p := range candidates {
			cleaned := filepath.Clean(p)
			if !seen[cleaned] {
				seen[cleaned] = true
				expanded = append(expanded, cleaned)
			}
		}
	}
	if len(expanded) == 0 {
		return nil, fmt.Errorf("target expansion returned no paths")
	}
	return expanded, nil
}

func hasGlobMeta(s string) bool {
	return strings.ContainsAny(s, "*?[")
}

// BuildGlobalFlags builds repository TLS flags for restic.
// The client passes secrets through environment variables.
func BuildGlobalFlags(repo config.RepositoryConfig) []string {
	var args []string
	if caCert := strings.TrimSpace(repo.CACertFile); caCert != "" {
		args = append(args, "--cacert="+caCert)
	}
	if repo.InsecureTLS {
		args = append(args, "--insecure-tls")
	}
	return args
}

// BuildBackupArgs builds the argument slice for restic backup.
func BuildBackupArgs(opts BackupOptions) []string {
	args := []string{"backup"}
	if opts.OneFileSystem {
		args = append(args, "--one-file-system")
	}
	if opts.UseVSS {
		args = append(args, "--use-fs-snapshot")
	}
	if opts.ExcludeCaches {
		args = append(args, "--exclude-caches")
	}
	if opts.HostOverride != "" {
		args = append(args, "--host="+opts.HostOverride)
	}
	for _, tag := range opts.Tags {
		if tag != "" {
			args = append(args, "--tag="+tag)
		}
	}
	exFileFlag := "--exclude-file="
	exFlag := "--exclude="
	if opts.ExcludeCaseInsensitive {
		exFileFlag = "--iexclude-file="
		exFlag = "--iexclude="
	}
	for _, ef := range opts.ExcludeFiles {
		if ef != "" {
			args = append(args, exFileFlag+ef)
		}
	}
	for _, ex := range opts.Excludes {
		if ex != "" {
			args = append(args, exFlag+ex)
		}
	}
	if len(opts.Targets) > 0 {
		args = append(args, "--")
		args = append(args, opts.Targets...)
	}
	return args
}

// BuildForgetArgs builds the argument slice for restic forget.
func BuildForgetArgs(cfg config.ForgetConfig) []string {
	args := []string{"forget"}
	if cfg.Prune != nil && *cfg.Prune {
		args = append(args, "--prune")
	}
	if cfg.KeepHourly > 0 {
		args = append(args, "--keep-hourly", strconv.Itoa(cfg.KeepHourly))
	}
	if cfg.KeepDaily > 0 {
		args = append(args, "--keep-daily", strconv.Itoa(cfg.KeepDaily))
	}
	if cfg.KeepWeekly > 0 {
		args = append(args, "--keep-weekly", strconv.Itoa(cfg.KeepWeekly))
	}
	if cfg.KeepMonthly > 0 {
		args = append(args, "--keep-monthly", strconv.Itoa(cfg.KeepMonthly))
	}
	if cfg.KeepYearly > 0 {
		args = append(args, "--keep-yearly", strconv.Itoa(cfg.KeepYearly))
	}
	for _, tag := range cfg.KeepTags {
		if tag != "" {
			args = append(args, "--keep-tag="+tag)
		}
	}
	return args
}

// BuildCheckArgs builds the argument slice for restic check.
func BuildCheckArgs(subsetNum, subsetCount int, extra []string) []string {
	args := []string{"check", "--read-data-subset", fmt.Sprintf("%d/%d", subsetNum, subsetCount)}
	args = append(args, extra...)
	return args
}
