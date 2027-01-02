package detect

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/neoautomata/restic-ops/internal/config"
)

func TestSortExcludes(t *testing.T) {
	in := []string{"/var/tmp/**", "**/cache/**", "**/Cache/**", "/tmp/**", "**/cache/**", "  "}
	got := SortExcludes(in)
	want := []string{"**/Cache/**", "**/cache/**", "/tmp/**", "/var/tmp/**"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SortExcludes = %v, want %v", got, want)
	}
}

func TestReplaceBackupExcludesTOML(t *testing.T) {
	t.Run("replaces multiline excludes and preserves comments and profiles", func(t *testing.T) {
		raw := `# Top comment
[repository]
uri = "local:/srv/repo"
password_file = "/etc/restic/pass"

[backup]
targets = ["/etc"]
excludes = [
  # old comment
  "/var/tmp/**",
  "/tmp/**", # inline comment with ]
]

[backup.profiles.nas]
targets = ["/mnt/nas"]
excludes = ["keep-me"]
`
		updated, err := ReplaceBackupExcludesTOML([]byte(raw), []string{"/tmp/**", "/var/tmp/**"})
		if err != nil {
			t.Fatalf("ReplaceBackupExcludesTOML failed: %v", err)
		}
		got := string(updated)
		if !strings.Contains(got, "# Top comment") {
			t.Fatalf("expected top comment preserved:\n%s", got)
		}
		if !strings.Contains(got, `excludes = ["keep-me"]`) {
			t.Fatalf("expected profile excludes untouched:\n%s", got)
		}
		cfg, err := config.Parse(updated, "linux")
		if err != nil {
			t.Fatalf("rewritten TOML failed config.Parse: %v", err)
		}
		if !reflect.DeepEqual(cfg.Backup.Excludes, []string{"/tmp/**", "/var/tmp/**"}) {
			t.Fatalf("Backup.Excludes = %v", cfg.Backup.Excludes)
		}
	})

	t.Run("inserts excludes when omitted from backup section", func(t *testing.T) {
		raw := `[repository]
uri = "local:/srv/repo"
password_file = "/etc/restic/pass"

[backup]
targets = ["/etc"]

[maintenance.forget]
prune = true
`
		updated, err := ReplaceBackupExcludesTOML([]byte(raw), []string{"/tmp/**"})
		if err != nil {
			t.Fatalf("ReplaceBackupExcludesTOML failed: %v", err)
		}
		cfg, err := config.Parse(updated, "linux")
		if err != nil {
			t.Fatalf("rewritten TOML failed config.Parse: %v", err)
		}
		if !reflect.DeepEqual(cfg.Backup.Excludes, []string{"/tmp/**"}) {
			t.Fatalf("Backup.Excludes = %v", cfg.Backup.Excludes)
		}
	})
}

func TestApplySuggestedExcludes(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	initial := `[repository]
uri = "local:/srv/repo"
password_file = "/etc/restic/pass"

[backup]
targets = ["/etc"]
excludes = [
  "/z-custom/**",
  "/a-custom/**",
]
`
	if err := os.WriteFile(cfgPath, []byte(initial), 0o640); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Parse([]byte(initial), "linux")
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	host := Result{GOOS: "linux", Template: "client"}

	res, err := ApplySuggestedExcludes(cfgPath, cfg, host)
	if err != nil {
		t.Fatalf("ApplySuggestedExcludes failed: %v", err)
	}
	if !res.Changed || len(res.Added) == 0 {
		t.Fatalf("expected changes and added excludes, got %+v", res)
	}
	if !slices.Contains(cfg.Backup.Excludes, "/a-custom/**") || !slices.Contains(cfg.Backup.Excludes, "/z-custom/**") {
		t.Fatalf("expected custom excludes preserved: %v", cfg.Backup.Excludes)
	}
	if !reflect.DeepEqual(cfg.Backup.Excludes, SortExcludes(cfg.Backup.Excludes)) {
		t.Fatalf("expected excludes sorted alphabetically: %v", cfg.Backup.Excludes)
	}

	// Second run must be a no-op.
	res2, err := ApplySuggestedExcludes(cfgPath, cfg, host)
	if err != nil {
		t.Fatalf("second ApplySuggestedExcludes failed: %v", err)
	}
	if res2.Changed || len(res2.Added) != 0 {
		t.Fatalf("expected no-op on second run, got %+v", res2)
	}
}
