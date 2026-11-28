package config_test

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/neoautomata/restic-ops/examples"
	"github.com/neoautomata/restic-ops/internal/config"
)

func TestParseEmbeddedTemplates(t *testing.T) {
	personalExcludes := []string{
		"**/.dotfiles/mos/*/build/**",
		"**/.dotfiles/golang/",
		"**/takeout-20*-001.tgz",
		"**/crashplan/backupArchives/**",
	}

	for _, name := range examples.TemplateNames() {
		t.Run(name, func(t *testing.T) {
			raw, err := examples.Template(name)
			if err != nil {
				t.Fatalf("read template %q: %v", name, err)
			}
			text := string(raw)
			for _, banned := range personalExcludes {
				if strings.Contains(text, banned) {
					t.Errorf("template %q still contains personal exclude %q", name, banned)
				}
			}

			goos := "linux"
			if name == "windows" {
				goos = "windows"
			}
			cfg, err := config.Parse(raw, goos)
			if err != nil {
				t.Fatalf("parse template %q failed: %v", name, err)
			}
			if cfg.Repository.S3AccessKeyFile != "" || cfg.Repository.S3SecretKeyFile != "" {
				t.Errorf("template %q must comment out S3 key files by default", name)
			}
			if _, err := cfg.ResolveBackup(""); err != nil {
				t.Fatalf("resolve default backup for %q failed: %v", name, err)
			}

			switch name {
			case "services":
				if len(cfg.Hooks.SQLite) != 0 {
					t.Errorf("services template must comment out host-specific sqlite hooks")
				}
				if cfg.Hooks.VictoriaMetrics.Enabled || cfg.Hooks.VictoriaLogs.Enabled {
					t.Errorf("services template must disable host-specific singleton hooks")
				}
			case "server":
				if len(cfg.Backup.Profiles) != 0 {
					t.Errorf("server template must comment out host-specific nas profile")
				}
				if cfg.Hooks.OPNsense.Enabled || cfg.Maintenance.Chown.Enabled {
					t.Errorf("server template must disable host-specific opnsense and chown")
				}
				for mName, m := range cfg.Mirrors {
					if m.Enabled {
						t.Errorf("server template mirror %q must be disabled by default", mName)
					}
				}
			}
		})
	}
}

func TestDefaultConfigPath(t *testing.T) {
	got := config.DefaultConfigPath()
	if runtime.GOOS == "windows" {
		if got != `C:\restic\config.toml` {
			t.Fatalf("DefaultConfigPath() = %q, want C:\\restic\\config.toml", got)
		}
		return
	}
	if got != "/etc/restic/config.toml" {
		t.Fatalf("DefaultConfigPath() = %q, want /etc/restic/config.toml", got)
	}
}

func TestIntPtrAndEffectiveHelpers(t *testing.T) {
	p := config.IntPtr(42)
	if p == nil || *p != 42 {
		t.Fatalf("IntPtr(42) = %v", p)
	}

	var emptyChown config.ChownConfig
	if emptyChown.EffectiveUID() != -1 || emptyChown.EffectiveGID() != -1 {
		t.Fatalf("nil ChownConfig effective uid/gid = %d/%d, want -1/-1", emptyChown.EffectiveUID(), emptyChown.EffectiveGID())
	}
	rootChown := config.ChownConfig{UID: config.IntPtr(0), GID: config.IntPtr(0)}
	if rootChown.EffectiveUID() != 0 || rootChown.EffectiveGID() != 0 {
		t.Fatalf("root ChownConfig effective uid/gid = %d/%d, want 0/0", rootChown.EffectiveUID(), rootChown.EffectiveGID())
	}

	if (config.SQLiteHookConfig{}).EffectiveRetentionDays() != 0 {
		t.Fatalf("nil SQLiteHookConfig retention must be 0")
	}
	if (config.SQLiteHookConfig{RetentionDays: config.IntPtr(14)}).EffectiveRetentionDays() != 14 {
		t.Fatalf("SQLiteHookConfig retention = 14 expected")
	}
	if (config.ProxmoxHookConfig{RetentionDays: config.IntPtr(0)}).EffectiveRetentionDays() != 0 {
		t.Fatalf("ProxmoxHookConfig retention 0 expected")
	}
	if (config.OPNsenseHookConfig{RetentionDays: config.IntPtr(7)}).EffectiveRetentionDays() != 7 {
		t.Fatalf("OPNsenseHookConfig retention 7 expected")
	}
	if (config.MetricsExportConfig{}).EffectiveMaxSnapshotAgeDays() != 0 {
		t.Fatalf("nil MetricsExportConfig max snapshot age must be 0")
	}
	if (config.MetricsExportConfig{MaxSnapshotAgeDays: config.IntPtr(90)}).EffectiveMaxSnapshotAgeDays() != 90 {
		t.Fatalf("MetricsExportConfig max snapshot age 90 expected")
	}
}

func TestDefaultsPreserveExplicitZeroAndKeepTags(t *testing.T) {
	raw := `
[repository]
uri = "s3:https://minio.example.internal/restic"
password_file = "/etc/restic/secrets/repo_pass"

[backup]
targets = ["/etc"]

[[hooks.sqlite]]
name = "keep-all"
source_db = "/var/lib/app/db.sqlite3"
backup_dir = "/var/lib/app/backups"
file_prefix = "app-"
retention_days = 0

[[hooks.sqlite]]
name = "default-retention"
source_db = "/var/lib/app2/db.sqlite3"
backup_dir = "/var/lib/app2/backups"
file_prefix = "app2-"

[hooks.proxmox]
enabled = true
retention_days = 0

[hooks.opnsense]
enabled = true
host = "router.example.internal"
key_file = "/etc/restic/secrets/opnsense_key"
secret_file = "/etc/restic/secrets/opnsense_secret"
retention_days = 0

[maintenance.forget]
keep_tags = ["release"]

[maintenance.metrics_export]
max_snapshot_age_days = 0
`
	cfg, err := config.Parse([]byte(raw), "linux")
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if cfg.Hooks.SQLite[0].RetentionDays == nil || cfg.Hooks.SQLite[0].EffectiveRetentionDays() != 0 {
		t.Fatalf("explicit sqlite retention_days = 0 was not preserved: %v", cfg.Hooks.SQLite[0].RetentionDays)
	}
	if cfg.Hooks.SQLite[1].EffectiveRetentionDays() != 10 {
		t.Fatalf("unset sqlite retention_days default = %d, want 10", cfg.Hooks.SQLite[1].EffectiveRetentionDays())
	}
	if cfg.Hooks.Proxmox.RetentionDays == nil || cfg.Hooks.Proxmox.EffectiveRetentionDays() != 0 {
		t.Fatalf("explicit proxmox retention_days = 0 was not preserved: %v", cfg.Hooks.Proxmox.RetentionDays)
	}
	if cfg.Hooks.OPNsense.RetentionDays == nil || cfg.Hooks.OPNsense.EffectiveRetentionDays() != 0 {
		t.Fatalf("explicit opnsense retention_days = 0 was not preserved: %v", cfg.Hooks.OPNsense.RetentionDays)
	}
	if cfg.Maintenance.MetricsExport.MaxSnapshotAgeDays == nil || cfg.Maintenance.MetricsExport.EffectiveMaxSnapshotAgeDays() != 0 {
		t.Fatalf("explicit max_snapshot_age_days = 0 was not preserved: %v", cfg.Maintenance.MetricsExport.MaxSnapshotAgeDays)
	}

	f := cfg.Maintenance.Forget
	if f.KeepHourly != 6 || f.KeepDaily != 6 || f.KeepWeekly != 7 || f.KeepMonthly != 15 || f.KeepYearly != 24 {
		t.Fatalf("time-based forget defaults must apply when keep_tags is set, got %+v", f)
	}
	if !reflect.DeepEqual(f.KeepTags, []string{"release"}) {
		t.Fatalf("custom keep_tags must be preserved, got %v", f.KeepTags)
	}
}

func TestParseValidationTable(t *testing.T) {
	baseRepo := `
[repository]
uri = "s3:https://example.internal/repo"
password_file = "/etc/restic/secrets/repo_pass"
`
	tests := []struct {
		name    string
		toml    string
		goos    string
		wantErr string
	}{
		{
			name: "minimal valid unix config",
			toml: baseRepo + `
[backup]
targets = ["/etc"]
`,
			goos: "linux",
		},
		{
			name: "minimal valid windows config",
			toml: `
[repository]
uri_file = 'C:\restic\secrets\repo'
password_file = 'C:\restic\secrets\repo_pass'

[backup]
targets = ['C:\Users']
use_vss = true
`,
			goos: "windows",
		},
		{
			name: "valid chown with uid 0 only",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = "/mnt/nas/s3/restic"
uid = 0
`,
			goos: "linux",
		},
		{
			name: "valid chown windows path",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = 'C:\restic\repo'
gid = 100
`,
			goos: "windows",
		},
		{
			name: "valid opnsense https URL and boundary retention",
			toml: baseRepo + `
[hooks.opnsense]
enabled = true
host = "https://router.example.internal:8443/"
key_file = "/etc/restic/secrets/key"
secret_file = "/etc/restic/secrets/secret"
retention_days = 36500
`,
			goos: "linux",
		},
		{
			name: "valid opnsense bare hostname with trailing slash",
			toml: baseRepo + `
[hooks.opnsense]
enabled = true
host = "router.example.internal/"
key_file = "/etc/restic/secrets/key"
secret_file = "/etc/restic/secrets/secret"
`,
			goos: "linux",
		},
		{
			name: "valid mirror with ca_cert_file",
			toml: baseRepo + `
[mirrors.cloud]
enabled = true
type = "rclone"
source = "a:b"
destination = "c:d"
ca_cert_file = "/etc/restic/ca.pem"
`,
			goos: "linux",
		},
		{
			name: "unknown key rejected",
			toml: baseRepo + `
bogus_key = true
`,
			goos:    "linux",
			wantErr: "unknown config keys",
		},
		{
			name: "missing uri and uri_file",
			toml: `
[repository]
password_file = "/etc/restic/secrets/repo_pass"
`,
			goos:    "linux",
			wantErr: "set repository.uri or repository.uri_file",
		},
		{
			name: "whitespace uri and uri_file rejected",
			toml: `
[repository]
uri = "   "
uri_file = "\t"
password_file = "/etc/restic/secrets/repo_pass"
`,
			goos:    "linux",
			wantErr: "set repository.uri or repository.uri_file",
		},
		{
			name: "both uri and uri_file set",
			toml: `
[repository]
uri = "s3:https://example.internal/repo"
uri_file = "/etc/restic/repo"
password_file = "/etc/restic/secrets/repo_pass"
`,
			goos:    "linux",
			wantErr: "set only one of repository.uri or repository.uri_file",
		},
		{
			name: "missing password_file",
			toml: `
[repository]
uri = "s3:https://example.internal/repo"
`,
			goos:    "linux",
			wantErr: "set repository.password_file",
		},
		{
			name: "whitespace password_file rejected",
			toml: `
[repository]
uri = "s3:https://example.internal/repo"
password_file = "   "
`,
			goos:    "linux",
			wantErr: "set repository.password_file",
		},
		{
			name: "only access key without secret key",
			toml: baseRepo + `
s3_access_key_file = "/etc/restic/secrets/access_key"
`,
			goos:    "linux",
			wantErr: "set both repository.s3_access_key_file and repository.s3_secret_key_file",
		},
		{
			name: "repository ca_cert_file and insecure_tls conflict",
			toml: baseRepo + `
ca_cert_file = "/etc/restic/ca.pem"
insecure_tls = true
`,
			goos:    "linux",
			wantErr: "repository cannot set both ca_cert_file and insecure_tls",
		},
		{
			name: "negative lock timeout",
			toml: baseRepo + `
[runtime]
lock_timeout = "-1m"
`,
			goos:    "linux",
			wantErr: "runtime.lock_timeout must be positive",
		},
		{
			name: "negative metrics timeout",
			toml: baseRepo + `
[telemetry.metrics]
timeout = "-5s"
`,
			goos:    "linux",
			wantErr: "telemetry.metrics.timeout must be positive",
		},
		{
			name: "metrics enabled without endpoint",
			toml: baseRepo + `
[telemetry.metrics]
enabled = true
`,
			goos:    "linux",
			wantErr: "set telemetry.metrics.endpoint when you enable telemetry.metrics",
		},
		{
			name: "metrics invalid endpoint scheme",
			toml: baseRepo + `
[telemetry.metrics]
enabled = true
endpoint = "ftp://vmetrics.example.internal/api"
`,
			goos:    "linux",
			wantErr: "telemetry.metrics.endpoint must use the http or https scheme",
		},
		{
			name: "metrics endpoint missing host",
			toml: baseRepo + `
[telemetry.metrics]
enabled = true
endpoint = "https://"
`,
			goos:    "linux",
			wantErr: "telemetry.metrics.endpoint must include a host",
		},
		{
			name: "metrics ca_cert_file and insecure_tls conflict",
			toml: baseRepo + `
[telemetry.metrics]
ca_cert_file = "/etc/restic/ca.pem"
insecure_tls = true
`,
			goos:    "linux",
			wantErr: "telemetry.metrics cannot set both ca_cert_file and insecure_tls",
		},
		{
			name: "logs negative timeout flush and batch size",
			toml: baseRepo + `
[telemetry.logs]
enabled = true
endpoint = "https://vlogs.example.internal/insert/jsonline"
timeout = "-1s"
flush_interval = "-2s"
batch_size = -10
`,
			goos:    "linux",
			wantErr: "telemetry.logs.flush_interval must be positive",
		},
		{
			name: "logs ca_cert_file and insecure_tls conflict",
			toml: baseRepo + `
[telemetry.logs]
ca_cert_file = "/etc/restic/ca.pem"
insecure_tls = true
`,
			goos:    "linux",
			wantErr: "telemetry.logs cannot set both ca_cert_file and insecure_tls",
		},
		{
			name: "negative forget keep_daily",
			toml: baseRepo + `
[maintenance.forget]
keep_daily = -1
`,
			goos:    "linux",
			wantErr: "maintenance.forget.keep_daily must not be negative",
		},
		{
			name: "negative check subset_count",
			toml: baseRepo + `
[maintenance.check]
subset_count = -2
`,
			goos:    "linux",
			wantErr: "maintenance.check.subset_count must be at least 1",
		},
		{
			name: "negative stale locks exclusive_max_age",
			toml: baseRepo + `
[maintenance.stale_locks]
exclusive_max_age = "-1h"
`,
			goos:    "linux",
			wantErr: "maintenance.stale_locks.exclusive_max_age must be positive",
		},
		{
			name: "negative stale locks shared_max_age",
			toml: baseRepo + `
[maintenance.stale_locks]
shared_max_age = "-1h"
`,
			goos:    "linux",
			wantErr: "maintenance.stale_locks.shared_max_age must be positive",
		},
		{
			name: "negative max_snapshot_age_days",
			toml: baseRepo + `
[maintenance.metrics_export]
max_snapshot_age_days = -1
`,
			goos:    "linux",
			wantErr: "maintenance.metrics_export.max_snapshot_age_days must be between 0 and 36500",
		},
		{
			name: "chown uid less than -1",
			toml: baseRepo + `
[maintenance.chown]
uid = -2
`,
			goos:    "linux",
			wantErr: "maintenance.chown.uid must be at least -1",
		},
		{
			name: "chown gid less than -1",
			toml: baseRepo + `
[backup.post_chown]
gid = -5
`,
			goos:    "linux",
			wantErr: "backup.post_chown.gid must be at least -1",
		},
		{
			name: "chown enabled with root path rejected",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = "/"
uid = 1000
`,
			goos:    "linux",
			wantErr: "must not be the filesystem root",
		},
		{
			name: "chown enabled with dotdot to root rejected",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = "/tmp/.."
uid = 1000
`,
			goos:    "linux",
			wantErr: "must not be the filesystem root",
		},
		{
			name: "chown enabled with relative path rejected",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = "relative/repo"
uid = 1000
`,
			goos:    "linux",
			wantErr: "must be an absolute path",
		},
		{
			name: "chown enabled with windows bare drive root rejected",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = 'C:\'
uid = 1000
`,
			goos:    "windows",
			wantErr: "must not be a bare drive root",
		},
		{
			name: "chown enabled without non-negative uid or gid rejected",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = "/mnt/nas/s3/restic"
uid = -1
gid = -1
`,
			goos:    "linux",
			wantErr: "requires uid or gid to be at least 0 when enabled",
		},
		{
			name: "chown enabled with both uid and gid nil rejected",
			toml: baseRepo + `
[backup.post_chown]
enabled = true
path = "/mnt/nas/s3/restic"
`,
			goos:    "linux",
			wantErr: "requires uid or gid to be at least 0 when enabled",
		},
		{
			name: "invalid profile name",
			toml: baseRepo + `
[backup.profiles."../bad"]
targets = ["/mnt/data"]
`,
			goos:    "linux",
			wantErr: "invalid characters",
		},
		{
			name: "sqlite retention negative rejected",
			toml: baseRepo + `
[[hooks.sqlite]]
name = "db"
source_db = "/var/lib/app/db.sqlite3"
backup_dir = "/var/lib/app/backups"
file_prefix = "app-"
retention_days = -1
`,
			goos:    "linux",
			wantErr: "hooks.sqlite[0].retention_days must be between 0 and 36500",
		},
		{
			name: "sqlite retention overflow rejected",
			toml: baseRepo + `
[[hooks.sqlite]]
name = "db"
source_db = "/var/lib/app/db.sqlite3"
backup_dir = "/var/lib/app/backups"
file_prefix = "app-"
retention_days = 36501
`,
			goos:    "linux",
			wantErr: "hooks.sqlite[0].retention_days must be between 0 and 36500",
		},
		{
			name: "sqlite file_prefix traversal rejected",
			toml: baseRepo + `
[[hooks.sqlite]]
name = "db"
source_db = "/var/lib/app/db.sqlite3"
backup_dir = "/var/lib/app/backups"
file_prefix = "../escape-"
`,
			goos:    "linux",
			wantErr: "hooks.sqlite[0].file_prefix contains invalid path characters",
		},
		{
			name: "sqlite file_suffix slash rejected",
			toml: baseRepo + `
[[hooks.sqlite]]
name = "db"
source_db = "/var/lib/app/db.sqlite3"
backup_dir = "/var/lib/app/backups"
file_prefix = "app-"
file_suffix = "/bad.sqlite3"
`,
			goos:    "linux",
			wantErr: "hooks.sqlite[0].file_suffix contains invalid path characters",
		},
		{
			name: "sqlite duplicate trimmed name rejected",
			toml: baseRepo + `
[[hooks.sqlite]]
name = "app"
source_db = "/a/db.sqlite3"
backup_dir = "/a/bak"
file_prefix = "a-"

[[hooks.sqlite]]
name = " app "
source_db = "/b/db.sqlite3"
backup_dir = "/b/bak"
file_prefix = "b-"
`,
			goos:    "linux",
			wantErr: `hooks.sqlite contains duplicate name "app"`,
		},
		{
			name: "proxmox retention overflow rejected",
			toml: baseRepo + `
[hooks.proxmox]
enabled = true
retention_days = 40000
`,
			goos:    "linux",
			wantErr: "hooks.proxmox.retention_days must be between 0 and 36500",
		},
		{
			name: "proxmox whitespace config_db rejected",
			toml: baseRepo + `
[hooks.proxmox]
enabled = true
config_db = "   "
`,
			goos:    "linux",
			wantErr: "set hooks.proxmox.config_db when you enable hooks.proxmox",
		},
		{
			name: "proxmox whitespace backup_dir rejected",
			toml: baseRepo + `
[hooks.proxmox]
enabled = true
backup_dir = "   "
`,
			goos:    "linux",
			wantErr: "set hooks.proxmox.backup_dir when you enable hooks.proxmox",
		},
		{
			name: "opnsense plaintext http rejected",
			toml: baseRepo + `
[hooks.opnsense]
enabled = true
host = "http://router.example.internal"
key_file = "/etc/restic/secrets/k"
secret_file = "/etc/restic/secrets/s"
`,
			goos:    "linux",
			wantErr: "hooks.opnsense.host must use the https scheme",
		},
		{
			name: "opnsense host validated when disabled",
			toml: baseRepo + `
[hooks.opnsense]
enabled = false
host = "http://router.example.internal"
`,
			goos:    "linux",
			wantErr: "hooks.opnsense.host must use the https scheme",
		},
		{
			name: "opnsense https url with userinfo rejected",
			toml: baseRepo + `
[hooks.opnsense]
enabled = false
host = "https://admin:pass@router.example.internal"
`,
			goos:    "linux",
			wantErr: "hooks.opnsense.host must not include userinfo, query, or fragment",
		},
		{
			name: "opnsense https url with query rejected",
			toml: baseRepo + `
[hooks.opnsense]
enabled = false
host = "https://router.example.internal?foo=1"
`,
			goos:    "linux",
			wantErr: "hooks.opnsense.host must not include userinfo, query, or fragment",
		},
		{
			name: "opnsense bare host with userinfo rejected",
			toml: baseRepo + `
[hooks.opnsense]
enabled = false
host = "admin@router.example.internal"
`,
			goos:    "linux",
			wantErr: "hooks.opnsense.host must be a valid hostname or https URL",
		},
		{
			name: "opnsense https without host rejected",
			toml: baseRepo + `
[hooks.opnsense]
enabled = true
host = "https://"
key_file = "/etc/restic/secrets/k"
secret_file = "/etc/restic/secrets/s"
`,
			goos:    "linux",
			wantErr: "hooks.opnsense.host must include a host",
		},
		{
			name: "opnsense tls conflict rejected",
			toml: baseRepo + `
[hooks.opnsense]
ca_cert_file = "/etc/restic/ca.pem"
insecure_tls = true
`,
			goos:    "linux",
			wantErr: "hooks.opnsense cannot set both ca_cert_file and insecure_tls",
		},
		{
			name: "opnsense file_prefix traversal rejected",
			toml: baseRepo + `
[hooks.opnsense]
file_prefix = "bad\\prefix"
`,
			goos:    "linux",
			wantErr: "hooks.opnsense.file_prefix contains invalid path characters",
		},
		{
			name: "opnsense negative timeout rejected",
			toml: baseRepo + `
[hooks.opnsense]
timeout = "-10s"
`,
			goos:    "linux",
			wantErr: "hooks.opnsense.timeout must not be negative",
		},
		{
			name: "victoriametrics leading dash podman_container rejected",
			toml: baseRepo + `
[hooks.victoriametrics]
enabled = true
podman_container = "--privileged"
`,
			goos:    "linux",
			wantErr: "hooks.victoriametrics.podman_container must not start with '-'",
		},
		{
			name: "victoriametrics podman_container with ca_cert_file rejected",
			toml: baseRepo + `
[hooks.victoriametrics]
enabled = false
podman_container = "vmetrics-db"
ca_cert_file = "/etc/restic/ca.pem"
`,
			goos:    "linux",
			wantErr: "hooks.victoriametrics: podman_container mode does not support ca_cert_file or insecure_tls",
		},
		{
			name: "victoriametrics podman_container with insecure_tls rejected",
			toml: baseRepo + `
[hooks.victoriametrics]
enabled = true
podman_container = "vmetrics-db"
insecure_tls = true
`,
			goos:    "linux",
			wantErr: "hooks.victoriametrics: podman_container mode does not support ca_cert_file or insecure_tls",
		},
		{
			name: "victoriametrics endpoint with query rejected",
			toml: baseRepo + `
[hooks.victoriametrics]
enabled = true
endpoint = "http://127.0.0.1:8428?x=1"
`,
			goos:    "linux",
			wantErr: "hooks.victoriametrics.endpoint must not include userinfo, query, or fragment",
		},
		{
			name: "victoriametrics endpoint with userinfo rejected",
			toml: baseRepo + `
[hooks.victoriametrics]
enabled = true
endpoint = "https://user:pass@127.0.0.1:8428"
`,
			goos:    "linux",
			wantErr: "hooks.victoriametrics.endpoint must not include userinfo, query, or fragment",
		},
		{
			name: "victoriametrics tls conflict and bad endpoint rejected",
			toml: baseRepo + `
[hooks.victoriametrics]
enabled = true
endpoint = "file:///etc/passwd"
ca_cert_file = "/etc/restic/ca.pem"
insecure_tls = true
`,
			goos:    "linux",
			wantErr: "hooks.victoriametrics.endpoint must use the http or https scheme",
		},
		{
			name: "victorialogs whitespace in podman_pod rejected",
			toml: baseRepo + `
[hooks.victorialogs]
enabled = true
podman_pod = "bad pod"
`,
			goos:    "linux",
			wantErr: "hooks.victorialogs.podman_pod must not contain whitespace",
		},
		{
			name: "victorialogs podman_pod with ca_cert_file rejected",
			toml: baseRepo + `
[hooks.victorialogs]
enabled = false
podman_pod = "vmetrics"
ca_cert_file = "/etc/restic/ca.pem"
`,
			goos:    "linux",
			wantErr: "hooks.victorialogs: podman_pod mode does not support ca_cert_file or insecure_tls",
		},
		{
			name: "victorialogs podman_pod with insecure_tls rejected",
			toml: baseRepo + `
[hooks.victorialogs]
enabled = true
podman_pod = "vmetrics"
insecure_tls = true
`,
			goos:    "linux",
			wantErr: "hooks.victorialogs: podman_pod mode does not support ca_cert_file or insecure_tls",
		},
		{
			name: "victorialogs endpoint with fragment rejected",
			toml: baseRepo + `
[hooks.victorialogs]
enabled = true
endpoint = "http://127.0.0.1:9428#frag"
`,
			goos:    "linux",
			wantErr: "hooks.victorialogs.endpoint must not include userinfo, query, or fragment",
		},
		{
			name: "victorialogs leading dash helper_image rejected",
			toml: baseRepo + `
[hooks.victorialogs]
enabled = true
helper_image = "-bad"
`,
			goos:    "linux",
			wantErr: "hooks.victorialogs.helper_image must not start with '-'",
		},
		{
			name: "victorialogs negative timeout rejected",
			toml: baseRepo + `
[hooks.victorialogs]
timeout = "-5s"
`,
			goos:    "linux",
			wantErr: "hooks.victorialogs.timeout must not be negative",
		},
		{
			name: "pre hook missing command rejected",
			toml: baseRepo + `
[[hooks.pre]]
name = "empty"
command = "   "
`,
			goos:    "linux",
			wantErr: "set hooks.pre[0].command",
		},
		{
			name: "pre hook duplicate name rejected",
			toml: baseRepo + `
[[hooks.pre]]
name = "snap"
command = "/bin/true"

[[hooks.pre]]
name = "snap"
command = "/bin/false"
`,
			goos:    "linux",
			wantErr: `hooks.pre contains duplicate name "snap"`,
		},
		{
			name: "post hook missing command rejected",
			toml: baseRepo + `
[[hooks.post]]
name = "empty"
`,
			goos:    "linux",
			wantErr: "set hooks.post[0].command",
		},
		{
			name: "post hook negative timeout rejected",
			toml: baseRepo + `
[[hooks.post]]
name = "cleanup"
command = "/bin/true"
timeout = "-1s"
`,
			goos:    "linux",
			wantErr: "hooks.post[0].timeout must not be negative",
		},
		{
			name: "unsupported mirror type",
			toml: baseRepo + `
[mirrors.bad]
enabled = true
type = "rsync"
source = "a"
destination = "b"
`,
			goos:    "linux",
			wantErr: "unsupported type",
		},
		{
			name: "mc mirror ca_cert_file rejected",
			toml: baseRepo + `
[mirrors.minio]
enabled = false
type = "mc"
ca_cert_file = "/etc/restic/ca.pem"
`,
			goos:    "linux",
			wantErr: "mirrors.minio: mc does not support ca_cert_file. Install the CA certificate in ~/.mc/certs/CAs or the OS trust store",
		},
		{
			name: "mc mirror config_file rejected",
			toml: baseRepo + `
[mirrors.minio]
enabled = false
type = "mc"
config_file = "/etc/restic/secrets/mc.json"
`,
			goos:    "linux",
			wantErr: "mirrors.minio: mc does not support config_file",
		},
		{
			name: "mirror enabled whitespace source rejected",
			toml: baseRepo + `
[mirrors.cloud]
enabled = true
type = "rclone"
source = "   "
destination = "dest:bucket"
`,
			goos:    "linux",
			wantErr: `mirror "cloud" requires source and destination`,
		},
		{
			name: "chown enabled with empty path rejected",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = "   "
uid = 1000
`,
			goos:    "linux",
			wantErr: "set maintenance.chown.path",
		},
		{
			name: "mirror tls conflict rejected",
			toml: baseRepo + `
[mirrors.cloud]
ca_cert_file = "/etc/restic/ca.pem"
insecure_tls = true
`,
			goos:    "linux",
			wantErr: "mirrors.cloud cannot set both ca_cert_file and insecure_tls",
		},
		{
			name: "mirror negative transfers rejected",
			toml: baseRepo + `
[mirrors.cloud]
transfers = -4
`,
			goos:    "linux",
			wantErr: "mirrors.cloud.transfers must not be negative",
		},
		{
			name: "mirror negative max_attempts rejected",
			toml: baseRepo + `
[mirrors.minio]
max_attempts = -1
`,
			goos:    "linux",
			wantErr: "mirrors.minio.max_attempts must not be negative",
		},
		{
			name: "mirror negative retry_delay rejected",
			toml: baseRepo + `
[mirrors.minio]
retry_delay = "-2s"
`,
			goos:    "linux",
			wantErr: "mirrors.minio.retry_delay must not be negative",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Parse([]byte(tc.toml), tc.goos)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.goos == "windows" && *cfg.Backup.OneFileSystem {
				t.Fatalf("expected one_file_system default false on windows")
			}
			if tc.goos == "linux" && !*cfg.Backup.OneFileSystem {
				t.Fatalf("expected one_file_system default true on linux")
			}
			if cfg.Runtime.LockTimeout.Duration != 30*time.Minute {
				t.Fatalf("unexpected default lock timeout: %v", cfg.Runtime.LockTimeout.Duration)
			}
		})
	}
}

func TestValidateDirectBuiltInHTTPZeroTimeout(t *testing.T) {
	cfg := &config.Config{
		Repository: config.RepositoryConfig{
			URI:          "s3:https://example.internal/repo",
			PasswordFile: "/etc/restic/secrets/pass",
		},
		Runtime: config.RuntimeConfig{
			LockTimeout: config.Duration{Duration: time.Minute},
		},
		Telemetry: config.TelemetryConfig{
			Metrics: config.MetricsConfig{Timeout: config.Duration{Duration: time.Second}},
			Logs: config.LogsConfig{
				Timeout:       config.Duration{Duration: time.Second},
				FlushInterval: config.Duration{Duration: time.Second},
				BatchSize:     10,
			},
		},
		Maintenance: config.MaintenanceConfig{
			Check: config.CheckConfig{SubsetCount: 1},
			StaleLocks: config.StaleLocksConfig{
				ExclusiveMaxAge: config.Duration{Duration: time.Hour},
				SharedMaxAge:    config.Duration{Duration: time.Hour},
			},
		},
		Hooks: config.HooksConfig{
			OPNsense: config.OPNsenseHookConfig{
				Enabled:    true,
				Host:       "router.example.internal",
				KeyFile:    "/k",
				SecretFile: "/s",
			},
			VictoriaMetrics: config.VMetricsHookConfig{
				Enabled:  true,
				Endpoint: "http://127.0.0.1:8428",
			},
			VictoriaLogs: config.VLogsHookConfig{
				Enabled:  true,
				Endpoint: "http://127.0.0.1:9428",
			},
		},
	}

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected error for zero timeouts on enabled HTTP hooks")
	}
	for _, want := range []string{
		"hooks.opnsense.timeout must be positive when enabled",
		"hooks.victoriametrics.timeout must be positive when enabled",
		"hooks.victorialogs.timeout must be positive when enabled",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("expected error containing %q, got %v", want, err)
		}
	}
}

func TestResolveBackupProfilesExcludesAndNilOneFS(t *testing.T) {
	raw := `
[repository]
uri = "s3:https://example.internal/repo"
password_file = "/etc/restic/secrets/repo_pass"

[backup]
targets = ["/etc", "/etc/", "/home"]
exclude_caches = true
excludes = ["**/.cache/**", "**/.cache/**"]
extra_excludes = ["**/.cache/**", "custom/**"]

[backup.profiles.nas]
targets = ["/mnt/nas/shared"]
host_override = "nas"
excludes = ["tmp/**", "tmp/**"]
`
	cfg, err := config.Parse([]byte(raw), "linux")
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}

	def, err := cfg.ResolveBackup("")
	if err != nil {
		t.Fatalf("resolve default: %v", err)
	}
	if def.Operation != "backup" || !def.RunHooks || !def.ExcludeCaches {
		t.Fatalf("unexpected default backup metadata: %+v", def)
	}
	if !reflect.DeepEqual(def.Targets, []string{"/etc", "/home"}) {
		t.Fatalf("expected deduplicated cleaned targets, got %v", def.Targets)
	}
	if !reflect.DeepEqual(def.Excludes, []string{"**/.cache/**", "custom/**"}) {
		t.Fatalf("expected deduplicated excludes, got %v", def.Excludes)
	}

	nas, err := cfg.ResolveBackup("nas")
	if err != nil {
		t.Fatalf("resolve nas: %v", err)
	}
	if nas.Operation != "nas-backup" || nas.HostOverride != "nas" || nas.RunHooks {
		t.Fatalf("unexpected nas profile metadata: %+v", nas)
	}
	if !reflect.DeepEqual(nas.Excludes, []string{"tmp/**"}) {
		t.Fatalf("expected deduplicated nas excludes, got %v", nas.Excludes)
	}

	if _, err := cfg.ResolveBackup("missing"); err == nil {
		t.Fatalf("expected error for unknown profile")
	}

	// Programmatically constructed Config with nil OneFileSystem must never panic.
	manual := &config.Config{
		Backup: config.BackupConfig{
			Targets: []string{"/etc"},
			Profiles: map[string]config.BackupProfile{
				"p": {Targets: []string{"/var"}},
			},
		},
	}
	effDef, err := manual.ResolveBackup("")
	if err != nil {
		t.Fatalf("ResolveBackup on manual default failed: %v", err)
	}
	if effDef.OneFileSystem != (runtime.GOOS != "windows") {
		t.Fatalf("unexpected OneFileSystem fallback: %v", effDef.OneFileSystem)
	}
	effProf, err := manual.ResolveBackup("p")
	if err != nil {
		t.Fatalf("ResolveBackup on manual profile failed: %v", err)
	}
	if effProf.OneFileSystem != (runtime.GOOS != "windows") {
		t.Fatalf("unexpected profile OneFileSystem fallback: %v", effProf.OneFileSystem)
	}
}

func TestSecretFilesDeterministicAndDeduplicated(t *testing.T) {
	cfg := &config.Config{
		Repository: config.RepositoryConfig{
			URIFile:         "/etc/restic/secrets/repo",
			PasswordFile:    "/etc/restic/secrets/repo_pass",
			S3AccessKeyFile: "/etc/restic/secrets/access_key",
			S3SecretKeyFile: "/etc/restic/secrets/secret_key",
		},
		Hooks: config.HooksConfig{
			OPNsense: config.OPNsenseHookConfig{
				Enabled:    true,
				KeyFile:    "/etc/restic/secrets/opnsense_key",
				SecretFile: "/etc/restic/secrets/opnsense_secret",
			},
		},
		Mirrors: map[string]config.MirrorConfig{
			"zeta": {
				Enabled:    true,
				ConfigFile: "/etc/restic/secrets/rclone_z.conf",
			},
			"alpha": {
				Enabled:    true,
				ConfigFile: "/etc/restic/secrets/rclone_a.conf",
			},
			"dup": {
				Enabled:    true,
				ConfigFile: "/etc/restic/secrets//rclone_a.conf",
			},
			"disabled": {
				Enabled:    false,
				ConfigFile: "/etc/restic/secrets/ignored.conf",
			},
		},
	}

	want := []string{
		filepath.Clean("/etc/restic/secrets/repo"),
		filepath.Clean("/etc/restic/secrets/repo_pass"),
		filepath.Clean("/etc/restic/secrets/access_key"),
		filepath.Clean("/etc/restic/secrets/secret_key"),
		filepath.Clean("/etc/restic/secrets/opnsense_key"),
		filepath.Clean("/etc/restic/secrets/opnsense_secret"),
		filepath.Clean("/etc/restic/secrets/rclone_a.conf"),
		filepath.Clean("/etc/restic/secrets/rclone_z.conf"),
	}
	for i := 0; i < 10; i++ {
		got := cfg.SecretFiles()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("SecretFiles() = %v, want %v", got, want)
		}
	}
}

func TestSecretFileSecurity(t *testing.T) {
	dir := t.TempDir()

	good := filepath.Join(dir, "good_secret")
	if err := os.WriteFile(good, []byte("super-secret\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	val, err := config.ReadSecretFile(good, true)
	if err != nil {
		t.Fatalf("expected 0600 file to succeed: %v", err)
	}
	if val != "super-secret" {
		t.Fatalf("expected trimmed secret, got %q", val)
	}

	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.ReadSecretFile(empty, true); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("expected empty file error, got %v", err)
	}

	if runtime.GOOS == "windows" {
		return
	}

	bad := filepath.Join(dir, "world_readable")
	if err := os.WriteFile(bad, []byte("secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(bad, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := config.ReadSecretFile(bad, true); err == nil || !strings.Contains(err.Error(), "insecure permissions") {
		t.Fatalf("expected insecure permissions error, got %v", err)
	}
	if val, err := config.ReadSecretFile(bad, false); err != nil || val != "secret" {
		t.Fatalf("ReadSecretFile with enforcePerm=false should read 0644 regular file, got %q, %v", val, err)
	}

	groupRead := filepath.Join(dir, "group_readable")
	if err := os.WriteFile(groupRead, []byte("secret\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(groupRead, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := config.CheckSecretFilePerm(groupRead); err == nil || !strings.Contains(err.Error(), "insecure permissions") {
		t.Fatalf("expected group-readable rejection, got %v", err)
	}

	link := filepath.Join(dir, "secret_link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if err := config.CheckSecretFilePerm(link); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("expected symbolic link rejection in CheckSecretFilePerm, got %v", err)
	}
	if _, err := config.ReadSecretFile(link, true); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("expected symbolic link rejection in ReadSecretFile, got %v", err)
	}

	subDir := filepath.Join(dir, "a_dir")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := config.CheckSecretFilePerm(subDir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected non-regular rejection for directory, got %v", err)
	}
}
