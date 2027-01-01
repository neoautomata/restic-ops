package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// RewriteConfig defines global and per-host exclude rules for restic rewrite.
type RewriteConfig struct {
	HostsDir string                       `toml:"hosts_dir"`
	Global   RewriteRuleSet               `toml:"global"`
	Hosts    map[string]RewriteHostConfig `toml:"hosts"`

	baseDir         string
	hostConfigFiles map[string]*RewriteHostFileConfig
	hostsDirFiles   map[string]*RewriteHostFileConfig
}

// RewriteRuleSet defines exclude patterns and exclude files for one rule block.
type RewriteRuleSet struct {
	ExcludeCaseInsensitive bool     `toml:"exclude_case_insensitive"`
	Excludes               []string `toml:"excludes"`
	IExcludes              []string `toml:"iexcludes"`
	ExcludeFiles           []string `toml:"exclude_files"`
	IExcludeFiles          []string `toml:"iexclude_files"`
}

// RewriteHostConfig defines per-host rewrite exclude settings inside RewriteConfig.
type RewriteHostConfig struct {
	InheritGlobal          *bool    `toml:"inherit_global"`
	ConfigFile             string   `toml:"config_file"`
	ExcludeCaseInsensitive bool     `toml:"exclude_case_insensitive"`
	Excludes               []string `toml:"excludes"`
	IExcludes              []string `toml:"iexcludes"`
	ExcludeFiles           []string `toml:"exclude_files"`
	IExcludeFiles          []string `toml:"iexclude_files"`
}

// RewriteHostFileConfig defines a standalone per-host rewrite configuration file.
type RewriteHostFileConfig struct {
	InheritGlobal          *bool    `toml:"inherit_global"`
	ExcludeCaseInsensitive bool     `toml:"exclude_case_insensitive"`
	Excludes               []string `toml:"excludes"`
	IExcludes              []string `toml:"iexcludes"`
	ExcludeFiles           []string `toml:"exclude_files"`
	IExcludeFiles          []string `toml:"iexclude_files"`
}

// ResolvedRewriteRules holds deduplicated exclude flags ready for restic rewrite.
type ResolvedRewriteRules struct {
	Excludes      []string
	IExcludes     []string
	ExcludeFiles  []string
	IExcludeFiles []string
}

// IsEmpty reports whether no exclude patterns or exclude files are present.
func (r ResolvedRewriteRules) IsEmpty() bool {
	return len(r.Excludes) == 0 && len(r.IExcludes) == 0 && len(r.ExcludeFiles) == 0 && len(r.IExcludeFiles) == 0
}

// Merge returns a copy combining r and other while removing duplicate entries in order.
func (r ResolvedRewriteRules) Merge(other ResolvedRewriteRules) ResolvedRewriteRules {
	return ResolvedRewriteRules{
		Excludes:      appendUniqueStrings(r.Excludes, other.Excludes),
		IExcludes:     appendUniqueStrings(r.IExcludes, other.IExcludes),
		ExcludeFiles:  appendUniqueStrings(r.ExcludeFiles, other.ExcludeFiles),
		IExcludeFiles: appendUniqueStrings(r.IExcludeFiles, other.IExcludeFiles),
	}
}

// RulesFromRuleSet converts a RewriteRuleSet into ResolvedRewriteRules.
func RulesFromRuleSet(rs RewriteRuleSet) ResolvedRewriteRules {
	var out ResolvedRewriteRules
	if rs.ExcludeCaseInsensitive {
		out.IExcludes = appendUniqueStrings(out.IExcludes, rs.Excludes)
		out.IExcludeFiles = appendUniqueStrings(out.IExcludeFiles, rs.ExcludeFiles)
	} else {
		out.Excludes = appendUniqueStrings(out.Excludes, rs.Excludes)
		out.ExcludeFiles = appendUniqueStrings(out.ExcludeFiles, rs.ExcludeFiles)
	}
	out.IExcludes = appendUniqueStrings(out.IExcludes, rs.IExcludes)
	out.IExcludeFiles = appendUniqueStrings(out.IExcludeFiles, rs.IExcludeFiles)
	return out
}

// LoadRewriteConfig loads and validates a rewrite TOML configuration file.
func LoadRewriteConfig(path string) (*RewriteConfig, error) {
	if strings.ContainsRune(path, 0) {
		return nil, errors.New("rewrite config path contains a null byte")
	}
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, errors.New("rewrite config path must not be empty")
	}
	cleaned := filepath.Clean(trimmed)
	if cleaned == "." {
		return nil, errors.New("rewrite config path must not be empty")
	}
	data, err := readConfigFile(cleaned)
	if err != nil {
		return nil, fmt.Errorf("read rewrite config %q: %w", cleaned, err)
	}
	baseDir := filepath.Dir(cleaned)
	cfg, err := parseRewriteConfig(data, baseDir)
	if err != nil {
		return nil, fmt.Errorf("parse rewrite config %q: %w", cleaned, err)
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("validate rewrite config %q: %w", cleaned, err)
	}
	return cfg, nil
}

func parseRewriteConfig(data []byte, baseDir string) (*RewriteConfig, error) {
	var cfg RewriteConfig
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return nil, err
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("unknown configuration keys: %s", strings.Join(keys, ", "))
	}
	cfg.baseDir = baseDir
	cfg.HostsDir = resolveRelativePath(baseDir, cfg.HostsDir)
	cfg.Global = normalizeRuleSet(cfg.Global, baseDir)
	if len(cfg.Hosts) > 0 {
		normalized := make(map[string]RewriteHostConfig, len(cfg.Hosts))
		for host, hc := range cfg.Hosts {
			hc.ConfigFile = resolveRelativePath(baseDir, hc.ConfigFile)
			rs := normalizeRuleSet(RewriteRuleSet{
				ExcludeCaseInsensitive: hc.ExcludeCaseInsensitive,
				Excludes:               hc.Excludes,
				IExcludes:              hc.IExcludes,
				ExcludeFiles:           hc.ExcludeFiles,
				IExcludeFiles:          hc.IExcludeFiles,
			}, baseDir)
			hc.Excludes = rs.Excludes
			hc.IExcludes = rs.IExcludes
			hc.ExcludeFiles = rs.ExcludeFiles
			hc.IExcludeFiles = rs.IExcludeFiles
			normalized[host] = hc
		}
		cfg.Hosts = normalized
	}
	return &cfg, nil
}

func (c *RewriteConfig) validate() error {
	var errs []error
	errs = append(errs, validateRuleSet("global", c.Global)...)

	hostNames := make([]string, 0, len(c.Hosts))
	for host := range c.Hosts {
		hostNames = append(hostNames, host)
	}
	sort.Strings(hostNames)
	for _, host := range hostNames {
		if err := validateRewriteHostName(host); err != nil {
			errs = append(errs, fmt.Errorf("hosts.%q: %w", host, err))
			continue
		}
		hc := c.Hosts[host]
		prefix := fmt.Sprintf("hosts.%s", host)
		errs = append(errs, validateRuleSet(prefix, RewriteRuleSet{
			ExcludeCaseInsensitive: hc.ExcludeCaseInsensitive,
			Excludes:               hc.Excludes,
			IExcludes:              hc.IExcludes,
			ExcludeFiles:           hc.ExcludeFiles,
			IExcludeFiles:          hc.IExcludeFiles,
		})...)
		if hc.ConfigFile != "" {
			loaded, err := loadRewriteHostFile(hc.ConfigFile)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s.config_file: %w", prefix, err))
			} else {
				if c.hostConfigFiles == nil {
					c.hostConfigFiles = make(map[string]*RewriteHostFileConfig)
				}
				c.hostConfigFiles[host] = loaded
			}
		}
	}

	if c.HostsDir != "" {
		if strings.ContainsRune(c.HostsDir, 0) {
			errs = append(errs, errors.New("hosts_dir contains a null byte"))
		} else if dirHandle, err := openDropInDir(c.HostsDir); err != nil {
			errs = append(errs, fmt.Errorf("hosts_dir %q: %w", c.HostsDir, err))
		} else {
			entries, readErr := dirHandle.ReadDir()
			if readErr != nil {
				errs = append(errs, fmt.Errorf("read hosts_dir %q: %w", c.HostsDir, readErr))
			} else {
				names := make([]string, 0, len(entries))
				for _, entry := range entries {
					if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".toml") {
						continue
					}
					names = append(names, entry.Name())
				}
				sort.Strings(names)
				if len(names) > 0 {
					c.hostsDirFiles = make(map[string]*RewriteHostFileConfig, len(names))
				}
				for _, name := range names {
					hostPath := filepath.Join(c.HostsDir, name)
					hostName := strings.TrimSuffix(name, ".toml")
					if err := validateRewriteHostName(hostName); err != nil {
						errs = append(errs, fmt.Errorf("hosts_dir file %q: %w", hostPath, err))
						continue
					}
					data, err := dirHandle.ReadFile(name)
					if err != nil {
						errs = append(errs, fmt.Errorf("hosts_dir file %q: %w", hostPath, err))
						continue
					}
					loaded, err := parseRewriteHostFile(hostPath, data)
					if err != nil {
						errs = append(errs, fmt.Errorf("hosts_dir file %q: %w", hostPath, err))
						continue
					}
					c.hostsDirFiles[hostName] = loaded
				}
			}
			if closeErr := dirHandle.Close(); closeErr != nil {
				errs = append(errs, fmt.Errorf("close hosts_dir %q: %w", c.HostsDir, closeErr))
			}
		}
	}

	return errors.Join(errs...)
}

// ResolveHostRules resolves effective rewrite exclude rules for host.
func (c *RewriteConfig) ResolveHostRules(host string) (ResolvedRewriteRules, error) {
	if c == nil {
		return ResolvedRewriteRules{}, nil
	}
	if err := validateRewriteHostName(host); err != nil {
		return ResolvedRewriteRules{}, fmt.Errorf("invalid host %q: %w", host, err)
	}

	hc, hasHost := c.Hosts[host]
	var configFileRules *RewriteHostFileConfig
	if hasHost && hc.ConfigFile != "" {
		configFileRules = c.hostConfigFiles[host]
	}

	var dirFileRules *RewriteHostFileConfig
	if c.HostsDir != "" {
		dirFileRules = c.hostsDirFiles[host]
	}

	inheritGlobal := true
	if dirFileRules != nil && dirFileRules.InheritGlobal != nil {
		inheritGlobal = *dirFileRules.InheritGlobal
	}
	if configFileRules != nil && configFileRules.InheritGlobal != nil {
		inheritGlobal = *configFileRules.InheritGlobal
	}
	if hasHost && hc.InheritGlobal != nil {
		inheritGlobal = *hc.InheritGlobal
	}

	var out ResolvedRewriteRules
	if inheritGlobal {
		out = out.Merge(RulesFromRuleSet(c.Global))
	}
	if hasHost {
		out = out.Merge(RulesFromRuleSet(RewriteRuleSet{
			ExcludeCaseInsensitive: hc.ExcludeCaseInsensitive,
			Excludes:               hc.Excludes,
			IExcludes:              hc.IExcludes,
			ExcludeFiles:           hc.ExcludeFiles,
			IExcludeFiles:          hc.IExcludeFiles,
		}))
	}
	if configFileRules != nil {
		out = out.Merge(RulesFromRuleSet(RewriteRuleSet{
			ExcludeCaseInsensitive: configFileRules.ExcludeCaseInsensitive,
			Excludes:               configFileRules.Excludes,
			IExcludes:              configFileRules.IExcludes,
			ExcludeFiles:           configFileRules.ExcludeFiles,
			IExcludeFiles:          configFileRules.IExcludeFiles,
		}))
	}
	if dirFileRules != nil {
		out = out.Merge(RulesFromRuleSet(RewriteRuleSet{
			ExcludeCaseInsensitive: dirFileRules.ExcludeCaseInsensitive,
			Excludes:               dirFileRules.Excludes,
			IExcludes:              dirFileRules.IExcludes,
			ExcludeFiles:           dirFileRules.ExcludeFiles,
			IExcludeFiles:          dirFileRules.IExcludeFiles,
		}))
	}
	return out, nil
}

func loadRewriteHostFile(path string) (*RewriteHostFileConfig, error) {
	if strings.ContainsRune(path, 0) {
		return nil, errors.New("host config path contains a null byte")
	}
	cleaned := filepath.Clean(strings.TrimSpace(path))
	data, err := readConfigFile(cleaned)
	if err != nil {
		return nil, err
	}
	return parseRewriteHostFile(cleaned, data)
}

func parseRewriteHostFile(cleaned string, data []byte) (*RewriteHostFileConfig, error) {
	var hc RewriteHostFileConfig
	md, err := toml.Decode(string(data), &hc)
	if err != nil {
		return nil, err
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("unknown configuration keys: %s", strings.Join(keys, ", "))
	}
	baseDir := filepath.Dir(cleaned)
	rs := normalizeRuleSet(RewriteRuleSet{
		ExcludeCaseInsensitive: hc.ExcludeCaseInsensitive,
		Excludes:               hc.Excludes,
		IExcludes:              hc.IExcludes,
		ExcludeFiles:           hc.ExcludeFiles,
		IExcludeFiles:          hc.IExcludeFiles,
	}, baseDir)
	hc.Excludes = rs.Excludes
	hc.IExcludes = rs.IExcludes
	hc.ExcludeFiles = rs.ExcludeFiles
	hc.IExcludeFiles = rs.IExcludeFiles
	if errs := validateRuleSet(cleaned, rs); len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return &hc, nil
}

func normalizeRuleSet(rs RewriteRuleSet, baseDir string) RewriteRuleSet {
	out := RewriteRuleSet{
		ExcludeCaseInsensitive: rs.ExcludeCaseInsensitive,
		Excludes:               make([]string, len(rs.Excludes)),
		IExcludes:              make([]string, len(rs.IExcludes)),
		ExcludeFiles:           make([]string, len(rs.ExcludeFiles)),
		IExcludeFiles:          make([]string, len(rs.IExcludeFiles)),
	}
	for i, v := range rs.Excludes {
		out.Excludes[i] = strings.TrimSpace(v)
	}
	for i, v := range rs.IExcludes {
		out.IExcludes[i] = strings.TrimSpace(v)
	}
	for i, v := range rs.ExcludeFiles {
		out.ExcludeFiles[i] = resolveRelativePath(baseDir, v)
	}
	for i, v := range rs.IExcludeFiles {
		out.IExcludeFiles[i] = resolveRelativePath(baseDir, v)
	}
	return out
}

func validateRuleSet(prefix string, rs RewriteRuleSet) []error {
	var errs []error
	for i, v := range rs.Excludes {
		if strings.TrimSpace(v) == "" {
			errs = append(errs, fmt.Errorf("%s.excludes[%d] must not be empty", prefix, i))
		}
	}
	for i, v := range rs.IExcludes {
		if strings.TrimSpace(v) == "" {
			errs = append(errs, fmt.Errorf("%s.iexcludes[%d] must not be empty", prefix, i))
		}
	}
	for i, p := range rs.ExcludeFiles {
		if err := validateRegularFile(fmt.Sprintf("%s.exclude_files[%d]", prefix, i), p); err != nil {
			errs = append(errs, err)
		}
	}
	for i, p := range rs.IExcludeFiles {
		if err := validateRegularFile(fmt.Sprintf("%s.iexclude_files[%d]", prefix, i), p); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func validateRegularFile(label, path string) error {
	if strings.ContainsRune(path, 0) {
		return fmt.Errorf("%s contains a null byte", label)
	}
	cleaned := strings.TrimSpace(path)
	if cleaned == "" {
		return fmt.Errorf("%s must not be empty", label)
	}
	if err := CheckDropInFilePerm(cleaned); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	return nil
}

func validateRewriteHostName(host string) error {
	trimmed := strings.TrimSpace(host)
	if trimmed == "" {
		return errors.New("host name must not be empty")
	}
	if trimmed != host {
		return errors.New("host name must not have leading or trailing whitespace")
	}
	if trimmed == "." || trimmed == ".." || strings.Contains(trimmed, "..") {
		return errors.New("host name must not contain path traversal")
	}
	if strings.ContainsAny(trimmed, "/\\\x00") {
		return errors.New("host name must not contain path separators")
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return errors.New("host name must not contain control characters")
		}
	}
	return nil
}

func resolveRelativePath(baseDir, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if filepath.IsAbs(trimmed) || baseDir == "" {
		return filepath.Clean(trimmed)
	}
	return filepath.Clean(filepath.Join(baseDir, trimmed))
}

func appendUniqueStrings(dst, src []string) []string {
	seen := make(map[string]struct{}, len(dst)+len(src))
	out := make([]string, 0, len(dst)+len(src))
	for _, s := range dst {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	for _, s := range src {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// ExtractStarterExcludes reads backup.excludes and backup.exclude_case_insensitive from a starter template.
func ExtractStarterExcludes(templateTOML []byte) ([]string, bool, error) {
	var parsed struct {
		Backup struct {
			ExcludeCaseInsensitive bool     `toml:"exclude_case_insensitive"`
			Excludes               []string `toml:"excludes"`
		} `toml:"backup"`
	}
	if _, err := toml.Decode(string(templateTOML), &parsed); err != nil {
		return nil, false, fmt.Errorf("parse starter template excludes: %w", err)
	}
	return appendUniqueStrings(nil, parsed.Backup.Excludes), parsed.Backup.ExcludeCaseInsensitive, nil
}

// RenderStarterRewriteConfig builds a rewrite TOML file pre-populated with excludes from templateTOML.
func RenderStarterRewriteConfig(templateName string, templateTOML []byte, hosts []string, hostsDir string) (string, error) {
	excludes, caseInsensitive, err := ExtractStarterExcludes(templateTOML)
	if err != nil {
		return "", err
	}
	cleanedHosts := make([]string, 0, len(hosts))
	seen := make(map[string]struct{}, len(hosts))
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if err := validateRewriteHostName(h); err != nil {
			return "", fmt.Errorf("invalid --host %q: %w", h, err)
		}
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		cleanedHosts = append(cleanedHosts, h)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# Rewrite exclude configuration generated from starter template %q.\n", templateName)
	b.WriteString("# Set [maintenance.rewrite].config_file in config.toml or pass --rewrite-config.\n\n")

	if dir := strings.TrimSpace(hostsDir); dir != "" {
		fmt.Fprintf(&b, "hosts_dir = %s\n\n", strconv.Quote(dir))
	} else {
		b.WriteString("# Optional directory containing per-host <hostname>.toml files.\n")
		b.WriteString("# hosts_dir = \"/etc/restic/rewrite.d\"\n\n")
	}

	b.WriteString("[global]\n")
	fmt.Fprintf(&b, "exclude_case_insensitive = %t\n", caseInsensitive)
	b.WriteString("excludes = [\n")
	for _, ex := range excludes {
		fmt.Fprintf(&b, "  %s,\n", strconv.Quote(ex))
	}
	b.WriteString("]\n")
	b.WriteString("iexcludes = []\n")
	b.WriteString("exclude_files = []\n")
	b.WriteString("iexclude_files = []\n")

	if len(cleanedHosts) == 0 {
		b.WriteString("\n# Optional per-host overrides. Global rules apply unless inherit_global = false.\n")
		b.WriteString("# [hosts.\"workstation\"]\n")
		b.WriteString("# inherit_global = true\n")
		b.WriteString("# exclude_case_insensitive = false\n")
		b.WriteString("# config_file = \"/etc/restic/rewrite.d/workstation.toml\"\n")
		b.WriteString("# excludes = []\n")
		b.WriteString("# iexcludes = []\n")
		b.WriteString("# exclude_files = []\n")
		b.WriteString("# iexclude_files = []\n")
		return b.String(), nil
	}

	for _, host := range cleanedHosts {
		fmt.Fprintf(&b, "\n[hosts.%s]\n", strconv.Quote(host))
		b.WriteString("inherit_global = true\n")
		b.WriteString("exclude_case_insensitive = false\n")
		b.WriteString("excludes = []\n")
		b.WriteString("iexcludes = []\n")
		b.WriteString("exclude_files = []\n")
		b.WriteString("iexclude_files = []\n")
	}
	return b.String(), nil
}
