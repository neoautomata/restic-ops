package config

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestLoadRewriteConfigAndResolveHostRules(t *testing.T) {
	dir := t.TempDir()
	hostsDir := filepath.Join(dir, "hosts.d")
	if err := os.MkdirAll(hostsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	globalExFile := filepath.Join(dir, "global.excludes")
	hostExFile := filepath.Join(dir, "host.excludes")
	dirExFile := filepath.Join(hostsDir, "dir.excludes")
	for _, p := range []string{globalExFile, hostExFile, dirExFile} {
		if err := os.WriteFile(p, []byte("*.tmp\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	extraHostCfg := filepath.Join(dir, "extra-alpha.toml")
	if err := os.WriteFile(extraHostCfg, []byte(`
excludes = ["/var/lib/extra/**"]
iexcludes = ["**/Temp/**"]
exclude_files = ["host.excludes"]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(hostsDir, "alpha.toml"), []byte(`
excludes = ["/srv/cache/**", "**/.cache/**"]
iexclude_files = ["dir.excludes"]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(hostsDir, "winbox.toml"), []byte(`
inherit_global = false
exclude_case_insensitive = true
excludes = ['C:\Temp\**']
exclude_files = ["dir.excludes"]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "rewrite.toml")
	if err := os.WriteFile(cfgPath, []byte(`
hosts_dir = "hosts.d"

[global]
excludes = ["**/.cache/**", "/tmp/**"]
exclude_files = ["global.excludes"]

[hosts.alpha]
config_file = "extra-alpha.toml"
excludes = ["/home/*/Downloads/**"]

[hosts.beta]
inherit_global = false
excludes = ["/opt/scratch/**"]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadRewriteConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadRewriteConfig failed: %v", err)
	}

	alphaRules, err := cfg.ResolveHostRules("alpha")
	if err != nil {
		t.Fatalf("ResolveHostRules(alpha) failed: %v", err)
	}
	wantAlphaExcludes := []string{"**/.cache/**", "/tmp/**", "/home/*/Downloads/**", "/var/lib/extra/**", "/srv/cache/**"}
	if !reflect.DeepEqual(alphaRules.Excludes, wantAlphaExcludes) {
		t.Fatalf("alpha Excludes = %v, want %v", alphaRules.Excludes, wantAlphaExcludes)
	}
	wantAlphaIExcludes := []string{"**/Temp/**"}
	if !reflect.DeepEqual(alphaRules.IExcludes, wantAlphaIExcludes) {
		t.Fatalf("alpha IExcludes = %v, want %v", alphaRules.IExcludes, wantAlphaIExcludes)
	}
	wantAlphaFiles := []string{globalExFile, hostExFile}
	if !reflect.DeepEqual(alphaRules.ExcludeFiles, wantAlphaFiles) {
		t.Fatalf("alpha ExcludeFiles = %v, want %v", alphaRules.ExcludeFiles, wantAlphaFiles)
	}
	wantAlphaIFiles := []string{dirExFile}
	if !reflect.DeepEqual(alphaRules.IExcludeFiles, wantAlphaIFiles) {
		t.Fatalf("alpha IExcludeFiles = %v, want %v", alphaRules.IExcludeFiles, wantAlphaIFiles)
	}

	betaRules, err := cfg.ResolveHostRules("beta")
	if err != nil {
		t.Fatalf("ResolveHostRules(beta) failed: %v", err)
	}
	if !reflect.DeepEqual(betaRules.Excludes, []string{"/opt/scratch/**"}) {
		t.Fatalf("beta Excludes = %v, want [/opt/scratch/**]", betaRules.Excludes)
	}
	if len(betaRules.ExcludeFiles) != 0 {
		t.Fatalf("beta ExcludeFiles = %v, want empty when inherit_global=false", betaRules.ExcludeFiles)
	}

	winRules, err := cfg.ResolveHostRules("winbox")
	if err != nil {
		t.Fatalf("ResolveHostRules(winbox) failed: %v", err)
	}
	if len(winRules.Excludes) != 0 || !reflect.DeepEqual(winRules.IExcludes, []string{`C:\Temp\**`}) {
		t.Fatalf("winbox rules = %+v, want case-insensitive excludes only", winRules)
	}
	if !reflect.DeepEqual(winRules.IExcludeFiles, []string{dirExFile}) {
		t.Fatalf("winbox IExcludeFiles = %v, want [%s]", winRules.IExcludeFiles, dirExFile)
	}

	unlistedRules, err := cfg.ResolveHostRules("gamma")
	if err != nil {
		t.Fatalf("ResolveHostRules(gamma) failed: %v", err)
	}
	if !reflect.DeepEqual(unlistedRules.Excludes, []string{"**/.cache/**", "/tmp/**"}) {
		t.Fatalf("gamma Excludes = %v, want global excludes", unlistedRules.Excludes)
	}
}

func TestLoadRewriteConfigErrors(t *testing.T) {
	dir := t.TempDir()

	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name:    "unknown key",
			content: "unknown_key = true\n",
			wantErr: "unknown configuration keys",
		},
		{
			name:    "empty exclude entry",
			content: "[global]\nexcludes = [\"  \"]\n",
			wantErr: "must not be empty",
		},
		{
			name:    "missing exclude file",
			content: "[global]\nexclude_files = [\"missing.txt\"]\n",
			wantErr: "global.exclude_files[0]",
		},
		{
			name:    "invalid host traversal",
			content: "[hosts.\"../evil\"]\nexcludes = [\"/tmp/**\"]\n",
			wantErr: "path traversal",
		},
		{
			name:    "missing hosts_dir",
			content: "hosts_dir = \"does-not-exist\"\n",
			wantErr: "hosts_dir",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".toml")
			if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadRewriteConfig(p)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("LoadRewriteConfig() err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestRenderStarterRewriteConfigRoundTrip(t *testing.T) {
	sampleTemplate := []byte(`
[backup]
exclude_case_insensitive = false
excludes = [
  "**/.cache/**",
  "/tmp/**",
]
`)
	dir := t.TempDir()
	hostsDir := filepath.Join(dir, "rewrite.d")
	if err := os.MkdirAll(hostsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	rendered, err := RenderStarterRewriteConfig("client", sampleTemplate, []string{"workstation", "nas"}, hostsDir)
	if err != nil {
		t.Fatalf("RenderStarterRewriteConfig failed: %v", err)
	}

	outPath := filepath.Join(dir, "rewrite.toml")
	if err := os.WriteFile(outPath, []byte(rendered), 0o600); err != nil {
		t.Fatal(err)
	}

	loaded, err := LoadRewriteConfig(outPath)
	if err != nil {
		t.Fatalf("LoadRewriteConfig on rendered starter failed: %v", err)
	}
	rules, err := loaded.ResolveHostRules("workstation")
	if err != nil {
		t.Fatalf("ResolveHostRules failed: %v", err)
	}
	want := []string{"**/.cache/**", "/tmp/**"}
	if !reflect.DeepEqual(rules.Excludes, want) {
		t.Fatalf("Excludes = %v, want %v", rules.Excludes, want)
	}
}

func TestResolveHostRulesUsesCachedHostFiles(t *testing.T) {
	dir := t.TempDir()
	hostsDir := filepath.Join(dir, "hosts.d")
	if err := os.MkdirAll(hostsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	extraHostCfg := filepath.Join(dir, "extra-alpha.toml")
	if err := os.WriteFile(extraHostCfg, []byte("excludes = [\"/var/lib/extra/**\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dirHostCfg := filepath.Join(hostsDir, "alpha.toml")
	if err := os.WriteFile(dirHostCfg, []byte("excludes = [\"/srv/cache/**\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "rewrite.toml")
	if err := os.WriteFile(cfgPath, []byte(`
hosts_dir = "hosts.d"

[global]
excludes = ["/tmp/**"]

[hosts.alpha]
config_file = "extra-alpha.toml"
excludes = ["/home/*/Downloads/**"]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadRewriteConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadRewriteConfig failed: %v", err)
	}

	// Mutate and remove the host files after loading to verify ResolveHostRules never re-reads disk.
	if err := os.WriteFile(extraHostCfg, []byte("excludes = [\"/tampered/**\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(dirHostCfg); err != nil {
		t.Fatal(err)
	}

	rules, err := cfg.ResolveHostRules("alpha")
	if err != nil {
		t.Fatalf("ResolveHostRules(alpha) failed: %v", err)
	}
	want := []string{"/tmp/**", "/home/*/Downloads/**", "/var/lib/extra/**", "/srv/cache/**"}
	if !reflect.DeepEqual(rules.Excludes, want) {
		t.Fatalf("alpha Excludes = %v, want %v", rules.Excludes, want)
	}
}

func TestLoadRewriteConfigHardeningUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because POSIX mode bits and Unix O_NOFOLLOW checks only run on Unix.
		t.Skip("unix permission and symlink checks do not apply on Windows")
	}

	t.Run("rejects symlink rewrite config", func(t *testing.T) {
		dir := t.TempDir()
		realCfg := filepath.Join(dir, "real.toml")
		if err := os.WriteFile(realCfg, []byte("[global]\nexcludes = [\"/tmp/**\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		linkCfg := filepath.Join(dir, "link.toml")
		if err := os.Symlink(realCfg, linkCfg); err != nil {
			t.Fatal(err)
		}
		_, err := LoadRewriteConfig(linkCfg)
		if err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("LoadRewriteConfig(symlink) err = %v, want symbolic link error", err)
		}
	})

	t.Run("rejects directory as rewrite config", func(t *testing.T) {
		dir := t.TempDir()
		_, err := LoadRewriteConfig(dir)
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("LoadRewriteConfig(dir) err = %v, want non-regular file error", err)
		}
	})

	t.Run("rejects world-writable rewrite config", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "rewrite.toml")
		if err := os.WriteFile(cfgPath, []byte("[global]\nexcludes = [\"/tmp/**\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(cfgPath, 0o666); err != nil {
			t.Fatal(err)
		}
		_, err := LoadRewriteConfig(cfgPath)
		if err == nil || !strings.Contains(err.Error(), "world-writable") {
			t.Fatalf("LoadRewriteConfig(world-writable) err = %v, want world-writable error", err)
		}
	})

	t.Run("rejects symlink hosts_dir", func(t *testing.T) {
		dir := t.TempDir()
		realHostsDir := filepath.Join(dir, "real.d")
		if err := os.MkdirAll(realHostsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		linkHostsDir := filepath.Join(dir, "hosts.d")
		if err := os.Symlink(realHostsDir, linkHostsDir); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(dir, "rewrite.toml")
		if err := os.WriteFile(cfgPath, []byte("hosts_dir = \"hosts.d\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadRewriteConfig(cfgPath)
		if err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("LoadRewriteConfig(symlink hosts_dir) err = %v, want symbolic link error", err)
		}
	})

	t.Run("rejects world-writable hosts_dir", func(t *testing.T) {
		dir := t.TempDir()
		hostsDir := filepath.Join(dir, "hosts.d")
		if err := os.MkdirAll(hostsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(hostsDir, 0o777); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(dir, "rewrite.toml")
		if err := os.WriteFile(cfgPath, []byte("hosts_dir = \"hosts.d\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadRewriteConfig(cfgPath)
		if err == nil || !strings.Contains(err.Error(), "world-writable") {
			t.Fatalf("LoadRewriteConfig(world-writable hosts_dir) err = %v, want world-writable error", err)
		}
	})

	t.Run("rejects symlink file inside hosts_dir", func(t *testing.T) {
		dir := t.TempDir()
		hostsDir := filepath.Join(dir, "hosts.d")
		if err := os.MkdirAll(hostsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dir, "outside.toml")
		if err := os.WriteFile(target, []byte("excludes = [\"/tmp/**\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(hostsDir, "alpha.toml")); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(dir, "rewrite.toml")
		if err := os.WriteFile(cfgPath, []byte("hosts_dir = \"hosts.d\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadRewriteConfig(cfgPath)
		if err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("LoadRewriteConfig(symlink in hosts_dir) err = %v, want symbolic link error", err)
		}
	})

	t.Run("rejects world-writable exclude_files entry", func(t *testing.T) {
		dir := t.TempDir()
		exFile := filepath.Join(dir, "ex.txt")
		if err := os.WriteFile(exFile, []byte("*.tmp\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(exFile, 0o666); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(dir, "rewrite.toml")
		if err := os.WriteFile(cfgPath, []byte("[global]\nexclude_files = [\"ex.txt\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadRewriteConfig(cfgPath)
		if err == nil || !strings.Contains(err.Error(), "world-writable") {
			t.Fatalf("LoadRewriteConfig(world-writable exclude_files) err = %v, want world-writable error", err)
		}
	})
}

func TestConfigValidateMaintenanceRewriteConfigFile(t *testing.T) {
	baseTOML := `
[repository]
uri = "s3:https://example.invalid/bucket"
password_file = "/etc/restic/password"
`
	t.Run("rejects whitespace-only config_file", func(t *testing.T) {
		raw := baseTOML + "\n[maintenance.rewrite]\nconfig_file = \"   \"\n"
		_, err := Parse([]byte(raw), "linux")
		if err == nil || !strings.Contains(err.Error(), "maintenance.rewrite.config_file must not be whitespace-only") {
			t.Fatalf("Parse() err = %v, want whitespace-only error", err)
		}
	})

	t.Run("rejects null byte config_file", func(t *testing.T) {
		cfg, err := Parse([]byte(baseTOML), "linux")
		if err != nil {
			t.Fatalf("Parse(base) failed: %v", err)
		}
		cfg.Maintenance.Rewrite.ConfigFile = "/etc/restic/\x00rewrite.toml"
		err = cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), "maintenance.rewrite.config_file contains a null byte") {
			t.Fatalf("Validate() err = %v, want null byte error", err)
		}
	})
}
