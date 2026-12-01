package detect

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"runtime"
	"strconv"
	"strings"

	"github.com/neoautomata/restic-ops/examples"
)

const (
	defaultUnixConfigDir    = "/etc/restic"
	defaultWindowsConfigDir = `C:\restic`
)

// CandidateDir pairs a backup directory path with a short description.
type CandidateDir struct {
	Path        string
	Description string
}

// Probe abstracts host checks for deterministic unit tests.
type Probe struct {
	GOOS     string
	Stat     func(string) (os.FileInfo, error)
	ReadDir  func(string) ([]os.DirEntry, error)
	LookPath func(string) (string, error)
}

// DefaultProbe returns a Probe for the local operating system.
func DefaultProbe() Probe {
	return Probe{
		GOOS:     runtime.GOOS,
		Stat:     os.Stat,
		ReadDir:  readDirAtMostOne,
		LookPath: exec.LookPath,
	}
}

// Result holds the detected host template, targets, and binary paths.
type Result struct {
	GOOS                 string
	Template             string
	Reason               string
	ExistingTargets      []string
	MissingCandidates    []CandidateDir
	UnreadableCandidates []CandidateDir
	EmptyExistingDirs    []string
	DetectedBinaries     map[string]string
}

// RenderOptions configures starter template rendering.
type RenderOptions struct {
	TemplateOverride string
	ConfigDir        string
}

type pathState int

const (
	pathMissing pathState = iota
	pathEmpty
	pathNonEmpty
	pathUnreadable
)

// CommonUnixCandidates lists Unix directories that host backups commonly include.
func CommonUnixCandidates() []CandidateDir {
	return []CandidateDir{
		{Path: "/etc", Description: "System and service configuration files"},
		{Path: "/home", Description: "User home directories"},
		{Path: "/root", Description: "Root user home directory and admin scripts"},
		{Path: "/usr/local", Description: "Locally installed scripts and binaries"},
		{Path: "/var/local", Description: "Local application data and backup staging dumps"},
		{Path: "/var/spool/cron", Description: "Cron and anacron schedules"},
		{Path: "/var/backups", Description: "OS package and database backup archives"},
		{Path: "/opt", Description: "Optional third-party application data"},
		{Path: "/srv", Description: "Site-specific service data (web, repositories, files)"},
		{Path: "/var/www", Description: "Web server document roots"},
		{Path: "/var/mail", Description: "Local mail spools"},
		{Path: "/var/docker", Description: "Docker compose stacks and data"},
		{Path: "/var/lib/docker/volumes", Description: "Docker named volumes"},
		{Path: "/var/lib/containers/storage/volumes", Description: "Podman named volumes"},
		{Path: "/var/lib/pve", Description: "Proxmox VE runtime state"},
		{Path: "/var/lib/pve-cluster", Description: "Proxmox VE cluster database"},
		{Path: "/var/lib/pve-firewall", Description: "Proxmox VE firewall rules"},
		{Path: "/var/lib/pve-manager", Description: "Proxmox VE manager state"},
	}
}

// CommonWindowsCandidates lists Windows paths that host backups commonly include.
func CommonWindowsCandidates() []CandidateDir {
	return []CandidateDir{
		{Path: `C:\Users`, Description: "User profiles (Documents, Desktop, AppData\\Roaming)"},
		{Path: `C:\restic\config.toml`, Description: "Restic-ops host configuration"},
		{Path: `C:\Data`, Description: "Custom local data directory"},
		{Path: `C:\Projects`, Description: "Local project files"},
		{Path: `C:\inetpub`, Description: "IIS web server files"},
	}
}

// Inspect checks the host to select a template, find existing targets, and locate binaries.
func Inspect(p Probe) Result {
	if p.GOOS == "" {
		p.GOOS = runtime.GOOS
	}
	if p.Stat == nil {
		p.Stat = os.Stat
	}
	if p.ReadDir == nil {
		p.ReadDir = readDirAtMostOne
	}
	if p.LookPath == nil {
		p.LookPath = exec.LookPath
	}

	res := Result{
		GOOS:             p.GOOS,
		DetectedBinaries: make(map[string]string),
	}

	for _, tool := range []string{"restic", "sqlite3", "qm", "podman", "rclone", "mc"} {
		if found, err := p.LookPath(tool); err == nil && found != "" {
			res.DetectedBinaries[tool] = found
		}
	}

	res.Template, res.Reason = detectTemplate(p, res.DetectedBinaries)

	candidates := CommonUnixCandidates()
	if p.GOOS == "windows" {
		candidates = CommonWindowsCandidates()
	}

	keepEmptyVarLocal := res.Template == "proxmox" || res.Template == "server"
	for _, c := range candidates {
		switch inspectPathState(p, c.Path) {
		case pathNonEmpty:
			res.ExistingTargets = append(res.ExistingTargets, c.Path)
		case pathUnreadable:
			res.ExistingTargets = append(res.ExistingTargets, c.Path)
			res.UnreadableCandidates = append(res.UnreadableCandidates, c)
		case pathEmpty:
			res.EmptyExistingDirs = append(res.EmptyExistingDirs, c.Path)
			if keepEmptyVarLocal && c.Path == "/var/local" {
				res.ExistingTargets = append(res.ExistingTargets, c.Path)
			} else {
				res.MissingCandidates = append(res.MissingCandidates, c)
			}
		default:
			res.MissingCandidates = append(res.MissingCandidates, c)
		}
	}

	return res
}

func detectTemplate(p Probe, bins map[string]string) (string, string) {
	if p.GOOS == "windows" {
		return "windows", "detected Windows operating system"
	}

	if pathExists(p, "/var/lib/pve-cluster/config.db") || pathExists(p, "/usr/sbin/qm") || bins["qm"] != "" {
		return "proxmox", "detected Proxmox VE (/var/lib/pve-cluster or qm)"
	}

	if pathExists(p, "/etc/truenas-release") ||
		pathExists(p, "/etc/truenas") ||
		pathExists(p, "/usr/local/bin/midclt") ||
		pathExists(p, "/mnt/nas/s3") ||
		(bins["rclone"] != "" && bins["mc"] != "") {
		return "server", "detected backup server environment"
	}

	if pathExists(p, "/opt/quadlet_data") ||
		pathExists(p, "/var/docker") ||
		pathExists(p, "/var/lib/docker") ||
		pathExists(p, "/var/lib/docker/volumes") ||
		bins["podman"] != "" {
		return "services", "detected container/services host (Podman or Docker)"
	}

	return "client", "default client template for Linux"
}

// RenderConfig renders the selected template with auto-detected targets and binaries.
func RenderConfig(templateOverride string, res Result) ([]byte, error) {
	return RenderConfigWithOptions(res, RenderOptions{TemplateOverride: templateOverride})
}

// RenderConfigWithOptions renders the selected template using opts and host inspection results.
func RenderConfigWithOptions(res Result, opts RenderOptions) ([]byte, error) {
	tmplName := res.Template
	reason := res.Reason
	if opts.TemplateOverride != "" && opts.TemplateOverride != "auto" {
		tmplName = opts.TemplateOverride
		if opts.TemplateOverride != res.Template {
			reason = "overridden via --template"
		}
	}

	base, err := examples.Template(tmplName)
	if err != nil {
		return nil, err
	}

	rendered := string(base)
	tmplWindows := tmplName == "windows"
	probeWindows := isProbeWindows(res)
	sameOS := tmplWindows == probeWindows

	if opts.ConfigDir != "" {
		rendered = rewriteConfigDir(rendered, tmplName, opts.ConfigDir)
	}

	var effectiveTargets []string
	if sameOS {
		effectiveTargets = resolveEffectiveTargets(tmplName, res, opts.ConfigDir)
		if len(effectiveTargets) > 0 {
			rendered = replaceDefaultBackupTargets(rendered, effectiveTargets)
		}
		if resticPath := res.DetectedBinaries["restic"]; resticPath != "" {
			rendered = replaceResticBinary(rendered, resticPath)
		}
	}

	var header bytes.Buffer
	appendBufferf(&header, "# restic-ops init-config generated this file (template: %s - %s).\n", tmplName, reason)
	appendBufferf(&header, "# IMPORTANT: Review this file before you run backups. Edit values for your host.\n")
	appendBufferf(&header, "# Check targets, excludes, repository URI, secret file paths, and optional hooks.\n")
	if sameOS {
		if len(res.UnreadableCandidates) > 0 {
			appendBufferf(&header, "#\n# Keep these directories in targets because init-config could not inspect them (permission denied):\n")
			for _, c := range res.UnreadableCandidates {
				appendBufferf(&header, "#   - %s (%s)\n", c.Path, c.Description)
			}
		}
		missing := filterMissingCandidates(res.MissingCandidates, effectiveTargets, tmplWindows, opts.ConfigDir)
		if len(missing) > 0 {
			appendBufferf(&header, "#\n# These common backup directories do not exist or are empty:\n")
			for _, c := range missing {
				appendBufferf(&header, "#   - %s (%s)\n", c.Path, c.Description)
			}
		}
	}
	appendBufferString(&header, "\n")
	appendBufferString(&header, rendered)
	return header.Bytes(), nil
}

func isProbeWindows(res Result) bool {
	if res.GOOS != "" {
		return res.GOOS == "windows"
	}
	if res.Template == "windows" {
		return true
	}
	if res.Template != "" {
		return false
	}
	return runtime.GOOS == "windows"
}

func resolveEffectiveTargets(tmplName string, res Result, configDir string) []string {
	if len(res.ExistingTargets) == 0 {
		return nil
	}
	targets := append([]string(nil), res.ExistingTargets...)

	if tmplName == "windows" {
		effConfigDir := defaultWindowsConfigDir
		if cleaned := cleanPathForOS("windows", configDir); cleaned != "" {
			effConfigDir = cleaned
		}
		if !strings.EqualFold(effConfigDir, defaultWindowsConfigDir) {
			for i, t := range targets {
				targets[i] = replaceDirPrefix(t, defaultWindowsConfigDir, effConfigDir, `\`, true)
			}
		}
		configFile := joinWindowsSubpath(effConfigDir, "config.toml")
		if !containsStringFold(targets, configFile) {
			targets = append(targets, configFile)
		}
		return targets
	}

	if (tmplName == "proxmox" || tmplName == "server") &&
		!containsString(targets, "/var/local") &&
		containsString(res.EmptyExistingDirs, "/var/local") {
		targets = append(targets, "/var/local")
	}
	return targets
}

func filterMissingCandidates(missing []CandidateDir, targets []string, tmplWindows bool, configDir string) []CandidateDir {
	if len(missing) == 0 {
		return missing
	}
	defaultWinConfig := joinWindowsSubpath(defaultWindowsConfigDir, "config.toml")
	hasCustomWinConfigDir := tmplWindows && cleanPathForOS("windows", configDir) != ""
	out := make([]CandidateDir, 0, len(missing))
	for _, c := range missing {
		if hasCustomWinConfigDir && strings.EqualFold(c.Path, defaultWinConfig) {
			continue
		}
		if tmplWindows {
			if containsStringFold(targets, c.Path) {
				continue
			}
		} else if containsString(targets, c.Path) {
			continue
		}
		out = append(out, c)
	}
	return out
}

func rewriteConfigDir(content, tmplName, configDir string) string {
	isWin := tmplName == "windows"
	targetOS := "linux"
	oldDir := defaultUnixConfigDir
	sep := "/"
	if isWin {
		targetOS = "windows"
		oldDir = defaultWindowsConfigDir
		sep = `\`
	}

	newDir := cleanPathForOS(targetOS, configDir)
	if newDir == "" {
		return content
	}
	if isWin && strings.EqualFold(newDir, oldDir) {
		return content
	}
	if !isWin && newDir == oldDir {
		return content
	}

	lineEnding := detectLineEnding(content)
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	for i, line := range lines {
		lines[i] = rewriteConfigDirLine(line, oldDir, newDir, sep, isWin)
	}
	return strings.Join(lines, lineEnding)
}

func rewriteConfigDirLine(line, oldDir, newDir, sep string, foldCase bool) string {
	code, comment := splitTOMLComment(line)
	if strings.TrimSpace(code) == "" && strings.HasPrefix(comment, "#") {
		bodyStart := 1
		for bodyStart < len(comment) && (comment[bodyStart] == ' ' || comment[bodyStart] == '\t') {
			bodyStart++
		}
		body := comment[bodyStart:]
		if isCommentedTOMLAssignment(body) {
			assignCode, trailingComment := splitTOMLComment(body)
			return code + comment[:bodyStart] +
				rewriteConfigDirCode(assignCode, oldDir, newDir, sep, foldCase) +
				rewriteUnquotedDirPrefix(trailingComment, oldDir, newDir, sep, foldCase)
		}
	}
	return rewriteConfigDirCode(code, oldDir, newDir, sep, foldCase) +
		rewriteUnquotedDirPrefix(comment, oldDir, newDir, sep, foldCase)
}

func isCommentedTOMLAssignment(body string) bool {
	eq := strings.IndexByte(body, '=')
	if eq <= 0 {
		return false
	}
	key := strings.TrimSpace(body[:eq])
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.'
		if !ok {
			return false
		}
	}
	val := strings.TrimSpace(body[eq+1:])
	return strings.HasPrefix(val, "'") || strings.HasPrefix(val, `"`)
}

func rewriteConfigDirCode(code, oldDir, newDir, sep string, foldCase bool) string {
	var b strings.Builder
	oldPrefix := oldDir + sep
	i := 0
	for i < len(code) {
		if code[i] == '"' || code[i] == '\'' {
			q := code[i]
			end := findClosingQuote(code, i, q)
			if end > i {
				rawToken := code[i : end+1]
				inner := code[i+1 : end]
				if q == '"' {
					if unquoted, err := strconv.Unquote(rawToken); err == nil {
						inner = unquoted
					}
				}
				updated := replaceDirPrefix(inner, oldDir, newDir, sep, foldCase)
				if updated != inner {
					appendBuilderString(&b, formatTOMLString(updated))
				} else {
					appendBuilderString(&b, rawToken)
				}
				i = end + 1
				continue
			}
		}
		if (i == 0 || isPathBoundary(code[i-1])) && hasPrefixMatch(code[i:], oldPrefix, foldCase) {
			appendBuilderString(&b, ensureTrailingSep(newDir, sep))
			i += len(oldPrefix)
			continue
		}
		appendBuilderByte(&b, code[i])
		i++
	}
	return b.String()
}

func rewriteUnquotedDirPrefix(text, oldDir, newDir, sep string, foldCase bool) string {
	if text == "" {
		return ""
	}
	var b strings.Builder
	oldPrefix := oldDir + sep
	i := 0
	for i < len(text) {
		if (i == 0 || isPathBoundary(text[i-1])) && hasPrefixMatch(text[i:], oldPrefix, foldCase) {
			appendBuilderString(&b, ensureTrailingSep(newDir, sep))
			i += len(oldPrefix)
			continue
		}
		appendBuilderByte(&b, text[i])
		i++
	}
	return b.String()
}

func appendBufferf(b *bytes.Buffer, format string, args ...any) {
	_, _ = fmt.Fprintf(b, format, args...) // bytes.Buffer.Write always returns a nil error.
}

func appendBufferString(b *bytes.Buffer, s string) {
	_, _ = b.WriteString(s) // bytes.Buffer.WriteString always returns a nil error.
}

func appendBuilderString(b *strings.Builder, s string) {
	_, _ = b.WriteString(s) // strings.Builder.WriteString always returns a nil error.
}

func appendBuilderByte(b *strings.Builder, c byte) {
	_ = b.WriteByte(c) // strings.Builder.WriteByte always returns a nil error.
}

func isPathBoundary(c byte) bool {
	switch c {
	case ' ', '\t', '(', '[', '=', '"', '\'':
		return true
	default:
		return false
	}
}

func findClosingQuote(line string, start int, quoteChar byte) int {
	escaped := false
	for i := start + 1; i < len(line); i++ {
		c := line[i]
		if quoteChar == '"' {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
		}
		if c == quoteChar {
			return i
		}
	}
	return -1
}

func replaceDirPrefix(raw, oldDir, newDir, sep string, foldCase bool) string {
	if equalMatch(raw, oldDir, foldCase) {
		return newDir
	}
	oldPrefix := oldDir + sep
	if hasPrefixMatch(raw, oldPrefix, foldCase) {
		rest := raw[len(oldPrefix):]
		return ensureTrailingSep(newDir, sep) + rest
	}
	return raw
}

func ensureTrailingSep(dir, sep string) string {
	if strings.HasSuffix(dir, sep) {
		return dir
	}
	return dir + sep
}

func hasPrefixMatch(s, prefix string, foldCase bool) bool {
	if len(s) < len(prefix) {
		return false
	}
	if foldCase {
		return strings.EqualFold(s[:len(prefix)], prefix)
	}
	return s[:len(prefix)] == prefix
}

func equalMatch(a, b string, foldCase bool) bool {
	if foldCase {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// replaceDefaultBackupTargets replaces the targets = [...] array under [backup].
func replaceDefaultBackupTargets(content string, targets []string) string {
	lineEnding := detectLineEnding(content)
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var out []string
	inBackup := false
	replaced := false

	for i := 0; i < len(lines); i++ {
		code := stripTOMLComment(lines[i])
		if strings.HasPrefix(code, "[") && strings.HasSuffix(code, "]") {
			inBackup = code == "[backup]"
		}

		if inBackup && !replaced {
			if rest, ok := matchTOMLKeyValue(code, "targets"); ok && strings.HasPrefix(rest, "[") {
				out = append(out, "targets = [")
				for _, t := range targets {
					out = append(out, fmt.Sprintf("  %s,", formatTOMLString(t)))
				}
				out = append(out, "]")

				depth := bracketDelta(rest)
				for depth > 0 && i+1 < len(lines) {
					i++
					depth += bracketDelta(stripTOMLComment(lines[i]))
				}
				replaced = true
				continue
			}
		}
		out = append(out, lines[i])
	}
	return strings.Join(out, lineEnding)
}

func replaceResticBinary(content, resticPath string) string {
	lineEnding := detectLineEnding(content)
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	inRepo := false
	replaced := false

	for i := 0; i < len(lines); i++ {
		code := stripTOMLComment(lines[i])
		if strings.HasPrefix(code, "[") && strings.HasSuffix(code, "]") {
			inRepo = code == "[repository]"
		}
		if inRepo && !replaced {
			if _, ok := matchTOMLKeyValue(code, "restic_binary"); ok {
				lines[i] = fmt.Sprintf("restic_binary = %s", formatTOMLString(resticPath))
				replaced = true
			}
		}
	}
	return strings.Join(lines, lineEnding)
}

func matchTOMLKeyValue(code, key string) (string, bool) {
	eq := strings.IndexByte(code, '=')
	if eq < 0 {
		return "", false
	}
	if strings.TrimSpace(code[:eq]) != key {
		return "", false
	}
	return strings.TrimSpace(code[eq+1:]), true
}

func stripTOMLComment(line string) string {
	code, _ := splitTOMLComment(line)
	return strings.TrimSpace(code)
}

func splitTOMLComment(line string) (string, string) {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			return line[:i], line[i:]
		}
	}
	return line, ""
}

func bracketDelta(code string) int {
	delta := 0
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(code); i++ {
		c := code[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '[':
			delta++
		case ']':
			delta--
		}
	}
	return delta
}

func formatTOMLString(s string) string {
	if strings.Contains(s, `\`) && isValidTOMLLiteral(s) {
		return "'" + s + "'"
	}
	return strconv.Quote(s)
}

func isValidTOMLLiteral(s string) bool {
	for _, r := range s {
		if r == '\'' || r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func detectLineEnding(content string) string {
	if strings.Contains(content, "\r\n") {
		return "\r\n"
	}
	return "\n"
}

func readDirAtMostOne(dir string) ([]os.DirEntry, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = f.Close() // Read-only directory handle close errors do not affect the read result.
	}()
	entries, err := f.ReadDir(1)
	if errors.Is(err, io.EOF) {
		return nil, nil
	}
	return entries, err
}

func pathExists(p Probe, rawPath string) bool {
	_, err := p.Stat(cleanPathForOS(p.GOOS, rawPath))
	return err == nil
}

func inspectPathState(p Probe, rawPath string) pathState {
	cleaned := cleanPathForOS(p.GOOS, rawPath)
	info, err := p.Stat(cleaned)
	if err != nil {
		if os.IsPermission(err) || errors.Is(err, os.ErrPermission) {
			return pathUnreadable
		}
		return pathMissing
	}
	if !info.IsDir() {
		if info.Size() > 0 {
			return pathNonEmpty
		}
		return pathEmpty
	}
	entries, err := p.ReadDir(cleaned)
	if err != nil {
		if os.IsPermission(err) || errors.Is(err, os.ErrPermission) {
			return pathUnreadable
		}
		return pathMissing
	}
	if len(entries) > 0 {
		return pathNonEmpty
	}
	return pathEmpty
}

func cleanPathForOS(goos, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if goos == "windows" {
		return cleanWindowsPath(trimmed)
	}
	return path.Clean(trimmed)
}

func cleanWindowsPath(raw string) string {
	s := strings.ReplaceAll(raw, "/", `\`)
	if strings.HasPrefix(s, `\\`) {
		rest := path.Clean(strings.ReplaceAll(s[2:], `\`, "/"))
		if rest == "." || rest == "/" {
			return `\\`
		}
		return `\\` + strings.ReplaceAll(strings.TrimPrefix(rest, "/"), "/", `\`)
	}
	if len(s) >= 2 && s[1] == ':' && isASCIIAlpha(s[0]) {
		drive := s[:2]
		rest := s[2:]
		if rest == "" {
			return drive
		}
		cleaned := path.Clean(strings.ReplaceAll(rest, `\`, "/"))
		return drive + strings.ReplaceAll(cleaned, "/", `\`)
	}
	cleaned := path.Clean(strings.ReplaceAll(s, `\`, "/"))
	return strings.ReplaceAll(cleaned, "/", `\`)
}

func joinWindowsSubpath(base, leaf string) string {
	return ensureTrailingSep(base, `\`) + leaf
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

func containsStringFold(list []string, target string) bool {
	for _, s := range list {
		if strings.EqualFold(s, target) {
			return true
		}
	}
	return false
}
