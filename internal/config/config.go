package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"
)

const maxRetentionDays = 36500

// Duration wraps time.Duration for TOML text decoding.
type Duration struct {
	time.Duration
}

// UnmarshalText parses a Go duration string such as "30m" or "4h".
func (d *Duration) UnmarshalText(text []byte) error {
	parsed, err := time.ParseDuration(string(text))
	if err != nil {
		return fmt.Errorf("parse duration %q: %w", string(text), err)
	}
	d.Duration = parsed
	return nil
}

// Config defines the complete configuration for restic-ops on one host.
type Config struct {
	Repository  RepositoryConfig        `toml:"repository"`
	Runtime     RuntimeConfig           `toml:"runtime"`
	Telemetry   TelemetryConfig         `toml:"telemetry"`
	Backup      BackupConfig            `toml:"backup"`
	Hooks       HooksConfig             `toml:"hooks"`
	Maintenance MaintenanceConfig       `toml:"maintenance"`
	Mirrors     map[string]MirrorConfig `toml:"mirrors"`
	DropIns     []LoadedDropIn          `toml:"-"`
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

// RuntimeConfig defines logging, locking, drop-in directory, and host identity settings.
type RuntimeConfig struct {
	Hostname    string   `toml:"hostname"`
	LogDir      string   `toml:"log_dir"`
	LockDir     string   `toml:"lock_dir"`
	DropInDir   string   `toml:"dropin_dir"`
	LockTimeout Duration `toml:"lock_timeout"`
}

// TelemetryConfig defines optional metrics and log shipping endpoints.
type TelemetryConfig struct {
	Metrics MetricsConfig `toml:"metrics"`
	Logs    LogsConfig    `toml:"logs"`
}

// MetricsConfig defines a VictoriaMetrics Prometheus import endpoint.
type MetricsConfig struct {
	Enabled     bool     `toml:"enabled"`
	Endpoint    string   `toml:"endpoint"`
	CACertFile  string   `toml:"ca_cert_file"`
	InsecureTLS bool     `toml:"insecure_tls"`
	Timeout     Duration `toml:"timeout"`
}

// LogsConfig defines a VictoriaLogs JSON-line ingestion endpoint.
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
	PostChown              ChownConfig              `toml:"post_chown"`
	Profiles               map[string]BackupProfile `toml:"profiles"`
}

// BackupProfile defines a secondary backup target set such as NAS shares.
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

// ProxmoxHookConfig defines Proxmox VE cluster database and VM config dumps.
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

// OPNsenseHookConfig defines OPNsense router XML configuration downloads.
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

// VMetricsHookConfig defines VictoriaMetrics snapshot create and delete hooks.
type VMetricsHookConfig struct {
	Enabled         bool     `toml:"enabled"`
	Endpoint        string   `toml:"endpoint"`
	PodmanContainer string   `toml:"podman_container"`
	PodmanBinary    string   `toml:"podman_binary"`
	CACertFile      string   `toml:"ca_cert_file"`
	InsecureTLS     bool     `toml:"insecure_tls"`
	Timeout         Duration `toml:"timeout"`
}

// VLogsHookConfig defines VictoriaLogs snapshot create, list, and delete hooks.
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
	Forget        ForgetConfig        `toml:"forget"`
	Check         CheckConfig         `toml:"check"`
	Chown         ChownConfig         `toml:"chown"`
	StaleLocks    StaleLocksConfig    `toml:"stale_locks"`
	MetricsExport MetricsExportConfig `toml:"metrics_export"`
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

// CheckConfig defines sharded integrity check settings.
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

// DefaultConfigPath returns the default config.toml path for the current OS.
func DefaultConfigPath() string {
	return defaultConfigPathForOS(runtime.GOOS)
}

func defaultConfigPathForOS(goos string) string {
	if goos == "windows" {
		return `C:\restic\config.toml`
	}
	return "/etc/restic/config.toml"
}

// Load reads config.toml, merges drop-in files from runtime.dropin_dir, applies defaults, and validates.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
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

	applyDefaults(&cfg, goos)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func applyDefaults(cfg *Config, goos string) {
	if cfg.Repository.ResticBinary == "" {
		if goos == "windows" {
			cfg.Repository.ResticBinary = `C:\restic\restic.exe`
		} else {
			cfg.Repository.ResticBinary = "/usr/bin/restic"
		}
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
	if cfg.Runtime.DropInDir == "" {
		if goos == "windows" {
			cfg.Runtime.DropInDir = `C:\restic\conf.d`
		} else {
			cfg.Runtime.DropInDir = "/etc/restic/conf.d"
		}
	}
	if cfg.Runtime.LockTimeout.Duration == 0 {
		cfg.Runtime.LockTimeout.Duration = 30 * time.Minute
	}

	if cfg.Telemetry.Metrics.Timeout.Duration == 0 {
		cfg.Telemetry.Metrics.Timeout.Duration = 10 * time.Second
	}
	if cfg.Telemetry.Logs.Timeout.Duration == 0 {
		cfg.Telemetry.Logs.Timeout.Duration = 10 * time.Second
	}
	if cfg.Telemetry.Logs.BatchSize == 0 {
		cfg.Telemetry.Logs.BatchSize = 50
	}
	if cfg.Telemetry.Logs.FlushInterval.Duration == 0 {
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

	for i := range cfg.Hooks.SQLite {
		if cfg.Hooks.SQLite[i].SQLiteBinary == "" {
			cfg.Hooks.SQLite[i].SQLiteBinary = "sqlite3"
		}
		if cfg.Hooks.SQLite[i].FileSuffix == "" {
			cfg.Hooks.SQLite[i].FileSuffix = ".sqlite3"
		}
		if cfg.Hooks.SQLite[i].RetentionDays == nil {
			cfg.Hooks.SQLite[i].RetentionDays = IntPtr(10)
		}
	}

	if cfg.Hooks.Proxmox.Enabled {
		if cfg.Hooks.Proxmox.ConfigDB == "" {
			cfg.Hooks.Proxmox.ConfigDB = "/var/lib/pve-cluster/config.db"
		}
		if cfg.Hooks.Proxmox.BackupDir == "" {
			cfg.Hooks.Proxmox.BackupDir = "/var/local/pve_backups"
		}
		if cfg.Hooks.Proxmox.RetentionDays == nil {
			cfg.Hooks.Proxmox.RetentionDays = IntPtr(30)
		}
		if cfg.Hooks.Proxmox.SQLiteBinary == "" {
			cfg.Hooks.Proxmox.SQLiteBinary = "sqlite3"
		}
		if cfg.Hooks.Proxmox.QMBinary == "" {
			cfg.Hooks.Proxmox.QMBinary = "/usr/sbin/qm"
		}
	}

	if cfg.Hooks.OPNsense.Enabled {
		if cfg.Hooks.OPNsense.BackupDir == "" {
			cfg.Hooks.OPNsense.BackupDir = "/var/local/opnsense"
		}
		if cfg.Hooks.OPNsense.FilePrefix == "" {
			cfg.Hooks.OPNsense.FilePrefix = "opnsense-router-config-"
		}
		if cfg.Hooks.OPNsense.RetentionDays == nil {
			cfg.Hooks.OPNsense.RetentionDays = IntPtr(30)
		}
		if cfg.Hooks.OPNsense.Timeout.Duration == 0 {
			cfg.Hooks.OPNsense.Timeout.Duration = 30 * time.Second
		}
	}

	if cfg.Hooks.VictoriaMetrics.Enabled {
		if cfg.Hooks.VictoriaMetrics.Endpoint == "" {
			cfg.Hooks.VictoriaMetrics.Endpoint = "http://127.0.0.1:8428"
		}
		if cfg.Hooks.VictoriaMetrics.PodmanBinary == "" {
			cfg.Hooks.VictoriaMetrics.PodmanBinary = "podman"
		}
		if cfg.Hooks.VictoriaMetrics.Timeout.Duration == 0 {
			cfg.Hooks.VictoriaMetrics.Timeout.Duration = 30 * time.Second
		}
	}

	if cfg.Hooks.VictoriaLogs.Enabled {
		if cfg.Hooks.VictoriaLogs.Endpoint == "" {
			cfg.Hooks.VictoriaLogs.Endpoint = "http://127.0.0.1:9428"
		}
		if cfg.Hooks.VictoriaLogs.HelperImage == "" {
			cfg.Hooks.VictoriaLogs.HelperImage = "alpine"
		}
		if cfg.Hooks.VictoriaLogs.PodmanBinary == "" {
			cfg.Hooks.VictoriaLogs.PodmanBinary = "podman"
		}
		if cfg.Hooks.VictoriaLogs.Timeout.Duration == 0 {
			cfg.Hooks.VictoriaLogs.Timeout.Duration = 30 * time.Second
		}
	}

	if cfg.Maintenance.Forget.Prune == nil {
		cfg.Maintenance.Forget.Prune = boolPtr(true)
	}
	if cfg.Maintenance.Forget.KeepHourly == 0 &&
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

	if cfg.Maintenance.Check.SubsetCount == 0 {
		cfg.Maintenance.Check.SubsetCount = 7
	}
	if cfg.Maintenance.StaleLocks.ExclusiveMaxAge.Duration == 0 {
		cfg.Maintenance.StaleLocks.ExclusiveMaxAge.Duration = 4 * time.Hour
	}
	if cfg.Maintenance.StaleLocks.SharedMaxAge.Duration == 0 {
		cfg.Maintenance.StaleLocks.SharedMaxAge.Duration = 8 * time.Hour
	}
	if cfg.Maintenance.MetricsExport.MaxSnapshotAgeDays == nil {
		cfg.Maintenance.MetricsExport.MaxSnapshotAgeDays = IntPtr(60)
	}

	for name, m := range cfg.Mirrors {
		if m.Type == "rclone" {
			if m.Binary == "" {
				m.Binary = "/usr/bin/rclone"
			}
			if m.Transfers == 0 {
				m.Transfers = 32
			}
		}
		if m.Type == "mc" {
			if m.Binary == "" {
				m.Binary = "/usr/local/bin/mc"
			}
			if m.MaxAttempts == 0 {
				m.MaxAttempts = 5
			}
			if m.RetryDelay.Duration == 0 {
				m.RetryDelay.Duration = 5 * time.Second
			}
		}
		cfg.Mirrors[name] = m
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
	addErr(validateTLS("repository", c.Repository.CACertFile, c.Repository.InsecureTLS))

	if c.Runtime.LockTimeout.Duration <= 0 {
		errs = append(errs, errors.New("runtime.lock_timeout must be positive"))
	}

	if c.Telemetry.Metrics.Timeout.Duration <= 0 {
		errs = append(errs, errors.New("telemetry.metrics.timeout must be positive"))
	}
	addErr(validateTLS("telemetry.metrics", c.Telemetry.Metrics.CACertFile, c.Telemetry.Metrics.InsecureTLS))
	if c.Telemetry.Metrics.Enabled && strings.TrimSpace(c.Telemetry.Metrics.Endpoint) == "" {
		errs = append(errs, errors.New("set telemetry.metrics.endpoint when you enable telemetry.metrics"))
	} else if c.Telemetry.Metrics.Endpoint != "" {
		addErr(validateHTTPURL("telemetry.metrics.endpoint", c.Telemetry.Metrics.Endpoint))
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
	addErr(validateTLS("telemetry.logs", c.Telemetry.Logs.CACertFile, c.Telemetry.Logs.InsecureTLS))
	if c.Telemetry.Logs.Enabled && strings.TrimSpace(c.Telemetry.Logs.Endpoint) == "" {
		errs = append(errs, errors.New("set telemetry.logs.endpoint when you enable telemetry.logs"))
	} else if c.Telemetry.Logs.Endpoint != "" {
		addErr(validateHTTPURL("telemetry.logs.endpoint", c.Telemetry.Logs.Endpoint))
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
	errs = append(errs, validateChown("maintenance.chown", c.Maintenance.Chown)...)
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

	errs = append(errs, validateChown("backup.post_chown", c.Backup.PostChown)...)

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
		if len(prof.Targets) == 0 {
			errs = append(errs, fmt.Errorf("backup profile %q requires at least one target", name))
		}
		errs = append(errs, validateChown(fmt.Sprintf("backup.profiles.%s.post_chown", name), prof.PostChown)...)
	}

	seenSQLite := make(map[string]bool, len(c.Hooks.SQLite))
	for i, s := range c.Hooks.SQLite {
		if strings.TrimSpace(s.SourceDB) == "" || strings.TrimSpace(s.BackupDir) == "" || strings.TrimSpace(s.FilePrefix) == "" {
			errs = append(errs, fmt.Errorf("hooks.sqlite[%d] requires source_db, backup_dir, and file_prefix", i))
		}
		addErr(validateFilenameFragment(fmt.Sprintf("hooks.sqlite[%d].file_prefix", i), s.FilePrefix))
		addErr(validateFilenameFragment(fmt.Sprintf("hooks.sqlite[%d].file_suffix", i), s.FileSuffix))
		addErr(validateRetentionDays(fmt.Sprintf("hooks.sqlite[%d].retention_days", i), s.RetentionDays))
		hookName := effectiveHookName(s.Name, s.SourceDB)
		if hookName != "" {
			if seenSQLite[hookName] {
				errs = append(errs, fmt.Errorf("hooks.sqlite contains duplicate name %q", hookName))
			}
			seenSQLite[hookName] = true
		}
	}

	addErr(validateRetentionDays("hooks.proxmox.retention_days", c.Hooks.Proxmox.RetentionDays))
	if c.Hooks.Proxmox.Enabled {
		if strings.TrimSpace(c.Hooks.Proxmox.ConfigDB) == "" {
			errs = append(errs, errors.New("set hooks.proxmox.config_db when you enable hooks.proxmox"))
		}
		if strings.TrimSpace(c.Hooks.Proxmox.BackupDir) == "" {
			errs = append(errs, errors.New("set hooks.proxmox.backup_dir when you enable hooks.proxmox"))
		}
	}

	addErr(validateTLS("hooks.opnsense", c.Hooks.OPNsense.CACertFile, c.Hooks.OPNsense.InsecureTLS))
	addErr(validateRetentionDays("hooks.opnsense.retention_days", c.Hooks.OPNsense.RetentionDays))
	if c.Hooks.OPNsense.FilePrefix != "" {
		addErr(validateFilenameFragment("hooks.opnsense.file_prefix", c.Hooks.OPNsense.FilePrefix))
	}
	if c.Hooks.OPNsense.Timeout.Duration < 0 {
		errs = append(errs, errors.New("hooks.opnsense.timeout must not be negative"))
	} else if c.Hooks.OPNsense.Enabled && c.Hooks.OPNsense.Timeout.Duration <= 0 {
		errs = append(errs, errors.New("hooks.opnsense.timeout must be positive when enabled"))
	}
	if c.Hooks.OPNsense.Enabled {
		if strings.TrimSpace(c.Hooks.OPNsense.Host) == "" ||
			strings.TrimSpace(c.Hooks.OPNsense.KeyFile) == "" ||
			strings.TrimSpace(c.Hooks.OPNsense.SecretFile) == "" {
			errs = append(errs, errors.New("hooks.opnsense requires host, key_file, and secret_file when enabled"))
		}
	}
	if c.Hooks.OPNsense.Host != "" && (!c.Hooks.OPNsense.Enabled || strings.TrimSpace(c.Hooks.OPNsense.Host) != "") {
		addErr(validateOPNsenseHost("hooks.opnsense.host", c.Hooks.OPNsense.Host))
	}

	addErr(validateTLS("hooks.victoriametrics", c.Hooks.VictoriaMetrics.CACertFile, c.Hooks.VictoriaMetrics.InsecureTLS))
	addErr(validatePodmanToken("hooks.victoriametrics.podman_container", c.Hooks.VictoriaMetrics.PodmanContainer))
	if strings.TrimSpace(c.Hooks.VictoriaMetrics.PodmanContainer) != "" &&
		(strings.TrimSpace(c.Hooks.VictoriaMetrics.CACertFile) != "" || c.Hooks.VictoriaMetrics.InsecureTLS) {
		errs = append(errs, errors.New("hooks.victoriametrics: podman_container mode does not support ca_cert_file or insecure_tls"))
	}
	if c.Hooks.VictoriaMetrics.Timeout.Duration < 0 {
		errs = append(errs, errors.New("hooks.victoriametrics.timeout must not be negative"))
	} else if c.Hooks.VictoriaMetrics.Enabled && c.Hooks.VictoriaMetrics.Timeout.Duration <= 0 {
		errs = append(errs, errors.New("hooks.victoriametrics.timeout must be positive when enabled"))
	}
	if c.Hooks.VictoriaMetrics.Enabled && strings.TrimSpace(c.Hooks.VictoriaMetrics.Endpoint) == "" {
		errs = append(errs, errors.New("set hooks.victoriametrics.endpoint when you enable hooks.victoriametrics"))
	} else if c.Hooks.VictoriaMetrics.Endpoint != "" {
		addErr(validateBaseHTTPURL("hooks.victoriametrics.endpoint", c.Hooks.VictoriaMetrics.Endpoint))
	}

	addErr(validateTLS("hooks.victorialogs", c.Hooks.VictoriaLogs.CACertFile, c.Hooks.VictoriaLogs.InsecureTLS))
	addErr(validatePodmanToken("hooks.victorialogs.podman_pod", c.Hooks.VictoriaLogs.PodmanPod))
	addErr(validatePodmanToken("hooks.victorialogs.helper_image", c.Hooks.VictoriaLogs.HelperImage))
	if strings.TrimSpace(c.Hooks.VictoriaLogs.PodmanPod) != "" &&
		(strings.TrimSpace(c.Hooks.VictoriaLogs.CACertFile) != "" || c.Hooks.VictoriaLogs.InsecureTLS) {
		errs = append(errs, errors.New("hooks.victorialogs: podman_pod mode does not support ca_cert_file or insecure_tls"))
	}
	if c.Hooks.VictoriaLogs.Timeout.Duration < 0 {
		errs = append(errs, errors.New("hooks.victorialogs.timeout must not be negative"))
	} else if c.Hooks.VictoriaLogs.Enabled && c.Hooks.VictoriaLogs.Timeout.Duration <= 0 {
		errs = append(errs, errors.New("hooks.victorialogs.timeout must be positive when enabled"))
	}
	if c.Hooks.VictoriaLogs.Enabled && strings.TrimSpace(c.Hooks.VictoriaLogs.Endpoint) == "" {
		errs = append(errs, errors.New("set hooks.victorialogs.endpoint when you enable hooks.victorialogs"))
	} else if c.Hooks.VictoriaLogs.Endpoint != "" {
		addErr(validateBaseHTTPURL("hooks.victorialogs.endpoint", c.Hooks.VictoriaLogs.Endpoint))
	}

	seenPre := make(map[string]bool, len(c.Hooks.Pre))
	for i, h := range c.Hooks.Pre {
		if strings.TrimSpace(h.Command) == "" {
			errs = append(errs, fmt.Errorf("set hooks.pre[%d].command", i))
		}
		if h.Timeout.Duration < 0 {
			errs = append(errs, fmt.Errorf("hooks.pre[%d].timeout must not be negative", i))
		}
		hookName := effectiveHookName(h.Name, h.Command)
		if hookName != "" {
			if seenPre[hookName] {
				errs = append(errs, fmt.Errorf("hooks.pre contains duplicate name %q", hookName))
			}
			seenPre[hookName] = true
		}
	}

	seenPost := make(map[string]bool, len(c.Hooks.Post))
	for i, h := range c.Hooks.Post {
		if strings.TrimSpace(h.Command) == "" {
			errs = append(errs, fmt.Errorf("set hooks.post[%d].command", i))
		}
		if h.Timeout.Duration < 0 {
			errs = append(errs, fmt.Errorf("hooks.post[%d].timeout must not be negative", i))
		}
		hookName := effectiveHookName(h.Name, h.Command)
		if hookName != "" {
			if seenPost[hookName] {
				errs = append(errs, fmt.Errorf("hooks.post contains duplicate name %q", hookName))
			}
			seenPost[hookName] = true
		}
	}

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
		addErr(validateTLS(fmt.Sprintf("mirrors.%s", name), m.CACertFile, m.InsecureTLS))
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
		}
		if m.MaxAttempts < 0 {
			errs = append(errs, fmt.Errorf("mirrors.%s.max_attempts must not be negative", name))
		}
		if m.RetryDelay.Duration < 0 {
			errs = append(errs, fmt.Errorf("mirrors.%s.retry_delay must not be negative", name))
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
		Operation:              profileName + "-backup",
		Targets:                targets,
		OneFileSystem:          resolveOneFileSystem(prof.OneFileSystem),
		UseVSS:                 prof.UseVSS,
		ExcludeCaches:          prof.ExcludeCaches,
		ExcludeCaseInsensitive: prof.ExcludeCaseInsensitive,
		Excludes:               appendUnique(appendUnique(nil, prof.Excludes), prof.ExtraExcludes),
		ExcludeFiles:           append([]string(nil), prof.ExcludeFiles...),
		HostOverride:           prof.HostOverride,
		Tags:                   append([]string(nil), prof.Tags...),
		RunHooks:               prof.RunHooks,
		PostChown:              prof.PostChown,
	}, nil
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

func validateChown(prefix string, ch ChownConfig) []error {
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
	if err := validateChownPath(prefix+".path", ch.Path); err != nil {
		errs = append(errs, err)
	}
	if ch.EffectiveUID() < 0 && ch.EffectiveGID() < 0 {
		errs = append(errs, fmt.Errorf("%s requires uid or gid to be at least 0 when enabled", prefix))
	}
	return errs
}

func validateChownPath(field, raw string) error {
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
	if strings.HasPrefix(raw, `\\`) {
		normalized := path.Clean(strings.ReplaceAll(raw[2:], `\`, "/"))
		parts := strings.Split(strings.Trim(normalized, "/"), "/")
		if normalized == "." || normalized == "/" || len(parts) < 3 {
			return fmt.Errorf("%s must not be a share root", field)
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

func validateRetentionDays(field string, v *int) error {
	if v == nil {
		return nil
	}
	if *v < 0 || *v > maxRetentionDays {
		return fmt.Errorf("%s must be between 0 and %d", field, maxRetentionDays)
	}
	return nil
}

func validateTLS(prefix, caCert string, insecure bool) error {
	if strings.TrimSpace(caCert) != "" && insecure {
		return fmt.Errorf("%s cannot set both ca_cert_file and insecure_tls", prefix)
	}
	return nil
}

func parseHTTPURL(field, raw string) (*url.URL, error) {
	if strings.ContainsAny(raw, " \t\r\n") {
		return nil, fmt.Errorf("%s must not contain whitespace", field)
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
	return u, nil
}

func validateHTTPURL(field, raw string) error {
	_, err := parseHTTPURL(field, raw)
	return err
}

func validateBaseHTTPURL(field, raw string) error {
	u, err := parseHTTPURL(field, raw)
	if err != nil {
		return err
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%s must not include userinfo, query, or fragment", field)
	}
	return nil
}

func validateOPNsenseHost(field, raw string) error {
	for _, r := range raw {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("%s must not contain whitespace or control characters", field)
		}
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
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("%s must not include userinfo, query, or fragment", field)
		}
		return nil
	}
	trimmed := strings.TrimRight(raw, "/")
	if trimmed == "" {
		return fmt.Errorf("%s must be a valid hostname or https URL", field)
	}
	u, err := url.Parse("https://" + trimmed)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.Path != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%s must be a valid hostname or https URL", field)
	}
	return nil
}

func validateFilenameFragment(field, val string) error {
	if strings.ContainsAny(val, `/\`+"\x00") || strings.Contains(val, "..") {
		return fmt.Errorf("%s contains invalid path characters", field)
	}
	return nil
}

func validatePodmanToken(field, val string) error {
	if val == "" {
		return nil
	}
	if strings.HasPrefix(val, "-") {
		return fmt.Errorf("%s must not start with '-'", field)
	}
	for _, r := range val {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("%s must not contain whitespace or control characters", field)
		}
	}
	return nil
}

func effectiveHookName(primary, fallback string) string {
	return nonEmpty(strings.TrimSpace(primary), strings.TrimSpace(fallback))
}

func shortHostname(h string) string {
	if idx := strings.IndexByte(h, '.'); idx > 0 {
		return h[:idx]
	}
	return h
}

func isSafeName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		ok := (r >= 'a' && r <= 'z') ||
			(r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') ||
			r == '-' || r == '_'
		if !ok {
			return false
		}
	}
	return true
}
