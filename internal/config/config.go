package config

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"
)

const (
	maxRetentionDays         = 36500
	defaultBackupExpectedAge = 26 * time.Hour
	maxDurationDays          = math.MaxInt64 / int64(24*time.Hour)
)

// Duration wraps time.Duration for TOML text decoding.
type Duration struct {
	time.Duration
}

// UnmarshalText parses a duration string such as "30m", "26h", or "7d".
func (d *Duration) UnmarshalText(text []byte) error {
	parsed, err := parseDuration(string(text))
	if err != nil {
		return fmt.Errorf("parse duration %q: %w", string(text), err)
	}
	d.Duration = parsed
	return nil
}

func parseDuration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("empty duration")
	}
	idx := strings.IndexByte(s, 'd')
	if idx < 0 {
		return time.ParseDuration(s)
	}
	sign := int64(1)
	dayPart := s[:idx]
	if strings.HasPrefix(dayPart, "-") {
		sign = -1
		dayPart = dayPart[1:]
	} else if strings.HasPrefix(dayPart, "+") {
		dayPart = dayPart[1:]
	}
	if dayPart == "" {
		return 0, errors.New("missing day count before 'd'")
	}
	days, err := strconv.ParseInt(dayPart, 10, 64)
	if err != nil || days < 0 || days > maxDurationDays {
		return 0, errors.New("day count out of range")
	}
	total := time.Duration(days) * 24 * time.Hour
	rem := s[idx+1:]
	if rem != "" {
		if strings.HasPrefix(rem, "+") || strings.HasPrefix(rem, "-") {
			return 0, errors.New("invalid sign after 'd'")
		}
		extra, err := time.ParseDuration(rem)
		if err != nil {
			return 0, err
		}
		if extra < 0 || int64(total) > math.MaxInt64-int64(extra) {
			return 0, errors.New("duration out of range")
		}
		total += extra
	}
	if sign < 0 {
		return -total, nil
	}
	return total, nil
}

// Config defines the complete configuration for restic-ops on one host.
type Config struct {
	Repository  RepositoryConfig        `toml:"repository"`
	Runtime     RuntimeConfig           `toml:"runtime"`
	Tools       ToolsConfig             `toml:"tools"`
	Telemetry   TelemetryConfig         `toml:"telemetry"`
	Backup      BackupConfig            `toml:"backup"`
	Hooks       HooksConfig             `toml:"hooks"`
	Maintenance MaintenanceConfig       `toml:"maintenance"`
	Mirrors     map[string]MirrorConfig `toml:"mirrors"`
	DropIns     []LoadedDropIn          `toml:"-"`
	meta        *toml.MetaData          `toml:"-"`
}

// HasDefinedKey reports whether key was explicitly set in config.toml.
func (c *Config) HasDefinedKey(key ...string) bool {
	return c != nil && isDefined(c.meta, key...)
}

// ToolsConfig defines managed binary downloads and updates for restic, rclone, and mc.
type ToolsConfig struct {
	Managed        bool     `toml:"managed"`
	Dir            string   `toml:"dir"`
	AutoUpdate     *bool    `toml:"auto_update"`
	UpdateInterval Duration `toml:"update_interval"`
	FailOnError    bool     `toml:"fail_on_error"`
	Timeout        Duration `toml:"timeout"`
}

// EffectiveAutoUpdate reports whether managed tools query for updates on cooldown.
func (c ToolsConfig) EffectiveAutoUpdate() bool {
	if c.AutoUpdate == nil {
		return true
	}
	return *c.AutoUpdate
}

// RepositoryConfig defines the restic binary, repository location, and credentials.
type RepositoryConfig struct {
	ResticBinary             string `toml:"restic_binary"`
	URI                      string `toml:"uri"`
	URIFile                  string `toml:"uri_file"`
	PasswordFile             string `toml:"password_file"`
	S3AccessKeyFile          string `toml:"s3_access_key_file"`
	S3SecretKeyFile          string `toml:"s3_secret_key_file"`
	CACertFile               string `toml:"ca_cert_file"`
	InsecureTLS              bool   `toml:"insecure_tls"`
	AllowInsecureSecretPerms bool   `toml:"allow_insecure_secret_perms"`
	AutoUpdate               bool   `toml:"auto_update"`
	AutoUpdateFailBackup     bool   `toml:"auto_update_fail_backup"`
}

// RuntimeConfig defines logging, locking, cache, drop-in, network wait, and host identity settings.
type RuntimeConfig struct {
	Hostname           string   `toml:"hostname"`
	LogDir             string   `toml:"log_dir"`
	LockDir            string   `toml:"lock_dir"`
	CacheDir           string   `toml:"cache_dir"`
	DropInDir          string   `toml:"dropin_dir"`
	LockTimeout        Duration `toml:"lock_timeout"`
	NetworkWaitTimeout Duration `toml:"network_wait_timeout"`
}

// TelemetryConfig defines optional metrics and log shipping endpoints.
type TelemetryConfig struct {
	Metrics MetricsConfig `toml:"metrics"`
	Logs    LogsConfig    `toml:"logs"`
}

// MetricsConfig defines a Prometheus import endpoint for VictoriaMetrics.
type MetricsConfig struct {
	Enabled     bool     `toml:"enabled"`
	Endpoint    string   `toml:"endpoint"`
	CACertFile  string   `toml:"ca_cert_file"`
	InsecureTLS bool     `toml:"insecure_tls"`
	Timeout     Duration `toml:"timeout"`
}

// LogsConfig defines a JSON-line ingestion endpoint for VictoriaLogs.
type LogsConfig struct {
	Enabled       bool     `toml:"enabled"`
	Endpoint      string   `toml:"endpoint"`
	CACertFile    string   `toml:"ca_cert_file"`
	InsecureTLS   bool     `toml:"insecure_tls"`
	Timeout       Duration `toml:"timeout"`
	BatchSize     int      `toml:"batch_size"`
	FlushInterval Duration `toml:"flush_interval"`
}

// BackupConfig defines the default host backup and optional named profiles.
type BackupConfig struct {
	Targets                []string                 `toml:"targets"`
	OneFileSystem          *bool                    `toml:"one_file_system"`
	UseVSS                 bool                     `toml:"use_vss"`
	ExcludeCaches          bool                     `toml:"exclude_caches"`
	ExcludeCaseInsensitive bool                     `toml:"exclude_case_insensitive"`
	Excludes               []string                 `toml:"excludes"`
	ExtraExcludes          []string                 `toml:"extra_excludes"`
	ExcludeFiles           []string                 `toml:"exclude_files"`
	HostOverride           string                   `toml:"host_override"`
	Tags                   []string                 `toml:"tags"`
	ExpectedMaxAge         Duration                 `toml:"expected_max_age"`
	PostChown              ChownConfig              `toml:"post_chown"`
	Profiles               map[string]BackupProfile `toml:"profiles"`
}

// BackupProfile defines a secondary set of backup targets, such as NAS shares.
type BackupProfile struct {
	Targets                []string    `toml:"targets"`
	OneFileSystem          *bool       `toml:"one_file_system"`
	UseVSS                 bool        `toml:"use_vss"`
	ExcludeCaches          bool        `toml:"exclude_caches"`
	ExcludeCaseInsensitive bool        `toml:"exclude_case_insensitive"`
	Excludes               []string    `toml:"excludes"`
	ExtraExcludes          []string    `toml:"extra_excludes"`
	ExcludeFiles           []string    `toml:"exclude_files"`
	HostOverride           string      `toml:"host_override"`
	Tags                   []string    `toml:"tags"`
	ExpectedMaxAge         Duration    `toml:"expected_max_age"`
	RunHooks               bool        `toml:"run_hooks"`
	PostChown              ChownConfig `toml:"post_chown"`
}

// EffectiveBackup holds resolved backup settings for one run.
type EffectiveBackup struct {
	Operation              string
	Targets                []string
	OneFileSystem          bool
	UseVSS                 bool
	ExcludeCaches          bool
	ExcludeCaseInsensitive bool
	Excludes               []string
	ExcludeFiles           []string
	HostOverride           string
	Tags                   []string
	ExpectedMaxAge         time.Duration
	RunHooks               bool
	PostChown              ChownConfig
}

// HooksConfig defines built-in snapshot modules and generic custom hooks.
type HooksConfig struct {
	SQLite          []SQLiteHookConfig `toml:"sqlite"`
	Proxmox         ProxmoxHookConfig  `toml:"proxmox"`
	OPNsense        OPNsenseHookConfig `toml:"opnsense"`
	VictoriaMetrics VMetricsHookConfig `toml:"victoriametrics"`
	VictoriaLogs    VLogsHookConfig    `toml:"victorialogs"`
	Pre             []CustomHookConfig `toml:"pre"`
	Post            []CustomHookConfig `toml:"post"`
}

// SQLiteHookConfig defines an online SQLite database backup with retention.
type SQLiteHookConfig struct {
	Name          string `toml:"name"`
	SourceDB      string `toml:"source_db"`
	BackupDir     string `toml:"backup_dir"`
	FilePrefix    string `toml:"file_prefix"`
	FileSuffix    string `toml:"file_suffix"`
	RetentionDays *int   `toml:"retention_days"`
	SQLiteBinary  string `toml:"sqlite_binary"`
}

// EffectiveRetentionDays returns the retention period in days, or 0 to disable pruning.
func (c SQLiteHookConfig) EffectiveRetentionDays() int {
	return effectiveNonNegativeInt(c.RetentionDays)
}

// ProxmoxHookConfig defines dumps for the Proxmox VE database and VM configurations.
type ProxmoxHookConfig struct {
	Enabled       bool   `toml:"enabled"`
	ConfigDB      string `toml:"config_db"`
	BackupDir     string `toml:"backup_dir"`
	RetentionDays *int   `toml:"retention_days"`
	DumpVMConfigs bool   `toml:"dump_vm_configs"`
	SQLiteBinary  string `toml:"sqlite_binary"`
	QMBinary      string `toml:"qm_binary"`
}

// EffectiveRetentionDays returns the retention period in days, or 0 to disable pruning.
func (c ProxmoxHookConfig) EffectiveRetentionDays() int {
	return effectiveNonNegativeInt(c.RetentionDays)
}

// OPNsenseHookConfig defines XML configuration downloads from an OPNsense router.
type OPNsenseHookConfig struct {
	Enabled       bool     `toml:"enabled"`
	Host          string   `toml:"host"`
	KeyFile       string   `toml:"key_file"`
	SecretFile    string   `toml:"secret_file"`
	BackupDir     string   `toml:"backup_dir"`
	FilePrefix    string   `toml:"file_prefix"`
	RetentionDays *int     `toml:"retention_days"`
	CACertFile    string   `toml:"ca_cert_file"`
	InsecureTLS   bool     `toml:"insecure_tls"`
	Timeout       Duration `toml:"timeout"`
}

// EffectiveRetentionDays returns the retention period in days, or 0 to disable pruning.
func (c OPNsenseHookConfig) EffectiveRetentionDays() int {
	return effectiveNonNegativeInt(c.RetentionDays)
}

// VMetricsHookConfig defines snapshot hooks for VictoriaMetrics.
type VMetricsHookConfig struct {
	Enabled         bool     `toml:"enabled"`
	Endpoint        string   `toml:"endpoint"`
	PodmanContainer string   `toml:"podman_container"`
	PodmanBinary    string   `toml:"podman_binary"`
	CACertFile      string   `toml:"ca_cert_file"`
	InsecureTLS     bool     `toml:"insecure_tls"`
	Timeout         Duration `toml:"timeout"`
}

// VLogsHookConfig defines snapshot hooks for VictoriaLogs.
type VLogsHookConfig struct {
	Enabled      bool     `toml:"enabled"`
	Endpoint     string   `toml:"endpoint"`
	PodmanPod    string   `toml:"podman_pod"`
	HelperImage  string   `toml:"helper_image"`
	PodmanBinary string   `toml:"podman_binary"`
	CACertFile   string   `toml:"ca_cert_file"`
	InsecureTLS  bool     `toml:"insecure_tls"`
	Timeout      Duration `toml:"timeout"`
}

// CustomHookConfig defines a command that runs before or after a backup.
type CustomHookConfig struct {
	Name    string   `toml:"name"`
	Command string   `toml:"command"`
	Args    []string `toml:"args"`
	Timeout Duration `toml:"timeout"`
}

// MaintenanceConfig defines server maintenance tasks.
type MaintenanceConfig struct {
	Forget        ForgetConfig             `toml:"forget"`
	Check         CheckConfig              `toml:"check"`
	Chown         ChownConfig              `toml:"chown"`
	StaleLocks    StaleLocksConfig         `toml:"stale_locks"`
	MetricsExport MetricsExportConfig      `toml:"metrics_export"`
	Rewrite       RewriteMaintenanceConfig `toml:"rewrite"`
}

// RewriteMaintenanceConfig defines the optional rewrite exclude configuration path.
type RewriteMaintenanceConfig struct {
	ConfigFile string `toml:"config_file"`
}

// ForgetConfig defines restic retention and pruning settings.
type ForgetConfig struct {
	KeepHourly  int      `toml:"keep_hourly"`
	KeepDaily   int      `toml:"keep_daily"`
	KeepWeekly  int      `toml:"keep_weekly"`
	KeepMonthly int      `toml:"keep_monthly"`
	KeepYearly  int      `toml:"keep_yearly"`
	KeepTags    []string `toml:"keep_tags"`
	Prune       *bool    `toml:"prune"`
}

// CheckConfig defines shard settings for repository integrity runs.
type CheckConfig struct {
	SubsetCount int `toml:"subset_count"`
}

// ChownConfig defines recursive ownership updates for a local repository path.
type ChownConfig struct {
	Enabled bool   `toml:"enabled"`
	Path    string `toml:"path"`
	UID     *int   `toml:"uid"`
	GID     *int   `toml:"gid"`
}

// EffectiveUID returns the configured UID, or -1 when unset.
func (c ChownConfig) EffectiveUID() int {
	if c.UID == nil {
		return -1
	}
	return *c.UID
}

// EffectiveGID returns the configured GID, or -1 when unset.
func (c ChownConfig) EffectiveGID() int {
	if c.GID == nil {
		return -1
	}
	return *c.GID
}

// StaleLocksConfig defines stale lock thresholds and unlock behavior.
type StaleLocksConfig struct {
	ExclusiveMaxAge     Duration `toml:"exclusive_max_age"`
	SharedMaxAge        Duration `toml:"shared_max_age"`
	ExitNonZeroOnUnlock bool     `toml:"exit_nonzero_on_unlock"`
}

// MetricsExportConfig defines snapshot age settings for metrics export.
type MetricsExportConfig struct {
	MaxSnapshotAgeDays *int `toml:"max_snapshot_age_days"`
}

// EffectiveMaxSnapshotAgeDays returns the maximum snapshot age in days, or 0 to disable expiration.
func (c MetricsExportConfig) EffectiveMaxSnapshotAgeDays() int {
	return effectiveNonNegativeInt(c.MaxSnapshotAgeDays)
}

// MirrorConfig defines one offsite mirror destination.
type MirrorConfig struct {
	Enabled      bool     `toml:"enabled"`
	Type         string   `toml:"type"`
	Binary       string   `toml:"binary"`
	ConfigFile   string   `toml:"config_file"`
	Source       string   `toml:"source"`
	Destination  string   `toml:"destination"`
	Transfers    int      `toml:"transfers"`
	DeleteDuring bool     `toml:"delete_during"`
	FastList     bool     `toml:"fast_list"`
	Cleanup      bool     `toml:"cleanup"`
	Remove       bool     `toml:"remove"`
	Overwrite    bool     `toml:"overwrite"`
	MaxAttempts  int      `toml:"max_attempts"`
	RetryDelay   Duration `toml:"retry_delay"`
	CACertFile   string   `toml:"ca_cert_file"`
	InsecureTLS  bool     `toml:"insecure_tls"`
}

// IntPtr returns a pointer to v.
func IntPtr(v int) *int { return &v }

func boolPtr(v bool) *bool { return &v }

func effectiveNonNegativeInt(v *int) int {
	if v == nil || *v <= 0 {
		return 0
	}
	return *v
}

// DefaultConfigPath returns the default path to config.toml for the current OS.
func DefaultConfigPath() string {
	return defaultConfigPathForOS(runtime.GOOS)
}

func defaultConfigPathForOS(goos string) string {
	if goos == "windows" {
		return `C:\restic\config.toml`
	}
	return "/etc/restic/config.toml"
}

// Load reads config.toml, merges drop-in files from runtime.dropin_dir, applies defaults, and validates all fields.
func Load(path string) (*Config, error) {
	data, err := readConfigFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	cfg, err := Parse(data, runtime.GOOS)
	if err != nil {
		return nil, err
	}
	if err := cfg.LoadDropIns(runtime.GOOS); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Parse decodes TOML bytes, applies defaults for goos, and validates all fields.
func Parse(data []byte, goos string) (*Config, error) {
	var cfg Config
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return nil, fmt.Errorf("decode config TOML: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		return nil, fmt.Errorf("unknown config keys: %s", strings.Join(keys, ", "))
	}

	cfg.meta = &md
	applyDefaults(&cfg, goos, &md)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func isDefined(md *toml.MetaData, key ...string) bool {
	return md != nil && md.IsDefined(key...)
}

func defaultToolBinaryForOS(tool, goos string) string {
	switch tool {
	case "restic":
		if goos == "windows" {
			return `C:\restic\restic.exe`
		}
		return "/usr/bin/restic"
	case "rclone":
		if goos == "windows" {
			return "rclone.exe"
		}
		return "/usr/bin/rclone"
	case "mc":
		if goos == "windows" {
			return "mc.exe"
		}
		return "/usr/local/bin/mc"
	default:
		return ""
	}
}

func toolBinaryFilename(tool, goos string) string {
	if goos == "windows" {
		return tool + ".exe"
	}
	return tool
}

func joinPathForOS(goos, dir, name string) string {
	if goos == "windows" {
		return strings.TrimRight(dir, `\/`) + `\` + name
	}
	return path.Join(dir, name)
}

func shouldManageResticBinary(binPath, defaultRestic, toolsDir, goos string) bool {
	if samePathForOS(binPath, defaultRestic, goos) {
		return true
	}
	parent := parentDirForOS(toolsDir, goos)
	if parent == "" {
		return false
	}
	parentRestic := joinPathForOS(goos, parent, toolBinaryFilename("restic", goos))
	return samePathForOS(binPath, parentRestic, goos)
}

func normalizePathForOS(p, goos string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	if goos == "windows" {
		s := strings.ReplaceAll(trimmed, `\`, "/")
		if isWindowsDrivePath(s) {
			drive := s[:2]
			rest := s[2:]
			if rest == "" {
				return drive
			}
			return drive + path.Clean(rest)
		}
		if strings.HasPrefix(s, "//") {
			rest := path.Clean(s[2:])
			if rest == "." || rest == "/" {
				return "//"
			}
			return "//" + strings.TrimPrefix(rest, "/")
		}
		return path.Clean(s)
	}
	return path.Clean(trimmed)
}

func samePathForOS(a, b, goos string) bool {
	na := normalizePathForOS(a, goos)
	nb := normalizePathForOS(b, goos)
	if na == "" || nb == "" {
		return false
	}
	if goos == "windows" {
		return strings.EqualFold(na, nb)
	}
	return na == nb
}

func parentDirForOS(dir, goos string) string {
	norm := normalizePathForOS(dir, goos)
	if norm == "" {
		return ""
	}
	if goos == "windows" {
		if isWindowsDrivePath(norm) {
			drive := norm[:2]
			rest := norm[2:]
			if rest == "" || rest == "/" {
				return ""
			}
			parent := path.Dir(rest)
			if parent == rest {
				return ""
			}
			if parent == "." {
				return drive
			}
			return drive + parent
		}
		if strings.HasPrefix(norm, "//") {
			rest := strings.TrimPrefix(norm, "//")
			if rest == "" {
				return ""
			}
			parent := path.Dir(rest)
			if parent == "." || parent == "/" || parent == rest {
				return ""
			}
			return "//" + parent
		}
		parent := path.Dir(norm)
		if parent == "." || parent == norm {
			return ""
		}
		return parent
	}
	parent := path.Dir(norm)
	if parent == "." || parent == norm {
		return ""
	}
	return parent
}

// BinaryPath returns the managed executable path for tool on the current OS.
func (c ToolsConfig) BinaryPath(tool string) string {
	return c.BinaryPathForOS(tool, runtime.GOOS)
}

// BinaryPathForOS returns the managed executable path for tool on goos.
func (c ToolsConfig) BinaryPathForOS(tool, goos string) string {
	dir := strings.TrimSpace(c.Dir)
	if dir == "" {
		return ""
	}
	return joinPathForOS(goos, dir, toolBinaryFilename(tool, goos))
}

// IsManagedBinary reports whether binPath matches the managed location for tool.
func (c ToolsConfig) IsManagedBinary(tool, binPath string) bool {
	if !c.Managed {
		return false
	}
	want := c.BinaryPath(tool)
	if want == "" || strings.TrimSpace(binPath) == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(binPath), filepath.Clean(want))
	}
	return filepath.Clean(binPath) == filepath.Clean(want)
}

// ManagedTools returns the configured managed tools required by this host in deterministic order.
func (c *Config) ManagedTools() []string {
	if !c.Tools.Managed {
		return nil
	}
	var out []string
	if c.Tools.IsManagedBinary("restic", c.Repository.ResticBinary) {
		out = append(out, "restic")
	}
	needRclone := false
	needMC := false
	for _, m := range c.Mirrors {
		if !m.Enabled {
			continue
		}
		if m.Type == "rclone" && c.Tools.IsManagedBinary("rclone", m.Binary) {
			needRclone = true
		}
		if m.Type == "mc" && c.Tools.IsManagedBinary("mc", m.Binary) {
			needMC = true
		}
	}
	if needRclone {
		out = append(out, "rclone")
	}
	if needMC {
		out = append(out, "mc")
	}
	return out
}

func applyDefaults(cfg *Config, goos string, md *toml.MetaData) {
	if cfg.Tools.Dir == "" {
		if goos == "windows" {
			cfg.Tools.Dir = `C:\restic\bin`
		} else {
			cfg.Tools.Dir = "/var/lib/restic-ops/bin"
		}
	}
	if cfg.Tools.AutoUpdate == nil {
		cfg.Tools.AutoUpdate = boolPtr(true)
	}
	if !isDefined(md, "tools", "update_interval") && cfg.Tools.UpdateInterval.Duration == 0 {
		cfg.Tools.UpdateInterval.Duration = 24 * time.Hour
	}
	if !isDefined(md, "tools", "timeout") && cfg.Tools.Timeout.Duration == 0 {
		cfg.Tools.Timeout.Duration = 2 * time.Minute
	}

	defaultRestic := defaultToolBinaryForOS("restic", goos)
	if cfg.Repository.ResticBinary == "" {
		cfg.Repository.ResticBinary = defaultRestic
	}
	if cfg.Tools.Managed && strings.TrimSpace(cfg.Tools.Dir) != "" &&
		shouldManageResticBinary(cfg.Repository.ResticBinary, defaultRestic, cfg.Tools.Dir, goos) {
		cfg.Repository.ResticBinary = cfg.Tools.BinaryPathForOS("restic", goos)
	}

	if cfg.Runtime.Hostname == "" {
		if h, err := os.Hostname(); err == nil {
			cfg.Runtime.Hostname = shortHostname(h)
		} else {
			cfg.Runtime.Hostname = "unknown"
		}
	}
	if cfg.Runtime.LogDir == "" {
		if goos == "windows" {
			cfg.Runtime.LogDir = `C:\restic\logs`
		} else {
			cfg.Runtime.LogDir = "/var/log/restic"
		}
	}
	if cfg.Runtime.LockDir == "" {
		if goos == "windows" {
			cfg.Runtime.LockDir = `C:\restic\locks`
		} else {
			cfg.Runtime.LockDir = "/run/lock/restic-ops"
		}
	}
	if !isDefined(md, "runtime", "dropin_dir") && cfg.Runtime.DropInDir == "" {
		if goos == "windows" {
			cfg.Runtime.DropInDir = `C:\restic\conf.d`
		} else {
			cfg.Runtime.DropInDir = "/etc/restic/conf.d"
		}
	}
	if !isDefined(md, "runtime", "lock_timeout") && cfg.Runtime.LockTimeout.Duration == 0 {
		cfg.Runtime.LockTimeout.Duration = 30 * time.Minute
	}
	if !isDefined(md, "runtime", "network_wait_timeout") && cfg.Runtime.NetworkWaitTimeout.Duration == 0 {
		cfg.Runtime.NetworkWaitTimeout.Duration = 5 * time.Minute
	}

	if !isDefined(md, "telemetry", "metrics", "timeout") && cfg.Telemetry.Metrics.Timeout.Duration == 0 {
		cfg.Telemetry.Metrics.Timeout.Duration = 10 * time.Second
	}
	if !isDefined(md, "telemetry", "logs", "timeout") && cfg.Telemetry.Logs.Timeout.Duration == 0 {
		cfg.Telemetry.Logs.Timeout.Duration = 10 * time.Second
	}
	if !isDefined(md, "telemetry", "logs", "batch_size") && cfg.Telemetry.Logs.BatchSize == 0 {
		cfg.Telemetry.Logs.BatchSize = 50
	}
	if !isDefined(md, "telemetry", "logs", "flush_interval") && cfg.Telemetry.Logs.FlushInterval.Duration == 0 {
		cfg.Telemetry.Logs.FlushInterval.Duration = 2 * time.Second
	}

	defaultOneFS := goos != "windows"
	if cfg.Backup.OneFileSystem == nil {
		cfg.Backup.OneFileSystem = boolPtr(defaultOneFS)
	}

	for name, prof := range cfg.Backup.Profiles {
		if prof.OneFileSystem == nil {
			prof.OneFileSystem = boolPtr(defaultOneFS)
		}
		cfg.Backup.Profiles[name] = prof
	}

	applyHookDefaults(&cfg.Hooks, goos, md)

	if cfg.Maintenance.Forget.Prune == nil {
		cfg.Maintenance.Forget.Prune = boolPtr(true)
	}
	if !isDefined(md, "maintenance", "forget", "keep_hourly") &&
		!isDefined(md, "maintenance", "forget", "keep_daily") &&
		!isDefined(md, "maintenance", "forget", "keep_weekly") &&
		!isDefined(md, "maintenance", "forget", "keep_monthly") &&
		!isDefined(md, "maintenance", "forget", "keep_yearly") &&
		cfg.Maintenance.Forget.KeepHourly == 0 &&
		cfg.Maintenance.Forget.KeepDaily == 0 &&
		cfg.Maintenance.Forget.KeepWeekly == 0 &&
		cfg.Maintenance.Forget.KeepMonthly == 0 &&
		cfg.Maintenance.Forget.KeepYearly == 0 {
		cfg.Maintenance.Forget.KeepHourly = 6
		cfg.Maintenance.Forget.KeepDaily = 6
		cfg.Maintenance.Forget.KeepWeekly = 7
		cfg.Maintenance.Forget.KeepMonthly = 15
		cfg.Maintenance.Forget.KeepYearly = 24
		if len(cfg.Maintenance.Forget.KeepTags) == 0 {
			cfg.Maintenance.Forget.KeepTags = []string{"indef"}
		}
	}

	if !isDefined(md, "maintenance", "check", "subset_count") && cfg.Maintenance.Check.SubsetCount == 0 {
		cfg.Maintenance.Check.SubsetCount = 7
	}
	if !isDefined(md, "maintenance", "stale_locks", "exclusive_max_age") && cfg.Maintenance.StaleLocks.ExclusiveMaxAge.Duration == 0 {
		cfg.Maintenance.StaleLocks.ExclusiveMaxAge.Duration = 4 * time.Hour
	}
	if !isDefined(md, "maintenance", "stale_locks", "shared_max_age") && cfg.Maintenance.StaleLocks.SharedMaxAge.Duration == 0 {
		cfg.Maintenance.StaleLocks.SharedMaxAge.Duration = 8 * time.Hour
	}
	if cfg.Maintenance.MetricsExport.MaxSnapshotAgeDays == nil {
		cfg.Maintenance.MetricsExport.MaxSnapshotAgeDays = IntPtr(60)
	}
	if !isDefined(md, "backup", "expected_max_age") && cfg.Backup.ExpectedMaxAge.Duration == 0 {
		cfg.Backup.ExpectedMaxAge.Duration = defaultBackupExpectedAge
	}

	for name, m := range cfg.Mirrors {
		if m.Type == "rclone" {
			defaultBin := defaultToolBinaryForOS("rclone", goos)
			if m.Binary == "" {
				m.Binary = defaultBin
			}
			if cfg.Tools.Managed && samePathForOS(m.Binary, defaultBin, goos) && strings.TrimSpace(cfg.Tools.Dir) != "" {
				m.Binary = cfg.Tools.BinaryPathForOS("rclone", goos)
			}
			if !isDefined(md, "mirrors", name, "transfers") && m.Transfers == 0 {
				m.Transfers = 32
			}
		}
		if m.Type == "mc" {
			defaultBin := defaultToolBinaryForOS("mc", goos)
			if m.Binary == "" {
				m.Binary = defaultBin
			}
			if cfg.Tools.Managed && samePathForOS(m.Binary, defaultBin, goos) && strings.TrimSpace(cfg.Tools.Dir) != "" {
				m.Binary = cfg.Tools.BinaryPathForOS("mc", goos)
			}
			if !isDefined(md, "mirrors", name, "max_attempts") && m.MaxAttempts == 0 {
				m.MaxAttempts = 5
			}
			if !isDefined(md, "mirrors", name, "retry_delay") && m.RetryDelay.Duration == 0 {
				m.RetryDelay.Duration = 5 * time.Second
			}
		}
		cfg.Mirrors[name] = m
	}
}

func applyHookDefaults(h *HooksConfig, goos string, md *toml.MetaData) {
	for i := range h.SQLite {
		if h.SQLite[i].SQLiteBinary == "" {
			h.SQLite[i].SQLiteBinary = "sqlite3"
		}
		if h.SQLite[i].FileSuffix == "" {
			h.SQLite[i].FileSuffix = ".sqlite3"
		}
		if h.SQLite[i].RetentionDays == nil {
			h.SQLite[i].RetentionDays = IntPtr(10)
		}
	}

	if h.Proxmox.Enabled {
		if h.Proxmox.ConfigDB == "" {
			h.Proxmox.ConfigDB = "/var/lib/pve-cluster/config.db"
		}
		if h.Proxmox.BackupDir == "" {
			h.Proxmox.BackupDir = "/var/local/pve_backups"
		}
		if h.Proxmox.RetentionDays == nil {
			h.Proxmox.RetentionDays = IntPtr(30)
		}
		if h.Proxmox.SQLiteBinary == "" {
			h.Proxmox.SQLiteBinary = "sqlite3"
		}
		if h.Proxmox.QMBinary == "" {
			h.Proxmox.QMBinary = "/usr/sbin/qm"
		}
	}

	if h.OPNsense.Enabled {
		if h.OPNsense.BackupDir == "" {
			if goos == "windows" {
				h.OPNsense.BackupDir = `C:\restic\opnsense`
			} else {
				h.OPNsense.BackupDir = "/var/local/opnsense"
			}
		}
		if h.OPNsense.FilePrefix == "" {
			h.OPNsense.FilePrefix = "opnsense-router-config-"
		}
		if h.OPNsense.RetentionDays == nil {
			h.OPNsense.RetentionDays = IntPtr(30)
		}
		if !isDefined(md, "hooks", "opnsense", "timeout") && h.OPNsense.Timeout.Duration == 0 {
			h.OPNsense.Timeout.Duration = 30 * time.Second
		}
	}

	if h.VictoriaMetrics.Enabled {
		if h.VictoriaMetrics.Endpoint == "" {
			h.VictoriaMetrics.Endpoint = "http://127.0.0.1:8428"
		}
		if h.VictoriaMetrics.PodmanBinary == "" {
			h.VictoriaMetrics.PodmanBinary = "podman"
		}
		if !isDefined(md, "hooks", "victoriametrics", "timeout") && h.VictoriaMetrics.Timeout.Duration == 0 {
			h.VictoriaMetrics.Timeout.Duration = 30 * time.Second
		}
	}

	if h.VictoriaLogs.Enabled {
		if h.VictoriaLogs.Endpoint == "" {
			h.VictoriaLogs.Endpoint = "http://127.0.0.1:9428"
		}
		if h.VictoriaLogs.HelperImage == "" {
			h.VictoriaLogs.HelperImage = "alpine"
		}
		if h.VictoriaLogs.PodmanBinary == "" {
			h.VictoriaLogs.PodmanBinary = "podman"
		}
		if !isDefined(md, "hooks", "victorialogs", "timeout") && h.VictoriaLogs.Timeout.Duration == 0 {
			h.VictoriaLogs.Timeout.Duration = 30 * time.Second
		}
	}
}

// Validate enforces static configuration rules without reading external files or network endpoints.
func (c *Config) Validate() error {
	var errs []error
	addErr := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}

	if isWhitespaceOnly(c.Repository.ResticBinary) {
		errs = append(errs, errors.New("repository.restic_binary must not be whitespace-only"))
	}
	hasURI := strings.TrimSpace(c.Repository.URI) != ""
	hasURIFile := strings.TrimSpace(c.Repository.URIFile) != ""
	if !hasURI && !hasURIFile {
		errs = append(errs, errors.New("set repository.uri or repository.uri_file"))
	}
	if hasURI && hasURIFile {
		errs = append(errs, errors.New("set only one of repository.uri or repository.uri_file"))
	}
	if strings.TrimSpace(c.Repository.PasswordFile) == "" {
		errs = append(errs, errors.New("set repository.password_file"))
	}
	if (strings.TrimSpace(c.Repository.S3AccessKeyFile) == "") != (strings.TrimSpace(c.Repository.S3SecretKeyFile) == "") {
		errs = append(errs, errors.New("set both repository.s3_access_key_file and repository.s3_secret_key_file"))
	}
	addErr(checkTLS("repository", c.Repository.CACertFile, c.Repository.InsecureTLS))

	if isWhitespaceOnly(c.Runtime.Hostname) {
		errs = append(errs, errors.New("runtime.hostname must not be whitespace-only"))
	}
	if isWhitespaceOnly(c.Runtime.LogDir) {
		errs = append(errs, errors.New("runtime.log_dir must not be whitespace-only"))
	}
	if strings.ContainsRune(c.Runtime.LogDir, 0) {
		errs = append(errs, errors.New("runtime.log_dir contains a null byte"))
	}
	if isWhitespaceOnly(c.Runtime.LockDir) {
		errs = append(errs, errors.New("runtime.lock_dir must not be whitespace-only"))
	}
	if strings.ContainsRune(c.Runtime.LockDir, 0) {
		errs = append(errs, errors.New("runtime.lock_dir contains a null byte"))
	}
	if isWhitespaceOnly(c.Runtime.CacheDir) {
		errs = append(errs, errors.New("runtime.cache_dir must not be whitespace-only"))
	}
	if strings.ContainsRune(c.Runtime.CacheDir, 0) {
		errs = append(errs, errors.New("runtime.cache_dir contains a null byte"))
	}
	if isWhitespaceOnly(c.Runtime.DropInDir) {
		errs = append(errs, errors.New("runtime.dropin_dir must not be whitespace-only"))
	}
	if strings.ContainsRune(c.Runtime.DropInDir, 0) {
		errs = append(errs, errors.New("runtime.dropin_dir contains a null byte"))
	}
	if c.Runtime.LockTimeout.Duration <= 0 {
		errs = append(errs, errors.New("runtime.lock_timeout must be positive"))
	}
	if c.Runtime.NetworkWaitTimeout.Duration < 0 {
		errs = append(errs, errors.New("runtime.network_wait_timeout must not be negative"))
	}

	if isWhitespaceOnly(c.Tools.Dir) {
		errs = append(errs, errors.New("tools.dir must not be whitespace-only"))
	}
	if strings.ContainsRune(c.Tools.Dir, 0) {
		errs = append(errs, errors.New("tools.dir contains a null byte"))
	}
	if c.Tools.Managed {
		addErr(checkChownPath("tools.dir", c.Tools.Dir))
	}
	if c.Tools.UpdateInterval.Duration < 0 {
		errs = append(errs, errors.New("tools.update_interval must not be negative"))
	}
	if c.Tools.Timeout.Duration <= 0 {
		errs = append(errs, errors.New("tools.timeout must be positive"))
	}

	if c.Telemetry.Metrics.Timeout.Duration <= 0 {
		errs = append(errs, errors.New("telemetry.metrics.timeout must be positive"))
	}
	addErr(checkTLS("telemetry.metrics", c.Telemetry.Metrics.CACertFile, c.Telemetry.Metrics.InsecureTLS))
	if c.Telemetry.Metrics.Enabled && strings.TrimSpace(c.Telemetry.Metrics.Endpoint) == "" {
		errs = append(errs, errors.New("set telemetry.metrics.endpoint when you enable telemetry.metrics"))
	} else if c.Telemetry.Metrics.Endpoint != "" {
		addErr(checkHTTPURL("telemetry.metrics.endpoint", c.Telemetry.Metrics.Endpoint))
	}

	if c.Telemetry.Logs.Timeout.Duration <= 0 {
		errs = append(errs, errors.New("telemetry.logs.timeout must be positive"))
	}
	if c.Telemetry.Logs.FlushInterval.Duration <= 0 {
		errs = append(errs, errors.New("telemetry.logs.flush_interval must be positive"))
	}
	if c.Telemetry.Logs.BatchSize <= 0 {
		errs = append(errs, errors.New("telemetry.logs.batch_size must be positive"))
	}
	addErr(checkTLS("telemetry.logs", c.Telemetry.Logs.CACertFile, c.Telemetry.Logs.InsecureTLS))
	if c.Telemetry.Logs.Enabled && strings.TrimSpace(c.Telemetry.Logs.Endpoint) == "" {
		errs = append(errs, errors.New("set telemetry.logs.endpoint when you enable telemetry.logs"))
	} else if c.Telemetry.Logs.Endpoint != "" {
		addErr(checkHTTPURL("telemetry.logs.endpoint", c.Telemetry.Logs.Endpoint))
	}

	if c.Maintenance.Forget.KeepHourly < 0 {
		errs = append(errs, errors.New("maintenance.forget.keep_hourly must not be negative"))
	}
	if c.Maintenance.Forget.KeepDaily < 0 {
		errs = append(errs, errors.New("maintenance.forget.keep_daily must not be negative"))
	}
	if c.Maintenance.Forget.KeepWeekly < 0 {
		errs = append(errs, errors.New("maintenance.forget.keep_weekly must not be negative"))
	}
	if c.Maintenance.Forget.KeepMonthly < 0 {
		errs = append(errs, errors.New("maintenance.forget.keep_monthly must not be negative"))
	}
	if c.Maintenance.Forget.KeepYearly < 0 {
		errs = append(errs, errors.New("maintenance.forget.keep_yearly must not be negative"))
	}

	if c.Maintenance.Check.SubsetCount < 1 {
		errs = append(errs, errors.New("maintenance.check.subset_count must be at least 1"))
	}
	errs = append(errs, checkChown("maintenance.chown", c.Maintenance.Chown)...)
	if c.Maintenance.StaleLocks.ExclusiveMaxAge.Duration <= 0 {
		errs = append(errs, errors.New("maintenance.stale_locks.exclusive_max_age must be positive"))
	}
	if c.Maintenance.StaleLocks.SharedMaxAge.Duration <= 0 {
		errs = append(errs, errors.New("maintenance.stale_locks.shared_max_age must be positive"))
	}
	if c.Maintenance.MetricsExport.MaxSnapshotAgeDays != nil {
		days := *c.Maintenance.MetricsExport.MaxSnapshotAgeDays
		if days < 0 || days > maxRetentionDays {
			errs = append(errs, fmt.Errorf("maintenance.metrics_export.max_snapshot_age_days must be between 0 and %d", maxRetentionDays))
		}
	}
	if isWhitespaceOnly(c.Maintenance.Rewrite.ConfigFile) {
		errs = append(errs, errors.New("maintenance.rewrite.config_file must not be whitespace-only"))
	}
	if strings.ContainsRune(c.Maintenance.Rewrite.ConfigFile, 0) {
		errs = append(errs, errors.New("maintenance.rewrite.config_file contains a null byte"))
	}

	if c.Backup.ExpectedMaxAge.Duration <= 0 {
		errs = append(errs, errors.New("backup.expected_max_age must be positive"))
	}
	errs = append(errs, checkChown("backup.post_chown", c.Backup.PostChown)...)

	profileNames := make([]string, 0, len(c.Backup.Profiles))
	for name := range c.Backup.Profiles {
		profileNames = append(profileNames, name)
	}
	sort.Strings(profileNames)
	for _, name := range profileNames {
		prof := c.Backup.Profiles[name]
		if !isSafeName(name) {
			errs = append(errs, fmt.Errorf("backup profile name %q contains invalid characters", name))
		}
		if len(appendUniqueTargets(nil, prof.Targets)) == 0 {
			errs = append(errs, fmt.Errorf("backup profile %q requires at least one target", name))
		}
		if prof.ExpectedMaxAge.Duration < 0 || (prof.ExpectedMaxAge.Duration == 0 && isDefined(c.meta, "backup", "profiles", name, "expected_max_age")) {
			errs = append(errs, fmt.Errorf("backup.profiles.%s.expected_max_age must be positive", name))
		}
		errs = append(errs, checkChown(fmt.Sprintf("backup.profiles.%s.post_chown", name), prof.PostChown)...)
	}

	errs = append(errs, checkHooks(c.Hooks)...)

	mirrorNames := make([]string, 0, len(c.Mirrors))
	for name := range c.Mirrors {
		mirrorNames = append(mirrorNames, name)
	}
	sort.Strings(mirrorNames)
	for _, name := range mirrorNames {
		m := c.Mirrors[name]
		if !isSafeName(name) {
			errs = append(errs, fmt.Errorf("mirror name %q contains invalid characters", name))
		}
		if isWhitespaceOnly(m.Binary) {
			errs = append(errs, fmt.Errorf("mirrors.%s.binary must not be whitespace-only", name))
		}
		addErr(checkTLS(fmt.Sprintf("mirrors.%s", name), m.CACertFile, m.InsecureTLS))
		if m.Type == "mc" {
			if strings.TrimSpace(m.CACertFile) != "" {
				errs = append(errs, fmt.Errorf("mirrors.%s: mc does not support ca_cert_file. Install the CA certificate in ~/.mc/certs/CAs or the OS trust store", name))
			}
			if strings.TrimSpace(m.ConfigFile) != "" {
				errs = append(errs, fmt.Errorf("mirrors.%s: mc does not support config_file", name))
			}
		}
		if m.Transfers < 0 {
			errs = append(errs, fmt.Errorf("mirrors.%s.transfers must not be negative", name))
		} else if m.Type == "rclone" && m.Transfers <= 0 {
			errs = append(errs, fmt.Errorf("mirrors.%s.transfers must be positive", name))
		}
		if m.MaxAttempts < 0 {
			errs = append(errs, fmt.Errorf("mirrors.%s.max_attempts must not be negative", name))
		} else if m.Type == "mc" && m.MaxAttempts <= 0 {
			errs = append(errs, fmt.Errorf("mirrors.%s.max_attempts must be positive", name))
		}
		if m.RetryDelay.Duration < 0 {
			errs = append(errs, fmt.Errorf("mirrors.%s.retry_delay must not be negative", name))
		} else if m.Type == "mc" && m.RetryDelay.Duration <= 0 {
			errs = append(errs, fmt.Errorf("mirrors.%s.retry_delay must be positive", name))
		}
		if !m.Enabled {
			continue
		}
		if m.Type != "rclone" && m.Type != "mc" {
			errs = append(errs, fmt.Errorf("mirror %q has unsupported type %q (expected rclone or mc)", name, m.Type))
		}
		if strings.TrimSpace(m.Source) == "" || strings.TrimSpace(m.Destination) == "" {
			errs = append(errs, fmt.Errorf("mirror %q requires source and destination", name))
		}
	}

	return errors.Join(errs...)
}

func checkHooks(h HooksConfig) []error {
	var errs []error
	addErr := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}

	seenSQLite := make(map[string]bool, len(h.SQLite))
	for i, s := range h.SQLite {
		if strings.TrimSpace(s.SourceDB) == "" || strings.TrimSpace(s.BackupDir) == "" || strings.TrimSpace(s.FilePrefix) == "" {
			errs = append(errs, fmt.Errorf("hooks.sqlite[%d] requires source_db, backup_dir, and file_prefix", i))
		}
		if isWhitespaceOnly(s.SQLiteBinary) {
			errs = append(errs, fmt.Errorf("hooks.sqlite[%d].sqlite_binary must not be whitespace-only", i))
		}
		if isWhitespaceOnly(s.FileSuffix) {
			errs = append(errs, fmt.Errorf("hooks.sqlite[%d].file_suffix must not be whitespace-only", i))
		}
		addErr(checkFilenameFragment(fmt.Sprintf("hooks.sqlite[%d].file_prefix", i), s.FilePrefix))
		addErr(checkFilenameFragment(fmt.Sprintf("hooks.sqlite[%d].file_suffix", i), s.FileSuffix))
		addErr(checkRetentionDays(fmt.Sprintf("hooks.sqlite[%d].retention_days", i), s.RetentionDays))
		hookName := effectiveHookName(s.Name, s.SourceDB)
		if hookName != "" {
			if seenSQLite[hookName] {
				errs = append(errs, fmt.Errorf("hooks.sqlite contains duplicate name %q", hookName))
			}
			seenSQLite[hookName] = true
		}
	}

	addErr(checkRetentionDays("hooks.proxmox.retention_days", h.Proxmox.RetentionDays))
	if isWhitespaceOnly(h.Proxmox.SQLiteBinary) {
		errs = append(errs, errors.New("hooks.proxmox.sqlite_binary must not be whitespace-only"))
	}
	if isWhitespaceOnly(h.Proxmox.QMBinary) {
		errs = append(errs, errors.New("hooks.proxmox.qm_binary must not be whitespace-only"))
	}
	if h.Proxmox.Enabled {
		if strings.TrimSpace(h.Proxmox.ConfigDB) == "" {
			errs = append(errs, errors.New("set hooks.proxmox.config_db when you enable hooks.proxmox"))
		}
		if strings.TrimSpace(h.Proxmox.BackupDir) == "" {
			errs = append(errs, errors.New("set hooks.proxmox.backup_dir when you enable hooks.proxmox"))
		}
	}

	addErr(checkTLS("hooks.opnsense", h.OPNsense.CACertFile, h.OPNsense.InsecureTLS))
	addErr(checkRetentionDays("hooks.opnsense.retention_days", h.OPNsense.RetentionDays))
	if h.OPNsense.FilePrefix != "" {
		addErr(checkFilenameFragment("hooks.opnsense.file_prefix", h.OPNsense.FilePrefix))
	}
	if h.OPNsense.Timeout.Duration < 0 {
		errs = append(errs, errors.New("hooks.opnsense.timeout must not be negative"))
	} else if h.OPNsense.Enabled && h.OPNsense.Timeout.Duration <= 0 {
		errs = append(errs, errors.New("hooks.opnsense.timeout must be positive when you enable hooks.opnsense"))
	}
	if h.OPNsense.Enabled {
		if strings.TrimSpace(h.OPNsense.Host) == "" ||
			strings.TrimSpace(h.OPNsense.KeyFile) == "" ||
			strings.TrimSpace(h.OPNsense.SecretFile) == "" {
			errs = append(errs, errors.New("hooks.opnsense requires host, key_file, and secret_file when you enable hooks.opnsense"))
		}
		if strings.TrimSpace(h.OPNsense.BackupDir) == "" {
			errs = append(errs, errors.New("set hooks.opnsense.backup_dir when you enable hooks.opnsense"))
		}
		if strings.TrimSpace(h.OPNsense.FilePrefix) == "" {
			errs = append(errs, errors.New("set hooks.opnsense.file_prefix when you enable hooks.opnsense"))
		}
	}
	if h.OPNsense.Host != "" && (!h.OPNsense.Enabled || strings.TrimSpace(h.OPNsense.Host) != "") {
		addErr(checkOPNsenseHost("hooks.opnsense.host", h.OPNsense.Host))
	}

	addErr(checkTLS("hooks.victoriametrics", h.VictoriaMetrics.CACertFile, h.VictoriaMetrics.InsecureTLS))
	if isWhitespaceOnly(h.VictoriaMetrics.PodmanBinary) {
		errs = append(errs, errors.New("hooks.victoriametrics.podman_binary must not be whitespace-only"))
	}
	addErr(checkPodmanToken("hooks.victoriametrics.podman_container", h.VictoriaMetrics.PodmanContainer))
	if strings.TrimSpace(h.VictoriaMetrics.PodmanContainer) != "" &&
		(strings.TrimSpace(h.VictoriaMetrics.CACertFile) != "" || h.VictoriaMetrics.InsecureTLS) {
		errs = append(errs, errors.New("hooks.victoriametrics: podman_container mode does not support ca_cert_file or insecure_tls"))
	}
	if h.VictoriaMetrics.Timeout.Duration < 0 {
		errs = append(errs, errors.New("hooks.victoriametrics.timeout must not be negative"))
	} else if h.VictoriaMetrics.Enabled && h.VictoriaMetrics.Timeout.Duration <= 0 {
		errs = append(errs, errors.New("hooks.victoriametrics.timeout must be positive when you enable hooks.victoriametrics"))
	}
	if h.VictoriaMetrics.Enabled && strings.TrimSpace(h.VictoriaMetrics.Endpoint) == "" {
		errs = append(errs, errors.New("set hooks.victoriametrics.endpoint when you enable hooks.victoriametrics"))
	} else if h.VictoriaMetrics.Endpoint != "" {
		addErr(checkBaseHTTPURL("hooks.victoriametrics.endpoint", h.VictoriaMetrics.Endpoint))
	}

	addErr(checkTLS("hooks.victorialogs", h.VictoriaLogs.CACertFile, h.VictoriaLogs.InsecureTLS))
	if isWhitespaceOnly(h.VictoriaLogs.PodmanBinary) {
		errs = append(errs, errors.New("hooks.victorialogs.podman_binary must not be whitespace-only"))
	}
	addErr(checkPodmanToken("hooks.victorialogs.podman_pod", h.VictoriaLogs.PodmanPod))
	addErr(checkPodmanToken("hooks.victorialogs.helper_image", h.VictoriaLogs.HelperImage))
	if strings.TrimSpace(h.VictoriaLogs.PodmanPod) != "" &&
		(strings.TrimSpace(h.VictoriaLogs.CACertFile) != "" || h.VictoriaLogs.InsecureTLS) {
		errs = append(errs, errors.New("hooks.victorialogs: podman_pod mode does not support ca_cert_file or insecure_tls"))
	}
	if h.VictoriaLogs.Timeout.Duration < 0 {
		errs = append(errs, errors.New("hooks.victorialogs.timeout must not be negative"))
	} else if h.VictoriaLogs.Enabled && h.VictoriaLogs.Timeout.Duration <= 0 {
		errs = append(errs, errors.New("hooks.victorialogs.timeout must be positive when you enable hooks.victorialogs"))
	}
	if h.VictoriaLogs.Enabled && strings.TrimSpace(h.VictoriaLogs.Endpoint) == "" {
		errs = append(errs, errors.New("set hooks.victorialogs.endpoint when you enable hooks.victorialogs"))
	} else if h.VictoriaLogs.Endpoint != "" {
		addErr(checkBaseHTTPURL("hooks.victorialogs.endpoint", h.VictoriaLogs.Endpoint))
	}

	seenPre := make(map[string]bool, len(h.Pre))
	for i, hook := range h.Pre {
		if strings.TrimSpace(hook.Command) == "" {
			errs = append(errs, fmt.Errorf("set hooks.pre[%d].command", i))
		}
		if hook.Timeout.Duration < 0 {
			errs = append(errs, fmt.Errorf("hooks.pre[%d].timeout must not be negative", i))
		}
		hookName := effectiveHookName(hook.Name, hook.Command)
		if hookName != "" {
			if seenPre[hookName] {
				errs = append(errs, fmt.Errorf("hooks.pre contains duplicate name %q", hookName))
			}
			seenPre[hookName] = true
		}
	}

	seenPost := make(map[string]bool, len(h.Post))
	for i, hook := range h.Post {
		if strings.TrimSpace(hook.Command) == "" {
			errs = append(errs, fmt.Errorf("set hooks.post[%d].command", i))
		}
		if hook.Timeout.Duration < 0 {
			errs = append(errs, fmt.Errorf("hooks.post[%d].timeout must not be negative", i))
		}
		hookName := effectiveHookName(hook.Name, hook.Command)
		if hookName != "" {
			if seenPost[hookName] {
				errs = append(errs, fmt.Errorf("hooks.post contains duplicate name %q", hookName))
			}
			seenPost[hookName] = true
		}
	}

	return errs
}

func isWhitespaceOnly(s string) bool {
	return s != "" && strings.TrimSpace(s) == ""
}

// ResolveBackup returns the effective backup settings for the default backup or a named profile.
func (c *Config) ResolveBackup(profileName string) (EffectiveBackup, error) {
	if profileName == "" {
		targets := appendUniqueTargets(nil, c.Backup.Targets)
		if len(targets) == 0 {
			return EffectiveBackup{}, errors.New("backup.targets is empty")
		}
		return EffectiveBackup{
			Operation:              "backup",
			Targets:                targets,
			OneFileSystem:          resolveOneFileSystem(c.Backup.OneFileSystem),
			UseVSS:                 c.Backup.UseVSS,
			ExcludeCaches:          c.Backup.ExcludeCaches,
			ExcludeCaseInsensitive: c.Backup.ExcludeCaseInsensitive,
			Excludes:               appendUnique(appendUnique(nil, c.Backup.Excludes), c.Backup.ExtraExcludes),
			ExcludeFiles:           append([]string(nil), c.Backup.ExcludeFiles...),
			HostOverride:           c.Backup.HostOverride,
			Tags:                   append([]string(nil), c.Backup.Tags...),
			ExpectedMaxAge:         effectiveBackupExpectedMaxAge(c.Backup.ExpectedMaxAge.Duration, 0),
			RunHooks:               true,
			PostChown:              c.Backup.PostChown,
		}, nil
	}

	prof, ok := c.Backup.Profiles[profileName]
	if !ok {
		return EffectiveBackup{}, fmt.Errorf("unknown backup profile %q", profileName)
	}
	targets := appendUniqueTargets(nil, prof.Targets)
	if len(targets) == 0 {
		return EffectiveBackup{}, fmt.Errorf("backup profile %q has no targets", profileName)
	}
	return EffectiveBackup{
		Operation:              "backup-" + profileName,
		Targets:                targets,
		OneFileSystem:          resolveOneFileSystem(prof.OneFileSystem),
		UseVSS:                 prof.UseVSS,
		ExcludeCaches:          prof.ExcludeCaches,
		ExcludeCaseInsensitive: prof.ExcludeCaseInsensitive,
		Excludes:               appendUnique(appendUnique(nil, prof.Excludes), prof.ExtraExcludes),
		ExcludeFiles:           append([]string(nil), prof.ExcludeFiles...),
		HostOverride:           prof.HostOverride,
		Tags:                   append([]string(nil), prof.Tags...),
		ExpectedMaxAge:         effectiveBackupExpectedMaxAge(c.Backup.ExpectedMaxAge.Duration, prof.ExpectedMaxAge.Duration),
		RunHooks:               prof.RunHooks,
		PostChown:              prof.PostChown,
	}, nil
}

func effectiveBackupExpectedMaxAge(base, override time.Duration) time.Duration {
	if override > 0 {
		return override
	}
	if base > 0 {
		return base
	}
	return defaultBackupExpectedAge
}

// SecretFiles returns configured secret file paths in deterministic, deduplicated order.
func (c *Config) SecretFiles() []string {
	var paths []string
	seen := make(map[string]bool)
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		cleaned := filepath.Clean(p)
		if seen[cleaned] {
			return
		}
		seen[cleaned] = true
		paths = append(paths, cleaned)
	}
	add(c.Repository.URIFile)
	add(c.Repository.PasswordFile)
	add(c.Repository.S3AccessKeyFile)
	add(c.Repository.S3SecretKeyFile)
	if c.Hooks.OPNsense.Enabled {
		add(c.Hooks.OPNsense.KeyFile)
		add(c.Hooks.OPNsense.SecretFile)
	}
	mirrorNames := make([]string, 0, len(c.Mirrors))
	for name := range c.Mirrors {
		mirrorNames = append(mirrorNames, name)
	}
	sort.Strings(mirrorNames)
	for _, name := range mirrorNames {
		m := c.Mirrors[name]
		if m.Enabled && m.ConfigFile != "" {
			add(m.ConfigFile)
		}
	}
	return paths
}

func resolveOneFileSystem(v *bool) bool {
	if v != nil {
		return *v
	}
	return runtime.GOOS != "windows"
}

func checkChown(prefix string, ch ChownConfig) []error {
	var errs []error
	if ch.UID != nil && *ch.UID < -1 {
		errs = append(errs, fmt.Errorf("%s.uid must be at least -1", prefix))
	}
	if ch.GID != nil && *ch.GID < -1 {
		errs = append(errs, fmt.Errorf("%s.gid must be at least -1", prefix))
	}
	if !ch.Enabled {
		return errs
	}
	if err := checkChownPath(prefix+".path", ch.Path); err != nil {
		errs = append(errs, err)
	}
	if ch.EffectiveUID() < 0 && ch.EffectiveGID() < 0 {
		errs = append(errs, fmt.Errorf("%s requires uid or gid of at least 0 when you enable %s", prefix, prefix))
	}
	return errs
}

func checkChownPath(field, raw string) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("set %s", field)
	}
	if strings.ContainsRune(raw, 0) {
		return fmt.Errorf("%s contains a null byte", field)
	}
	if isWindowsDrivePath(raw) {
		if len(raw) < 3 || (raw[2] != '\\' && raw[2] != '/') {
			return fmt.Errorf("%s must be an absolute path", field)
		}
		rest := path.Clean(strings.ReplaceAll(raw[2:], `\`, "/"))
		if rest == "/" || rest == "." || rest == "" {
			return fmt.Errorf("%s must not be a bare drive root", field)
		}
		return nil
	}
	if isUNCOrDevicePrefix(raw) {
		rest := strings.ReplaceAll(raw[2:], `\`, "/")
		rawParts := strings.Split(rest, "/")
		for _, p := range rawParts {
			if p == ".." {
				return fmt.Errorf("%s must not contain parent directory traversal", field)
			}
		}
		if len(rawParts) > 0 && (rawParts[0] == "?" || rawParts[0] == ".") {
			return fmt.Errorf("%s must not use a Windows device or extended path prefix", field)
		}
		normalized := path.Clean(rest)
		trimmed := strings.Trim(normalized, "/")
		if normalized == "." || normalized == "/" || trimmed == "" {
			return fmt.Errorf("%s must not be a share root", field)
		}
		parts := strings.Split(trimmed, "/")
		if len(parts) < 3 {
			return fmt.Errorf("%s must not be a share root", field)
		}
		for _, p := range parts {
			if p == "" || p == "." || p == ".." {
				return fmt.Errorf("%s must not be a share root", field)
			}
		}
		return nil
	}
	if !strings.HasPrefix(raw, "/") {
		return fmt.Errorf("%s must be an absolute path", field)
	}
	if path.Clean(raw) == "/" {
		return fmt.Errorf("%s must not be the filesystem root", field)
	}
	return nil
}

func isWindowsDrivePath(p string) bool {
	if len(p) < 2 || p[1] != ':' {
		return false
	}
	c := p[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isUNCOrDevicePrefix(p string) bool {
	if len(p) < 2 {
		return false
	}
	return (p[0] == '\\' || p[0] == '/') && (p[1] == '\\' || p[1] == '/')
}

func checkRetentionDays(field string, v *int) error {
	if v == nil {
		return nil
	}
	if *v < 0 || *v > maxRetentionDays {
		return fmt.Errorf("%s must be between 0 and %d", field, maxRetentionDays)
	}
	return nil
}

func checkTLS(prefix, caCert string, insecure bool) error {
	if strings.TrimSpace(caCert) != "" && insecure {
		return fmt.Errorf("%s cannot set both ca_cert_file and insecure_tls", prefix)
	}
	return nil
}

func containsSpaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func checkURLPort(field string, u *url.URL) error {
	if strings.HasSuffix(u.Host, ":") {
		return fmt.Errorf("%s has an empty port", field)
	}
	port := u.Port()
	if port == "" {
		return nil
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return fmt.Errorf("%s has an invalid port %q", field, port)
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("%s port must be between 1 and 65535", field)
	}
	return nil
}

func parseHTTPURL(field, raw string) (*url.URL, error) {
	if containsSpaceOrControl(raw) {
		return nil, fmt.Errorf("%s must not contain whitespace or control characters", field)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%s is not a valid URL: %w", field, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%s must use the http or https scheme", field)
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("%s must include a host", field)
	}
	if err := checkURLPort(field, u); err != nil {
		return nil, err
	}
	return u, nil
}

func checkHTTPURL(field, raw string) error {
	u, err := parseHTTPURL(field, raw)
	if err != nil {
		return err
	}
	if u.User != nil {
		return fmt.Errorf("%s must not include userinfo", field)
	}
	if u.ForceQuery {
		return fmt.Errorf("%s must not include an empty query", field)
	}
	if u.Fragment != "" || strings.ContainsRune(raw, '#') {
		return fmt.Errorf("%s must not include a fragment", field)
	}
	return nil
}

func checkBaseHTTPURL(field, raw string) error {
	u, err := parseHTTPURL(field, raw)
	if err != nil {
		return err
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(raw, "?#") {
		return fmt.Errorf("%s must not include userinfo, query, or fragment", field)
	}
	return nil
}

func checkOPNsenseHost(field, raw string) error {
	if containsSpaceOrControl(raw) {
		return fmt.Errorf("%s must not contain whitespace or control characters", field)
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return fmt.Errorf("%s is not a valid URL: %w", field, err)
		}
		if u.Scheme != "https" {
			return fmt.Errorf("%s must use the https scheme", field)
		}
		if u.Host == "" || u.Hostname() == "" {
			return fmt.Errorf("%s must include a host", field)
		}
		if err := checkURLPort(field, u); err != nil {
			return err
		}
		if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(raw, "?#") {
			return fmt.Errorf("%s must not include userinfo, query, or fragment", field)
		}
		if u.Path != "" && u.Path != "/" {
			return fmt.Errorf("%s must not include a path", field)
		}
		return nil
	}
	trimmed := strings.TrimRight(raw, "/")
	if trimmed == "" || strings.ContainsAny(trimmed, "?#") {
		return fmt.Errorf("%s must be a valid hostname or https URL", field)
	}
	u, err := url.Parse("https://" + trimmed)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.Path != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("%s must be a valid hostname or https URL", field)
	}
	if err := checkURLPort(field, u); err != nil {
		return err
	}
	return nil
}

func checkFilenameFragment(field, val string) error {
	if strings.ContainsAny(val, `/\:*?`+"\x00") || strings.Contains(val, "..") {
		return fmt.Errorf("%s contains invalid path characters", field)
	}
	for _, r := range val {
		if unicode.IsControl(r) {
			return fmt.Errorf("%s contains invalid control characters", field)
		}
	}
	return nil
}

func checkPodmanToken(field, val string) error {
	if val == "" {
		return nil
	}
	if strings.HasPrefix(val, "-") {
		return fmt.Errorf("%s must not start with '-'", field)
	}
	if containsSpaceOrControl(val) {
		return fmt.Errorf("%s must not contain whitespace or control characters", field)
	}
	return nil
}

func effectiveHookName(primary, fallback string) string {
	return nonEmpty(strings.TrimSpace(primary), strings.TrimSpace(fallback))
}

func shortHostname(h string) string {
	trimmed := strings.TrimSpace(h)
	if trimmed == "" {
		return "unknown"
	}
	if idx := strings.IndexByte(trimmed, '.'); idx > 0 {
		return trimmed[:idx]
	}
	return trimmed
}

func isSafeNameStart(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '_'
}

func isSafeName(s string) bool {
	if s == "" || !isSafeNameStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !isSafeNameStart(c) && c != '-' {
			return false
		}
	}
	return true
}
