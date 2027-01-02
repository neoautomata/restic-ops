package detect

import (
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/neoautomata/restic-ops/examples"
	"github.com/neoautomata/restic-ops/internal/config"
)

// Suggestion describes one optional configuration improvement for the host.
type Suggestion struct {
	Category string
	Title    string
	Snippet  string
}

// SuggestConfig compares cfg against the current schema and detected host state.
func SuggestConfig(cfg *config.Config, host Result) []Suggestion {
	if cfg == nil {
		return nil
	}
	var out []Suggestion

	// 1. Recommended config keys omitted from config.toml.
	if len(cfg.Backup.Targets) > 0 {
		if !cfg.HasDefinedKey("backup", "expected_max_age") {
			rec := "26h"
			note := "Use \"26h\" for daily servers or \"7d\" for laptops."
			if host.GOOS == "windows" {
				rec = "7d"
			}
			out = append(out, Suggestion{
				Category: "config",
				Title:    fmt.Sprintf("Set backup.expected_max_age (active default: %s). %s", cfg.Backup.ExpectedMaxAge.Duration, note),
				Snippet:  fmt.Sprintf("[backup]\nexpected_max_age = %q", rec),
			})
		}
		if !cfg.HasDefinedKey("backup", "exclude_caches") && !cfg.Backup.ExcludeCaches {
			out = append(out, Suggestion{
				Category: "config",
				Title:    "Enable backup.exclude_caches to skip directories marked with CACHEDIR.TAG.",
				Snippet:  "[backup]\nexclude_caches = true",
			})
		}
	}
	if !cfg.HasDefinedKey("runtime", "network_wait_timeout") {
		out = append(out, Suggestion{
			Category: "config",
			Title:    fmt.Sprintf("Set runtime.network_wait_timeout explicitly (active default: %s).", cfg.Runtime.NetworkWaitTimeout.Duration),
			Snippet:  "[runtime]\nnetwork_wait_timeout = \"5m\"",
		})
	}
	if !cfg.HasDefinedKey("tools", "managed") {
		out = append(out, Suggestion{
			Category: "config",
			Title:    "Consider enabling tools.managed to manage restic, rclone, and mc binaries automatically.",
			Snippet:  "[tools]\nmanaged = true",
		})
	}
	if !cfg.Telemetry.Metrics.Enabled && !cfg.Telemetry.Logs.Enabled {
		out = append(out, Suggestion{
			Category: "config",
			Title:    "Enable telemetry.metrics or telemetry.logs to monitor backup health and detect silent failures.",
			Snippet:  "[telemetry.metrics]\nenabled = true",
		})
	}

	// 2. Non-empty host directories not covered by backup targets or excludes.
	if len(cfg.Backup.Targets) > 0 || len(cfg.Backup.Profiles) > 0 {
		allTargets := collectAllTargets(cfg)
		allExcludes := collectAllExcludes(cfg)
		descMap := candidateDescriptions(host.GOOS)
		for _, candidate := range host.ExistingTargets {
			if isPathCoveredByTargets(candidate, allTargets, host.GOOS) || isPathExcluded(candidate, allExcludes, host.GOOS) {
				continue
			}
			title := fmt.Sprintf("Non-empty directory %q is not in backup.targets.", candidate)
			if desc := descMap[candidate]; desc != "" {
				title = fmt.Sprintf("Non-empty directory %q (%s) is not in backup.targets.", candidate, desc)
			}
			out = append(out, Suggestion{
				Category: "target",
				Title:    title,
				Snippet:  fmt.Sprintf("[backup]\ntargets = [..., %q]", candidate),
			})
		}
	}

	// 3. Detected services without enabled built-in hooks.
	if host.Template == "proxmox" && !cfg.Hooks.Proxmox.Enabled {
		out = append(out, Suggestion{
			Category: "hook",
			Title:    "This host runs Proxmox VE, but hooks.proxmox is disabled.",
			Snippet:  "[hooks.proxmox]\nenabled = true",
		})
	}

	// 4. Security and configuration hygiene.
	if cfg.Repository.InsecureTLS {
		out = append(out, Suggestion{
			Category: "security",
			Title:    "repository.insecure_tls is true. Replace it with ca_cert_file or a valid TLS certificate when possible.",
		})
	}
	if cfg.Repository.AutoUpdate && cfg.Tools.Managed {
		out = append(out, Suggestion{
			Category: "config",
			Title:    "restic-ops ignores repository.auto_update when tools.managed is true. Set repository.auto_update = false.",
			Snippet:  "[repository]\nauto_update = false",
		})
	}

	// 5. Recommended starter excludes missing from backup.excludes and backup.extra_excludes.
	if len(cfg.Backup.Targets) > 0 && strings.TrimSpace(host.Template) != "" {
		if missing := missingStarterExcludes(cfg, host); len(missing) > 0 {
			var snippet strings.Builder
			snippet.WriteString("[backup]\nexcludes = [\n  ...,\n")
			for _, pat := range missing {
				fmt.Fprintf(&snippet, "  %s,\n", strconv.Quote(pat))
			}
			snippet.WriteString("]")
			out = append(out, Suggestion{
				Category: "exclude",
				Title:    fmt.Sprintf("Add %d recommended exclude pattern(s) from starter template %q to backup.excludes.", len(missing), host.Template),
				Snippet:  snippet.String(),
			})
		}
	}

	return out
}

func missingStarterExcludes(cfg *config.Config, host Result) []string {
	tmplData, err := examples.Template(host.Template)
	if err != nil {
		return nil
	}
	recommended, tmplCaseInsensitive, err := config.ExtractStarterExcludes(tmplData)
	if err != nil || len(recommended) == 0 {
		return nil
	}

	caseInsensitive := cfg.Backup.ExcludeCaseInsensitive || tmplCaseInsensitive || host.GOOS == "windows"
	normalize := func(pat string) string {
		p := strings.TrimSpace(pat)
		if host.GOOS == "windows" {
			p = strings.ReplaceAll(p, `\`, "/")
		}
		if caseInsensitive {
			p = strings.ToLower(p)
		}
		return p
	}

	have := make(map[string]struct{})
	for _, pat := range collectAllExcludes(cfg) {
		if norm := normalize(pat); norm != "" {
			have[norm] = struct{}{}
		}
	}

	var missing []string
	for _, pat := range recommended {
		if _, ok := have[normalize(pat)]; !ok {
			missing = append(missing, pat)
		}
	}
	return missing
}

// FormatSuggestions renders suggestions as readable indented text for CLI output.
func FormatSuggestions(suggestions []Suggestion) string {
	if len(suggestions) == 0 {
		return "No configuration suggestions.\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\nSuggestions (%d):\n", len(suggestions))
	for _, s := range suggestions {
		fmt.Fprintf(&b, "  - [%s] %s\n", s.Category, s.Title)
		if strings.TrimSpace(s.Snippet) != "" {
			for _, line := range strings.Split(s.Snippet, "\n") {
				fmt.Fprintf(&b, "      %s\n", line)
			}
		}
	}
	return b.String()
}

func candidateDescriptions(goos string) map[string]string {
	cands := CommonUnixCandidates()
	if goos == "windows" {
		cands = CommonWindowsCandidates()
	}
	out := make(map[string]string, len(cands))
	for _, c := range cands {
		out[c.Path] = c.Description
	}
	return out
}

func collectAllTargets(cfg *config.Config) []string {
	var targets []string
	targets = append(targets, cfg.Backup.Targets...)
	for _, prof := range cfg.Backup.Profiles {
		targets = append(targets, prof.Targets...)
	}
	return targets
}

func collectAllExcludes(cfg *config.Config) []string {
	var excludes []string
	excludes = append(excludes, cfg.Backup.Excludes...)
	excludes = append(excludes, cfg.Backup.ExtraExcludes...)
	return excludes
}

func normalizeCleanPath(p, goos string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	if goos == "windows" {
		trimmed = strings.ReplaceAll(trimmed, `\`, "/")
		trimmed = strings.ToLower(trimmed)
	}
	cleaned := path.Clean(trimmed)
	if cleaned != "/" {
		cleaned = strings.TrimRight(cleaned, "/")
	}
	return cleaned
}

func isPathCoveredByTargets(candidate string, targets []string, goos string) bool {
	nc := normalizeCleanPath(candidate, goos)
	if nc == "" {
		return false
	}
	for _, t := range targets {
		nt := normalizeCleanPath(t, goos)
		if nt == "" {
			continue
		}
		if nt == nc {
			return true
		}
		// Parent directory target covers candidate (e.g. "/opt" covers "/opt/quadlet_data").
		if nt == "/" || strings.HasPrefix(nc, nt+"/") {
			return true
		}
		// Glob target directly under candidate (e.g. "/var/lib/docker/volumes/*_*" covers "/var/lib/docker/volumes").
		if strings.ContainsAny(nt, "*?[") && strings.HasPrefix(nt, nc+"/") {
			return true
		}
	}
	return false
}

func isPathExcluded(candidate string, excludes []string, goos string) bool {
	nc := normalizeCleanPath(candidate, goos)
	if nc == "" {
		return false
	}
	for _, ex := range excludes {
		nex := normalizeCleanPath(ex, goos)
		if nex == "" {
			continue
		}
		if nex == nc || nex == nc+"/**" || nex == nc+"/*" {
			return true
		}
	}
	return false
}
