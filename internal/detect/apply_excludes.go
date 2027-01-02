package detect

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/neoautomata/restic-ops/internal/config"
)

// ApplyExcludesResult summarizes an exclude update applied to config.toml.
type ApplyExcludesResult struct {
	Template string
	Added    []string
	Total    int
	Changed  bool
}

// SortExcludes deduplicates excludes and sorts them alphabetically (case-insensitive with exact tie-break).
func SortExcludes(excludes []string) []string {
	seen := make(map[string]struct{}, len(excludes))
	out := make([]string, 0, len(excludes))
	for _, raw := range excludes {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		li := strings.ToLower(out[i])
		lj := strings.ToLower(out[j])
		if li != lj {
			return li < lj
		}
		return out[i] < out[j]
	})
	return out
}

// MergeAndSortExcludes merges missing starter excludes into cfg.Backup.Excludes and sorts the result alphabetically.
func MergeAndSortExcludes(cfg *config.Config, host Result) (merged []string, added []string, changed bool) {
	if cfg == nil {
		return nil, nil, false
	}
	if len(cfg.Backup.Targets) > 0 && strings.TrimSpace(host.Template) != "" {
		added = missingStarterExcludes(cfg, host)
	}
	combined := make([]string, 0, len(cfg.Backup.Excludes)+len(added))
	combined = append(combined, cfg.Backup.Excludes...)
	combined = append(combined, added...)
	merged = SortExcludes(combined)
	changed = !slices.Equal(cfg.Backup.Excludes, merged)
	return merged, added, changed
}

// ApplySuggestedExcludes merges missing starter excludes, sorts backup.excludes alphabetically,
// validates the rewritten TOML, and atomically replaces configPath when changes are needed.
func ApplySuggestedExcludes(configPath string, cfg *config.Config, host Result) (ApplyExcludesResult, error) {
	if cfg == nil {
		return ApplyExcludesResult{}, errors.New("config is nil")
	}
	cleaned := filepath.Clean(strings.TrimSpace(configPath))
	if cleaned == "" || cleaned == "." {
		return ApplyExcludesResult{}, errors.New("config path must not be empty")
	}

	merged, added, changed := MergeAndSortExcludes(cfg, host)
	res := ApplyExcludesResult{
		Template: host.Template,
		Added:    added,
		Total:    len(merged),
		Changed:  changed,
	}
	if !changed {
		return res, nil
	}

	info, err := os.Lstat(cleaned)
	if err != nil {
		return ApplyExcludesResult{}, fmt.Errorf("stat config %q: %w", cleaned, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return ApplyExcludesResult{}, fmt.Errorf("refuse to rewrite symlinked config %q", cleaned)
	}
	if !info.Mode().IsRegular() {
		return ApplyExcludesResult{}, fmt.Errorf("config %q must be a regular file", cleaned)
	}

	raw, err := os.ReadFile(cleaned)
	if err != nil {
		return ApplyExcludesResult{}, fmt.Errorf("read config %q: %w", cleaned, err)
	}
	updated, err := ReplaceBackupExcludesTOML(raw, merged)
	if err != nil {
		return ApplyExcludesResult{}, fmt.Errorf("update backup.excludes in %q: %w", cleaned, err)
	}

	goos := host.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	if _, err := config.Parse(updated, goos); err != nil {
		return ApplyExcludesResult{}, fmt.Errorf("verify rewritten config %q: %w", cleaned, err)
	}

	if err := writeFileAtomic(cleaned, updated, info.Mode().Perm()); err != nil {
		return ApplyExcludesResult{}, fmt.Errorf("write config %q: %w", cleaned, err)
	}

	cfg.Backup.Excludes = merged
	return res, nil
}

// ReplaceBackupExcludesTOML replaces or inserts the excludes array inside [backup] while preserving other sections and comments.
func ReplaceBackupExcludesTOML(raw []byte, excludes []string) ([]byte, error) {
	newline := "\n"
	if strings.Contains(string(raw), "\r\n") {
		newline = "\r\n"
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	hasTrailingNewline := strings.HasSuffix(text, "\n")
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")

	backupStart := -1
	backupEnd := len(lines)
	for i, line := range lines {
		header, ok := parseTOMLTableHeader(line)
		if !ok {
			continue
		}
		if header == "backup" {
			backupStart = i
			continue
		}
		if backupStart >= 0 {
			backupEnd = i
			break
		}
	}
	if backupStart < 0 {
		return nil, errors.New("[backup] section not found")
	}

	formattedLines := formatExcludesBlockLines(excludes)

	// Locate an existing excludes = [...] assignment inside [backup].
	exStart := -1
	exEnd := -1
	for i := backupStart + 1; i < backupEnd; i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !isExcludesKeyLine(trimmed) {
			continue
		}
		endIdx, err := findTOMLArrayEnd(lines, i, backupEnd)
		if err != nil {
			return nil, err
		}
		exStart = i
		exEnd = endIdx
		break
	}

	var out []string
	if exStart >= 0 {
		out = make([]string, 0, len(lines)-(exEnd-exStart+1)+len(formattedLines))
		out = append(out, lines[:exStart]...)
		out = append(out, formattedLines...)
		out = append(out, lines[exEnd+1:]...)
	} else {
		insertAt := backupEnd
		for insertAt > backupStart+1 && strings.TrimSpace(lines[insertAt-1]) == "" {
			insertAt--
		}
		out = make([]string, 0, len(lines)+len(formattedLines))
		out = append(out, lines[:insertAt]...)
		out = append(out, formattedLines...)
		out = append(out, lines[insertAt:]...)
	}

	joined := strings.Join(out, newline)
	if hasTrailingNewline {
		joined += newline
	}
	return []byte(joined), nil
}

func formatExcludesBlockLines(excludes []string) []string {
	if len(excludes) == 0 {
		return []string{"excludes = []"}
	}
	lines := make([]string, 0, len(excludes)+2)
	lines = append(lines, "excludes = [")
	for _, ex := range excludes {
		lines = append(lines, "  "+formatExcludeTOMLString(ex)+",")
	}
	lines = append(lines, "]")
	return lines
}

func formatExcludeTOMLString(s string) string {
	if strings.Contains(s, `\`) && !strings.Contains(s, "'") && !strings.ContainsAny(s, "\n\r\t") {
		return "'" + s + "'"
	}
	return strconv.Quote(s)
}

func parseTOMLTableHeader(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "[[") {
		return "", false
	}
	closeIdx := strings.IndexByte(trimmed, ']')
	if closeIdx <= 1 {
		return "", false
	}
	rest := strings.TrimSpace(trimmed[closeIdx+1:])
	if rest != "" && !strings.HasPrefix(rest, "#") {
		return "", false
	}
	return strings.TrimSpace(trimmed[1:closeIdx]), true
}

func isExcludesKeyLine(trimmed string) bool {
	if !strings.HasPrefix(trimmed, "excludes") {
		return false
	}
	rest := strings.TrimSpace(trimmed[len("excludes"):])
	return strings.HasPrefix(rest, "=")
}

func findTOMLArrayEnd(lines []string, startIdx, limit int) (int, error) {
	depth := 0
	seenOpen := false
	for i := startIdx; i < limit; i++ {
		line := lines[i]
		inDouble := false
		inSingle := false
		escaped := false
		for j := 0; j < len(line); j++ {
			ch := line[j]
			if inDouble {
				if escaped {
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
					continue
				}
				if ch == '"' {
					inDouble = false
				}
				continue
			}
			if inSingle {
				if ch == '\'' {
					inSingle = false
				}
				continue
			}
			switch ch {
			case '#':
				j = len(line)
			case '"':
				inDouble = true
			case '\'':
				inSingle = true
			case '[':
				depth++
				seenOpen = true
			case ']':
				depth--
				if seenOpen && depth == 0 {
					return i, nil
				}
			}
		}
		if i == startIdx && !seenOpen {
			return -1, fmt.Errorf("line %d: excludes value must start with '['", startIdx+1)
		}
	}
	return -1, fmt.Errorf("line %d: unterminated excludes array", startIdx+1)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".restic-ops-config-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		// Best-effort removal of the temporary file after an error.
		_ = os.Remove(tmpPath)
	}

	if err := tmp.Chmod(perm); err != nil {
		// Ignore close error because Chmod already failed.
		_ = tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		// Ignore close error because Write already failed.
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		// Ignore close error because Sync already failed.
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return err
	}
	return nil
}
