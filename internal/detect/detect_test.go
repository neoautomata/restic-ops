package detect

import (
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/neoautomata/restic-ops/internal/config"
)

type fakeFileInfo struct {
	name string
	dir  bool
	size int64
}

func (f fakeFileInfo) Name() string { return f.name }
func (f fakeFileInfo) Size() int64  { return f.size }
func (f fakeFileInfo) Mode() os.FileMode {
	if f.dir {
		return os.ModeDir | 0o755
	}
	return 0o644
}
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.dir }
func (f fakeFileInfo) Sys() any           { return nil }

type fakeDirEntry struct{ name string }

func (d fakeDirEntry) Name() string               { return d.name }
func (d fakeDirEntry) IsDir() bool                { return false }
func (d fakeDirEntry) Type() os.FileMode          { return 0 }
func (d fakeDirEntry) Info() (os.FileInfo, error) { return fakeFileInfo{name: d.name, size: 10}, nil }

// makeProbe builds a parent-consistent filesystem probe.
// When any directory or regular file exists at a path, all ancestor directories exist and are non-empty.
func makeProbe(goos string, existingDirs map[string]int, existingFiles map[string]int64, unreadable map[string]bool, existingBins map[string]string) Probe {
	dirs := make(map[string]int, len(existingDirs))
	for p, n := range existingDirs {
		cleaned := cleanPathForOS(goos, p)
		dirs[cleaned] = n
	}
	files := make(map[string]int64, len(existingFiles))
	for p, sz := range existingFiles {
		cleaned := cleanPathForOS(goos, p)
		files[cleaned] = sz
	}
	unreadableClean := make(map[string]bool, len(unreadable))
	for p, v := range unreadable {
		if v {
			unreadableClean[cleanPathForOS(goos, p)] = true
		}
	}

	ensureAncestors := func(child string) {
		cur := child
		for {
			parent := parentPathForOS(goos, cur)
			if parent == "" || parent == cur {
				break
			}
			if _, ok := files[parent]; !ok && !unreadableClean[parent] {
				if dirs[parent] == 0 {
					dirs[parent] = 1
				}
			}
			cur = parent
		}
	}
	for p := range existingDirs {
		ensureAncestors(cleanPathForOS(goos, p))
	}
	for p := range existingFiles {
		ensureAncestors(cleanPathForOS(goos, p))
	}
	for p := range unreadableClean {
		ensureAncestors(p)
	}

	return Probe{
		GOOS: goos,
		Stat: func(p string) (os.FileInfo, error) {
			cleaned := cleanPathForOS(goos, p)
			if sz, ok := files[cleaned]; ok {
				return fakeFileInfo{name: cleaned, dir: false, size: sz}, nil
			}
			if _, ok := dirs[cleaned]; ok {
				return fakeFileInfo{name: cleaned, dir: true}, nil
			}
			if unreadableClean[cleaned] {
				return fakeFileInfo{name: cleaned, dir: true}, nil
			}
			return nil, os.ErrNotExist
		},
		ReadDir: func(p string) ([]os.DirEntry, error) {
			cleaned := cleanPathForOS(goos, p)
			if unreadableClean[cleaned] {
				return nil, os.ErrPermission
			}
			n, ok := dirs[cleaned]
			if !ok {
				return nil, os.ErrNotExist
			}
			entries := make([]os.DirEntry, n)
			for i := 0; i < n; i++ {
				entries[i] = fakeDirEntry{name: "file"}
			}
			return entries, nil
		},
		LookPath: func(bin string) (string, error) {
			if p, ok := existingBins[bin]; ok {
				return p, nil
			}
			return "", os.ErrNotExist
		},
	}
}

func parentPathForOS(goos, p string) string {
	if goos == "windows" {
		norm := strings.ReplaceAll(p, `\`, "/")
		if len(norm) >= 2 && norm[1] == ':' {
			rest := norm[2:]
			if rest == "" || rest == "/" {
				return ""
			}
			parent := path.Dir(rest)
			if parent == "." || parent == "/" {
				return norm[:2] + `\`
			}
			return norm[:2] + strings.ReplaceAll(parent, "/", `\`)
		}
		return ""
	}
	if p == "/" || p == "" {
		return ""
	}
	return path.Dir(p)
}

func TestInspectTemplateDetectionAndNonEmptyTargets(t *testing.T) {
	tests := []struct {
		name              string
		goos              string
		existingDirs      map[string]int
		existingFiles     map[string]int64
		existingBins      map[string]string
		wantTemplate      string
		wantInspectTarget []string
		wantParsedTargets []string
		wantResticBinary  string
	}{
		{
			name: "proxmox host preserves empty /var/local",
			goos: "linux",
			existingDirs: map[string]int{
				"/etc":                 5,
				"/home":                0, // empty: must NOT be auto-populated
				"/var/lib/pve-cluster": 2,
				"/var/local":           0, // empty: preserved on proxmox for staging dumps
			},
			existingBins:      map[string]string{"qm": "/usr/sbin/qm", "restic": "/usr/bin/restic"},
			wantTemplate:      "proxmox",
			wantInspectTarget: []string{"/etc", "/var/local", "/var/lib/pve-cluster"},
			wantParsedTargets: []string{"/etc", "/var/local", "/var/lib/pve-cluster"},
			wantResticBinary:  "/usr/bin/restic",
		},
		{
			name: "backup server via /mnt/nas/s3 preserves empty /var/local and parent /var/spool/cron",
			goos: "linux",
			existingDirs: map[string]int{
				"/etc":                     4,
				"/mnt/nas/s3":              3,
				"/var/local":               0,
				"/var/spool/cron/crontabs": 1,
			},
			existingBins:      map[string]string{"restic": "/usr/local/bin/restic"},
			wantTemplate:      "server",
			wantInspectTarget: []string{"/etc", "/var/local", "/var/spool/cron"},
			wantParsedTargets: []string{"/etc", "/var/local", "/var/spool/cron"},
			wantResticBinary:  "/usr/local/bin/restic",
		},
		{
			name: "backup server via rclone and mc together",
			goos: "linux",
			existingDirs: map[string]int{
				"/etc": 2,
			},
			existingBins:      map[string]string{"rclone": "/usr/bin/rclone", "mc": "/usr/local/bin/mc"},
			wantTemplate:      "server",
			wantInspectTarget: []string{"/etc"},
			wantParsedTargets: []string{"/etc"},
			wantResticBinary:  "/usr/bin/restic",
		},
		{
			name: "NFS client with /mnt/nas is client not server",
			goos: "linux",
			existingDirs: map[string]int{
				"/etc":     4,
				"/home":    2,
				"/mnt/nas": 5,
			},
			existingBins:      map[string]string{"rclone": "/usr/bin/rclone"},
			wantTemplate:      "client",
			wantInspectTarget: []string{"/etc", "/home"},
			wantParsedTargets: []string{"/etc", "/home"},
			wantResticBinary:  "/usr/bin/restic",
		},
		{
			name: "services host",
			goos: "linux",
			existingDirs: map[string]int{
				"/etc":        2,
				"/var/docker": 3,
			},
			existingBins:      map[string]string{"podman": "/usr/bin/podman"},
			wantTemplate:      "services",
			wantInspectTarget: []string{"/etc", "/var/docker"},
			wantParsedTargets: []string{"/etc", "/var/docker"},
			wantResticBinary:  "/usr/bin/restic",
		},
		{
			name: "windows workstation preserves config.toml and patches restic_binary",
			goos: "windows",
			existingDirs: map[string]int{
				`C:\Users`: 3,
				`C:\Data`:  0,
			},
			existingFiles: map[string]int64{
				`C:\restic\config.toml`: 128,
			},
			existingBins:      map[string]string{"restic": `C:\Program Files\restic\restic.exe`},
			wantTemplate:      "windows",
			wantInspectTarget: []string{`C:\Users`, `C:\restic\config.toml`},
			wantParsedTargets: []string{`C:\Users`, `C:\restic\config.toml`},
			wantResticBinary:  `C:\Program Files\restic\restic.exe`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			probe := makeProbe(tc.goos, tc.existingDirs, tc.existingFiles, nil, tc.existingBins)

			res := Inspect(probe)
			if res.Template != tc.wantTemplate {
				t.Fatalf("template got %q want %q", res.Template, tc.wantTemplate)
			}
			if !reflect.DeepEqual(res.ExistingTargets, tc.wantInspectTarget) {
				t.Fatalf("inspect targets got %v want %v", res.ExistingTargets, tc.wantInspectTarget)
			}

			rendered, err := RenderConfig("auto", res)
			if err != nil {
				t.Fatalf("RenderConfig failed: %v", err)
			}
			if !strings.Contains(string(rendered), "Review this file before you run backups") {
				t.Fatalf("expected review notice in rendered config:\n%s", string(rendered))
			}
			cfg, err := config.Parse(rendered, tc.goos)
			if err != nil {
				t.Fatalf("rendered config failed config.Parse: %v\n%s", err, string(rendered))
			}
			if !reflect.DeepEqual(cfg.Backup.Targets, tc.wantParsedTargets) {
				t.Fatalf("parsed config targets got %v want %v", cfg.Backup.Targets, tc.wantParsedTargets)
			}
			if cfg.Repository.ResticBinary != tc.wantResticBinary {
				t.Fatalf("restic_binary got %q want %q", cfg.Repository.ResticBinary, tc.wantResticBinary)
			}
		})
	}
}

func TestDetectTemplateAllTriggers(t *testing.T) {
	tests := []struct {
		name          string
		existingDirs  map[string]int
		existingFiles map[string]int64
		wantTemplate  string
	}{
		{
			name:          "proxmox via config.db file alone",
			existingFiles: map[string]int64{"/var/lib/pve-cluster/config.db": 4096},
			wantTemplate:  "proxmox",
		},
		{
			name:          "proxmox via /usr/sbin/qm alone",
			existingFiles: map[string]int64{"/usr/sbin/qm": 1024},
			wantTemplate:  "proxmox",
		},
		{
			name:          "server via /etc/truenas-release alone",
			existingFiles: map[string]int64{"/etc/truenas-release": 64},
			wantTemplate:  "server",
		},
		{
			name:          "server via /usr/local/bin/midclt alone",
			existingFiles: map[string]int64{"/usr/local/bin/midclt": 2048},
			wantTemplate:  "server",
		},
		{
			name:         "services via /opt/quadlet_data alone",
			existingDirs: map[string]int{"/opt/quadlet_data": 2},
			wantTemplate: "services",
		},
		{
			name:         "services via /var/lib/docker/volumes alone",
			existingDirs: map[string]int{"/var/lib/docker/volumes": 1},
			wantTemplate: "services",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			probe := makeProbe("linux", tc.existingDirs, tc.existingFiles, nil, nil)
			res := Inspect(probe)
			if res.Template != tc.wantTemplate {
				t.Fatalf("Template = %q, want %q (reason: %q)", res.Template, tc.wantTemplate, res.Reason)
			}
		})
	}
}

func TestRenderConfigWithOptionsCustomConfigDir(t *testing.T) {
	t.Run("unix custom config dir rewrites all paths", func(t *testing.T) {
		probe := makeProbe("linux", map[string]int{
			"/etc":         2,
			"/etc/truenas": 1,
		}, nil, nil, map[string]string{"restic": "/opt/bin/restic"})
		res := Inspect(probe)

		rendered, err := RenderConfigWithOptions(res, RenderOptions{
			ConfigDir: "/opt/custom-restic/",
		})
		if err != nil {
			t.Fatalf("RenderConfigWithOptions failed: %v", err)
		}
		text := string(rendered)
		if strings.Contains(text, "/etc/restic/") {
			t.Fatalf("expected /etc/restic/ prefixes to be rewritten:\n%s", text)
		}
		cfg, err := config.Parse(rendered, "linux")
		if err != nil {
			t.Fatalf("config.Parse failed: %v\n%s", err, text)
		}
		if cfg.Repository.URIFile != "/opt/custom-restic/secrets/repo" {
			t.Fatalf("uri_file got %q", cfg.Repository.URIFile)
		}
		if cfg.Repository.PasswordFile != "/opt/custom-restic/secrets/repo_pass" {
			t.Fatalf("password_file got %q", cfg.Repository.PasswordFile)
		}
		if cfg.Runtime.DropInDir != "/opt/custom-restic/conf.d" {
			t.Fatalf("dropin_dir got %q", cfg.Runtime.DropInDir)
		}
		if cfg.Hooks.OPNsense.KeyFile != "/opt/custom-restic/secrets/opnsense_key" {
			t.Fatalf("opnsense key_file got %q", cfg.Hooks.OPNsense.KeyFile)
		}
		if cfg.Mirrors["cloud"].ConfigFile != "/opt/custom-restic/secrets/rclone.conf" {
			t.Fatalf("rclone config_file got %q", cfg.Mirrors["cloud"].ConfigFile)
		}
		if cfg.Repository.ResticBinary != "/opt/bin/restic" {
			t.Fatalf("restic_binary got %q", cfg.Repository.ResticBinary)
		}
	})

	t.Run("windows custom config dir with apostrophe produces valid TOML even when commented keys are uncommented", func(t *testing.T) {
		probe := makeProbe("windows", map[string]int{
			`C:\Users`: 3,
		}, nil, nil, nil)
		res := Inspect(probe)

		rendered, err := RenderConfigWithOptions(res, RenderOptions{
			ConfigDir: `D:\O'Brien\restic\`,
		})
		if err != nil {
			t.Fatalf("RenderConfigWithOptions failed: %v", err)
		}
		cfg, err := config.Parse(rendered, "windows")
		if err != nil {
			t.Fatalf("config.Parse failed: %v\n%s", err, string(rendered))
		}
		if cfg.Repository.ResticBinary != `D:\O'Brien\restic\restic.exe` {
			t.Fatalf("restic_binary got %q", cfg.Repository.ResticBinary)
		}
		if cfg.Repository.URIFile != `D:\O'Brien\restic\secrets\repo` {
			t.Fatalf("uri_file got %q", cfg.Repository.URIFile)
		}
		if cfg.Runtime.LogDir != `D:\O'Brien\restic\logs` {
			t.Fatalf("log_dir got %q", cfg.Runtime.LogDir)
		}
		wantTargets := []string{`C:\Users`, `D:\O'Brien\restic\config.toml`}
		if !reflect.DeepEqual(cfg.Backup.Targets, wantTargets) {
			t.Fatalf("targets got %v want %v", cfg.Backup.Targets, wantTargets)
		}
		if strings.Contains(string(rendered), `C:\restic\config.toml`) {
			t.Fatalf("expected C:\\restic\\config.toml to be filtered from missing candidates when ConfigDir is set:\n%s", string(rendered))
		}

		// Uncommenting S3 credentials and CA cert lines must still parse cleanly as valid TOML.
		uncommented := string(rendered)
		uncommented = strings.Replace(uncommented, "# s3_access_key_file = ", "s3_access_key_file = ", 1)
		uncommented = strings.Replace(uncommented, "# s3_secret_key_file = ", "s3_secret_key_file = ", 1)
		uncommented = strings.Replace(uncommented, "# ca_cert_file = ", "ca_cert_file = ", 1)
		cfg2, err := config.Parse([]byte(uncommented), "windows")
		if err != nil {
			t.Fatalf("uncommented windows config failed config.Parse: %v\n%s", err, uncommented)
		}
		if cfg2.Repository.S3AccessKeyFile != `D:\O'Brien\restic\secrets\access_key` {
			t.Fatalf("uncommented s3_access_key_file = %q", cfg2.Repository.S3AccessKeyFile)
		}
		if cfg2.Repository.S3SecretKeyFile != `D:\O'Brien\restic\secrets\secret_key` {
			t.Fatalf("uncommented s3_secret_key_file = %q", cfg2.Repository.S3SecretKeyFile)
		}
		if cfg2.Repository.CACertFile != `D:\O'Brien\restic\ca.pem` {
			t.Fatalf("uncommented ca_cert_file = %q", cfg2.Repository.CACertFile)
		}
	})
}

func TestRenderConfigWithOptionsEdgeCases(t *testing.T) {
	t.Run("unknown template returns error", func(t *testing.T) {
		probe := makeProbe("linux", map[string]int{"/etc": 1}, nil, nil, nil)
		res := Inspect(probe)
		if _, err := RenderConfigWithOptions(res, RenderOptions{TemplateOverride: "unknown-tmpl"}); err == nil || !strings.Contains(err.Error(), "unknown template") {
			t.Fatalf("expected unknown template error, got %v", err)
		}
	})

	t.Run("empty existing targets preserves default template targets", func(t *testing.T) {
		probe := makeProbe("linux", nil, nil, nil, nil)
		res := Inspect(probe)
		if len(res.ExistingTargets) != 0 {
			t.Fatalf("expected no ExistingTargets, got %v", res.ExistingTargets)
		}
		rendered, err := RenderConfig("auto", res)
		if err != nil {
			t.Fatalf("RenderConfig failed: %v", err)
		}
		cfg, err := config.Parse(rendered, "linux")
		if err != nil {
			t.Fatalf("config.Parse failed: %v", err)
		}
		if !containsString(cfg.Backup.Targets, "/etc") || !containsString(cfg.Backup.Targets, "/home") {
			t.Fatalf("expected default client targets to stay intact, got %v", cfg.Backup.Targets)
		}
	})
}

func TestRenderConfigWithOptionsCrossOSAndTemplateOverride(t *testing.T) {
	t.Run("linux host overriding to windows keeps windows defaults", func(t *testing.T) {
		probe := makeProbe("linux", map[string]int{"/etc": 4, "/home": 2}, nil, nil, map[string]string{"restic": "/usr/local/bin/restic"})
		res := Inspect(probe)

		rendered, err := RenderConfigWithOptions(res, RenderOptions{
			TemplateOverride: "windows",
		})
		if err != nil {
			t.Fatalf("RenderConfigWithOptions failed: %v", err)
		}
		cfg, err := config.Parse(rendered, "windows")
		if err != nil {
			t.Fatalf("config.Parse failed: %v\n%s", err, string(rendered))
		}
		if cfg.Repository.ResticBinary != `C:\restic\restic.exe` {
			t.Fatalf("expected windows restic_binary to be preserved, got %q", cfg.Repository.ResticBinary)
		}
		wantTargets := []string{`C:\Users`, `C:\restic\config.toml`}
		if !reflect.DeepEqual(cfg.Backup.Targets, wantTargets) {
			t.Fatalf("expected windows targets to be preserved, got %v", cfg.Backup.Targets)
		}
	})

	t.Run("windows host overriding to client keeps unix defaults", func(t *testing.T) {
		probe := makeProbe("windows", map[string]int{`C:\Users`: 2}, nil, nil, map[string]string{"restic": `C:\tools\restic.exe`})
		res := Inspect(probe)

		rendered, err := RenderConfigWithOptions(res, RenderOptions{
			TemplateOverride: "client",
		})
		if err != nil {
			t.Fatalf("RenderConfigWithOptions failed: %v", err)
		}
		cfg, err := config.Parse(rendered, "linux")
		if err != nil {
			t.Fatalf("config.Parse failed: %v\n%s", err, string(rendered))
		}
		if cfg.Repository.ResticBinary != "/usr/bin/restic" {
			t.Fatalf("expected unix restic_binary to be preserved, got %q", cfg.Repository.ResticBinary)
		}
		if !containsString(cfg.Backup.Targets, "/etc") {
			t.Fatalf("expected unix targets to be preserved, got %v", cfg.Backup.Targets)
		}
	})

	t.Run("linux client overriding to proxmox preserves empty /var/local", func(t *testing.T) {
		probe := makeProbe("linux", map[string]int{
			"/etc":       3,
			"/var/local": 0,
		}, nil, nil, nil)
		res := Inspect(probe)
		if res.Template != "client" {
			t.Fatalf("expected client template, got %q", res.Template)
		}

		rendered, err := RenderConfigWithOptions(res, RenderOptions{
			TemplateOverride: "proxmox",
		})
		if err != nil {
			t.Fatalf("RenderConfigWithOptions failed: %v", err)
		}
		cfg, err := config.Parse(rendered, "linux")
		if err != nil {
			t.Fatalf("config.Parse failed: %v", err)
		}
		if !reflect.DeepEqual(cfg.Backup.Targets, []string{"/etc", "/var/local"}) {
			t.Fatalf("expected /var/local to be preserved, got %v", cfg.Backup.Targets)
		}
		if !strings.Contains(string(rendered), "(template: proxmox - overridden via --template).") {
			t.Fatalf("expected overridden header reason, got:\n%s", string(rendered))
		}
	})

	t.Run("matching template override keeps detected reason", func(t *testing.T) {
		probe := makeProbe("linux", map[string]int{"/etc": 3}, nil, nil, nil)
		res := Inspect(probe)
		if res.Reason != "default client template for Linux" {
			t.Fatalf("unexpected client reason: %q", res.Reason)
		}

		rendered, err := RenderConfigWithOptions(res, RenderOptions{
			TemplateOverride: "client",
		})
		if err != nil {
			t.Fatalf("RenderConfigWithOptions failed: %v", err)
		}
		if !strings.Contains(string(rendered), "(template: client - default client template for Linux).") {
			t.Fatalf("expected detected reason to stay when override matches detected template:\n%s", string(rendered))
		}
	})
}

func TestInspectPermissionDeniedPreservesDirectories(t *testing.T) {
	probe := makeProbe("linux",
		map[string]int{"/etc": 3},
		nil,
		map[string]bool{"/root": true, "/var/spool/cron": true},
		nil,
	)
	res := Inspect(probe)
	wantTargets := []string{"/etc", "/root", "/var/spool/cron"}
	if !reflect.DeepEqual(res.ExistingTargets, wantTargets) {
		t.Fatalf("ExistingTargets got %v want %v", res.ExistingTargets, wantTargets)
	}
	if len(res.UnreadableCandidates) != 2 {
		t.Fatalf("expected 2 UnreadableCandidates, got %d", len(res.UnreadableCandidates))
	}

	rendered, err := RenderConfig("auto", res)
	if err != nil {
		t.Fatalf("RenderConfig failed: %v", err)
	}
	if !strings.Contains(string(rendered), "permission denied") {
		t.Fatalf("expected permission denied note in rendered header:\n%s", string(rendered))
	}
	cfg, err := config.Parse(rendered, "linux")
	if err != nil {
		t.Fatalf("config.Parse failed: %v", err)
	}
	if !reflect.DeepEqual(cfg.Backup.Targets, wantTargets) {
		t.Fatalf("parsed targets got %v want %v", cfg.Backup.Targets, wantTargets)
	}
}

func TestInspectStatEACCESAndNonRootDockerHost(t *testing.T) {
	// Simulate a non-root Docker host where /var/lib/docker exists (0710) and Stat("/var/lib/docker/volumes") fails with EACCES.
	probe := Probe{
		GOOS: "linux",
		Stat: func(p string) (os.FileInfo, error) {
			switch p {
			case "/etc", "/var/lib/docker":
				return fakeFileInfo{name: p, dir: true}, nil
			case "/var/lib/docker/volumes":
				return nil, os.ErrPermission
			default:
				return nil, os.ErrNotExist
			}
		},
		ReadDir: func(p string) ([]os.DirEntry, error) {
			switch p {
			case "/etc":
				return []os.DirEntry{fakeDirEntry{name: "hosts"}}, nil
			default:
				return nil, os.ErrPermission
			}
		},
		LookPath: func(string) (string, error) {
			return "", os.ErrNotExist
		},
	}

	res := Inspect(probe)
	if res.Template != "services" {
		t.Fatalf("template got %q want services", res.Template)
	}
	wantTargets := []string{"/etc", "/var/lib/docker/volumes"}
	if !reflect.DeepEqual(res.ExistingTargets, wantTargets) {
		t.Fatalf("ExistingTargets got %v want %v", res.ExistingTargets, wantTargets)
	}
	if len(res.UnreadableCandidates) != 1 || res.UnreadableCandidates[0].Path != "/var/lib/docker/volumes" {
		t.Fatalf("UnreadableCandidates got %+v want /var/lib/docker/volumes", res.UnreadableCandidates)
	}
}

func TestRewriteConfigDirLine(t *testing.T) {
	tests := []struct {
		name     string
		line     string
		oldDir   string
		newDir   string
		sep      string
		foldCase bool
		want     string
	}{
		{
			name:   "unix double-quoted value rewritten",
			line:   `uri_file = "/etc/restic/secrets/repo"`,
			oldDir: "/etc/restic",
			newDir: "/opt/custom",
			sep:    "/",
			want:   `uri_file = "/opt/custom/secrets/repo"`,
		},
		{
			name:   "unix single-quoted value rewritten",
			line:   `uri_file = '/etc/restic/secrets/repo'`,
			oldDir: "/etc/restic",
			newDir: "/opt/custom",
			sep:    "/",
			want:   `uri_file = "/opt/custom/secrets/repo"`,
		},
		{
			name:   "unix commented assignment with quote in ConfigDir re-quoted",
			line:   `# ca_cert_file = "/etc/restic/ca.pem"`,
			oldDir: "/etc/restic",
			newDir: `/opt/my"dir`,
			sep:    "/",
			want:   `# ca_cert_file = "/opt/my\"dir/ca.pem"`,
		},
		{
			name:   "unix URL in comment not corrupted",
			line:   `# See https://docs.example.com/etc/restic/guide for details`,
			oldDir: "/etc/restic",
			newDir: "/opt/custom",
			sep:    "/",
			want:   `# See https://docs.example.com/etc/restic/guide for details`,
		},
		{
			name:   "unix embedded subpath in comment not corrupted",
			line:   `# Backup /mnt/backup/etc/restic/secrets separately`,
			oldDir: "/etc/restic",
			newDir: "/opt/custom",
			sep:    "/",
			want:   `# Backup /mnt/backup/etc/restic/secrets separately`,
		},
		{
			name:   "unix URL and embedded subpath in quoted string not corrupted",
			line:   `docs = "https://docs.example.com/etc/restic/guide" # and /etc/restic/secrets/`,
			oldDir: "/etc/restic",
			newDir: "/opt/custom",
			sep:    "/",
			want:   `docs = "https://docs.example.com/etc/restic/guide" # and /opt/custom/secrets/`,
		},
		{
			name:     "windows apostrophe in prose comment does not pair quotes",
			line:     `# Don't edit 'C:\restic\config.toml' directly`,
			oldDir:   `C:\restic`,
			newDir:   `D:\O'Brien\restic`,
			sep:      `\`,
			foldCase: true,
			want:     `# Don't edit 'D:\O'Brien\restic\config.toml' directly`,
		},
		{
			name:     "windows commented assignment with apostrophe re-quoted for safe uncommenting",
			line:     `# ca_cert_file = 'C:\restic\ca.pem'`,
			oldDir:   `C:\restic`,
			newDir:   `D:\O'Brien\restic`,
			sep:      `\`,
			foldCase: true,
			want:     `# ca_cert_file = "D:\\O'Brien\\restic\\ca.pem"`,
		},
		{
			name:     "windows inline comment with apostrophe preserves code and rewrites both",
			line:     `uri_file = 'C:\restic\secrets\repo' # Don't edit 'C:\restic\config.toml'`,
			oldDir:   `C:\restic`,
			newDir:   `D:\O'Brien\restic`,
			sep:      `\`,
			foldCase: true,
			want:     `uri_file = "D:\\O'Brien\\restic\\secrets\\repo" # Don't edit 'D:\O'Brien\restic\config.toml'`,
		},
		{
			name:     "windows double-quoted basic string in code rewritten",
			line:     `uri_file = "C:\\restic\\secrets\\repo"`,
			oldDir:   `C:\restic`,
			newDir:   `D:\custom\restic`,
			sep:      `\`,
			foldCase: true,
			want:     `uri_file = 'D:\custom\restic\secrets\repo'`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := rewriteConfigDirLine(tc.line, tc.oldDir, tc.newDir, tc.sep, tc.foldCase)
			if got != tc.want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

func TestReplaceDefaultBackupTargetsEdgeCases(t *testing.T) {
	tests := []struct {
		name    string
		content string
		targets []string
		want    string
	}{
		{
			name:    "trailing comments and single-line array with brackets in string",
			content: "[backup] # host defaults\ntargets = [\"/etc/[a]\"] # inline\nexclude_caches = true\n",
			targets: []string{"/etc", "/home"},
			want:    "[backup] # host defaults\ntargets = [\n  \"/etc\",\n  \"/home\",\n]\nexclude_caches = true\n",
		},
		{
			name:    "multi-line closing bracket comment and CRLF",
			content: "[backup]\r\ntargets = [ # open\r\n  \"/etc\",\r\n] # close\r\n[other]\r\nx = 1\r\n",
			targets: []string{`C:\Users`, `C:\Users\O'Connor`},
			want:    "[backup]\r\ntargets = [\r\n  'C:\\Users',\r\n  \"C:\\\\Users\\\\O'Connor\",\r\n]\r\n[other]\r\nx = 1\r\n",
		},
		{
			name:    "control character forces double quoting",
			content: "[backup]\ntargets = [\"/a\"]\n",
			targets: []string{"C:\\bad\tpath"},
			want:    "[backup]\ntargets = [\n  \"C:\\\\bad\\tpath\",\n]\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := replaceDefaultBackupTargets(tc.content, tc.targets)
			if got != tc.want {
				t.Fatalf("got:\n%q\nwant:\n%q", got, tc.want)
			}
		})
	}
}

func TestReplaceResticBinaryEdgeCases(t *testing.T) {
	tests := []struct {
		name       string
		content    string
		resticPath string
		want       string
	}{
		{
			name:       "only replaces inside [repository] section",
			content:    "[other]\nrestic_binary = \"/keep\"\n[repository] # main\nrestic_binary = \"/usr/bin/restic\" # default\n[runtime]\nrestic_binary = \"/also-keep\"\n",
			resticPath: "/opt/bin/restic",
			want:       "[other]\nrestic_binary = \"/keep\"\n[repository] # main\nrestic_binary = \"/opt/bin/restic\"\n[runtime]\nrestic_binary = \"/also-keep\"\n",
		},
		{
			name:       "windows path with apostrophe double-quoted with CRLF preserved",
			content:    "[repository]\r\nrestic_binary = 'C:\\restic\\restic.exe'\r\n",
			resticPath: `D:\O'Brien\restic.exe`,
			want:       "[repository]\r\nrestic_binary = \"D:\\\\O'Brien\\\\restic.exe\"\r\n",
		},
		{
			name:       "missing key leaves content unchanged",
			content:    "[repository]\nuri = \"local:/repo\"\n",
			resticPath: "/opt/bin/restic",
			want:       "[repository]\nuri = \"local:/repo\"\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := replaceResticBinary(tc.content, tc.resticPath)
			if got != tc.want {
				t.Fatalf("got:\n%q\nwant:\n%q", got, tc.want)
			}
		})
	}
}

func TestCleanPathForOS(t *testing.T) {
	tests := []struct {
		goos string
		raw  string
		want string
	}{
		{goos: "linux", raw: "", want: ""},
		{goos: "linux", raw: "   ", want: ""},
		{goos: "linux", raw: "/etc/restic/", want: "/etc/restic"},
		{goos: "linux", raw: "/var//local/.", want: "/var/local"},
		{goos: "windows", raw: `C:\restic\`, want: `C:\restic`},
		{goos: "windows", raw: `D:/Data/../Restic/`, want: `D:\Restic`},
		{goos: "windows", raw: `C:\`, want: `C:\`},
		{goos: "windows", raw: `C:\.`, want: `C:\`},
		{goos: "windows", raw: `C:`, want: `C:`},
		{goos: "windows", raw: `C:.`, want: `C:.`},
		{goos: "windows", raw: `C:foo\..`, want: `C:.`},
		{goos: "windows", raw: `C:foo\..\..`, want: `C:..`},
		{goos: "windows", raw: `C:foo\bar\`, want: `C:foo\bar`},
		{goos: "windows", raw: `\\`, want: `\\`},
		{goos: "windows", raw: `\\srv\share\dir\`, want: `\\srv\share\dir`},
	}
	for _, tc := range tests {
		got := cleanPathForOS(tc.goos, tc.raw)
		if got != tc.want {
			t.Errorf("cleanPathForOS(%q, %q) = %q want %q", tc.goos, tc.raw, got, tc.want)
		}
	}
}

func TestDefaultProbeFilesystemStates(t *testing.T) {
	dir := t.TempDir()
	emptyDir := filepath.Join(dir, "empty")
	fullDir := filepath.Join(dir, "full")
	emptyFile := filepath.Join(dir, "empty.txt")
	fullFile := filepath.Join(dir, "full.txt")
	missingPath := filepath.Join(dir, "missing")

	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fullDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		f := filepath.Join(fullDir, string(rune('a'+i)))
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(emptyFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullFile, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}

	probe := DefaultProbe()

	t.Run("readDirAtMostOne bounds directory read", func(t *testing.T) {
		entries, err := probe.ReadDir(emptyDir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("empty dir got len=%d err=%v want 0, nil", len(entries), err)
		}
		entries, err = probe.ReadDir(fullDir)
		if err != nil || len(entries) != 1 {
			t.Fatalf("full dir got len=%d err=%v want 1, nil", len(entries), err)
		}
	})

	t.Run("inspectPathState handles regular files directories and missing paths", func(t *testing.T) {
		cases := []struct {
			name string
			path string
			want pathState
		}{
			{name: "empty dir", path: emptyDir, want: pathEmpty},
			{name: "non-empty dir", path: fullDir, want: pathNonEmpty},
			{name: "empty file", path: emptyFile, want: pathEmpty},
			{name: "non-empty file", path: fullFile, want: pathNonEmpty},
			{name: "missing path", path: missingPath, want: pathMissing},
		}
		for _, tc := range cases {
			if got := inspectPathState(probe, tc.path); got != tc.want {
				t.Errorf("%s: inspectPathState(%q) = %v, want %v", tc.name, tc.path, got, tc.want)
			}
		}
	})

	t.Run("unreadable directory", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("requires non-root Unix user to enforce chmod 0000")
		}
		unreadableDir := filepath.Join(dir, "no-read")
		if err := os.MkdirAll(unreadableDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(unreadableDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(unreadableDir, 0o700); err != nil {
				t.Errorf("restore unreadable dir mode: %v", err)
			}
		})

		if got := inspectPathState(probe, unreadableDir); got != pathUnreadable {
			t.Fatalf("unreadable dir state = %v, want pathUnreadable", got)
		}
	})
}

func TestInspectZeroValueProbeDefaults(t *testing.T) {
	res := Inspect(Probe{})
	if res.GOOS != runtime.GOOS {
		t.Errorf("Inspect(Probe{}).GOOS = %q, want %q", res.GOOS, runtime.GOOS)
	}
	if res.Template == "" {
		t.Errorf("Inspect(Probe{}).Template is empty, want non-empty")
	}
	if res.DetectedBinaries == nil {
		t.Errorf("Inspect(Probe{}).DetectedBinaries is nil, want initialized map")
	}
}

func TestIsProbeWindowsFallback(t *testing.T) {
	tests := []struct {
		name string
		res  Result
		want bool
	}{
		{name: "explicit windows GOOS", res: Result{GOOS: "windows", Template: "client"}, want: true},
		{name: "explicit linux GOOS", res: Result{GOOS: "linux", Template: "windows"}, want: false},
		{name: "empty GOOS with windows template", res: Result{Template: "windows"}, want: true},
		{name: "empty GOOS with non-windows template", res: Result{Template: "client"}, want: false},
		{name: "empty GOOS and empty template uses runtime.GOOS", res: Result{}, want: runtime.GOOS == "windows"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isProbeWindows(tc.res); got != tc.want {
				t.Errorf("isProbeWindows(%+v) = %v, want %v", tc.res, got, tc.want)
			}
		})
	}
}

func TestRewriteConfigDirEarlyReturns(t *testing.T) {
	unixContent := "uri_file = \"/etc/restic/secrets/repo\"\n"
	winContent := "uri_file = 'C:\\restic\\secrets\\repo'\r\n"

	tests := []struct {
		name      string
		content   string
		tmplName  string
		configDir string
	}{
		{name: "empty configDir returns unchanged", content: unixContent, tmplName: "client", configDir: ""},
		{name: "whitespace configDir returns unchanged", content: unixContent, tmplName: "client", configDir: "   "},
		{name: "unix default dir returns unchanged", content: unixContent, tmplName: "client", configDir: "/etc/restic/"},
		{name: "windows default dir case-insensitive returns unchanged", content: winContent, tmplName: "windows", configDir: `c:\RESTIC\`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := rewriteConfigDir(tc.content, tc.tmplName, tc.configDir); got != tc.content {
				t.Errorf("rewriteConfigDir() = %q, want unchanged %q", got, tc.content)
			}
		})
	}
}
