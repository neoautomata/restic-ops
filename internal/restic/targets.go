package restic

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// TargetIssue describes a missing, unreadable, unmatched, empty, or unsupported backup target.
type TargetIssue struct {
	Target string
	Reason string
}

func (ti TargetIssue) Error() string {
	return fmt.Sprintf("target %q: %s", ti.Target, ti.Reason)
}

// resolveTargetCandidates checks literal paths with os.Lstat before globbing.
// It preserves leading or trailing spaces when the literal path exists.
func resolveTargetCandidates(raw string) (candidates []string, empty bool, issueReason string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, true, "target path is empty", nil
	}

	if _, statErr := os.Lstat(raw); statErr == nil {
		return []string{raw}, false, "", nil
	}
	if trimmed != raw {
		if _, statErr := os.Lstat(trimmed); statErr == nil {
			return []string{trimmed}, false, "", nil
		}
	}

	if hasGlobMeta(trimmed) {
		matches, globErr := filepath.Glob(trimmed)
		if globErr != nil {
			return nil, false, fmt.Sprintf("invalid glob: %v", globErr), fmt.Errorf("invalid target glob %q: %w", trimmed, globErr)
		}
		if len(matches) == 0 {
			return nil, false, "glob matched no paths", fmt.Errorf("target glob %q matched no paths", trimmed)
		}
		sort.Strings(matches)
		return matches, false, "", nil
	}

	return []string{trimmed}, false, "", nil
}

// InspectTargets expands globs and checks each target for existence, type, and content.
// It returns usable targets in validTargets and records problems in issues.
func InspectTargets(targets []string) (validTargets []string, issues []TargetIssue) {
	seen := make(map[string]bool)

	for _, raw := range targets {
		candidates, empty, reason, err := resolveTargetCandidates(raw)
		if empty {
			issues = append(issues, TargetIssue{Target: raw, Reason: reason})
			continue
		}
		if err != nil {
			issues = append(issues, TargetIssue{Target: strings.TrimSpace(raw), Reason: reason})
			continue
		}

		for _, p := range candidates {
			cleaned := filepath.Clean(p)
			if seen[cleaned] {
				continue
			}
			seen[cleaned] = true

			info, statErr := os.Stat(cleaned)
			if statErr != nil {
				if errors.Is(statErr, os.ErrNotExist) {
					issues = append(issues, TargetIssue{Target: cleaned, Reason: "does not exist"})
				} else {
					issues = append(issues, TargetIssue{Target: cleaned, Reason: fmt.Sprintf("cannot access: %v", statErr)})
				}
				continue
			}

			if info.IsDir() {
				dirEmpty, dirErr := isDirEmpty(cleaned)
				if dirErr != nil {
					if errors.Is(dirErr, os.ErrNotExist) {
						issues = append(issues, TargetIssue{Target: cleaned, Reason: "does not exist"})
					} else {
						issues = append(issues, TargetIssue{Target: cleaned, Reason: fmt.Sprintf("cannot read directory: %v", dirErr)})
					}
					continue
				}
				if dirEmpty {
					issues = append(issues, TargetIssue{Target: cleaned, Reason: "directory is empty"})
				}
				validTargets = append(validTargets, cleaned)
				continue
			}

			if !info.Mode().IsRegular() {
				issues = append(issues, TargetIssue{Target: cleaned, Reason: "not a regular file or directory"})
				continue
			}

			if info.Size() == 0 {
				issues = append(issues, TargetIssue{Target: cleaned, Reason: "file is empty"})
			}
			validTargets = append(validTargets, cleaned)
		}
	}

	return validTargets, issues
}

func isDirEmpty(dir string) (bool, error) {
	f, err := os.Open(dir)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()

	entries, err := f.Readdirnames(1)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		return false, err
	}
	return len(entries) == 0, nil
}
