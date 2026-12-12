package config_test

import (
	"errors"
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

func TestEffectiveHelpers(t *testing.T) {
	retentionCases := []struct {
		name string
		in   *int
		want int
	}{
		{name: "nil disables pruning", in: nil, want: 0},
		{name: "negative clamps to 0", in: config.IntPtr(-5), want: 0},
		{name: "zero disables pruning", in: config.IntPtr(0), want: 0},
		{name: "positive preserved", in: config.IntPtr(14), want: 14},
	}
	for _, tc := range retentionCases {
		t.Run("retention/"+tc.name, func(t *testing.T) {
			if got := (config.SQLiteHookConfig{RetentionDays: tc.in}).EffectiveRetentionDays(); got != tc.want {
				t.Errorf("SQLiteHookConfig.EffectiveRetentionDays() = %d, want %d", got, tc.want)
			}
			if got := (config.ProxmoxHookConfig{RetentionDays: tc.in}).EffectiveRetentionDays(); got != tc.want {
				t.Errorf("ProxmoxHookConfig.EffectiveRetentionDays() = %d, want %d", got, tc.want)
			}
			if got := (config.OPNsenseHookConfig{RetentionDays: tc.in}).EffectiveRetentionDays(); got != tc.want {
				t.Errorf("OPNsenseHookConfig.EffectiveRetentionDays() = %d, want %d", got, tc.want)
			}
			if got := (config.MetricsExportConfig{MaxSnapshotAgeDays: tc.in}).EffectiveMaxSnapshotAgeDays(); got != tc.want {
				t.Errorf("MetricsExportConfig.EffectiveMaxSnapshotAgeDays() = %d, want %d", got, tc.want)
			}
		})
	}

	chownCases := []struct {
		name    string
		uid     *int
		gid     *int
		wantUID int
		wantGID int
	}{
		{name: "nil defaults to -1", wantUID: -1, wantGID: -1},
		{name: "explicit -1 preserved", uid: config.IntPtr(-1), gid: config.IntPtr(-1), wantUID: -1, wantGID: -1},
		{name: "root 0 preserved", uid: config.IntPtr(0), gid: config.IntPtr(0), wantUID: 0, wantGID: 0},
		{name: "non-zero preserved", uid: config.IntPtr(1000), gid: config.IntPtr(100), wantUID: 1000, wantGID: 100},
	}
	for _, tc := range chownCases {
		t.Run("chown/"+tc.name, func(t *testing.T) {
			ch := config.ChownConfig{UID: tc.uid, GID: tc.gid}
			if got := ch.EffectiveUID(); got != tc.wantUID {
				t.Errorf("EffectiveUID() = %d, want %d", got, tc.wantUID)
			}
			if got := ch.EffectiveGID(); got != tc.wantGID {
				t.Errorf("EffectiveGID() = %d, want %d", got, tc.wantGID)
			}
		})
	}
}

func TestApplyDefaultsLinuxAndWindows(t *testing.T) {
	raw := `
[repository]
uri = "s3:https://minio.example.internal/restic"
password_file = "/etc/restic/secrets/repo_pass"

[backup]
targets = ["/etc"]

[backup.profiles.nas]
targets = ["/mnt/nas"]

[[hooks.sqlite]]
source_db = "/var/lib/app/db.sqlite3"
backup_dir = "/var/lib/app/backups"
file_prefix = "app-"

[hooks.proxmox]
enabled = true

[hooks.opnsense]
enabled = true
host = "router.example.internal"
key_file = "/k"
secret_file = "/s"

[hooks.victoriametrics]
enabled = true

[hooks.victorialogs]
enabled = true

[mirrors.cloud]
enabled = true
type = "rclone"
source = "a:b"
destination = "c:d"

[mirrors.minio]
enabled = true
type = "mc"
source = "a/b"
destination = "c/d"
`

	tests := []struct {
		goos             string
		wantResticBinary string
		wantLogDir       string
		wantLockDir      string
		wantDropInDir    string
		wantOneFS        bool
		wantOPNsenseDir  string
		wantRcloneBinary string
		wantMCBinary     string
	}{
		{
			goos:             "linux",
			wantResticBinary: "/usr/bin/restic",
			wantLogDir:       "/var/log/restic",
			wantLockDir:      "/run/lock/restic-ops",
			wantDropInDir:    "/etc/restic/conf.d",
			wantOneFS:        true,
			wantOPNsenseDir:  "/var/local/opnsense",
			wantRcloneBinary: "/usr/bin/rclone",
			wantMCBinary:     "/usr/local/bin/mc",
		},
		{
			goos:             "windows",
			wantResticBinary: `C:\restic\restic.exe`,
			wantLogDir:       `C:\restic\logs`,
			wantLockDir:      `C:\restic\locks`,
			wantDropInDir:    `C:\restic\conf.d`,
			wantOneFS:        false,
			wantOPNsenseDir:  `C:\restic\opnsense`,
			wantRcloneBinary: "rclone.exe",
			wantMCBinary:     "mc.exe",
		},
	}

	for _, tc := range tests {
		t.Run(tc.goos, func(t *testing.T) {
			cfg, err := config.Parse([]byte(raw), tc.goos)
			if err != nil {
				t.Fatalf("Parse(%s) failed: %v", tc.goos, err)
			}
			if cfg.Repository.ResticBinary != tc.wantResticBinary {
				t.Errorf("ResticBinary = %q, want %q", cfg.Repository.ResticBinary, tc.wantResticBinary)
			}
			if cfg.Runtime.Hostname == "" {
				t.Errorf("Runtime.Hostname must default to non-empty value")
			}
			if cfg.Runtime.LogDir != tc.wantLogDir {
				t.Errorf("LogDir = %q, want %q", cfg.Runtime.LogDir, tc.wantLogDir)
			}
			if cfg.Runtime.LockDir != tc.wantLockDir {
				t.Errorf("LockDir = %q, want %q", cfg.Runtime.LockDir, tc.wantLockDir)
			}
			if cfg.Runtime.DropInDir != tc.wantDropInDir {
				t.Errorf("DropInDir = %q, want %q", cfg.Runtime.DropInDir, tc.wantDropInDir)
			}
			if cfg.Runtime.LockTimeout.Duration != 30*time.Minute {
				t.Errorf("LockTimeout = %v, want 30m", cfg.Runtime.LockTimeout.Duration)
			}
			if cfg.Telemetry.Metrics.Timeout.Duration != 10*time.Second {
				t.Errorf("Metrics.Timeout = %v, want 10s", cfg.Telemetry.Metrics.Timeout.Duration)
			}
			if cfg.Telemetry.Logs.Timeout.Duration != 10*time.Second ||
				cfg.Telemetry.Logs.BatchSize != 50 ||
				cfg.Telemetry.Logs.FlushInterval.Duration != 2*time.Second {
				t.Errorf("Logs defaults unexpected: %+v", cfg.Telemetry.Logs)
			}
			if cfg.Backup.OneFileSystem == nil || *cfg.Backup.OneFileSystem != tc.wantOneFS {
				t.Errorf("Backup.OneFileSystem = %v, want %v", cfg.Backup.OneFileSystem, tc.wantOneFS)
			}
			if prof := cfg.Backup.Profiles["nas"]; prof.OneFileSystem == nil || *prof.OneFileSystem != tc.wantOneFS {
				t.Errorf("Profile OneFileSystem = %v, want %v", prof.OneFileSystem, tc.wantOneFS)
			}
			if s := cfg.Hooks.SQLite[0]; s.SQLiteBinary != "sqlite3" || s.FileSuffix != ".sqlite3" || s.EffectiveRetentionDays() != 10 {
				t.Errorf("SQLite defaults unexpected: %+v", s)
			}
			if p := cfg.Hooks.Proxmox; p.ConfigDB != "/var/lib/pve-cluster/config.db" ||
				p.BackupDir != "/var/local/pve_backups" ||
				p.EffectiveRetentionDays() != 30 ||
				p.SQLiteBinary != "sqlite3" ||
				p.QMBinary != "/usr/sbin/qm" {
				t.Errorf("Proxmox defaults unexpected: %+v", p)
			}
			if o := cfg.Hooks.OPNsense; o.BackupDir != tc.wantOPNsenseDir ||
				o.FilePrefix != "opnsense-router-config-" ||
				o.EffectiveRetentionDays() != 30 ||
				o.Timeout.Duration != 30*time.Second {
				t.Errorf("OPNsense defaults unexpected: %+v", o)
			}
			if vm := cfg.Hooks.VictoriaMetrics; vm.Endpoint != "http://127.0.0.1:8428" ||
				vm.PodmanBinary != "podman" ||
				vm.Timeout.Duration != 30*time.Second {
				t.Errorf("VictoriaMetrics defaults unexpected: %+v", vm)
			}
			if vl := cfg.Hooks.VictoriaLogs; vl.Endpoint != "http://127.0.0.1:9428" ||
				vl.HelperImage != "alpine" ||
				vl.PodmanBinary != "podman" ||
				vl.Timeout.Duration != 30*time.Second {
				t.Errorf("VictoriaLogs defaults unexpected: %+v", vl)
			}
			if f := cfg.Maintenance.Forget; f.Prune == nil || !*f.Prune ||
				f.KeepHourly != 6 || f.KeepDaily != 6 || f.KeepWeekly != 7 ||
				f.KeepMonthly != 15 || f.KeepYearly != 24 || !reflect.DeepEqual(f.KeepTags, []string{"indef"}) {
				t.Errorf("Forget defaults unexpected: %+v", f)
			}
			if cfg.Maintenance.Check.SubsetCount != 7 {
				t.Errorf("SubsetCount = %d, want 7", cfg.Maintenance.Check.SubsetCount)
			}
			if cfg.Maintenance.StaleLocks.ExclusiveMaxAge.Duration != 4*time.Hour ||
				cfg.Maintenance.StaleLocks.SharedMaxAge.Duration != 8*time.Hour {
				t.Errorf("StaleLocks defaults unexpected: %+v", cfg.Maintenance.StaleLocks)
			}
			if cfg.Maintenance.MetricsExport.EffectiveMaxSnapshotAgeDays() != 60 {
				t.Errorf("MaxSnapshotAgeDays = %d, want 60", cfg.Maintenance.MetricsExport.EffectiveMaxSnapshotAgeDays())
			}
			if rc := cfg.Mirrors["cloud"]; rc.Binary != tc.wantRcloneBinary || rc.Transfers != 32 {
				t.Errorf("rclone mirror defaults unexpected: %+v", rc)
			}
			if mc := cfg.Mirrors["minio"]; mc.Binary != tc.wantMCBinary || mc.MaxAttempts != 5 || mc.RetryDelay.Duration != 5*time.Second {
				t.Errorf("mc mirror defaults unexpected: %+v", mc)
			}
		})
	}
}

func TestLoadHappyAndSecurityChecks(t *testing.T) {
	dir := t.TempDir()

	t.Run("missing config file wraps os.ErrNotExist", func(t *testing.T) {
		_, err := config.Load(filepath.Join(dir, "does-not-exist.toml"))
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected os.ErrNotExist, got %v", err)
		}
	})

	t.Run("happy path with missing dropin_dir succeeds", func(t *testing.T) {
		cfgPath := filepath.Join(dir, "happy.toml")
		body := `
[repository]
uri = "s3:https://minio.example.internal/restic"
password_file = "/etc/restic/secrets/repo_pass"

[runtime]
dropin_dir = "` + filepath.ToSlash(filepath.Join(dir, "missing_conf.d")) + `"

[backup]
targets = ["/etc"]
`
		if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(cfgPath)
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if len(cfg.DropIns) != 0 {
			t.Fatalf("expected no drop-ins when dropin_dir does not exist, got %+v", cfg.DropIns)
		}
	})

	t.Run("explicit empty dropin_dir disables drop-ins", func(t *testing.T) {
		cfgPath := filepath.Join(dir, "no-dropin.toml")
		body := `
[repository]
uri = "s3:https://minio.example.internal/restic"
password_file = "/etc/restic/secrets/repo_pass"

[runtime]
dropin_dir = ""

[backup]
targets = ["/etc"]
`
		if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(cfgPath)
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if cfg.Runtime.DropInDir != "" {
			t.Fatalf("expected empty DropInDir to stay empty, got %q", cfg.Runtime.DropInDir)
		}
	})

	badTOMLCases := []struct {
		name    string
		body    string
		wantErr string
	}{
		{
			name:    "invalid TOML syntax",
			body:    "[repository\nuri = 'x'\n",
			wantErr: "decode config TOML",
		},
		{
			name:    "duplicate TOML keys",
			body:    "[repository]\nuri = \"a\"\nuri = \"b\"\npassword_file = \"/p\"\n",
			wantErr: "decode config TOML",
		},
		{
			name:    "wrong field type",
			body:    "[repository]\nuri = \"a\"\npassword_file = \"/p\"\n[telemetry.logs]\nbatch_size = \"fifty\"\n",
			wantErr: "decode config TOML",
		},
		{
			name:    "invalid duration string",
			body:    "[repository]\nuri = \"a\"\npassword_file = \"/p\"\n[runtime]\nlock_timeout = \"forever\"\n",
			wantErr: "parse duration",
		},
	}
	for _, tc := range badTOMLCases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".toml")
			if err := os.WriteFile(p, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := config.Load(p)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Load(%s) error = %v, want substring %q", tc.name, err, tc.wantErr)
			}
		})
	}

	t.Run("oversized config file rejected", func(t *testing.T) {
		huge := filepath.Join(dir, "huge.toml")
		if err := os.WriteFile(huge, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(huge, (10<<20)+1); err != nil {
			t.Fatal(err)
		}
		_, err := config.Load(huge)
		if err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected oversized config error, got %v", err)
		}
	})

	if runtime.GOOS == "windows" {
		return
	}

	t.Run("symlink config file rejected", func(t *testing.T) {
		target := filepath.Join(dir, "real.toml")
		if err := os.WriteFile(target, []byte("[repository]\nuri = \"a\"\npassword_file = \"/p\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "link.toml")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if _, err := config.Load(link); err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("expected symlink config rejection, got %v", err)
		}
	})

	t.Run("world-writable and group-writable config file rejected", func(t *testing.T) {
		p := filepath.Join(dir, "writable.toml")
		if err := os.WriteFile(p, []byte("[repository]\nuri = \"a\"\npassword_file = \"/p\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o666); err != nil {
			t.Fatal(err)
		}
		if _, err := config.Load(p); err == nil || !strings.Contains(err.Error(), "world-writable") {
			t.Fatalf("expected world-writable config rejection, got %v", err)
		}
		if err := os.Chmod(p, 0o664); err != nil {
			t.Fatal(err)
		}
		if _, err := config.Load(p); err == nil || !strings.Contains(err.Error(), "group-writable") {
			t.Fatalf("expected group-writable config rejection, got %v", err)
		}
	})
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
		name     string
		toml     string
		goos     string
		wantErrs []string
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
			name: "valid telemetry endpoint with query and IPv6 host",
			toml: baseRepo + `
[telemetry.metrics]
enabled = true
endpoint = "https://[::1]:8428/api/v1/import/prometheus?extra_label=env:prod"
`,
			goos: "linux",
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
			name: "valid chown windows path and UNC subpath",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = 'C:\restic\repo'
gid = 100

[backup.post_chown]
enabled = true
path = '\\fileserver\backups\restic'
uid = 1000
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
			name: "valid underscore and digit-leading profile and mirror names",
			toml: baseRepo + `
[backup.profiles._nas_01]
targets = ["/mnt/nas"]

[mirrors.01-cloud]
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
			goos:     "linux",
			wantErrs: []string{"unknown config keys"},
		},
		{
			name: "missing uri and uri_file",
			toml: `
[repository]
password_file = "/etc/restic/secrets/repo_pass"
`,
			goos:     "linux",
			wantErrs: []string{"set repository.uri or repository.uri_file"},
		},
		{
			name: "whitespace uri and uri_file rejected",
			toml: `
[repository]
uri = "   "
uri_file = "\t"
password_file = "/etc/restic/secrets/repo_pass"
`,
			goos:     "linux",
			wantErrs: []string{"set repository.uri or repository.uri_file"},
		},
		{
			name: "both uri and uri_file set",
			toml: `
[repository]
uri = "s3:https://example.internal/repo"
uri_file = "/etc/restic/repo"
password_file = "/etc/restic/secrets/repo_pass"
`,
			goos:     "linux",
			wantErrs: []string{"set only one of repository.uri or repository.uri_file"},
		},
		{
			name: "missing password_file",
			toml: `
[repository]
uri = "s3:https://example.internal/repo"
`,
			goos:     "linux",
			wantErrs: []string{"set repository.password_file"},
		},
		{
			name: "whitespace password_file rejected",
			toml: `
[repository]
uri = "s3:https://example.internal/repo"
password_file = "   "
`,
			goos:     "linux",
			wantErrs: []string{"set repository.password_file"},
		},
		{
			name: "only access key without secret key",
			toml: baseRepo + `
s3_access_key_file = "/etc/restic/secrets/access_key"
`,
			goos:     "linux",
			wantErrs: []string{"set both repository.s3_access_key_file and repository.s3_secret_key_file"},
		},
		{
			name: "repository ca_cert_file and insecure_tls conflict",
			toml: baseRepo + `
ca_cert_file = "/etc/restic/ca.pem"
insecure_tls = true
`,
			goos:     "linux",
			wantErrs: []string{"repository cannot set both ca_cert_file and insecure_tls"},
		},
		{
			name: "whitespace-only binaries and runtime paths rejected",
			toml: baseRepo + `
restic_binary = "   "

[runtime]
hostname = "  "
log_dir = "  "
lock_dir = "  "
dropin_dir = "  "

[[hooks.sqlite]]
source_db = "/a/db.sqlite3"
backup_dir = "/a/bak"
file_prefix = "a-"
file_suffix = "  "
sqlite_binary = "  "

[hooks.proxmox]
enabled = true
sqlite_binary = "  "
qm_binary = "  "

[hooks.victoriametrics]
enabled = true
podman_binary = "  "

[hooks.victorialogs]
enabled = true
podman_binary = "  "

[mirrors.cloud]
enabled = true
type = "rclone"
binary = "  "
source = "a:b"
destination = "c:d"
`,
			goos: "linux",
			wantErrs: []string{
				"repository.restic_binary must not be whitespace-only",
				"runtime.hostname must not be whitespace-only",
				"runtime.log_dir must not be whitespace-only",
				"runtime.lock_dir must not be whitespace-only",
				"runtime.dropin_dir must not be whitespace-only",
				"hooks.sqlite[0].sqlite_binary must not be whitespace-only",
				"hooks.sqlite[0].file_suffix must not be whitespace-only",
				"hooks.proxmox.sqlite_binary must not be whitespace-only",
				"hooks.proxmox.qm_binary must not be whitespace-only",
				"hooks.victoriametrics.podman_binary must not be whitespace-only",
				"hooks.victorialogs.podman_binary must not be whitespace-only",
				"mirrors.cloud.binary must not be whitespace-only",
			},
		},
		{
			name: "explicit zero numeric and duration values rejected instead of overwritten",
			toml: baseRepo + `
[runtime]
lock_timeout = "0s"

[telemetry.metrics]
timeout = "0s"

[telemetry.logs]
timeout = "0s"
batch_size = 0
flush_interval = "0s"

[maintenance.check]
subset_count = 0

[maintenance.stale_locks]
exclusive_max_age = "0s"
shared_max_age = "0s"

[hooks.opnsense]
enabled = true
host = "router.example.internal"
key_file = "/k"
secret_file = "/s"
timeout = "0s"

[hooks.victoriametrics]
enabled = true
timeout = "0s"

[hooks.victorialogs]
enabled = true
timeout = "0s"

[mirrors.cloud]
enabled = true
type = "rclone"
source = "a:b"
destination = "c:d"
transfers = 0

[mirrors.minio]
enabled = true
type = "mc"
source = "a/b"
destination = "c/d"
max_attempts = 0
retry_delay = "0s"
`,
			goos: "linux",
			wantErrs: []string{
				"runtime.lock_timeout must be positive",
				"telemetry.metrics.timeout must be positive",
				"telemetry.logs.timeout must be positive",
				"telemetry.logs.batch_size must be positive",
				"telemetry.logs.flush_interval must be positive",
				"maintenance.check.subset_count must be at least 1",
				"maintenance.stale_locks.exclusive_max_age must be positive",
				"maintenance.stale_locks.shared_max_age must be positive",
				"hooks.opnsense.timeout must be positive when you enable hooks.opnsense",
				"hooks.victoriametrics.timeout must be positive when you enable hooks.victoriametrics",
				"hooks.victorialogs.timeout must be positive when you enable hooks.victorialogs",
				"mirrors.cloud.transfers must be positive",
				"mirrors.minio.max_attempts must be positive",
				"mirrors.minio.retry_delay must be positive",
			},
		},
		{
			name: "negative lock timeout",
			toml: baseRepo + `
[runtime]
lock_timeout = "-1m"
`,
			goos:     "linux",
			wantErrs: []string{"runtime.lock_timeout must be positive"},
		},
		{
			name: "negative metrics timeout",
			toml: baseRepo + `
[telemetry.metrics]
timeout = "-5s"
`,
			goos:     "linux",
			wantErrs: []string{"telemetry.metrics.timeout must be positive"},
		},
		{
			name: "metrics enabled without endpoint",
			toml: baseRepo + `
[telemetry.metrics]
enabled = true
`,
			goos:     "linux",
			wantErrs: []string{"set telemetry.metrics.endpoint when you enable telemetry.metrics"},
		},
		{
			name: "metrics invalid endpoint scheme",
			toml: baseRepo + `
[telemetry.metrics]
enabled = true
endpoint = "ftp://vmetrics.example.internal/api"
`,
			goos:     "linux",
			wantErrs: []string{"telemetry.metrics.endpoint must use the http or https scheme"},
		},
		{
			name: "metrics endpoint missing host",
			toml: baseRepo + `
[telemetry.metrics]
enabled = true
endpoint = "https://"
`,
			goos:     "linux",
			wantErrs: []string{"telemetry.metrics.endpoint must include a host"},
		},
		{
			name: "telemetry URL rejects userinfo empty query empty fragment bad port and unicode space",
			toml: baseRepo + `
[telemetry.metrics]
enabled = true
endpoint = "https://user:pass@vmetrics.example.internal/api"

[telemetry.logs]
enabled = true
endpoint = "https://vlogs.example.internal/api#"
`,
			goos: "linux",
			wantErrs: []string{
				"telemetry.metrics.endpoint must not include userinfo",
				"telemetry.logs.endpoint must not include a fragment",
			},
		},
		{
			name: "telemetry URL rejects empty query and port errors",
			toml: baseRepo + `
[telemetry.metrics]
enabled = true
endpoint = "https://vmetrics.example.internal/api?"

[telemetry.logs]
enabled = true
endpoint = "https://vlogs.example.internal:99999/api"
`,
			goos: "linux",
			wantErrs: []string{
				"telemetry.metrics.endpoint must not include an empty query",
				"telemetry.logs.endpoint port must be between 1 and 65535",
			},
		},
		{
			name: "telemetry URL rejects trailing colon port and unicode whitespace",
			toml: baseRepo + `
[telemetry.metrics]
enabled = true
endpoint = "https://vmetrics.example.internal:/api"

[telemetry.logs]
enabled = true
endpoint = "https://vlogs.example.internal/api\u00a0"
`,
			goos: "linux",
			wantErrs: []string{
				"telemetry.metrics.endpoint has an empty port",
				"telemetry.logs.endpoint must not contain whitespace or control characters",
			},
		},
		{
			name: "metrics ca_cert_file and insecure_tls conflict",
			toml: baseRepo + `
[telemetry.metrics]
ca_cert_file = "/etc/restic/ca.pem"
insecure_tls = true
`,
			goos:     "linux",
			wantErrs: []string{"telemetry.metrics cannot set both ca_cert_file and insecure_tls"},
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
			goos: "linux",
			wantErrs: []string{
				"telemetry.logs.timeout must be positive",
				"telemetry.logs.flush_interval must be positive",
				"telemetry.logs.batch_size must be positive",
			},
		},
		{
			name: "logs enabled without endpoint",
			toml: baseRepo + `
[telemetry.logs]
enabled = true
`,
			goos:     "linux",
			wantErrs: []string{"set telemetry.logs.endpoint when you enable telemetry.logs"},
		},
		{
			name: "logs ca_cert_file and insecure_tls conflict",
			toml: baseRepo + `
[telemetry.logs]
ca_cert_file = "/etc/restic/ca.pem"
insecure_tls = true
`,
			goos:     "linux",
			wantErrs: []string{"telemetry.logs cannot set both ca_cert_file and insecure_tls"},
		},
		{
			name: "negative forget keep counts",
			toml: baseRepo + `
[maintenance.forget]
keep_hourly = -1
keep_daily = -2
keep_weekly = -3
keep_monthly = -4
keep_yearly = -5
`,
			goos: "linux",
			wantErrs: []string{
				"maintenance.forget.keep_hourly must not be negative",
				"maintenance.forget.keep_daily must not be negative",
				"maintenance.forget.keep_weekly must not be negative",
				"maintenance.forget.keep_monthly must not be negative",
				"maintenance.forget.keep_yearly must not be negative",
			},
		},
		{
			name: "negative check subset_count",
			toml: baseRepo + `
[maintenance.check]
subset_count = -2
`,
			goos:     "linux",
			wantErrs: []string{"maintenance.check.subset_count must be at least 1"},
		},
		{
			name: "negative stale locks exclusive_max_age and shared_max_age",
			toml: baseRepo + `
[maintenance.stale_locks]
exclusive_max_age = "-1h"
shared_max_age = "-2h"
`,
			goos: "linux",
			wantErrs: []string{
				"maintenance.stale_locks.exclusive_max_age must be positive",
				"maintenance.stale_locks.shared_max_age must be positive",
			},
		},
		{
			name: "negative max_snapshot_age_days",
			toml: baseRepo + `
[maintenance.metrics_export]
max_snapshot_age_days = -1
`,
			goos:     "linux",
			wantErrs: []string{"maintenance.metrics_export.max_snapshot_age_days must be between 0 and 36500"},
		},
		{
			name: "chown uid and gid less than -1",
			toml: baseRepo + `
[maintenance.chown]
uid = -2

[backup.post_chown]
gid = -5
`,
			goos: "linux",
			wantErrs: []string{
				"maintenance.chown.uid must be at least -1",
				"backup.post_chown.gid must be at least -1",
			},
		},
		{
			name: "chown enabled with root path rejected",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = "/"
uid = 1000
`,
			goos:     "linux",
			wantErrs: []string{"must not be the filesystem root"},
		},
		{
			name: "chown enabled with dotdot to root rejected",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = "/tmp/.."
uid = 1000
`,
			goos:     "linux",
			wantErrs: []string{"must not be the filesystem root"},
		},
		{
			name: "chown enabled with relative path rejected",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = "relative/repo"
uid = 1000
`,
			goos:     "linux",
			wantErrs: []string{"must be an absolute path"},
		},
		{
			name: "chown enabled with null byte rejected",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = "/mnt/repo\u0000bad"
uid = 1000
`,
			goos:     "linux",
			wantErrs: []string{"contains a null byte"},
		},
		{
			name: "chown enabled with windows bare drive root and drive-relative path rejected",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = 'C:\'
uid = 1000

[backup.post_chown]
enabled = true
path = 'C:relative'
uid = 1000
`,
			goos: "windows",
			wantErrs: []string{
				"maintenance.chown.path must not be a bare drive root",
				"backup.post_chown.path must be an absolute path",
			},
		},
		{
			name: "chown enabled with UNC traversal and extended device prefixes rejected",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = '\\server\share\..\..\escape\a\b'
uid = 1000

[backup.post_chown]
enabled = true
path = '\\?\UNC\server\share'
uid = 1000

[backup.profiles.p1]
targets = ['/srv/a']

[backup.profiles.p1.post_chown]
enabled = true
path = '\\.\PhysicalDrive0'
uid = 1000

[backup.profiles.p2]
targets = ['/srv/b']

[backup.profiles.p2.post_chown]
enabled = true
path = '\\server\share\'
uid = 1000
`,
			goos: "windows",
			wantErrs: []string{
				"maintenance.chown.path must not contain parent directory traversal",
				"backup.post_chown.path must not use a Windows device or extended path prefix",
				"backup.profiles.p1.post_chown.path must not use a Windows device or extended path prefix",
				"backup.profiles.p2.post_chown.path must not be a share root",
			},
		},
		{
			name: "chown enabled with forward-slash UNC traversal, device prefixes, and share roots rejected",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = "//server/share/../../escape/a/b"
uid = 1000

[backup.post_chown]
enabled = true
path = "//?/C:/"
uid = 1000

[backup.profiles.p1]
targets = ["/srv/a"]

[backup.profiles.p1.post_chown]
enabled = true
path = "//./PhysicalDrive0"
uid = 1000

[backup.profiles.p2]
targets = ["/srv/b"]

[backup.profiles.p2.post_chown]
enabled = true
path = "//server/share"
uid = 1000
`,
			goos: "windows",
			wantErrs: []string{
				"maintenance.chown.path must not contain parent directory traversal",
				"backup.post_chown.path must not use a Windows device or extended path prefix",
				"backup.profiles.p1.post_chown.path must not use a Windows device or extended path prefix",
				"backup.profiles.p2.post_chown.path must not be a share root",
			},
		},
		{
			name: "chown enabled without non-negative uid or gid rejected",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = "/mnt/nas/s3/restic"
uid = -1
gid = -1

[backup.post_chown]
enabled = true
path = "/mnt/nas/s3/restic"
`,
			goos: "linux",
			wantErrs: []string{
				"maintenance.chown requires uid or gid of at least 0 when you enable maintenance.chown",
				"backup.post_chown requires uid or gid of at least 0 when you enable backup.post_chown",
			},
		},
		{
			name: "invalid and leading-dash profile names and whitespace-only targets rejected",
			toml: baseRepo + `
[backup.profiles."../bad"]
targets = ["/mnt/data"]

[backup.profiles."-flag"]
targets = ["/mnt/data"]

[backup.profiles.blank]
targets = ["   ", ""]
`,
			goos: "linux",
			wantErrs: []string{
				`backup profile name "../bad" contains invalid characters`,
				`backup profile name "-flag" contains invalid characters`,
				`backup profile "blank" requires at least one target`,
			},
		},
		{
			name: "sqlite missing required fields rejected",
			toml: baseRepo + `
[[hooks.sqlite]]
name = "incomplete"
source_db = "   "
backup_dir = "/bak"
file_prefix = "p-"
`,
			goos:     "linux",
			wantErrs: []string{"hooks.sqlite[0] requires source_db, backup_dir, and file_prefix"},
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
			goos:     "linux",
			wantErrs: []string{"hooks.sqlite[0].retention_days must be between 0 and 36500"},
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
			goos:     "linux",
			wantErrs: []string{"hooks.sqlite[0].retention_days must be between 0 and 36500"},
		},
		{
			name: "sqlite filename fragment traversal control and wildcard chars rejected",
			toml: baseRepo + `
[[hooks.sqlite]]
name = "db1"
source_db = "/var/lib/app/db.sqlite3"
backup_dir = "/var/lib/app/backups"
file_prefix = "../escape-"
file_suffix = "/bad.sqlite3"

[[hooks.sqlite]]
name = "db2"
source_db = "/var/lib/app/db2.sqlite3"
backup_dir = "/var/lib/app/backups"
file_prefix = "bad\u0007prefix-"
file_suffix = "bad:*.sqlite3"
`,
			goos: "linux",
			wantErrs: []string{
				"hooks.sqlite[0].file_prefix contains invalid path characters",
				"hooks.sqlite[0].file_suffix contains invalid path characters",
				"hooks.sqlite[1].file_prefix contains invalid control characters",
				"hooks.sqlite[1].file_suffix contains invalid path characters",
			},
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
			goos:     "linux",
			wantErrs: []string{`hooks.sqlite contains duplicate name "app"`},
		},
		{
			name: "proxmox retention overflow and whitespace paths rejected",
			toml: baseRepo + `
[hooks.proxmox]
enabled = true
retention_days = 40000
config_db = "   "
backup_dir = "   "
`,
			goos: "linux",
			wantErrs: []string{
				"hooks.proxmox.retention_days must be between 0 and 36500",
				"set hooks.proxmox.config_db when you enable hooks.proxmox",
				"set hooks.proxmox.backup_dir when you enable hooks.proxmox",
			},
		},
		{
			name: "opnsense enabled missing fields and whitespace backup_dir/file_prefix rejected",
			toml: baseRepo + `
[hooks.opnsense]
enabled = true
host = ""
key_file = ""
secret_file = ""
backup_dir = "   "
file_prefix = "   "
`,
			goos: "linux",
			wantErrs: []string{
				"hooks.opnsense requires host, key_file, and secret_file when you enable hooks.opnsense",
				"set hooks.opnsense.backup_dir when you enable hooks.opnsense",
				"set hooks.opnsense.file_prefix when you enable hooks.opnsense",
			},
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
			goos:     "linux",
			wantErrs: []string{"hooks.opnsense.host must use the https scheme"},
		},
		{
			name: "opnsense host checked when disabled",
			toml: baseRepo + `
[hooks.opnsense]
enabled = false
host = "http://router.example.internal"
`,
			goos:     "linux",
			wantErrs: []string{"hooks.opnsense.host must use the https scheme"},
		},
		{
			name: "opnsense https url with path rejected",
			toml: baseRepo + `
[hooks.opnsense]
enabled = false
host = "https://router.example.internal/api/v1"
`,
			goos:     "linux",
			wantErrs: []string{"hooks.opnsense.host must not include a path"},
		},
		{
			name: "opnsense https url with userinfo rejected",
			toml: baseRepo + `
[hooks.opnsense]
enabled = false
host = "https://admin:pass@router.example.internal"
`,
			goos:     "linux",
			wantErrs: []string{"hooks.opnsense.host must not include userinfo, query, or fragment"},
		},
		{
			name: "opnsense https url with empty query rejected",
			toml: baseRepo + `
[hooks.opnsense]
enabled = false
host = "https://router.example.internal?"
`,
			goos:     "linux",
			wantErrs: []string{"hooks.opnsense.host must not include userinfo, query, or fragment"},
		},
		{
			name: "opnsense https url with empty fragment rejected",
			toml: baseRepo + `
[hooks.opnsense]
enabled = false
host = "https://router.example.internal#"
`,
			goos:     "linux",
			wantErrs: []string{"hooks.opnsense.host must not include userinfo, query, or fragment"},
		},
		{
			name: "opnsense bare host with userinfo rejected",
			toml: baseRepo + `
[hooks.opnsense]
enabled = false
host = "admin@router.example.internal"
`,
			goos:     "linux",
			wantErrs: []string{"hooks.opnsense.host must be a valid hostname or https URL"},
		},
		{
			name: "opnsense bare host with invalid port rejected",
			toml: baseRepo + `
[hooks.opnsense]
enabled = false
host = "router.example.internal:0"
`,
			goos:     "linux",
			wantErrs: []string{"hooks.opnsense.host port must be between 1 and 65535"},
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
			goos:     "linux",
			wantErrs: []string{"hooks.opnsense.host must include a host"},
		},
		{
			name: "opnsense tls conflict file_prefix traversal and negative timeout rejected",
			toml: baseRepo + `
[hooks.opnsense]
ca_cert_file = "/etc/restic/ca.pem"
insecure_tls = true
file_prefix = "bad\\prefix"
timeout = "-10s"
`,
			goos: "linux",
			wantErrs: []string{
				"hooks.opnsense cannot set both ca_cert_file and insecure_tls",
				"hooks.opnsense.file_prefix contains invalid path characters",
				"hooks.opnsense.timeout must not be negative",
			},
		},
		{
			name: "victoriametrics leading dash podman_container rejected",
			toml: baseRepo + `
[hooks.victoriametrics]
enabled = true
podman_container = "--privileged"
`,
			goos:     "linux",
			wantErrs: []string{"hooks.victoriametrics.podman_container must not start with '-'"},
		},
		{
			name: "victoriametrics podman_container with ca_cert_file or insecure_tls rejected",
			toml: baseRepo + `
[hooks.victoriametrics]
enabled = true
podman_container = "vmetrics-db"
ca_cert_file = "/etc/restic/ca.pem"
insecure_tls = true
`,
			goos: "linux",
			wantErrs: []string{
				"hooks.victoriametrics cannot set both ca_cert_file and insecure_tls",
				"hooks.victoriametrics: podman_container mode does not support ca_cert_file or insecure_tls",
			},
		},
		{
			name: "victoriametrics endpoint with empty query rejected",
			toml: baseRepo + `
[hooks.victoriametrics]
enabled = true
endpoint = "http://127.0.0.1:8428?"
`,
			goos:     "linux",
			wantErrs: []string{"hooks.victoriametrics.endpoint must not include userinfo, query, or fragment"},
		},
		{
			name: "victoriametrics endpoint with userinfo rejected",
			toml: baseRepo + `
[hooks.victoriametrics]
enabled = true
endpoint = "https://user:pass@127.0.0.1:8428"
`,
			goos:     "linux",
			wantErrs: []string{"hooks.victoriametrics.endpoint must not include userinfo, query, or fragment"},
		},
		{
			name: "victoriametrics whitespace endpoint when enabled rejected",
			toml: baseRepo + `
[hooks.victoriametrics]
enabled = true
endpoint = "   "
`,
			goos:     "linux",
			wantErrs: []string{"set hooks.victoriametrics.endpoint when you enable hooks.victoriametrics"},
		},
		{
			name: "victoriametrics tls conflict and bad endpoint both reported",
			toml: baseRepo + `
[hooks.victoriametrics]
enabled = true
endpoint = "file:///etc/passwd"
ca_cert_file = "/etc/restic/ca.pem"
insecure_tls = true
`,
			goos: "linux",
			wantErrs: []string{
				"hooks.victoriametrics cannot set both ca_cert_file and insecure_tls",
				"hooks.victoriametrics.endpoint must use the http or https scheme",
			},
		},
		{
			name: "victorialogs whitespace in podman_pod and leading dash helper_image rejected",
			toml: baseRepo + `
[hooks.victorialogs]
enabled = true
podman_pod = "bad pod"
helper_image = "-bad"
`,
			goos: "linux",
			wantErrs: []string{
				"hooks.victorialogs.podman_pod must not contain whitespace",
				"hooks.victorialogs.helper_image must not start with '-'",
			},
		},
		{
			name: "victorialogs podman_pod with ca_cert_file rejected",
			toml: baseRepo + `
[hooks.victorialogs]
enabled = false
podman_pod = "vmetrics"
ca_cert_file = "/etc/restic/ca.pem"
`,
			goos:     "linux",
			wantErrs: []string{"hooks.victorialogs: podman_pod mode does not support ca_cert_file or insecure_tls"},
		},
		{
			name: "victorialogs endpoint with empty fragment and negative timeout rejected",
			toml: baseRepo + `
[hooks.victorialogs]
enabled = true
endpoint = "http://127.0.0.1:9428#"
timeout = "-5s"
`,
			goos: "linux",
			wantErrs: []string{
				"hooks.victorialogs.endpoint must not include userinfo, query, or fragment",
				"hooks.victorialogs.timeout must not be negative",
			},
		},
		{
			name: "victorialogs whitespace endpoint when enabled rejected",
			toml: baseRepo + `
[hooks.victorialogs]
enabled = true
endpoint = "   "
`,
			goos:     "linux",
			wantErrs: []string{"set hooks.victorialogs.endpoint when you enable hooks.victorialogs"},
		},
		{
			name: "pre and post hook missing command negative timeout and duplicate names rejected",
			toml: baseRepo + `
[[hooks.pre]]
name = "empty"
command = "   "
timeout = "-1s"

[[hooks.pre]]
name = "snap"
command = "/bin/true"

[[hooks.pre]]
name = "snap"
command = "/bin/false"

[[hooks.post]]
name = "empty"
timeout = "-2s"

[[hooks.post]]
name = "cleanup"
command = "/bin/true"

[[hooks.post]]
name = "cleanup"
command = "/bin/false"
`,
			goos: "linux",
			wantErrs: []string{
				"set hooks.pre[0].command",
				"hooks.pre[0].timeout must not be negative",
				`hooks.pre contains duplicate name "snap"`,
				"set hooks.post[0].command",
				"hooks.post[0].timeout must not be negative",
				`hooks.post contains duplicate name "cleanup"`,
			},
		},
		{
			name: "mirror leading dash invalid name and unsupported type rejected",
			toml: baseRepo + `
[mirrors."-evil"]
enabled = true
type = "rsync"
source = "a"
destination = "b"
`,
			goos: "linux",
			wantErrs: []string{
				`mirror name "-evil" contains invalid characters`,
				"unsupported type",
			},
		},
		{
			name: "mc mirror ca_cert_file and config_file rejected",
			toml: baseRepo + `
[mirrors.minio]
enabled = false
type = "mc"
ca_cert_file = "/etc/restic/ca.pem"
config_file = "/etc/restic/secrets/mc.json"
`,
			goos: "linux",
			wantErrs: []string{
				"mirrors.minio: mc does not support ca_cert_file. Install the CA certificate in ~/.mc/certs/CAs or the OS trust store",
				"mirrors.minio: mc does not support config_file",
			},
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
			goos:     "linux",
			wantErrs: []string{`mirror "cloud" requires source and destination`},
		},
		{
			name: "chown enabled with empty path rejected",
			toml: baseRepo + `
[maintenance.chown]
enabled = true
path = "   "
uid = 1000
`,
			goos:     "linux",
			wantErrs: []string{"set maintenance.chown.path"},
		},
		{
			name: "mirror tls conflict and negative numeric fields rejected",
			toml: baseRepo + `
[mirrors.cloud]
ca_cert_file = "/etc/restic/ca.pem"
insecure_tls = true
transfers = -4

[mirrors.minio]
max_attempts = -1
retry_delay = "-2s"
`,
			goos: "linux",
			wantErrs: []string{
				"mirrors.cloud cannot set both ca_cert_file and insecure_tls",
				"mirrors.cloud.transfers must not be negative",
				"mirrors.minio.max_attempts must not be negative",
				"mirrors.minio.retry_delay must not be negative",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Parse([]byte(tc.toml), tc.goos)
			if len(tc.wantErrs) > 0 {
				if err == nil {
					t.Fatalf("expected errors %v, got nil", tc.wantErrs)
				}
				msg := err.Error()
				for _, want := range tc.wantErrs {
					if !strings.Contains(msg, want) {
						t.Errorf("error %q missing expected substring %q", msg, want)
					}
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
				BackupDir:  "/var/local/opnsense",
				FilePrefix: "opnsense-",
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
		"hooks.opnsense.timeout must be positive when you enable hooks.opnsense",
		"hooks.victoriametrics.timeout must be positive when you enable hooks.victoriametrics",
		"hooks.victorialogs.timeout must be positive when you enable hooks.victorialogs",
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
use_vss = true
exclude_caches = true
exclude_case_insensitive = true
excludes = ["**/.cache/**", "**/.cache/**"]
extra_excludes = ["**/.cache/**", "custom/**"]
exclude_files = ["/etc/restic/excludes.txt"]
host_override = "edge01"
tags = ["daily", "host"]

[backup.post_chown]
enabled = true
path = "/mnt/repo"
uid = 500
gid = 500

[backup.profiles.nas]
targets = ["/mnt/nas/shared"]
use_vss = true
exclude_case_insensitive = true
host_override = "nas"
excludes = ["tmp/**", "tmp/**"]
exclude_files = ["/etc/restic/nas-excludes.txt"]
tags = ["nas"]

[backup.profiles.nas.post_chown]
enabled = true
path = "/mnt/nas/repo"
uid = 473
`
	cfg, err := config.Parse([]byte(raw), "linux")
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}

	def, err := cfg.ResolveBackup("")
	if err != nil {
		t.Fatalf("resolve default: %v", err)
	}
	if def.Operation != "backup" || !def.RunHooks || !def.ExcludeCaches || !def.UseVSS || !def.ExcludeCaseInsensitive || def.HostOverride != "edge01" {
		t.Fatalf("unexpected default backup metadata: %+v", def)
	}
	if !reflect.DeepEqual(def.Targets, []string{"/etc", "/home"}) {
		t.Fatalf("expected deduplicated cleaned targets, got %v", def.Targets)
	}
	if !reflect.DeepEqual(def.Excludes, []string{"**/.cache/**", "custom/**"}) {
		t.Fatalf("expected deduplicated excludes, got %v", def.Excludes)
	}
	if !reflect.DeepEqual(def.ExcludeFiles, []string{"/etc/restic/excludes.txt"}) {
		t.Fatalf("ExcludeFiles = %v, want [/etc/restic/excludes.txt]", def.ExcludeFiles)
	}
	if !reflect.DeepEqual(def.Tags, []string{"daily", "host"}) {
		t.Fatalf("Tags = %v, want [daily host]", def.Tags)
	}
	if !def.PostChown.Enabled || def.PostChown.Path != "/mnt/repo" || def.PostChown.EffectiveUID() != 500 || def.PostChown.EffectiveGID() != 500 {
		t.Fatalf("PostChown unexpected: %+v", def.PostChown)
	}

	// Mutating returned slices must not mutate underlying Config.
	def.ExcludeFiles[0] = "mutated"
	def.Tags[0] = "mutated"
	if cfg.Backup.ExcludeFiles[0] != "/etc/restic/excludes.txt" || cfg.Backup.Tags[0] != "daily" {
		t.Fatalf("ResolveBackup must copy ExcludeFiles and Tags slices")
	}

	nas, err := cfg.ResolveBackup("nas")
	if err != nil {
		t.Fatalf("resolve nas: %v", err)
	}
	if nas.Operation != "backup-nas" || nas.HostOverride != "nas" || nas.RunHooks || !nas.UseVSS || !nas.ExcludeCaseInsensitive {
		t.Fatalf("unexpected nas profile metadata: %+v", nas)
	}
	if !reflect.DeepEqual(nas.Excludes, []string{"tmp/**"}) {
		t.Fatalf("expected deduplicated nas excludes, got %v", nas.Excludes)
	}
	if !reflect.DeepEqual(nas.ExcludeFiles, []string{"/etc/restic/nas-excludes.txt"}) {
		t.Fatalf("nas ExcludeFiles = %v", nas.ExcludeFiles)
	}
	if !reflect.DeepEqual(nas.Tags, []string{"nas"}) {
		t.Fatalf("nas Tags = %v", nas.Tags)
	}
	if !nas.PostChown.Enabled || nas.PostChown.Path != "/mnt/nas/repo" || nas.PostChown.EffectiveUID() != 473 || nas.PostChown.EffectiveGID() != -1 {
		t.Fatalf("nas PostChown unexpected: %+v", nas.PostChown)
	}

	if _, err := cfg.ResolveBackup("missing"); err == nil {
		t.Fatalf("expected error for unknown profile")
	}

	// Empty targets on default and profile return clear errors.
	empty := &config.Config{
		Backup: config.BackupConfig{
			Targets: []string{"   "},
			Profiles: map[string]config.BackupProfile{
				"empty": {Targets: []string{"  ", ""}},
			},
		},
	}
	if _, err := empty.ResolveBackup(""); err == nil || !strings.Contains(err.Error(), "backup.targets is empty") {
		t.Fatalf("expected empty backup.targets error, got %v", err)
	}
	if _, err := empty.ResolveBackup("empty"); err == nil || !strings.Contains(err.Error(), `backup profile "empty" has no targets`) {
		t.Fatalf("expected empty profile targets error, got %v", err)
	}

	// Programmatically constructed Config with nil OneFileSystem must not panic.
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

	// Empty and whitespace-only paths must be rejected before opening.
	for _, raw := range []string{"", "   \t"} {
		if _, err := config.ReadSecretFile(raw, true); err == nil || !strings.Contains(err.Error(), "path is empty") {
			t.Fatalf("ReadSecretFile(%q) error = %v, want path is empty", raw, err)
		}
		if err := config.CheckSecretFilePerm(raw); err == nil || !strings.Contains(err.Error(), "path is empty") {
			t.Fatalf("CheckSecretFilePerm(%q) error = %v, want path is empty", raw, err)
		}
	}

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

	// Preserve leading spaces, interior spaces, and multi-line content. Trim only trailing CR/LF.
	spaced := filepath.Join(dir, "spaced_secret")
	if err := os.WriteFile(spaced, []byte(" line one \nline two \r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	val, err = config.ReadSecretFile("  "+spaced+"  ", true)
	if err != nil {
		t.Fatalf("expected spaced secret to succeed: %v", err)
	}
	if val != " line one \nline two " {
		t.Fatalf("spaced secret = %q, want %q", val, " line one \nline two ")
	}

	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.ReadSecretFile(empty, true); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("expected empty file error, got %v", err)
	}

	// Oversized secret (> 1 MiB) must be rejected.
	oversized := filepath.Join(dir, "oversized_secret")
	if err := os.WriteFile(oversized, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(oversized, (1<<20)+1); err != nil {
		t.Fatal(err)
	}
	if _, err := config.ReadSecretFile(oversized, true); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
		t.Fatalf("expected oversized secret rejection, got %v", err)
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

func TestRuntimeCacheDirAndNetworkWaitConfig(t *testing.T) {
	base := `
[repository]
uri = "local:/srv/repo"
password_file = "/etc/restic/secrets/repo_pass"

[backup]
targets = ["/etc"]
`

	tests := []struct {
		name        string
		extra       string
		wantCache   string
		wantWait    time.Duration
		wantErrText string
	}{
		{
			name:      "defaults apply when omitted",
			extra:     "",
			wantCache: "",
			wantWait:  5 * time.Minute,
		},
		{
			name: "explicit zero disables network wait",
			extra: `
[runtime]
network_wait_timeout = "0s"
`,
			wantCache: "",
			wantWait:  0,
		},
		{
			name: "custom cache_dir and network_wait_timeout preserved",
			extra: `
[runtime]
cache_dir = "/var/cache/custom-restic"
network_wait_timeout = "10m"
`,
			wantCache: "/var/cache/custom-restic",
			wantWait:  10 * time.Minute,
		},
		{
			name: "negative network_wait_timeout rejected",
			extra: `
[runtime]
network_wait_timeout = "-1s"
`,
			wantErrText: "runtime.network_wait_timeout must not be negative",
		},
		{
			name: "whitespace cache_dir rejected",
			extra: `
[runtime]
cache_dir = "   "
`,
			wantErrText: "runtime.cache_dir must not be whitespace-only",
		},
		{
			name: "null byte in cache_dir rejected",
			extra: `
[runtime]
cache_dir = "/var/cache/a\u0000b"
`,
			wantErrText: "runtime.cache_dir contains a null byte",
		},
		{
			name: "null byte in log_dir rejected",
			extra: `
[runtime]
log_dir = "/var/log/a\u0000b"
`,
			wantErrText: "runtime.log_dir contains a null byte",
		},
		{
			name: "null byte in lock_dir rejected",
			extra: `
[runtime]
lock_dir = "/run/lock/a\u0000b"
`,
			wantErrText: "runtime.lock_dir contains a null byte",
		},
		{
			name: "null byte in dropin_dir rejected",
			extra: `
[runtime]
dropin_dir = "/etc/restic/conf.d\u0000x"
`,
			wantErrText: "runtime.dropin_dir contains a null byte",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Parse([]byte(base+tc.extra), "linux")
			if tc.wantErrText != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrText) {
					t.Fatalf("got err=%v, want substring %q", err, tc.wantErrText)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected parse error: %v", err)
			}
			if cfg.Runtime.CacheDir != tc.wantCache {
				t.Errorf("Runtime.CacheDir = %q, want %q", cfg.Runtime.CacheDir, tc.wantCache)
			}
			if cfg.Runtime.NetworkWaitTimeout.Duration != tc.wantWait {
				t.Errorf("Runtime.NetworkWaitTimeout = %s, want %s", cfg.Runtime.NetworkWaitTimeout.Duration, tc.wantWait)
			}
		})
	}
}

func TestToolsConfigDefaultsAndValidation(t *testing.T) {
	base := `
[repository]
uri = "local:/srv/repo"
password_file = "/etc/restic/secrets/repo_pass"

[backup]
targets = ["/etc"]
`

	t.Run("linux defaults when unmanaged", func(t *testing.T) {
		cfg, err := config.Parse([]byte(base), "linux")
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		if cfg.Tools.Managed {
			t.Errorf("Tools.Managed = true, want false")
		}
		if cfg.Tools.Dir != "/var/lib/restic-ops/bin" {
			t.Errorf("Tools.Dir = %q, want /var/lib/restic-ops/bin", cfg.Tools.Dir)
		}
		if !cfg.Tools.EffectiveAutoUpdate() {
			t.Errorf("Tools.EffectiveAutoUpdate() = false, want true")
		}
		if cfg.Tools.UpdateInterval.Duration != 24*time.Hour {
			t.Errorf("Tools.UpdateInterval = %s, want 24h", cfg.Tools.UpdateInterval.Duration)
		}
		if cfg.Tools.Timeout.Duration != 2*time.Minute {
			t.Errorf("Tools.Timeout = %s, want 2m", cfg.Tools.Timeout.Duration)
		}
		if cfg.Repository.ResticBinary != "/usr/bin/restic" {
			t.Errorf("ResticBinary = %q, want /usr/bin/restic", cfg.Repository.ResticBinary)
		}
		if got := cfg.ManagedTools(); len(got) != 0 {
			t.Errorf("ManagedTools() = %v, want empty", got)
		}
	})

	t.Run("managed mode resolves default restic, rclone, and mc binaries while preserving custom paths", func(t *testing.T) {
		raw := base + `
[tools]
managed = true
dir = "/opt/restic-tools"
auto_update = false
update_interval = "12h"
timeout = "90s"

[mirrors.cloud]
enabled = true
type = "rclone"
source = "/srv/repo"
destination = "b2:bucket"

[mirrors.local_s3]
enabled = true
type = "mc"
source = "/srv/repo"
destination = "minio/restic"

[mirrors.custom_rclone]
enabled = true
type = "rclone"
binary = "/custom/rclone"
source = "/srv/repo"
destination = "s3:bucket"
`
		cfg, err := config.Parse([]byte(raw), "linux")
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		if cfg.Repository.ResticBinary != "/opt/restic-tools/restic" {
			t.Errorf("ResticBinary = %q, want /opt/restic-tools/restic", cfg.Repository.ResticBinary)
		}
		if cfg.Mirrors["cloud"].Binary != "/opt/restic-tools/rclone" {
			t.Errorf("cloud mirror binary = %q, want /opt/restic-tools/rclone", cfg.Mirrors["cloud"].Binary)
		}
		if cfg.Mirrors["local_s3"].Binary != "/opt/restic-tools/mc" {
			t.Errorf("local_s3 mirror binary = %q, want /opt/restic-tools/mc", cfg.Mirrors["local_s3"].Binary)
		}
		if cfg.Mirrors["custom_rclone"].Binary != "/custom/rclone" {
			t.Errorf("custom_rclone mirror binary = %q, want /custom/rclone", cfg.Mirrors["custom_rclone"].Binary)
		}
		if cfg.Tools.EffectiveAutoUpdate() {
			t.Errorf("EffectiveAutoUpdate() = true, want false")
		}
		if runtime.GOOS != "windows" {
			want := []string{"restic", "rclone", "mc"}
			if got := cfg.ManagedTools(); !reflect.DeepEqual(got, want) {
				t.Errorf("ManagedTools() = %v, want %v", got, want)
			}
		}
	})

	t.Run("managed mode overrides template default /usr/bin/restic", func(t *testing.T) {
		raw := `
[repository]
restic_binary = "/usr/bin/restic"
uri = "local:/srv/repo"
password_file = "/etc/restic/secrets/repo_pass"

[tools]
managed = true

[backup]
targets = ["/etc"]
`
		cfg, err := config.Parse([]byte(raw), "linux")
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		if cfg.Repository.ResticBinary != "/var/lib/restic-ops/bin/restic" {
			t.Errorf("ResticBinary = %q, want /var/lib/restic-ops/bin/restic", cfg.Repository.ResticBinary)
		}
	})

	t.Run("windows defaults when managed", func(t *testing.T) {
		raw := base + `
[tools]
managed = true
`
		cfg, err := config.Parse([]byte(raw), "windows")
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		if cfg.Tools.Dir != `C:\restic\bin` {
			t.Errorf("Tools.Dir = %q, want C:\\restic\\bin", cfg.Tools.Dir)
		}
		if cfg.Repository.ResticBinary != `C:\restic\bin\restic.exe` {
			t.Errorf("ResticBinary = %q, want C:\\restic\\bin\\restic.exe", cfg.Repository.ResticBinary)
		}
	})

	t.Run("managed mode switches restic_binary in parent of tools.dir and case-insensitive Windows default", func(t *testing.T) {
		cases := []struct {
			name string
			goos string
			raw  string
			want string
		}{
			{
				name: "windows custom install dir parent restic.exe switched",
				goos: "windows",
				raw: `
[repository]
restic_binary = 'D:\restic\restic.exe'
uri = "local:/srv/repo"
password_file = 'D:\restic\secrets\repo_pass'

[tools]
managed = true
dir = 'D:\restic\bin'

[backup]
targets = ['C:\Users']
`,
				want: `D:\restic\bin\restic.exe`,
			},
			{
				name: "windows case-insensitive default restic.exe switched",
				goos: "windows",
				raw: `
[repository]
restic_binary = 'c:\Restic\RESTIC.EXE'
uri = "local:/srv/repo"
password_file = 'C:\restic\secrets\repo_pass'

[tools]
managed = true

[backup]
targets = ['C:\Users']
`,
				want: `C:\restic\bin\restic.exe`,
			},
			{
				name: "windows explicit custom restic path elsewhere preserved",
				goos: "windows",
				raw: `
[repository]
restic_binary = 'E:\custom\restic.exe'
uri = "local:/srv/repo"
password_file = 'D:\restic\secrets\repo_pass'

[tools]
managed = true
dir = 'D:\restic\bin'

[backup]
targets = ['C:\Users']
`,
				want: `E:\custom\restic.exe`,
			},
			{
				name: "linux parent of tools.dir switched",
				goos: "linux",
				raw: `
[repository]
restic_binary = "/opt/restic/restic"
uri = "local:/srv/repo"
password_file = "/etc/restic/secrets/repo_pass"

[tools]
managed = true
dir = "/opt/restic/bin"

[backup]
targets = ["/etc"]
`,
				want: "/opt/restic/bin/restic",
			},
			{
				name: "linux explicit custom restic path elsewhere preserved",
				goos: "linux",
				raw: `
[repository]
restic_binary = "/usr/local/bin/restic"
uri = "local:/srv/repo"
password_file = "/etc/restic/secrets/repo_pass"

[tools]
managed = true
dir = "/opt/restic/bin"

[backup]
targets = ["/etc"]
`,
				want: "/usr/local/bin/restic",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cfg, err := config.Parse([]byte(tc.raw), tc.goos)
				if err != nil {
					t.Fatalf("Parse(%s) failed: %v", tc.goos, err)
				}
				if cfg.Repository.ResticBinary != tc.want {
					t.Errorf("ResticBinary = %q, want %q", cfg.Repository.ResticBinary, tc.want)
				}
			})
		}
	})

	t.Run("IsManagedBinary false and empty guards", func(t *testing.T) {
		unmanaged := config.ToolsConfig{Managed: false, Dir: "/opt/bin"}
		if unmanaged.IsManagedBinary("restic", "/opt/bin/restic") {
			t.Errorf("IsManagedBinary() = true when Managed is false, want false")
		}
		emptyDir := config.ToolsConfig{Managed: true, Dir: "   "}
		if emptyDir.IsManagedBinary("restic", "/opt/bin/restic") {
			t.Errorf("IsManagedBinary() = true when Dir is blank, want false")
		}
		managed := config.ToolsConfig{Managed: true, Dir: "/opt/bin"}
		if managed.IsManagedBinary("restic", "") || managed.IsManagedBinary("restic", "   ") {
			t.Errorf("IsManagedBinary() = true for empty binPath, want false")
		}
		if managed.IsManagedBinary("restic", "/usr/bin/restic") {
			t.Errorf("IsManagedBinary() = true for non-managed path, want false")
		}
		wantPath := managed.BinaryPath("restic")
		if !managed.IsManagedBinary("restic", wantPath) {
			t.Errorf("IsManagedBinary(%q) = false, want true", wantPath)
		}
	})

	validationCases := []struct {
		name    string
		extra   string
		wantErr string
	}{
		{
			name:    "whitespace dir rejected",
			extra:   "[tools]\ndir = \"   \"\n",
			wantErr: "tools.dir must not be whitespace-only",
		},
		{
			name:    "null byte in tools.dir rejected",
			extra:   "[tools]\ndir = \"/opt/bin\\u0000x\"\n",
			wantErr: "tools.dir contains a null byte",
		},
		{
			name:    "relative dir rejected when managed",
			extra:   "[tools]\nmanaged = true\ndir = \"relative/bin\"\n",
			wantErr: "tools.dir must be an absolute path",
		},
		{
			name:    "root dir rejected when managed",
			extra:   "[tools]\nmanaged = true\ndir = \"/\"\n",
			wantErr: "tools.dir must not be the filesystem root",
		},
		{
			name:    "negative update_interval rejected",
			extra:   "[tools]\nupdate_interval = \"-5m\"\n",
			wantErr: "tools.update_interval must not be negative",
		},
		{
			name:    "zero timeout rejected",
			extra:   "[tools]\ntimeout = \"0s\"\n",
			wantErr: "tools.timeout must be positive",
		},
	}

	for _, tc := range validationCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := config.Parse([]byte(base+tc.extra), "linux"); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got err=%v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestBackupExpectedMaxAgeAndDayDuration(t *testing.T) {
	base := `
[repository]
uri = "local:/srv/repo"
password_file = "/etc/restic/pass"
`
	t.Run("defaults to 26h and supports day durations and profile overrides", func(t *testing.T) {
		cfgDefault, err := config.Parse([]byte(base+"[backup]\ntargets = [\"/etc\"]\n"), "linux")
		if err != nil {
			t.Fatalf("parse default failed: %v", err)
		}
		effDef, err := cfgDefault.ResolveBackup("")
		if err != nil || effDef.ExpectedMaxAge != 26*time.Hour {
			t.Fatalf("default ExpectedMaxAge = %v (err=%v), want 26h", effDef.ExpectedMaxAge, err)
		}

		raw := base + `
[backup]
targets = ["/etc"]
expected_max_age = "7d"

[backup.profiles.inherit]
targets = ["/home"]

[backup.profiles.weekly]
targets = ["/var"]
expected_max_age = "1d12h"
`
		cfg, err := config.Parse([]byte(raw), "linux")
		if err != nil {
			t.Fatalf("parse day duration config failed: %v", err)
		}
		effMain, err := cfg.ResolveBackup("")
		if err != nil || effMain.ExpectedMaxAge != 7*24*time.Hour {
			t.Fatalf("main ExpectedMaxAge = %v (err=%v), want 168h", effMain.ExpectedMaxAge, err)
		}
		effInherit, err := cfg.ResolveBackup("inherit")
		if err != nil || effInherit.ExpectedMaxAge != 7*24*time.Hour {
			t.Fatalf("inherit ExpectedMaxAge = %v (err=%v), want 168h", effInherit.ExpectedMaxAge, err)
		}
		effWeekly, err := cfg.ResolveBackup("weekly")
		if err != nil || effWeekly.ExpectedMaxAge != 36*time.Hour {
			t.Fatalf("weekly ExpectedMaxAge = %v (err=%v), want 36h", effWeekly.ExpectedMaxAge, err)
		}
	})

	t.Run("rejects invalid zero or negative expected_max_age", func(t *testing.T) {
		cases := []struct {
			name    string
			extra   string
			wantErr string
		}{
			{
				name:    "zero backup expected_max_age",
				extra:   "[backup]\ntargets = [\"/etc\"]\nexpected_max_age = \"0s\"\n",
				wantErr: "backup.expected_max_age must be positive",
			},
			{
				name:    "zero profile expected_max_age",
				extra:   "[backup]\ntargets = [\"/etc\"]\n[backup.profiles.nas]\ntargets = [\"/mnt/nas\"]\nexpected_max_age = \"0s\"\n",
				wantErr: "backup.profiles.nas.expected_max_age must be positive",
			},
			{
				name:    "negative backup expected_max_age",
				extra:   "[backup]\ntargets = [\"/etc\"]\nexpected_max_age = \"-7d\"\n",
				wantErr: "backup.expected_max_age must be positive",
			},
			{
				name:    "negative profile expected_max_age",
				extra:   "[backup]\ntargets = [\"/etc\"]\n[backup.profiles.nas]\ntargets = [\"/mnt/nas\"]\nexpected_max_age = \"-2h\"\n",
				wantErr: "backup.profiles.nas.expected_max_age must be positive",
			},
			{
				name:    "missing day count before d",
				extra:   "[backup]\ntargets = [\"/etc\"]\nexpected_max_age = \"d\"\n",
				wantErr: "missing day count",
			},
			{
				name:    "overflowing day count",
				extra:   "[backup]\ntargets = [\"/etc\"]\nexpected_max_age = \"999999999d\"\n",
				wantErr: "day count out of range",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := config.Parse([]byte(base+tc.extra), "linux"); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got err=%v, want substring %q", err, tc.wantErr)
				}
			})
		}
	})
}

func TestConfigHasDefinedKey(t *testing.T) {
	raw := `
[repository]
uri = "local:/srv/repo"
password_file = "/etc/restic/pass"

[backup]
targets = ["/etc"]
expected_max_age = "48h"
`
	parsed, err := config.Parse([]byte(raw), "linux")
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}

	var nilCfg *config.Config
	emptyCfg := &config.Config{}

	cases := []struct {
		name string
		cfg  *config.Config
		key  []string
		want bool
	}{
		{
			name: "defined nested key",
			cfg:  parsed,
			key:  []string{"backup", "expected_max_age"},
			want: true,
		},
		{
			name: "defined repository key",
			cfg:  parsed,
			key:  []string{"repository", "uri"},
			want: true,
		},
		{
			name: "undefined key with default value",
			cfg:  parsed,
			key:  []string{"runtime", "lock_timeout"},
			want: false,
		},
		{
			name: "unknown key",
			cfg:  parsed,
			key:  []string{"backup", "nonexistent"},
			want: false,
		},
		{
			name: "empty config without metadata",
			cfg:  emptyCfg,
			key:  []string{"backup", "expected_max_age"},
			want: false,
		},
		{
			name: "nil config receiver",
			cfg:  nilCfg,
			key:  []string{"backup", "expected_max_age"},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.HasDefinedKey(tc.key...); got != tc.want {
				t.Fatalf("HasDefinedKey(%v) = %v, want %v", tc.key, got, tc.want)
			}
		})
	}
}
