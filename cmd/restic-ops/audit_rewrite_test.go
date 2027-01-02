package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/ops"
)

func TestRewriteInitConfigCLI(t *testing.T) {
	t.Run("writes starter excludes to stdout", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := run([]string{"rewrite", "init-config", "--template", "windows", "--host", "winbox"}, nil, &out, &errBuf)
		if code != 0 {
			t.Fatalf("code = %d, stderr = %s", code, errBuf.String())
		}
		got := out.String()
		if !strings.Contains(got, "exclude_case_insensitive = true") {
			t.Fatalf("expected case-insensitive flag for windows template:\n%s", got)
		}
		if !strings.Contains(got, `[hosts."winbox"]`) {
			t.Fatalf("expected [hosts.\"winbox\"] section:\n%s", got)
		}
	})

	t.Run("writes file exclusively and round-trips through LoadRewriteConfig", func(t *testing.T) {
		dir := t.TempDir()
		outPath := filepath.Join(dir, "rewrite.toml")
		var out, errBuf bytes.Buffer
		code := run([]string{"rewrite", "init-config", "--template", "server", "--host", "nas", "--output", outPath}, nil, &out, &errBuf)
		if code != 0 {
			t.Fatalf("code = %d, stderr = %s", code, errBuf.String())
		}
		loaded, err := config.LoadRewriteConfig(outPath)
		if err != nil {
			t.Fatalf("LoadRewriteConfig(%q) failed: %v", outPath, err)
		}
		rules, err := loaded.ResolveHostRules("nas")
		if err != nil {
			t.Fatalf("ResolveHostRules failed: %v", err)
		}
		if len(rules.Excludes) == 0 {
			t.Fatalf("expected starter excludes to be populated")
		}

		// Second write to same path must fail.
		out.Reset()
		errBuf.Reset()
		code = run([]string{"rewrite", "init-config", "--output", outPath}, nil, &out, &errBuf)
		if code != 1 || !strings.Contains(errBuf.String(), "already exists") {
			t.Fatalf("second write code=%d stderr=%q, want code=1 already exists", code, errBuf.String())
		}
	})

	t.Run("rejects output dash", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := run([]string{"rewrite", "init-config", "--output", "-"}, nil, &out, &errBuf)
		if code != 2 {
			t.Fatalf("code = %d, want 2 (stderr=%s)", code, errBuf.String())
		}
	})
}

func TestAuditAndRewriteFlagValidation(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantCode int
	}{
		{name: "audit unknown action", args: []string{"audit", "bogus"}, wantCode: 2},
		{name: "audit usage depth without by-dir", args: []string{"audit", "usage", "--depth", "3"}, wantCode: 2},
		{name: "audit usage top without by-dir", args: []string{"audit", "usage", "--top", "10"}, wantCode: 2},
		{name: "audit usage all-snapshots without by-dir", args: []string{"audit", "usage", "--all-snapshots"}, wantCode: 2},
		{name: "audit usage invalid depth", args: []string{"audit", "usage", "--by-dir", "--depth", "0"}, wantCode: 2},
		{name: "audit large-files invalid min-size", args: []string{"audit", "large-files", "--min-size", "not-a-size"}, wantCode: 2},
		{name: "audit large-files negative top", args: []string{"audit", "large-files", "--top", "-1"}, wantCode: 2},
		{name: "rewrite missing host selector", args: []string{"rewrite", "--exclude", "/tmp/**"}, wantCode: 2},
		{name: "rewrite host and all-hosts", args: []string{"rewrite", "--host", "a", "--all-hosts"}, wantCode: 2},
		{name: "rewrite profile without use-config-excludes", args: []string{"rewrite", "--host", "a", "--profile", "nas"}, wantCode: 2},
		{name: "rewrite forget without apply", args: []string{"rewrite", "--host", "a", "--forget"}, wantCode: 2},
		{name: "rewrite prune without forget", args: []string{"rewrite", "--host", "a", "--apply", "--prune"}, wantCode: 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := run(tc.args, nil, &out, &errBuf)
			if code != tc.wantCode {
				t.Fatalf("run(%v) = %d, want %d (stderr=%s)", tc.args, code, tc.wantCode, errBuf.String())
			}
		})
	}
}

func TestValidateChecksRewriteConfigFile(t *testing.T) {
	dir := t.TempDir()
	badRewrite := filepath.Join(dir, "bad-rewrite.toml")
	if err := os.WriteFile(badRewrite, []byte("bogus_key = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pw := filepath.Join(dir, "pass")
	if err := os.WriteFile(pw, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Repository: config.RepositoryConfig{
			ResticBinary:             "/bin/sh",
			URI:                      "s3:https://example.invalid/repo",
			PasswordFile:             pw,
			AllowInsecureSecretPerms: true,
		},
		Maintenance: config.MaintenanceConfig{
			Rewrite: config.RewriteMaintenanceConfig{
				ConfigFile: badRewrite,
			},
		},
	}

	var out, errBuf bytes.Buffer
	code := runValidateForOS(cfg, "linux", &out, &errBuf)
	if code == 0 || !strings.Contains(errBuf.String(), "maintenance.rewrite.config_file") {
		t.Fatalf("runValidateForOS code=%d stderr=%q, want rewrite config error", code, errBuf.String())
	}
}

func TestValidateApplyExcludesStandaloneAndWithSuggest(t *testing.T) {
	dir := t.TempDir()
	pw := filepath.Join(dir, "pass")
	if err := os.WriteFile(pw, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.toml")
	raw := `[repository]
restic_binary = "/bin/sh"
uri = "local:/srv/repo"
password_file = "` + filepath.ToSlash(pw) + `"
allow_insecure_secret_perms = true

[backup]
targets = ["/etc"]
excludes = ["/z-custom/**", "/a-custom/**"]
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	// Standalone --apply-excludes updates and sorts without printing other suggestions.
	var out, errBuf bytes.Buffer
	code := run([]string{"--config", cfgPath, "validate", "--apply-excludes"}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("validate --apply-excludes code=%d stderr=%q", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Updated ") || strings.Contains(out.String(), "Suggestions (") {
		t.Fatalf("unexpected standalone --apply-excludes stdout:\n%s", out.String())
	}

	// Combined --suggest --apply-excludes reports up to date and prints remaining non-exclude suggestions.
	out.Reset()
	errBuf.Reset()
	code = run([]string{"--config", cfgPath, "validate", "--suggest", "--apply-excludes"}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("validate --suggest --apply-excludes code=%d stderr=%q", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "up to date and sorted") || strings.Contains(out.String(), "[exclude]") {
		t.Fatalf("unexpected combined stdout:\n%s", out.String())
	}
}

func TestFormatAuditTables(t *testing.T) {
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	usage := formatAuditUsageTable(&ops.AuditUsageReport{
		RepoTotalRawBytes:  5 * 1024 * 1024 * 1024,
		RepoTotalSnapshots: 12,
		DirDepth:           2,
		Hosts: []ops.HostUsageReport{
			{
				Hostname:           "workstation",
				SnapshotCount:      12,
				RawBytes:           5 * 1024 * 1024 * 1024,
				LatestRestoreBytes: 8 * 1024 * 1024 * 1024,
				LatestSnapshotID:   "abcd1234",
				OldestSnapshotTime: ts,
				NewestSnapshotTime: ts,
			},
		},
		Directories: []ops.DirUsageEntry{
			{Hostname: "workstation", Directory: "/home/alice", Bytes: 4 * 1024 * 1024 * 1024, FileCount: 250},
		},
	})
	if !strings.Contains(usage, "workstation") || !strings.Contains(usage, "/home/alice") || !strings.Contains(usage, "5.00 GiB") {
		t.Fatalf("unexpected usage table:\n%s", usage)
	}

	large := formatAuditLargeFilesTable(&ops.AuditLargeFilesReport{
		MinSizeBytes:     1024 * 1024 * 1024,
		SnapshotsScanned: 2,
		TotalMatches:     1,
		Files: []ops.LargeFileEntry{
			{
				Hostname:         "workstation",
				Path:             "/vms/disk.qcow2",
				Size:             2 * 1024 * 1024 * 1024,
				SnapshotCount:    2,
				NewestSnapshotID: "abcd1234",
			},
		},
	})
	if !strings.Contains(large, "/vms/disk.qcow2") || !strings.Contains(large, "2.00 GiB") {
		t.Fatalf("unexpected large-files table:\n%s", large)
	}
}
