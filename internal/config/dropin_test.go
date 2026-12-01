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

	"github.com/neoautomata/restic-ops/internal/config"
)

func TestDropInLoadMergeAndInspect(t *testing.T) {
	dir := t.TempDir()
	dropInDir := filepath.Join(dir, "conf.d")
	if err := os.MkdirAll(dropInDir, 0o755); err != nil {
		t.Fatal(err)
	}

	baseCfg := `
[repository]
uri = "s3:https://minio.example.internal/restic"
password_file = "/etc/restic/secrets/repo_pass"

[runtime]
hostname = "app01"
dropin_dir = "` + filepath.ToSlash(dropInDir) + `"

[backup]
targets = ["/etc"]

[[hooks.pre]]
name = "shared"
command = "/usr/local/bin/base-pre.sh"
`
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(baseCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	dropIn1 := `
[backup]
targets = ["/var/lib/myapp/", "/etc/", "   "]
extra_excludes = ["/var/lib/myapp/tmp/**"]

[[hooks.sqlite]]
name = "shared"
source_db = "/var/lib/myapp/app.sqlite3"
backup_dir = "/var/lib/myapp/backups"
file_prefix = "myapp-"

[[hooks.pre]]
name = "myapp-snap"
command = "/usr/local/bin/myapp-snap.sh"

[[hooks.post]]
name = "shared"
command = "/usr/local/bin/myapp-post.sh"
`
	if err := os.WriteFile(filepath.Join(dropInDir, "10-myapp.toml"), []byte(dropIn1), 0o644); err != nil {
		t.Fatal(err)
	}

	// Non-TOML files and subdirectories must be ignored.
	if err := os.WriteFile(filepath.Join(dropInDir, "README.txt"), []byte("ignore"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dropInDir, "subdir.toml"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}

	report, err := cfg.BuildInspectReport("")
	if err != nil {
		t.Fatalf("BuildInspectReport failed: %v", err)
	}
	if !report.HasTarget("/etc") || !report.HasTarget("/var/lib/myapp") || !report.HasTarget("/var/lib/myapp/") {
		t.Fatalf("expected merged targets, got %v", report.Targets)
	}
	if !reflect.DeepEqual(report.Targets, []string{"/etc", "/var/lib/myapp"}) {
		t.Fatalf("expected cleaned deduplicated targets, got %v", report.Targets)
	}
	for _, wantHook := range []string{"shared", "myapp-snap"} {
		if !report.HasHook(wantHook) {
			t.Errorf("expected hook %q in report: %+v", wantHook, report.Hooks)
		}
	}
	if !report.HasDropIn("10-myapp.toml") || !report.HasDropIn("10-myapp") {
		t.Errorf("expected drop-in 10-myapp.toml in report: %+v", report.DropIns)
	}

	// Check collision-free hook attribution by (type, phase, name).
	gotSources := make(map[string]string)
	for _, h := range report.Hooks {
		gotSources[h.Type+":"+h.Phase+":"+h.Name] = h.Source
	}
	if gotSources["custom:pre:shared"] != "config.toml" {
		t.Errorf("base pre hook 'shared' attributed to %q, want config.toml", gotSources["custom:pre:shared"])
	}
	if gotSources["custom:post:shared"] != "conf.d/10-myapp.toml" {
		t.Errorf("drop-in post hook 'shared' attributed to %q", gotSources["custom:post:shared"])
	}
	if gotSources["sqlite:pre+post:shared"] != "conf.d/10-myapp.toml" {
		t.Errorf("drop-in sqlite hook 'shared' attributed to %q", gotSources["sqlite:pre+post:shared"])
	}
}

func TestDropInLexicalOrderSingletonHooksAndExampleFile(t *testing.T) {
	dir := t.TempDir()
	dropInDir := filepath.Join(dir, "conf.d")
	if err := os.MkdirAll(dropInDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Copy the shipped example drop-in to prove it merges cleanly with a base config.
	exampleBytes, err := os.ReadFile(filepath.Join("..", "..", "examples", "conf.d", "10-app-example.toml"))
	if err != nil {
		t.Fatalf("read example drop-in: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dropInDir, "10-app-example.toml"), exampleBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	singletonDropIn := `
[backup]
targets = ["/var/local/opnsense"]

[hooks.proxmox]
enabled = true

[hooks.opnsense]
enabled = true
host = "router.example.internal"
key_file = "/etc/restic/secrets/opnsense_key"
secret_file = "/etc/restic/secrets/opnsense_secret"

[hooks.victoriametrics]
enabled = true

[hooks.victorialogs]
enabled = true
`
	if err := os.WriteFile(filepath.Join(dropInDir, "20-singletons.toml"), []byte(singletonDropIn), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dropInDir, "05-first.toml"), []byte("[backup]\ntargets = [\"/srv/first\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	baseCfg := `
[repository]
uri = "s3:https://minio.example.internal/restic"
password_file = "/etc/restic/secrets/repo_pass"

[runtime]
dropin_dir = "` + filepath.ToSlash(dropInDir) + `"

[backup]
targets = ["/etc"]
`
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(baseCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}

	wantOrder := []string{"05-first.toml", "10-app-example.toml", "20-singletons.toml"}
	gotOrder := make([]string, len(cfg.DropIns))
	for i, di := range cfg.DropIns {
		gotOrder[i] = di.Name
	}
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("DropIns order = %v, want %v", gotOrder, wantOrder)
	}

	// Singleton defaults must apply when enabled from a drop-in.
	if cfg.Hooks.Proxmox.ConfigDB != "/var/lib/pve-cluster/config.db" || cfg.Hooks.Proxmox.EffectiveRetentionDays() != 30 {
		t.Errorf("proxmox drop-in defaults not applied: %+v", cfg.Hooks.Proxmox)
	}
	if cfg.Hooks.OPNsense.Timeout.Duration != 30*time.Second || cfg.Hooks.OPNsense.FilePrefix != "opnsense-router-config-" {
		t.Errorf("opnsense drop-in defaults not applied: %+v", cfg.Hooks.OPNsense)
	}
	if cfg.Hooks.VictoriaMetrics.Endpoint != "http://127.0.0.1:8428" || cfg.Hooks.VictoriaMetrics.Timeout.Duration != 30*time.Second {
		t.Errorf("victoriametrics drop-in defaults not applied: %+v", cfg.Hooks.VictoriaMetrics)
	}
	if cfg.Hooks.VictoriaLogs.Endpoint != "http://127.0.0.1:9428" || cfg.Hooks.VictoriaLogs.HelperImage != "alpine" {
		t.Errorf("victorialogs drop-in defaults not applied: %+v", cfg.Hooks.VictoriaLogs)
	}

	report, err := cfg.BuildInspectReport("")
	if err != nil {
		t.Fatalf("BuildInspectReport failed: %v", err)
	}
	wantTargets := []string{"/etc", "/srv/first", "/var/lib/myapp", "/var/local/opnsense"}
	if !reflect.DeepEqual(report.Targets, wantTargets) {
		t.Fatalf("report.Targets = %v, want %v", report.Targets, wantTargets)
	}

	gotSources := make(map[string]string)
	for _, h := range report.Hooks {
		gotSources[h.Type+":"+h.Name] = h.Source
	}
	for key, wantSrc := range map[string]string{
		"sqlite:myapp-db":                 "conf.d/10-app-example.toml",
		"custom:myapp-snap":               "conf.d/10-app-example.toml",
		"custom:myapp-unsnap":             "conf.d/10-app-example.toml",
		"proxmox:proxmox":                 "conf.d/20-singletons.toml",
		"opnsense:opnsense":               "conf.d/20-singletons.toml",
		"victoriametrics:victoriametrics": "conf.d/20-singletons.toml",
		"victorialogs:victorialogs":       "conf.d/20-singletons.toml",
	} {
		if gotSources[key] != wantSrc {
			t.Errorf("hook %q source = %q, want %q", key, gotSources[key], wantSrc)
		}
	}
}

func TestDropInCreatesNewProfileSafely(t *testing.T) {
	base := `
[repository]
uri = "s3:https://minio.example.internal/restic"
password_file = "/etc/restic/secrets/repo_pass"

[backup]
targets = ["/etc"]
`
	cfg, err := config.Parse([]byte(base), "linux")
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	dropIn := `
[backup]
profile = "media"
targets = ["/srv/media/", "/srv/media"]
extra_excludes = ["**/*.tmp", "**/*.tmp"]
`
	if err := cfg.MergeDropIn("20-media.toml", "/etc/restic/conf.d/20-media.toml", []byte(dropIn)); err != nil {
		t.Fatalf("MergeDropIn failed: %v", err)
	}
	eff, err := cfg.ResolveBackup("media")
	if err != nil {
		t.Fatalf("ResolveBackup(media) failed: %v", err)
	}
	if !eff.OneFileSystem {
		t.Fatalf("expected new profile on linux config to inherit OneFileSystem=true")
	}
	if !reflect.DeepEqual(eff.Targets, []string{"/srv/media"}) {
		t.Fatalf("expected deduplicated profile targets, got %v", eff.Targets)
	}
	if !reflect.DeepEqual(eff.Excludes, []string{"**/*.tmp"}) {
		t.Fatalf("expected deduplicated profile extra_excludes, got %v", eff.Excludes)
	}
}

func TestMergeDropInFailureLeavesConfigUnchanged(t *testing.T) {
	base := `
[repository]
uri = "s3:https://minio.example.internal/restic"
password_file = "/etc/restic/secrets/repo_pass"

[backup]
targets = ["/etc"]
extra_excludes = ["/etc/cache/**"]
`
	badDropIns := []struct {
		name    string
		payload string
		wantErr string
	}{
		{
			name: "invalid hook URL with valid targets",
			payload: `
[backup]
targets = ["/srv/app"]
extra_excludes = ["**/*.tmp"]

[hooks.opnsense]
enabled = true
host = "http://insecure.example.internal"
key_file = "/etc/restic/secrets/k"
secret_file = "/etc/restic/secrets/s"
`,
			wantErr: "hooks.opnsense.host must use the https scheme",
		},
		{
			name: "explicit zero hook timeout",
			payload: `
[backup]
targets = ["/srv/app"]

[hooks.victoriametrics]
enabled = true
timeout = "0s"
`,
			wantErr: "hooks.victoriametrics.timeout must be positive when you enable hooks.victoriametrics",
		},
		{
			name: "new profile with only whitespace targets",
			payload: `
[backup]
profile = "empty_prof"
targets = ["   ", ""]
`,
			wantErr: `backup profile "empty_prof" requires at least one target`,
		},
		{
			name: "leading dash profile name rejected",
			payload: `
[backup]
profile = "-bad"
targets = ["/srv/app"]
`,
			wantErr: `invalid backup profile name "-bad"`,
		},
		{
			name: "disabled singleton hook with explicit zero timeout rejected",
			payload: `
[hooks.opnsense]
enabled = false
timeout = "0s"
`,
			wantErr: "hooks.opnsense sets fields while enabled is false",
		},
	}

	for _, tc := range badDropIns {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Parse([]byte(base), "linux")
			if err != nil {
				t.Fatalf("Parse failed: %v", err)
			}
			err = cfg.MergeDropIn("99-bad.toml", "/etc/restic/conf.d/99-bad.toml", []byte(tc.payload))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("MergeDropIn error = %v, want substring %q", err, tc.wantErr)
			}
			if !reflect.DeepEqual(cfg.Backup.Targets, []string{"/etc"}) {
				t.Fatalf("failed MergeDropIn mutated Backup.Targets: %v", cfg.Backup.Targets)
			}
			if !reflect.DeepEqual(cfg.Backup.ExtraExcludes, []string{"/etc/cache/**"}) {
				t.Fatalf("failed MergeDropIn mutated Backup.ExtraExcludes: %v", cfg.Backup.ExtraExcludes)
			}
			if len(cfg.Backup.Profiles) != 0 {
				t.Fatalf("failed MergeDropIn mutated Backup.Profiles: %+v", cfg.Backup.Profiles)
			}
			if len(cfg.DropIns) != 0 {
				t.Fatalf("failed MergeDropIn appended DropIns: %+v", cfg.DropIns)
			}
			if cfg.Hooks.OPNsense.Enabled || cfg.Hooks.VictoriaMetrics.Enabled {
				t.Fatalf("failed MergeDropIn mutated singleton hooks: %+v", cfg.Hooks)
			}
		})
	}
}

func TestDropInWindowsCaseInsensitiveTomlAndHasDropIn(t *testing.T) {
	dir := t.TempDir()
	dropInDir := filepath.Join(dir, "conf.d")
	if err := os.MkdirAll(dropInDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dropInDir, "10-WIN.TOML"), []byte("[backup]\ntargets = [\"/srv/app\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	base := `
[repository]
uri = "s3:https://minio.example.internal/restic"
password_file = "/etc/restic/secrets/repo_pass"

[runtime]
dropin_dir = "` + filepath.ToSlash(dropInDir) + `"

[backup]
targets = ["/etc"]
`
	cfg, err := config.Parse([]byte(base), "windows")
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if err := cfg.LoadDropIns("windows"); err != nil {
		t.Fatalf("LoadDropIns(windows) failed: %v", err)
	}
	if len(cfg.DropIns) != 1 || cfg.DropIns[0].Name != "10-WIN.TOML" {
		t.Fatalf("expected uppercase .TOML loaded on windows, got %+v", cfg.DropIns)
	}

	report, err := cfg.BuildInspectReport("")
	if err != nil {
		t.Fatalf("BuildInspectReport failed: %v", err)
	}
	if !report.HasDropIn("10-WIN") {
		t.Fatalf("expected HasDropIn(\"10-WIN\") to match 10-WIN.TOML")
	}
	if !report.HasDropIn("10-WIN.TOML") || !report.HasDropIn("10-WIN.toml") {
		t.Fatalf("expected HasDropIn to match .TOML and .toml extensions for 10-WIN.TOML")
	}
	if report.HasDropIn("10-win") {
		t.Fatalf("expected HasDropIn not to ignore basename case differences")
	}
}

func TestDropInRejectsSingletonConflictsNoOpsAndDuplicates(t *testing.T) {
	baseWithHooks := `
[repository]
uri = "s3:https://minio.example.internal/restic"
password_file = "/etc/restic/secrets/repo_pass"

[backup]
targets = ["/etc"]

[[hooks.sqlite]]
name = "db1"
source_db = "/var/lib/db1.sqlite3"
backup_dir = "/var/lib/bak"
file_prefix = "db1-"

[hooks.proxmox]
enabled = true

[hooks.opnsense]
enabled = true
host = "router.example.internal"
key_file = "/etc/restic/secrets/key"
secret_file = "/etc/restic/secrets/secret"

[hooks.victoriametrics]
enabled = true

[hooks.victorialogs]
enabled = true

[[hooks.pre]]
name = "pre1"
command = "/bin/true"

[[hooks.post]]
name = "post1"
command = "/bin/true"
`

	conflictTests := []struct {
		name    string
		base    string
		dropIn  string
		wantErr string
	}{
		{
			name:    "proxmox already enabled",
			base:    baseWithHooks,
			dropIn:  "[hooks.proxmox]\nenabled = true\n",
			wantErr: "hooks.proxmox is already enabled",
		},
		{
			name:    "opnsense already enabled",
			base:    baseWithHooks,
			dropIn:  "[hooks.opnsense]\nenabled = true\nhost = \"r.example.internal\"\nkey_file = \"/k\"\nsecret_file = \"/s\"\n",
			wantErr: "hooks.opnsense is already enabled",
		},
		{
			name:    "victoriametrics already enabled",
			base:    baseWithHooks,
			dropIn:  "[hooks.victoriametrics]\nenabled = true\n",
			wantErr: "hooks.victoriametrics is already enabled",
		},
		{
			name:    "victorialogs already enabled",
			base:    baseWithHooks,
			dropIn:  "[hooks.victorialogs]\nenabled = true\n",
			wantErr: "hooks.victorialogs is already enabled",
		},
		{
			name:    "proxmox fields set while disabled",
			base:    baseWithHooks,
			dropIn:  "[hooks.proxmox]\nconfig_db = \"/other/config.db\"\n",
			wantErr: "hooks.proxmox sets fields while enabled is false",
		},
		{
			name:    "opnsense fields set while disabled",
			base:    baseWithHooks,
			dropIn:  "[hooks.opnsense]\nhost = \"router.example.internal\"\n",
			wantErr: "hooks.opnsense sets fields while enabled is false",
		},
		{
			name:    "victoriametrics fields set while disabled",
			base:    baseWithHooks,
			dropIn:  "[hooks.victoriametrics]\nendpoint = \"http://127.0.0.1:8428\"\n",
			wantErr: "hooks.victoriametrics sets fields while enabled is false",
		},
		{
			name:    "victorialogs fields set while disabled",
			base:    baseWithHooks,
			dropIn:  "[hooks.victorialogs]\nhelper_image = \"alpine\"\n",
			wantErr: "hooks.victorialogs sets fields while enabled is false",
		},
		{
			name: "duplicate sqlite hook across base and drop-in",
			base: baseWithHooks,
			dropIn: `
[[hooks.sqlite]]
name = "db1"
source_db = "/var/lib/other.sqlite3"
backup_dir = "/var/lib/bak2"
file_prefix = "other-"
`,
			wantErr: `duplicate hooks.sqlite name "db1"`,
		},
		{
			name: "duplicate pre hook across base and drop-in",
			base: baseWithHooks,
			dropIn: `
[[hooks.pre]]
name = "pre1"
command = "/bin/echo"
`,
			wantErr: `duplicate hooks.pre name "pre1"`,
		},
		{
			name: "duplicate post hook across base and drop-in",
			base: baseWithHooks,
			dropIn: `
[[hooks.post]]
name = "post1"
command = "/bin/echo"
`,
			wantErr: `duplicate hooks.post name "post1"`,
		},
	}

	for _, tc := range conflictTests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Parse([]byte(tc.base), "linux")
			if err != nil {
				t.Fatalf("Parse base failed: %v", err)
			}
			err = cfg.MergeDropIn("10-test.toml", "/etc/restic/conf.d/10-test.toml", []byte(tc.dropIn))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestDropInRejectsRepositoryOverridePermsSymlinksAndOversized(t *testing.T) {
	dir := t.TempDir()
	dropInDir := filepath.Join(dir, "conf.d")
	if err := os.MkdirAll(dropInDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseCfg := `
[repository]
uri = "s3:https://minio.example.internal/restic"
password_file = "/etc/restic/secrets/repo_pass"

[runtime]
dropin_dir = "` + filepath.ToSlash(dropInDir) + `"

[backup]
targets = ["/etc"]
`
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(baseCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	badKeys := filepath.Join(dropInDir, "01-bad.toml")
	if err := os.WriteFile(badKeys, []byte("[repository]\nuri = \"evil\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(cfgPath); err == nil || !strings.Contains(err.Error(), "unsupported drop-in keys") {
		t.Fatalf("expected unsupported drop-in keys error, got %v", err)
	}
	if err := os.Remove(badKeys); err != nil {
		t.Fatal(err)
	}

	// Reject oversized drop-in file (> 10 MiB).
	hugeDropIn := filepath.Join(dropInDir, "01-huge.toml")
	if err := os.WriteFile(hugeDropIn, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(hugeDropIn, (10<<20)+1); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(cfgPath); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
		t.Fatalf("expected oversized drop-in rejection, got %v", err)
	}
	if err := os.Remove(hugeDropIn); err != nil {
		t.Fatal(err)
	}

	// Reject empty/whitespace paths in permission checks.
	if err := config.CheckDropInDirPerm("   "); err == nil || !strings.Contains(err.Error(), "path is empty") {
		t.Fatalf("expected empty path rejection in CheckDropInDirPerm, got %v", err)
	}
	if err := config.CheckDropInFilePerm(""); err == nil || !strings.Contains(err.Error(), "path is empty") {
		t.Fatalf("expected empty path rejection in CheckDropInFilePerm, got %v", err)
	}

	if runtime.GOOS == "windows" {
		return
	}

	// Reject world-writable drop-in file.
	ww := filepath.Join(dropInDir, "02-writable.toml")
	if err := os.WriteFile(ww, []byte("[backup]\ntargets = [\"/tmp\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ww, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(cfgPath); err == nil || !strings.Contains(err.Error(), "world-writable") {
		t.Fatalf("expected world-writable rejection, got %v", err)
	}
	if err := config.CheckDropInFilePerm(ww); err == nil || !strings.Contains(err.Error(), "world-writable") {
		t.Fatalf("expected world-writable rejection in CheckDropInFilePerm, got %v", err)
	}

	// Reject group-writable drop-in file.
	if err := os.Chmod(ww, 0o664); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(cfgPath); err == nil || !strings.Contains(err.Error(), "group-writable") {
		t.Fatalf("expected group-writable rejection, got %v", err)
	}
	if err := os.Remove(ww); err != nil {
		t.Fatal(err)
	}

	// Reject symbolic link drop-in file.
	target := filepath.Join(dir, "outside.toml")
	if err := os.WriteFile(target, []byte("[backup]\ntargets = [\"/tmp\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkFile := filepath.Join(dropInDir, "03-link.toml")
	if err := os.Symlink(target, linkFile); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(cfgPath); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("expected symbolic link drop-in file rejection, got %v", err)
	}
	if err := os.Remove(linkFile); err != nil {
		t.Fatal(err)
	}

	// Reject group-writable drop-in directory.
	if err := os.Chmod(dropInDir, 0o775); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(cfgPath); err == nil || !strings.Contains(err.Error(), "group-writable") {
		t.Fatalf("expected group-writable drop-in dir rejection, got %v", err)
	}
	if err := os.Chmod(dropInDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Reject symbolic link drop-in directory (with and without trailing slash).
	linkDir := filepath.Join(dir, "conf.d.link")
	if err := os.Symlink(dropInDir, linkDir); err != nil {
		t.Fatal(err)
	}
	if err := config.CheckDropInDirPerm(linkDir); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("expected symbolic link drop-in dir rejection, got %v", err)
	}
	if err := config.CheckDropInDirPerm(linkDir + "/"); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("expected trailing-slash symbolic link drop-in dir rejection, got %v", err)
	}

	// Reject non-directory path.
	regFile := filepath.Join(dir, "not_a_dir")
	if err := os.WriteFile(regFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := config.CheckDropInDirPerm(regFile); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("expected non-directory rejection, got %v", err)
	}

	// Missing path must wrap os.ErrNotExist.
	missingDir := filepath.Join(dir, "missing_conf.d")
	if err := config.CheckDropInDirPerm(missingDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist for missing drop-in dir, got %v", err)
	}
}

func TestCleanTargetPathPreservesLiteralSpaces(t *testing.T) {
	raw := `
[repository]
uri = "s3:https://minio.example.internal/restic"
password_file = "/etc/restic/secrets/repo_pass"

[backup]
targets = ["/srv/trailing ", " /srv/leading", "   ", "/srv/trailing /"]
`
	cfg, err := config.Parse([]byte(raw), "linux")
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	report, err := cfg.BuildInspectReport("")
	if err != nil {
		t.Fatalf("BuildInspectReport failed: %v", err)
	}
	want := []string{"/srv/trailing ", " /srv/leading"}
	if !reflect.DeepEqual(report.Targets, want) {
		t.Fatalf("Targets = %q, want %q", report.Targets, want)
	}
	if !report.HasTarget("/srv/trailing ") || !report.HasTarget("/srv/trailing /") {
		t.Fatalf("expected HasTarget to match literal trailing space path, got %q", report.Targets)
	}
	if report.HasTarget("/srv/trailing") {
		t.Fatalf("expected HasTarget not to match trimmed path when literal space differs")
	}
}

func TestBuildInspectReportRunHooks(t *testing.T) {
	raw := `
[repository]
uri = "s3:https://minio.example.internal/restic"
password_file = "/etc/restic/secrets/repo_pass"

[backup]
targets = ["/etc"]

[backup.profiles.nas]
targets = ["/mnt/nas"]
run_hooks = false

[backup.profiles.app]
targets = ["/srv/app"]
run_hooks = true

[[hooks.pre]]
name = "db-snap"
command = "/usr/local/bin/snap.sh"
`
	cfg, err := config.Parse([]byte(raw), "linux")
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	defReport, err := cfg.BuildInspectReport("")
	if err != nil {
		t.Fatalf("BuildInspectReport default failed: %v", err)
	}
	if !defReport.RunHooks || !defReport.HasHook("db-snap") {
		t.Fatalf("default profile must run hooks and report db-snap: %+v", defReport)
	}

	nasReport, err := cfg.BuildInspectReport("nas")
	if err != nil {
		t.Fatalf("BuildInspectReport nas failed: %v", err)
	}
	if nasReport.RunHooks {
		t.Fatalf("nas profile must report RunHooks=false")
	}
	if len(nasReport.Hooks) != 0 || nasReport.HasHook("db-snap") {
		t.Fatalf("nas profile with run_hooks=false must not list hooks, got %+v", nasReport.Hooks)
	}

	appReport, err := cfg.BuildInspectReport("app")
	if err != nil {
		t.Fatalf("BuildInspectReport app failed: %v", err)
	}
	if !appReport.RunHooks || !appReport.HasHook("db-snap") {
		t.Fatalf("app profile with run_hooks=true must report db-snap: %+v", appReport)
	}
}
