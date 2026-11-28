package detect

import (
	"os"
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

func makeProbe(goos string, existingDirs map[string]int, unreadable map[string]bool, existingBins map[string]string) Probe {
	return Probe{
		GOOS: goos,
		Stat: func(p string) (os.FileInfo, error) {
			if _, ok := existingDirs[p]; ok {
				return fakeFileInfo{name: p, dir: true}, nil
			}
			if unreadable[p] {
				return fakeFileInfo{name: p, dir: true}, nil
			}
			return nil, os.ErrNotExist
		},
		ReadDir: func(p string) ([]os.DirEntry, error) {
			if unreadable[p] {
				return nil, os.ErrPermission
			}
			n, ok := existingDirs[p]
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

func TestInspectTemplateDetectionAndNonEmptyTargets(t *testing.T) {
	tests := []struct {
		name              string
		goos              string
		existingDirs      map[string]int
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
			name: "backup server via /mnt/nas/s3 preserves empty /var/local",
			goos: "linux",
			existingDirs: map[string]int{
				"/etc":                     4,
				"/mnt/nas/s3":              3,
				"/var/local":               0,
				"/var/spool/cron/crontabs": 1,
			},
			existingBins:      map[string]string{"restic": "/usr/local/bin/restic"},
			wantTemplate:      "server",
			wantInspectTarget: []string{"/etc", "/var/local", "/var/spool/cron/crontabs"},
			wantParsedTargets: []string{"/etc", "/var/local", "/var/spool/cron/crontabs"},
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
			existingBins:      map[string]string{"restic": `C:\Program Files\restic\restic.exe`},
			wantTemplate:      "windows",
			wantInspectTarget: []string{`C:\Users`},
			wantParsedTargets: []string{`C:\Users`, `C:\restic\config.toml`},
			wantResticBinary:  `C:\Program Files\restic\restic.exe`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			probe := makeProbe(tc.goos, tc.existingDirs, nil, tc.existingBins)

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
			if !strings.Contains(string(rendered), "Review and edit this file") {
				t.Fatalf("expected review notice in rendered config")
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

func TestRenderConfigWithOptionsCustomConfigDir(t *testing.T) {
	t.Run("unix custom config dir rewrites all paths", func(t *testing.T) {
		probe := makeProbe("linux", map[string]int{
			"/etc":         2,
			"/etc/truenas": 1,
		}, nil, map[string]string{"restic": "/opt/bin/restic"})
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

	t.Run("windows custom config dir with apostrophe produces valid TOML", func(t *testing.T) {
		probe := makeProbe("windows", map[string]int{
			`C:\Users`: 3,
		}, nil, nil)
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
	})
}

func TestRenderConfigWithOptionsCrossOSAndTemplateOverride(t *testing.T) {
	t.Run("linux host overriding to windows keeps windows defaults", func(t *testing.T) {
		probe := makeProbe("linux", map[string]int{"/etc": 4, "/home": 2}, nil, map[string]string{"restic": "/usr/local/bin/restic"})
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
		probe := makeProbe("windows", map[string]int{`C:\Users`: 2}, nil, map[string]string{"restic": `C:\tools\restic.exe`})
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
		}, nil, nil)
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
		probe := makeProbe("linux", map[string]int{"/etc": 3}, nil, nil)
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
			name:     "windows apostrophe in comment does not pair quotes",
			line:     `# Don't edit 'C:\restic\config.toml' directly`,
			oldDir:   `C:\restic`,
			newDir:   `D:\O'Brien\restic`,
			sep:      `\`,
			foldCase: true,
			want:     `# Don't edit 'D:\O'Brien\restic\config.toml' directly`,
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

func TestCleanPathForOS(t *testing.T) {
	tests := []struct {
		goos string
		raw  string
		want string
	}{
		{goos: "linux", raw: "/etc/restic/", want: "/etc/restic"},
		{goos: "linux", raw: "/var//local/.", want: "/var/local"},
		{goos: "windows", raw: `C:\restic\`, want: `C:\restic`},
		{goos: "windows", raw: `D:/Data/../Restic/`, want: `D:\Restic`},
		{goos: "windows", raw: `C:\`, want: `C:\`},
		{goos: "windows", raw: `\\srv\share\dir\`, want: `\\srv\share\dir`},
	}
	for _, tc := range tests {
		got := cleanPathForOS(tc.goos, tc.raw)
		if got != tc.want {
			t.Errorf("cleanPathForOS(%q, %q) = %q want %q", tc.goos, tc.raw, got, tc.want)
		}
	}
}

func TestDefaultProbeReadDirAtMostOne(t *testing.T) {
	dir := t.TempDir()
	emptyDir := filepath.Join(dir, "empty")
	fullDir := filepath.Join(dir, "full")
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

	probe := DefaultProbe()
	entries, err := probe.ReadDir(emptyDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("empty dir got len=%d err=%v want 0, nil", len(entries), err)
	}
	entries, err = probe.ReadDir(fullDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("full dir got len=%d err=%v want 1, nil", len(entries), err)
	}

	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		unreadableDir := filepath.Join(dir, "no-read")
		if err := os.MkdirAll(unreadableDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(unreadableDir, 0o000); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(unreadableDir, 0o700) }()

		state := inspectPathState(probe, unreadableDir)
		if state != pathUnreadable {
			t.Fatalf("unreadable dir state got %v want pathUnreadable", state)
		}
	}
}
