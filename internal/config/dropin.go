package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// DropInConfig defines the allowed sections inside a conf.d drop-in file.
// Drop-in files can add backup targets, excludes, and hooks.
// Drop-in files cannot modify repository credentials or telemetry.
type DropInConfig struct {
	Backup DropInBackupConfig `toml:"backup"`
	Hooks  HooksConfig        `toml:"hooks"`
}

// DropInBackupConfig adds targets and exclude patterns to the default backup or a named profile.
type DropInBackupConfig struct {
	Profile       string   `toml:"profile"`
	Targets       []string `toml:"targets"`
	ExtraExcludes []string `toml:"extra_excludes"`
}

type hookKey struct {
	hookType string
	phase    string
	name     string
}

// LoadedDropIn records metadata about one loaded conf.d drop-in file.
type LoadedDropIn struct {
	Name          string   `json:"name"`
	Path          string   `json:"path"`
	Profile       string   `json:"profile,omitempty"`
	Targets       []string `json:"targets,omitempty"`
	ExtraExcludes []string `json:"extra_excludes,omitempty"`
	Hooks         []string `json:"hooks,omitempty"`
	hookKeys      []hookKey
}

// InspectReport summarizes effective targets, hooks, and drop-in files without reading secrets.
type InspectReport struct {
	Hostname  string           `json:"hostname"`
	DropInDir string           `json:"dropin_dir"`
	Profile   string           `json:"profile"`
	RunHooks  bool             `json:"run_hooks"`
	Targets   []string         `json:"targets"`
	Hooks     []RegisteredHook `json:"hooks"`
	DropIns   []LoadedDropIn   `json:"dropins"`
}

// RegisteredHook describes one installed pre-backup or post-backup hook.
type RegisteredHook struct {
	Name   string `json:"name"`
	Type   string `json:"type"`
	Phase  string `json:"phase"`
	Source string `json:"source"`
}

// LoadDropIns reads all drop-in files in Runtime.DropInDir in lexical order and merges them into Config.
func (c *Config) LoadDropIns(goos string) error {
	dir := strings.TrimSpace(c.Runtime.DropInDir)
	if dir == "" {
		return nil
	}
	dirHandle, err := openDropInDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() {
		_ = dirHandle.Close() // Read-only directory handle close errors do not affect loaded drop-ins.
	}()

	entries, err := dirHandle.ReadDir()
	if err != nil {
		return err
	}

	var files []string
	for _, entry := range entries {
		if entry.IsDir() || !isDropInFilename(entry.Name(), goos) {
			continue
		}
		files = append(files, entry.Name())
	}
	sort.Strings(files)

	for _, name := range files {
		fullPath := filepath.Join(dirHandle.dirPath, name)
		data, err := dirHandle.ReadFile(name)
		if err != nil {
			return err
		}
		if err := c.mergeDropIn(name, fullPath, data, goos); err != nil {
			return fmt.Errorf("drop-in %q: %w", fullPath, err)
		}
	}

	return c.Validate()
}

// MergeDropIn decodes, validates, and merges a single drop-in TOML payload into Config.
func (c *Config) MergeDropIn(name, fullPath string, data []byte) error {
	return c.mergeDropIn(name, fullPath, data, runtime.GOOS)
}

func (c *Config) mergeDropIn(name, fullPath string, data []byte, goos string) error {
	var di DropInConfig
	md, err := toml.Decode(string(data), &di)
	if err != nil {
		return fmt.Errorf("decode TOML: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		return fmt.Errorf("unsupported drop-in keys: %s", strings.Join(keys, ", "))
	}

	if di.Backup.Profile != "" {
		if !isSafeName(di.Backup.Profile) {
			return fmt.Errorf("invalid backup profile name %q", di.Backup.Profile)
		}
		existing, exists := c.Backup.Profiles[di.Backup.Profile]
		if !exists && len(appendUniqueTargets(existing.Targets, di.Backup.Targets)) == 0 {
			return fmt.Errorf("backup profile %q requires at least one target", di.Backup.Profile)
		}
	}

	if err := c.checkDropInHooks(di.Hooks, &md); err != nil {
		return err
	}

	applyHookDefaults(&di.Hooks, goos, &md)
	if errs := checkHooks(di.Hooks); len(errs) > 0 {
		return errors.Join(errs...)
	}

	if di.Backup.Profile == "" {
		c.Backup.Targets = appendUniqueTargets(c.Backup.Targets, di.Backup.Targets)
		c.Backup.ExtraExcludes = appendUnique(c.Backup.ExtraExcludes, di.Backup.ExtraExcludes)
	} else {
		if c.Backup.Profiles == nil {
			c.Backup.Profiles = make(map[string]BackupProfile)
		}
		prof, exists := c.Backup.Profiles[di.Backup.Profile]
		if !exists && prof.OneFileSystem == nil {
			defaultOneFS := goos != "windows"
			if c.Backup.OneFileSystem != nil {
				defaultOneFS = *c.Backup.OneFileSystem
			}
			prof.OneFileSystem = boolPtr(defaultOneFS)
		}
		prof.Targets = appendUniqueTargets(prof.Targets, di.Backup.Targets)
		prof.ExtraExcludes = appendUnique(prof.ExtraExcludes, di.Backup.ExtraExcludes)
		c.Backup.Profiles[di.Backup.Profile] = prof
	}

	var hookNames []string
	var hookKeys []hookKey
	recordHook := func(hookType, phase, hookName string) {
		hookNames = append(hookNames, hookName)
		hookKeys = append(hookKeys, hookKey{hookType: hookType, phase: phase, name: hookName})
	}

	for _, s := range di.Hooks.SQLite {
		c.Hooks.SQLite = append(c.Hooks.SQLite, s)
		recordHook("sqlite", "pre+post", effectiveHookName(s.Name, s.SourceDB))
	}
	if di.Hooks.Proxmox.Enabled {
		c.Hooks.Proxmox = di.Hooks.Proxmox
		recordHook("proxmox", "pre+post", "proxmox")
	}
	if di.Hooks.OPNsense.Enabled {
		c.Hooks.OPNsense = di.Hooks.OPNsense
		recordHook("opnsense", "pre+post", "opnsense")
	}
	if di.Hooks.VictoriaMetrics.Enabled {
		c.Hooks.VictoriaMetrics = di.Hooks.VictoriaMetrics
		recordHook("victoriametrics", "pre+post", "victoriametrics")
	}
	if di.Hooks.VictoriaLogs.Enabled {
		c.Hooks.VictoriaLogs = di.Hooks.VictoriaLogs
		recordHook("victorialogs", "pre+post", "victorialogs")
	}
	for _, h := range di.Hooks.Pre {
		c.Hooks.Pre = append(c.Hooks.Pre, h)
		recordHook("custom", "pre", effectiveHookName(h.Name, h.Command))
	}
	for _, h := range di.Hooks.Post {
		c.Hooks.Post = append(c.Hooks.Post, h)
		recordHook("custom", "post", effectiveHookName(h.Name, h.Command))
	}

	c.DropIns = append(c.DropIns, LoadedDropIn{
		Name:          name,
		Path:          fullPath,
		Profile:       di.Backup.Profile,
		Targets:       appendUniqueTargets(nil, di.Backup.Targets),
		ExtraExcludes: appendUnique(nil, di.Backup.ExtraExcludes),
		Hooks:         hookNames,
		hookKeys:      hookKeys,
	})
	return nil
}

func (c *Config) checkDropInHooks(dh HooksConfig, md *toml.MetaData) error {
	if dh.Proxmox.Enabled {
		if c.Hooks.Proxmox.Enabled {
			return errors.New("hooks.proxmox is already enabled")
		}
	} else if proxmoxHasFields(dh.Proxmox, md) {
		return errors.New("hooks.proxmox sets fields while enabled is false")
	}

	if dh.OPNsense.Enabled {
		if c.Hooks.OPNsense.Enabled {
			return errors.New("hooks.opnsense is already enabled")
		}
	} else if opnsenseHasFields(dh.OPNsense, md) {
		return errors.New("hooks.opnsense sets fields while enabled is false")
	}

	if dh.VictoriaMetrics.Enabled {
		if c.Hooks.VictoriaMetrics.Enabled {
			return errors.New("hooks.victoriametrics is already enabled")
		}
	} else if vmetricsHasFields(dh.VictoriaMetrics, md) {
		return errors.New("hooks.victoriametrics sets fields while enabled is false")
	}

	if dh.VictoriaLogs.Enabled {
		if c.Hooks.VictoriaLogs.Enabled {
			return errors.New("hooks.victorialogs is already enabled")
		}
	} else if vlogsHasFields(dh.VictoriaLogs, md) {
		return errors.New("hooks.victorialogs sets fields while enabled is false")
	}

	seenSQLite := make(map[string]bool, len(c.Hooks.SQLite))
	for _, s := range c.Hooks.SQLite {
		if n := effectiveHookName(s.Name, s.SourceDB); n != "" {
			seenSQLite[n] = true
		}
	}
	for _, s := range dh.SQLite {
		n := effectiveHookName(s.Name, s.SourceDB)
		if n == "" {
			continue
		}
		if seenSQLite[n] {
			return fmt.Errorf("duplicate hooks.sqlite name %q", n)
		}
		seenSQLite[n] = true
	}

	seenPre := make(map[string]bool, len(c.Hooks.Pre))
	for _, h := range c.Hooks.Pre {
		if n := effectiveHookName(h.Name, h.Command); n != "" {
			seenPre[n] = true
		}
	}
	for _, h := range dh.Pre {
		n := effectiveHookName(h.Name, h.Command)
		if n == "" {
			continue
		}
		if seenPre[n] {
			return fmt.Errorf("duplicate hooks.pre name %q", n)
		}
		seenPre[n] = true
	}

	seenPost := make(map[string]bool, len(c.Hooks.Post))
	for _, h := range c.Hooks.Post {
		if n := effectiveHookName(h.Name, h.Command); n != "" {
			seenPost[n] = true
		}
	}
	for _, h := range dh.Post {
		n := effectiveHookName(h.Name, h.Command)
		if n == "" {
			continue
		}
		if seenPost[n] {
			return fmt.Errorf("duplicate hooks.post name %q", n)
		}
		seenPost[n] = true
	}

	return nil
}

// BuildInspectReport builds a secret-free summary of installed targets, hooks, and drop-in files.
func (c *Config) BuildInspectReport(profileName string) (InspectReport, error) {
	eff, err := c.ResolveBackup(profileName)
	if err != nil {
		return InspectReport{}, err
	}

	var registered []RegisteredHook
	if eff.RunHooks {
		hookSource := make(map[hookKey]string)
		for _, di := range c.DropIns {
			for _, hk := range di.hookKeys {
				hookSource[hk] = "conf.d/" + di.Name
			}
		}
		srcFor := func(hookType, phase, name string) string {
			if s, ok := hookSource[hookKey{hookType: hookType, phase: phase, name: name}]; ok {
				return s
			}
			return "config.toml"
		}

		for _, s := range c.Hooks.SQLite {
			name := effectiveHookName(s.Name, s.SourceDB)
			registered = append(registered, RegisteredHook{
				Name:   name,
				Type:   "sqlite",
				Phase:  "pre+post",
				Source: srcFor("sqlite", "pre+post", name),
			})
		}
		if c.Hooks.Proxmox.Enabled {
			registered = append(registered, RegisteredHook{
				Name:   "proxmox",
				Type:   "proxmox",
				Phase:  "pre+post",
				Source: srcFor("proxmox", "pre+post", "proxmox"),
			})
		}
		if c.Hooks.OPNsense.Enabled {
			registered = append(registered, RegisteredHook{
				Name:   "opnsense",
				Type:   "opnsense",
				Phase:  "pre+post",
				Source: srcFor("opnsense", "pre+post", "opnsense"),
			})
		}
		if c.Hooks.VictoriaMetrics.Enabled {
			registered = append(registered, RegisteredHook{
				Name:   "victoriametrics",
				Type:   "victoriametrics",
				Phase:  "pre+post",
				Source: srcFor("victoriametrics", "pre+post", "victoriametrics"),
			})
		}
		if c.Hooks.VictoriaLogs.Enabled {
			registered = append(registered, RegisteredHook{
				Name:   "victorialogs",
				Type:   "victorialogs",
				Phase:  "pre+post",
				Source: srcFor("victorialogs", "pre+post", "victorialogs"),
			})
		}
		for _, h := range c.Hooks.Pre {
			name := effectiveHookName(h.Name, h.Command)
			registered = append(registered, RegisteredHook{
				Name:   name,
				Type:   "custom",
				Phase:  "pre",
				Source: srcFor("custom", "pre", name),
			})
		}
		for _, h := range c.Hooks.Post {
			name := effectiveHookName(h.Name, h.Command)
			registered = append(registered, RegisteredHook{
				Name:   name,
				Type:   "custom",
				Phase:  "post",
				Source: srcFor("custom", "post", name),
			})
		}
	}

	profLabel := profileName
	if profLabel == "" {
		profLabel = "default"
	}

	return InspectReport{
		Hostname:  c.Runtime.Hostname,
		DropInDir: c.Runtime.DropInDir,
		Profile:   profLabel,
		RunHooks:  eff.RunHooks,
		Targets:   eff.Targets,
		Hooks:     registered,
		DropIns:   append([]LoadedDropIn(nil), c.DropIns...),
	}, nil
}

// HasTarget returns true when target is in the resolved target list.
func (r InspectReport) HasTarget(target string) bool {
	want := cleanTargetPath(target)
	for _, t := range r.Targets {
		if t == target || cleanTargetPath(t) == want {
			return true
		}
	}
	return false
}

// HasHook reports whether the report contains a hook with name.
func (r InspectReport) HasHook(name string) bool {
	for _, h := range r.Hooks {
		if h.Name == name {
			return true
		}
	}
	return false
}

// HasDropIn reports whether the report contains a drop-in file matching name, with or without a .toml suffix.
func (r InspectReport) HasDropIn(name string) bool {
	wantBase, hasExt := stripTOMLExt(name)
	for _, di := range r.DropIns {
		if di.Name == name {
			return true
		}
		diBase, diHasExt := stripTOMLExt(di.Name)
		if !hasExt && diHasExt && diBase == wantBase {
			return true
		}
		if hasExt && diHasExt && diBase == wantBase && strings.EqualFold(di.Name[len(diBase):], name[len(wantBase):]) {
			return true
		}
	}
	return false
}

func stripTOMLExt(name string) (string, bool) {
	if len(name) >= 5 && strings.EqualFold(name[len(name)-5:], ".toml") {
		return name[:len(name)-5], true
	}
	return name, false
}

func isDropInFilename(name, goos string) bool {
	if goos == "windows" {
		return strings.HasSuffix(strings.ToLower(name), ".toml")
	}
	return strings.HasSuffix(name, ".toml")
}

func proxmoxHasFields(p ProxmoxHookConfig, md *toml.MetaData) bool {
	return p.ConfigDB != "" ||
		p.BackupDir != "" ||
		p.RetentionDays != nil ||
		p.DumpVMConfigs ||
		p.SQLiteBinary != "" ||
		p.QMBinary != "" ||
		isDefined(md, "hooks", "proxmox", "config_db") ||
		isDefined(md, "hooks", "proxmox", "backup_dir") ||
		isDefined(md, "hooks", "proxmox", "dump_vm_configs") ||
		isDefined(md, "hooks", "proxmox", "sqlite_binary") ||
		isDefined(md, "hooks", "proxmox", "qm_binary")
}

func opnsenseHasFields(o OPNsenseHookConfig, md *toml.MetaData) bool {
	return o.Host != "" ||
		o.KeyFile != "" ||
		o.SecretFile != "" ||
		o.BackupDir != "" ||
		o.FilePrefix != "" ||
		o.RetentionDays != nil ||
		o.CACertFile != "" ||
		o.InsecureTLS ||
		o.Timeout.Duration != 0 ||
		isDefined(md, "hooks", "opnsense", "host") ||
		isDefined(md, "hooks", "opnsense", "key_file") ||
		isDefined(md, "hooks", "opnsense", "secret_file") ||
		isDefined(md, "hooks", "opnsense", "backup_dir") ||
		isDefined(md, "hooks", "opnsense", "file_prefix") ||
		isDefined(md, "hooks", "opnsense", "ca_cert_file") ||
		isDefined(md, "hooks", "opnsense", "insecure_tls") ||
		isDefined(md, "hooks", "opnsense", "timeout")
}

func vmetricsHasFields(v VMetricsHookConfig, md *toml.MetaData) bool {
	return v.Endpoint != "" ||
		v.PodmanContainer != "" ||
		v.PodmanBinary != "" ||
		v.CACertFile != "" ||
		v.InsecureTLS ||
		v.Timeout.Duration != 0 ||
		isDefined(md, "hooks", "victoriametrics", "endpoint") ||
		isDefined(md, "hooks", "victoriametrics", "podman_container") ||
		isDefined(md, "hooks", "victoriametrics", "podman_binary") ||
		isDefined(md, "hooks", "victoriametrics", "ca_cert_file") ||
		isDefined(md, "hooks", "victoriametrics", "insecure_tls") ||
		isDefined(md, "hooks", "victoriametrics", "timeout")
}

func vlogsHasFields(v VLogsHookConfig, md *toml.MetaData) bool {
	return v.Endpoint != "" ||
		v.PodmanPod != "" ||
		v.HelperImage != "" ||
		v.PodmanBinary != "" ||
		v.CACertFile != "" ||
		v.InsecureTLS ||
		v.Timeout.Duration != 0 ||
		isDefined(md, "hooks", "victorialogs", "endpoint") ||
		isDefined(md, "hooks", "victorialogs", "podman_pod") ||
		isDefined(md, "hooks", "victorialogs", "helper_image") ||
		isDefined(md, "hooks", "victorialogs", "podman_binary") ||
		isDefined(md, "hooks", "victorialogs", "ca_cert_file") ||
		isDefined(md, "hooks", "victorialogs", "insecure_tls") ||
		isDefined(md, "hooks", "victorialogs", "timeout")
}

func cleanTargetPath(p string) string {
	if strings.TrimSpace(p) == "" {
		return ""
	}
	return filepath.Clean(p)
}

func appendUniqueTargets(base, additions []string) []string {
	seen := make(map[string]bool, len(base)+len(additions))
	out := make([]string, 0, len(base)+len(additions))
	add := func(raw string) {
		cleaned := cleanTargetPath(raw)
		if cleaned == "" || seen[cleaned] {
			return
		}
		seen[cleaned] = true
		out = append(out, cleaned)
	}
	for _, s := range base {
		add(s)
	}
	for _, a := range additions {
		add(a)
	}
	return out
}

func appendUnique(base, additions []string) []string {
	seen := make(map[string]bool, len(base)+len(additions))
	out := make([]string, 0, len(base)+len(additions))
	add := func(s string) {
		if strings.TrimSpace(s) == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	for _, s := range base {
		add(s)
	}
	for _, a := range additions {
		add(a)
	}
	return out
}

func nonEmpty(primary, fallback string) string {
	if primary != "" {
		return primary
	}
	return fallback
}
