//go:build !windows

package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/neoautomata/restic-ops/internal/selfupdate"
)

func locateInstallSh(t *testing.T) (scriptPath, repoRoot string) {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("..", "..", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("install.sh not found at %q: %v", abs, err)
	}
	return abs, filepath.Dir(abs)
}

func runBash(t *testing.T, script string, env []string, args ...string) (int, string, string) {
	t.Helper()
	cmdArgs := append([]string{"-euo", "pipefail", "-c", script, "_"}, args...)
	cmd := exec.Command("bash", cmdArgs...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return 0, stdout.String(), stderr.String()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), stdout.String(), stderr.String()
	}
	t.Fatalf("bash execution failed: %v", err)
	return -1, "", ""
}

func TestInstallShValidatePathArgAndTrailingSlash(t *testing.T) {
	installSh, _ := locateInstallSh(t)

	invalidPaths := []struct {
		name string
		val  string
	}{
		{name: "empty", val: ""},
		{name: "relative", val: "usr/local/bin"},
		{name: "root", val: "/"},
		{name: "multi slash root", val: "///"},
		{name: "space", val: "/opt/my dir"},
		{name: "tab", val: "/opt/a\tb"},
		{name: "newline", val: "/opt/a\nb"},
		{name: "percent", val: "/opt/a%b"},
		{name: "dollar", val: "/opt/$HOME"},
		{name: "single quote", val: "/opt/a'b"},
		{name: "double quote", val: `/opt/a"b`},
		{name: "backslash", val: `/opt/a\b`},
		{name: "dot segment", val: "/opt/./bin"},
		{name: "dotdot segment", val: "/opt/../bin"},
		{name: "trailing dotdot", val: "/opt/bin/.."},
	}

	for _, tc := range invalidPaths {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			code, _, errOut := runBash(t, `source "$1"; validate_path_arg --prefix "$2"`, nil, installSh, tc.val)
			if code != 2 {
				t.Fatalf("validate_path_arg(%q) returned code=%d, want 2 (stderr=%q)", tc.val, code, errOut)
			}
		})
	}

	validCases := []struct {
		in   string
		want string
	}{
		{in: "/usr/local/bin", want: "/usr/local/bin"},
		{in: "/opt/restic-ops/", want: "/opt/restic-ops"},
		{in: "/etc/restic///", want: "/etc/restic"},
	}
	for _, tc := range validCases {
		t.Run("accept_"+tc.in, func(t *testing.T) {
			code, out, errOut := runBash(t, `source "$1"; validate_path_arg --prefix "$2"; strip_trailing_slash "$2"`, nil, installSh, tc.in)
			if code != 0 || out != tc.want {
				t.Fatalf("validate/strip(%q) = code %d out %q (stderr=%q), want code 0 out %q", tc.in, code, out, errOut, tc.want)
			}
		})
	}
}

func TestInstallShCLIOptionParsing(t *testing.T) {
	installSh, _ := locateInstallSh(t)

	for _, helpFlag := range []string{"--help", "-h"} {
		code, out, errOut := runBash(t, `bash "$1" "$2"`, nil, installSh, helpFlag)
		if code != 0 || !strings.Contains(out, "Usage: ./install.sh") {
			t.Fatalf("%s failed: code=%d out=%q err=%q", helpFlag, code, out, errOut)
		}
	}

	emptyCfgDir := t.TempDir()

	rejectCases := []struct {
		name string
		args []string
	}{
		{name: "missing systemd mode", args: []string{"--config-dir", emptyCfgDir}},
		{name: "missing systemd mode with other flag", args: []string{"--config-dir", emptyCfgDir, "--skip-build"}},
		{name: "unknown option", args: []string{"--no-systemd", "--bogus"}},
		{name: "missing prefix value", args: []string{"--no-systemd", "--prefix"}},
		{name: "option-like prefix value", args: []string{"--no-systemd", "--prefix", "--skip-build"}},
		{name: "missing config-dir value", args: []string{"--no-systemd", "--config-dir"}},
		{name: "missing bash-completion-dir value", args: []string{"--no-systemd", "--bash-completion-dir"}},
		{name: "missing template value", args: []string{"--no-systemd", "--template"}},
		{name: "duplicate prefix", args: []string{"--no-systemd", "--prefix", "/opt/a", "--prefix", "/opt/b"}},
		{name: "duplicate config-dir", args: []string{"--no-systemd", "--config-dir", "/etc/a", "--config-dir", "/etc/b"}},
		{name: "duplicate bash-completion-dir", args: []string{"--no-systemd", "--bash-completion-dir", "/etc/a", "--bash-completion-dir", "/etc/b"}},
		{name: "invalid bash-completion-dir relative", args: []string{"--no-systemd", "--bash-completion-dir", "relative/dir"}},
		{name: "duplicate template", args: []string{"--no-systemd", "--template", "client", "--template", "server"}},
		{name: "systemd client and server conflict", args: []string{"--systemd-client", "--systemd-server"}},
		{name: "systemd client and no-systemd conflict", args: []string{"--systemd-client", "--no-systemd"}},
		{name: "systemd server and no-systemd conflict", args: []string{"--systemd-server", "--no-systemd"}},
		{name: "all three systemd flags conflict", args: []string{"--systemd-client", "--systemd-server", "--no-systemd"}},
		{name: "windows template on Linux", args: []string{"--no-systemd", "--template", "windows"}},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			allArgs := append([]string{installSh}, tc.args...)
			code, _, errOut := runBash(t, `bash "$@"`, nil, allArgs...)
			if code != 2 {
				t.Fatalf("args %v returned code=%d, want 2 (stderr=%q)", tc.args, code, errOut)
			}
		})
	}

	validSystemdCases := []struct {
		name string
		flag string
		want string
	}{
		{name: "systemd client", flag: "--systemd-client", want: "client"},
		{name: "systemd server", flag: "--systemd-server", want: "server"},
		{name: "no systemd", flag: "--no-systemd", want: "none"},
	}
	for _, tc := range validSystemdCases {
		t.Run("accept_"+tc.name, func(t *testing.T) {
			code, out, errOut := runBash(t, `source "$1"; parse_args "$2"; printf '%s' "${INSTALL_SYSTEMD}"`, nil, installSh, tc.flag)
			if code != 0 || out != tc.want {
				t.Fatalf("parse_args %s = code %d INSTALL_SYSTEMD=%q, want code 0 %q (stderr=%q)", tc.flag, code, out, tc.want, errOut)
			}
		})
	}

	t.Run("defaults systemd mode from self-update.toml when omitted", func(t *testing.T) {
		savedCases := []struct {
			name    string
			content string
			want    string
			wantErr int
		}{
			{name: "saved client", content: "repo_dir = \"/opt/repo\"\nsystemd = \"client\"\n", want: "client"},
			{name: "saved server", content: "repo_dir = \"/opt/repo\"\nsystemd = \"server\"\n", want: "server"},
			{name: "saved none", content: "repo_dir = \"/opt/repo\"\nsystemd = \"none\"\n", want: "none"},
			{name: "saved single-quoted", content: "repo_dir = '/opt/repo'\nsystemd = 'client'\n", want: "client"},
			{name: "saved empty", content: "repo_dir = \"/opt/repo\"\nsystemd = \"\"\n", wantErr: 2},
			{name: "missing systemd key", content: "repo_dir = \"/opt/repo\"\n", wantErr: 2},
			{name: "invalid systemd value", content: "repo_dir = \"/opt/repo\"\nsystemd = \"both\"\n", wantErr: 2},
		}
		for _, tc := range savedCases {
			t.Run(tc.name, func(t *testing.T) {
				cfgDir := t.TempDir()
				metaPath := filepath.Join(cfgDir, selfupdate.MetadataFileName)
				if err := os.WriteFile(metaPath, []byte(tc.content), 0o644); err != nil {
					t.Fatal(err)
				}
				code, out, errOut := runBash(t, `source "$1"; parse_args --config-dir "$2"; printf '%s:%s' "${INSTALL_SYSTEMD}" "${SYSTEMD_FROM_SELF_UPDATE}"`, nil, installSh, cfgDir)
				if tc.wantErr != 0 {
					if code != tc.wantErr {
						t.Fatalf("parse_args with %s = code %d, want %d (stderr=%q)", tc.name, code, tc.wantErr, errOut)
					}
					return
				}
				wantOut := tc.want + ":1"
				if code != 0 || out != wantOut {
					t.Fatalf("parse_args with %s = code %d out=%q, want code 0 %q (stderr=%q)", tc.name, code, out, wantOut, errOut)
				}
			})
		}

		t.Run("explicit flag overrides saved mode", func(t *testing.T) {
			cfgDir := t.TempDir()
			metaPath := filepath.Join(cfgDir, selfupdate.MetadataFileName)
			if err := os.WriteFile(metaPath, []byte("repo_dir = \"/opt/repo\"\nsystemd = \"client\"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			code, out, errOut := runBash(t, `source "$1"; parse_args --config-dir "$2" --systemd-server; printf '%s:%s' "${INSTALL_SYSTEMD}" "${SYSTEMD_FROM_SELF_UPDATE}"`, nil, installSh, cfgDir)
			if code != 0 || out != "server:0" {
				t.Fatalf("override = code %d out=%q, want code 0 server:0 (stderr=%q)", code, out, errOut)
			}
		})

		t.Run("rejects symlink self-update.toml", func(t *testing.T) {
			cfgDir := t.TempDir()
			target := filepath.Join(cfgDir, "real.toml")
			if err := os.WriteFile(target, []byte("repo_dir = \"/opt/repo\"\nsystemd = \"client\"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(cfgDir, selfupdate.MetadataFileName)); err != nil {
				t.Fatal(err)
			}
			code, _, errOut := runBash(t, `source "$1"; parse_args --config-dir "$2"`, nil, installSh, cfgDir)
			if code != 1 {
				t.Fatalf("symlink self-update.toml = code %d, want 1 (stderr=%q)", code, errOut)
			}
		})
	})
}

func TestInstallShCheckGoVersion(t *testing.T) {
	installSh, _ := locateInstallSh(t)
	dir := t.TempDir()
	goMod := filepath.Join(dir, "go.mod")
	if err := os.WriteFile(goMod, []byte("module example.com/test\n\ngo 1.27.4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	emptyGoMod := filepath.Join(dir, "empty.mod")
	if err := os.WriteFile(emptyGoMod, []byte("module example.com/test\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		modPath  string
		goVer    string
		wantCode int
	}{
		{name: "exact match", modPath: goMod, goVer: "go1.27.4", wantCode: 0},
		{name: "higher patch", modPath: goMod, goVer: "go1.27.5", wantCode: 0},
		{name: "higher minor", modPath: goMod, goVer: "go1.28.0", wantCode: 0},
		{name: "higher major", modPath: goMod, goVer: "go2.0.0", wantCode: 0},
		{name: "lower minor", modPath: goMod, goVer: "go1.26.9", wantCode: 1},
		{name: "lower patch", modPath: goMod, goVer: "go1.27.3", wantCode: 1},
		{name: "prerelease of exact version", modPath: goMod, goVer: "go1.27.4rc1", wantCode: 1},
		{name: "unparseable version", modPath: goMod, goVer: "not-go", wantCode: 1},
		{name: "missing directive", modPath: emptyGoMod, goVer: "go1.27.4", wantCode: 1},
		{name: "missing go.mod", modPath: filepath.Join(dir, "missing.mod"), goVer: "go1.27.4", wantCode: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, _, errOut := runBash(t, `source "$1"; check_go_version "$2" "$3"`, nil, installSh, tc.modPath, tc.goVer)
			if code != tc.wantCode {
				t.Fatalf("check_go_version(%q, %q) = code %d, want %d (stderr=%q)", tc.modPath, tc.goVer, code, tc.wantCode, errOut)
			}
		})
	}
}

func TestInstallShResolveBuildVersion(t *testing.T) {
	installSh, _ := locateInstallSh(t)

	t.Run("explicit override takes precedence", func(t *testing.T) {
		code, out, errOut := runBash(t, `source "$1"; resolve_build_version "2026.12.20_1324-custom" "$2" "2026.01.01_0000"`, nil, installSh, t.TempDir())
		if code != 0 || out != "2026.12.20_1324-custom" {
			t.Fatalf("resolve_build_version explicit = code %d out=%q err=%q", code, out, errOut)
		}
	})

	t.Run("non-git directory formats YYYY.MM.DD_HHMM", func(t *testing.T) {
		code, out, errOut := runBash(t, `source "$1"; resolve_build_version "" "$2" "2026.12.20_1324"`, nil, installSh, t.TempDir())
		if code != 0 || out != "2026.12.20_1324" {
			t.Fatalf("resolve_build_version non-git = code %d out=%q err=%q", code, out, errOut)
		}
	})

	t.Run("git repository uses deterministic commit UTC timestamp and short hash", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			// Skip when git is absent from PATH because this subtest initializes a real repository.
			t.Skip("git is not installed in PATH")
		}
		repoDir := t.TempDir()
		setup := `
set -euo pipefail
git -C "$1" init -q
git -C "$1" config user.email "test@example.com"
git -C "$1" config user.name "Test"
printf 'hello\n' > "$1/file.txt"
git -C "$1" add file.txt
GIT_AUTHOR_DATE="2025-06-15T08:30:00Z" GIT_COMMITTER_DATE="2025-06-15T08:30:00Z" git -C "$1" commit -q -m "initial"
git -C "$1" rev-parse HEAD
`
		code, hashOut, errOut := runBash(t, setup, nil, repoDir)
		if code != 0 {
			t.Fatalf("git init/commit failed: code=%d err=%q", code, errOut)
		}
		wantHash := strings.ToLower(strings.TrimSpace(hashOut)[:7])
		// Pass a different fallback stamp to prove the Git commit timestamp takes precedence.
		code, out, errOut := runBash(t, `source "$1"; resolve_build_version "" "$2" "2026.12.20_1324"`, nil, installSh, repoDir)
		want := "2025.06.15_0830-" + wantHash
		if code != 0 || out != want {
			t.Fatalf("resolve_build_version git = code %d out=%q, want %q (err=%q)", code, out, want, errOut)
		}
	})

	t.Run("parse_args validates --version", func(t *testing.T) {
		cases := []struct {
			name     string
			args     string
			wantCode int
		}{
			{name: "valid version", args: `--no-systemd --version 2026.12.20_1324-abc1234`, wantCode: 0},
			{name: "duplicate version", args: `--no-systemd --version 1.0 --version 2.0`, wantCode: 2},
			{name: "invalid whitespace", args: `--no-systemd --version "1.0 bad"`, wantCode: 2},
			{name: "missing value", args: `--no-systemd --version`, wantCode: 2},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				code, _, errOut := runBash(t, `source "$1"; parse_args `+tc.args, nil, installSh)
				if code != tc.wantCode {
					t.Fatalf("parse_args %s = code %d, want %d (err=%q)", tc.args, code, tc.wantCode, errOut)
				}
			})
		}
	})
}

func TestInstallShDestinationSafetyChecks(t *testing.T) {
	installSh, _ := locateInstallSh(t)
	dir := t.TempDir()

	realDir := filepath.Join(dir, "real-dir")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realFile := filepath.Join(realDir, "file.txt")
	if err := os.WriteFile(realFile, []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	symDir := filepath.Join(dir, "sym-dir")
	if err := os.Symlink(realDir, symDir); err != nil {
		t.Fatal(err)
	}
	symFile := filepath.Join(realDir, "sym-file")
	if err := os.Symlink(realFile, symFile); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(realDir, "dangling")
	if err := os.Symlink(filepath.Join(realDir, "missing"), dangling); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		fn       string
		target   string
		wantCode int
	}{
		{name: "valid file ancestor", fn: "reject_symlink_ancestors", target: filepath.Join(realDir, "new.txt"), wantCode: 0},
		{name: "symlink ancestor", fn: "reject_symlink_ancestors", target: filepath.Join(symDir, "sub", "file.txt"), wantCode: 1},
		{name: "valid file dest existing", fn: "reject_unsafe_file_dest", target: realFile, wantCode: 0},
		{name: "valid file dest new", fn: "reject_unsafe_file_dest", target: filepath.Join(realDir, "new.txt"), wantCode: 0},
		{name: "file dest is symlink", fn: "reject_unsafe_file_dest", target: symFile, wantCode: 1},
		{name: "file dest is dangling symlink", fn: "reject_unsafe_file_dest", target: dangling, wantCode: 1},
		{name: "file dest is directory", fn: "reject_unsafe_file_dest", target: realDir, wantCode: 1},
		{name: "file dest under symlink ancestor", fn: "reject_unsafe_file_dest", target: filepath.Join(symDir, "new.txt"), wantCode: 1},
		{name: "valid dir dest existing", fn: "reject_unsafe_dir_dest", target: realDir, wantCode: 0},
		{name: "valid dir dest new", fn: "reject_unsafe_dir_dest", target: filepath.Join(realDir, "sub"), wantCode: 0},
		{name: "dir dest is symlink", fn: "reject_unsafe_dir_dest", target: symDir, wantCode: 1},
		{name: "dir dest is file", fn: "reject_unsafe_dir_dest", target: realFile, wantCode: 1},
		{name: "dir dest under symlink ancestor", fn: "reject_unsafe_dir_dest", target: filepath.Join(symDir, "sub"), wantCode: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, _, errOut := runBash(t, `source "$1"; "$2" "$3"`, nil, installSh, tc.fn, tc.target)
			if code != tc.wantCode {
				t.Fatalf("%s(%q) = code %d, want %d (stderr=%q)", tc.fn, tc.target, code, tc.wantCode, errOut)
			}
		})
	}
}

func TestInstallShAtomicInstallFile(t *testing.T) {
	installSh, _ := locateInstallSh(t)
	dir := t.TempDir()

	src1 := filepath.Join(dir, "src1")
	src2 := filepath.Join(dir, "src2")
	if err := os.WriteFile(src1, []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src2, []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(dir, "restic-ops")
	if code, _, errOut := runBash(t, `source "$1"; atomic_install_file "$2" "$3" 0755`, nil, installSh, src1, dst); code != 0 {
		t.Fatalf("initial atomic_install_file failed: code=%d err=%q", code, errOut)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %o, want 0755", info.Mode().Perm())
	}

	// Replace atomically with different content and mode 0644.
	if code, _, errOut := runBash(t, `source "$1"; atomic_install_file "$2" "$3" 0644`, nil, installSh, src2, dst); code != 0 {
		t.Fatalf("replace atomic_install_file failed: code=%d err=%q", code, errOut)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "v2\n" {
		t.Fatalf("content = %q, want %q", string(got), "v2\n")
	}
	info, err = os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("replaced mode = %o, want 0644", info.Mode().Perm())
	}

	// Ensure zero .tmp.* artifacts remain.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp.") {
			t.Fatalf("leftover temp file found: %q", e.Name())
		}
	}

	// Reject symlink and directory destinations.
	symDst := filepath.Join(dir, "sym-dst")
	if err := os.Symlink(dst, symDst); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runBash(t, `source "$1"; atomic_install_file "$2" "$3" 0644`, nil, installSh, src1, symDst); code != 1 {
		t.Fatalf("expected symlink dest rejection with code 1, got %d", code)
	}
	subDir := filepath.Join(dir, "sub-dir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runBash(t, `source "$1"; atomic_install_file "$2" "$3" 0644`, nil, installSh, src1, subDir); code != 1 {
		t.Fatalf("expected directory dest rejection with code 1, got %d", code)
	}
}

func TestInstallShEnsureSecretFile(t *testing.T) {
	installSh, _ := locateInstallSh(t)
	dir := t.TempDir()

	secPath := filepath.Join(dir, "repo_pass")
	if code, _, errOut := runBash(t, `source "$1"; ensure_secret_file "$2"`, nil, installSh, secPath); code != 0 {
		t.Fatalf("create secret failed: code=%d err=%q", code, errOut)
	}
	info, err := os.Stat(secPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || info.Size() != 0 {
		t.Fatalf("created secret mode=%o size=%d, want 0600 and 0", info.Mode().Perm(), info.Size())
	}

	// Populate secret with loose permissions. Rerun must preserve content and restore mode 0600.
	if err := os.WriteFile(secPath, []byte("top-secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(secPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runBash(t, `source "$1"; ensure_secret_file "$2"`, nil, installSh, secPath); code != 0 {
		t.Fatalf("rerun ensure_secret_file failed: code=%d err=%q", code, errOut)
	}
	got, err := os.ReadFile(secPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "top-secret\n" {
		t.Fatalf("secret content changed to %q", string(got))
	}
	info, err = os.Stat(secPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("restored secret mode = %o, want 0600", info.Mode().Perm())
	}

	// Reject symlink and directory.
	symSec := filepath.Join(dir, "sym_sec")
	if err := os.Symlink(secPath, symSec); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runBash(t, `source "$1"; ensure_secret_file "$2"`, nil, installSh, symSec); code != 1 {
		t.Fatalf("expected symlink secret rejection with code 1, got %d", code)
	}
	dirSec := filepath.Join(dir, "dir_sec")
	if err := os.MkdirAll(dirSec, 0o700); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runBash(t, `source "$1"; ensure_secret_file "$2"`, nil, installSh, dirSec); code != 1 {
		t.Fatalf("expected directory secret rejection with code 1, got %d", code)
	}
}

func TestInstallShRenderSystemdUnits(t *testing.T) {
	installSh, repoRoot := locateInstallSh(t)
	srcDir := filepath.Join(repoRoot, "examples", "systemd")
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatalf("no systemd units found in %q", srcDir)
	}

	outDir := t.TempDir()
	customPrefix := "/opt/restic-bin"
	customCfgDir := "/srv/restic-cfg"
	wantExecPrefix := "ExecStart=" + customPrefix + "/restic-ops --config " + customCfgDir + "/config.toml"

	serviceCount := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		src := filepath.Join(srcDir, entry.Name())
		dst := filepath.Join(outDir, entry.Name())
		script := `
source "$1"
setup_traps
PREFIX="$2"
CONFIG_DIR="$3"
CONFIG_FILE="${CONFIG_DIR}/config.toml"
render_systemd_unit "$4" "$5"
`
		code, _, errOut := runBash(t, script, nil, installSh, customPrefix, customCfgDir, src, dst)
		if code != 0 {
			t.Fatalf("render_systemd_unit(%s) failed: code=%d err=%q", entry.Name(), code, errOut)
		}
		info, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("%s mode = %o, want 0644", entry.Name(), info.Mode().Perm())
		}
		rendered, err := os.ReadFile(dst)
		if err != nil {
			t.Fatal(err)
		}
		text := string(rendered)
		if strings.HasSuffix(entry.Name(), ".service") {
			serviceCount++
			if !strings.Contains(text, wantExecPrefix) {
				t.Errorf("%s missing %q:\n%s", entry.Name(), wantExecPrefix, text)
			}
			if strings.Contains(text, "/usr/local/bin/restic-ops") || strings.Contains(text, "/etc/restic/config.toml") {
				t.Errorf("%s still contains default path:\n%s", entry.Name(), text)
			}
		}
	}
	if serviceCount < 5 {
		t.Fatalf("expected at least 5 rendered .service units, got %d", serviceCount)
	}
}

func TestInstallShReconcilesSystemdUnits(t *testing.T) {
	installSh, _ := locateInstallSh(t)
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	cfgDir := filepath.Join(tmp, "etc")
	unitDir := filepath.Join(tmp, "systemd")
	logFile := filepath.Join(tmp, "systemctl.log")
	nasFlagFile := filepath.Join(tmp, "has-nas")

	for _, d := range []string{binDir, cfgDir, unitDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Fake systemctl logs every invocation.
	fakeSystemctl := filepath.Join(binDir, "systemctl")
	if err := os.WriteFile(fakeSystemctl, []byte("#!/usr/bin/env bash\nprintf '%s\\n' \"$*\" >> \""+logFile+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Fake restic-ops supports validate and inspect --profile nas.
	fakeResticOps := filepath.Join(binDir, "restic-ops")
	fakeResticOpsScript := `#!/usr/bin/env bash
for arg in "$@"; do
  if [[ "${arg}" == "validate" ]]; then
    exit 0
  fi
  if [[ "${arg}" == "nas" ]]; then
    if [[ -f "` + nasFlagFile + `" ]]; then
      exit 0
    fi
    echo "ERROR: unknown backup profile \"nas\"" >&2
    exit 1
  fi
done
exit 0
`
	if err := os.WriteFile(fakeResticOps, []byte(fakeResticOpsScript), 0o755); err != nil {
		t.Fatal(err)
	}

	runInstallUnits := func(mode string, withSystemctl bool) (int, string, string) {
		t.Helper()
		_ = os.Remove(logFile)
		pathEnv := binDir + ":" + os.Getenv("PATH")
		if !withSystemctl {
			// Build a PATH that has standard utilities (awk, cp, mv, rm, mktemp) but not fakeSystemctl.
			noSysBin := filepath.Join(tmp, "no-sys-bin")
			_ = os.MkdirAll(noSysBin, 0o755)
			for _, tool := range []string{"awk", "basename", "chmod", "cp", "dirname", "id", "mktemp", "mv", "rm"} {
				if p, err := exec.LookPath(tool); err == nil {
					_ = os.Symlink(p, filepath.Join(noSysBin, tool))
				}
			}
			pathEnv = noSysBin
		}
		script := `
source "$1"
setup_traps
PREFIX="$2"
CONFIG_DIR="$3"
CONFIG_FILE="${CONFIG_DIR}/config.toml"
install_systemd_units "$4" "$5"
`
		return runBash(t, script, []string{"PATH=" + pathEnv}, installSh, binDir, cfgDir, mode, unitDir)
	}

	listUnitFiles := func() map[string]bool {
		t.Helper()
		entries, err := os.ReadDir(unitDir)
		if err != nil {
			t.Fatal(err)
		}
		got := make(map[string]bool, len(entries))
		for _, e := range entries {
			got[e.Name()] = true
		}
		return got
	}

	readLog := func() string {
		data, err := os.ReadFile(logFile)
		if err != nil {
			return ""
		}
		return string(data)
	}

	// Preserve a user drop-in directory across all transitions.
	dropInDir := filepath.Join(unitDir, "restic-ops-unlock-stale.service.d")
	if err := os.MkdirAll(dropInDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dropInFile := filepath.Join(dropInDir, "override.conf")
	if err := os.WriteFile(dropInFile, []byte("[Service]\nProtectHome=false\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Install client mode.
	if code, _, errOut := runInstallUnits("client", true); code != 0 {
		t.Fatalf("client install failed: code=%d err=%q", code, errOut)
	}
	units := listUnitFiles()
	if !units["restic-ops-backup.service"] || !units["restic-ops-backup.timer"] {
		t.Fatalf("expected client units, got %v", units)
	}

	// 2. Switch client -> server (with nas profile).
	if err := os.WriteFile(nasFlagFile, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := runInstallUnits("server", true); code != 0 {
		t.Fatalf("client->server failed: code=%d out=%q err=%q", code, out, errOut)
	}
	units = listUnitFiles()
	if units["restic-ops-backup.service"] || units["restic-ops-backup.timer"] {
		t.Fatalf("client units were not removed on switch to server: %v", units)
	}
	if !units["restic-ops-daily.timer"] || !units["restic-ops-backup-nas.timer"] {
		t.Fatalf("expected server + nas units, got %v", units)
	}
	if log := readLog(); !strings.Contains(log, "disable --now restic-ops-backup.timer") || !strings.Contains(log, "daemon-reload") {
		t.Fatalf("expected disable --now for client timer and daemon-reload, got:\n%s", log)
	}

	// 3. Re-run server after removing nas profile: nas timer must be removed.
	if err := os.Remove(nasFlagFile); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runInstallUnits("server", true); code != 0 {
		t.Fatalf("server without nas failed: code=%d err=%q", code, errOut)
	}
	units = listUnitFiles()
	if units["restic-ops-backup-nas.timer"] {
		t.Fatalf("restic-ops-backup-nas.timer was not removed when nas profile disappeared: %v", units)
	}
	if log := readLog(); !strings.Contains(log, "disable --now restic-ops-backup-nas.timer") {
		t.Fatalf("expected disable --now for nas timer, got:\n%s", log)
	}

	// 4. Switch server -> client: all server units must be removed.
	if code, _, errOut := runInstallUnits("client", true); code != 0 {
		t.Fatalf("server->client failed: code=%d err=%q", code, errOut)
	}
	units = listUnitFiles()
	for _, obsolete := range []string{
		"restic-ops-backup@.service",
		"restic-ops-daily.service",
		"restic-ops-daily.timer",
		"restic-ops-export-metrics.service",
		"restic-ops-export-metrics.timer",
		"restic-ops-unlock-stale.service",
		"restic-ops-unlock-stale.timer",
	} {
		if units[obsolete] {
			t.Fatalf("obsolete server unit %s remained after switching to client", obsolete)
		}
	}
	if !units["restic-ops-backup.service"] || !units["restic-ops-backup.timer"] {
		t.Fatalf("expected client units after switch, got %v", units)
	}

	// 5. Switch client -> none: all managed units must be removed, drop-in preserved.
	if code, _, errOut := runInstallUnits("none", true); code != 0 {
		t.Fatalf("client->none failed: code=%d err=%q", code, errOut)
	}
	units = listUnitFiles()
	if units["restic-ops-backup.service"] || units["restic-ops-backup.timer"] {
		t.Fatalf("client units were not removed on --no-systemd: %v", units)
	}
	if _, err := os.Stat(dropInFile); err != nil {
		t.Fatalf("user drop-in file was not preserved: %v", err)
	}
	if log := readLog(); !strings.Contains(log, "disable --now restic-ops-backup.timer") || !strings.Contains(log, "daemon-reload") {
		t.Fatalf("expected disable --now and daemon-reload on --no-systemd, got:\n%s", log)
	}

	// 6. Mode none with no existing units succeeds without systemctl in PATH.
	if code, _, errOut := runInstallUnits("none", false); code != 0 {
		t.Fatalf("none mode without systemctl failed: code=%d err=%q", code, errOut)
	}

	// 7. Reject symlinked obsolete unit file (fail closed).
	symUnit := filepath.Join(unitDir, "restic-ops-daily.timer")
	if err := os.Symlink(dropInFile, symUnit); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runInstallUnits("none", true); code != 1 {
		t.Fatalf("expected symlinked obsolete unit rejection with code 1, got %d", code)
	}
}

func TestInstallShCDPATHIsolation(t *testing.T) {
	installSh, repoRoot := locateInstallSh(t)
	code, out, errOut := runBash(
		t,
		`cd /tmp; source "$1"; printf '%s' "${SCRIPT_DIR}"`,
		[]string{"CDPATH=/tmp"},
		installSh,
	)
	if code != 0 {
		t.Fatalf("CDPATH isolation check failed: code=%d err=%q", code, errOut)
	}
	if out != repoRoot {
		t.Fatalf("SCRIPT_DIR = %q, want %q", out, repoRoot)
	}
}

func TestInstallShSignalTrapsCleanup(t *testing.T) {
	installSh, _ := locateInstallSh(t)

	cases := []struct {
		name     string
		sig      syscall.Signal
		wantCode int
	}{
		{name: "SIGINT", sig: syscall.SIGINT, wantCode: 130},
		{name: "SIGTERM", sig: syscall.SIGTERM, wantCode: 143},
		{name: "SIGHUP", sig: syscall.SIGHUP, wantCode: 129},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			readyFile := filepath.Join(dir, "ready.txt")
			inflightFile := filepath.Join(dir, "inflight.tmp.12345")

			script := `
source "$1"
setup_traps
ensure_staging_dir
touch "${STAGING_DIR}/artifact"
touch "$2"
INFLIGHT_TMP_FILE="$2"
printf '%s\n' "${STAGING_DIR}" > "$3"
sleep 30 </dev/null >/dev/null 2>&1 &
wait "$!"
`
			var cmd *exec.Cmd
			if tc.sig == syscall.SIGHUP && exec.Command("env", "--default-signal=HUP", "true").Run() == nil {
				// Reset inherited SIG_IGN on SIGHUP so non-interactive bash can trap HUP.
				cmd = exec.Command("env", "--default-signal=HUP", "bash", "-euo", "pipefail", "-c", script, "_", installSh, inflightFile, readyFile)
			} else {
				cmd = exec.Command("bash", "-euo", "pipefail", "-c", "trap - HUP\n"+script, "_", installSh, inflightFile, readyFile)
			}
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatalf("start bash: %v", err)
			}
			defer func() {
				if cmd.Process != nil {
					// Process group may already have exited cleanly after handling the signal.
					_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				}
			}()

			stagingDir := waitForFile(t, readyFile, 5*time.Second)

			if err := cmd.Process.Signal(tc.sig); err != nil {
				t.Fatalf("send %s: %v", tc.name, err)
			}

			waitErr := cmd.Wait()
			var exitErr *exec.ExitError
			if !errors.As(waitErr, &exitErr) {
				t.Fatalf("expected ExitError after %s, got %v (stderr=%q)", tc.name, waitErr, stderr.String())
			}
			if exitErr.ExitCode() != tc.wantCode {
				t.Fatalf("exit code = %d, want %d (stderr=%q)", exitErr.ExitCode(), tc.wantCode, stderr.String())
			}

			if _, err := os.Stat(stagingDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("STAGING_DIR %q was not removed after %s (stat err=%v)", stagingDir, tc.name, err)
			}
			if _, err := os.Stat(inflightFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("INFLIGHT_TMP_FILE %q was not removed after %s (stat err=%v)", inflightFile, tc.name, err)
			}
		})
	}
}

func TestInstallShInstallBashCompletion(t *testing.T) {
	installSh, _ := locateInstallSh(t)
	dir := t.TempDir()

	fakeBin := filepath.Join(dir, "restic-ops")
	fakeScript := "#!/usr/bin/env bash\nprintf '# fake completion\\ncomplete -F _restic_ops restic-ops\\n'\n"
	if err := os.WriteFile(fakeBin, []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}

	compDir := filepath.Join(dir, "completions")
	script := `
source "$1"
setup_traps
BASH_COMPLETION_DIR="$2"
install_bash_completion "$3"
`
	if code, _, errOut := runBash(t, script, nil, installSh, compDir, fakeBin); code != 0 {
		t.Fatalf("install_bash_completion failed: code=%d err=%q", code, errOut)
	}

	dst := filepath.Join(compDir, "restic-ops")
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("completion file mode = %o, want 0644", info.Mode().Perm())
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "complete -F _restic_ops restic-ops") {
		t.Fatalf("unexpected completion file content: %q", string(got))
	}

	// Reject symlink destination.
	symDir := filepath.Join(dir, "sym-completions")
	if err := os.Symlink(compDir, symDir); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runBash(t, script, nil, installSh, symDir, fakeBin); code != 1 {
		t.Fatalf("expected symlink completion dir rejection with code 1, got %d", code)
	}
}

func TestInstallShSelfUpdateMetadata(t *testing.T) {
	installSh, _ := locateInstallSh(t)

	t.Run("detect_vcs_repo prefers jj over git and returns 1 for non-repo", func(t *testing.T) {
		nonRepo := t.TempDir()
		if code, _, _ := runBash(t, `source "$1"; detect_vcs_repo "$2"`, nil, installSh, nonRepo); code != 1 {
			t.Fatalf("non-repo detect_vcs_repo code = %d, want 1", code)
		}

		gitRepo := t.TempDir()
		if err := os.MkdirAll(filepath.Join(gitRepo, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if code, out, errOut := runBash(t, `source "$1"; detect_vcs_repo "$2"`, nil, installSh, gitRepo); code != 0 || out != "git" {
			t.Fatalf("git repo detect_vcs_repo = code %d out=%q err=%q", code, out, errOut)
		}

		colocatedRepo := t.TempDir()
		if err := os.MkdirAll(filepath.Join(colocatedRepo, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(colocatedRepo, ".jj"), 0o755); err != nil {
			t.Fatal(err)
		}
		if code, out, errOut := runBash(t, `source "$1"; detect_vcs_repo "$2"`, nil, installSh, colocatedRepo); code != 0 || out != "jj" {
			t.Fatalf("colocated repo detect_vcs_repo = code %d out=%q err=%q", code, out, errOut)
		}

		subDir := filepath.Join(colocatedRepo, "nested", "sub")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if code, out, errOut := runBash(t, `source "$1"; detect_vcs_repo "$2"`, nil, installSh, subDir); code != 0 || out != "jj" {
			t.Fatalf("nested subdir detect_vcs_repo = code %d out=%q err=%q", code, out, errOut)
		}
	})

	t.Run("writes parseable self-update.toml inside repo and skips non-repo", func(t *testing.T) {
		cfgDir := t.TempDir()
		repoDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(repoDir, ".jj"), 0o755); err != nil {
			t.Fatal(err)
		}

		script := `
source "$1"
setup_traps
PREFIX="/opt/bin"
CONFIG_DIR="$2"
BASH_COMPLETION_DIR="/usr/share/bash-completion/completions"
TEMPLATE="server"
INSTALL_SYSTEMD="server"
NO_SELF_UPDATE=0
install_self_update_metadata "$3"
`
		if code, out, errOut := runBash(t, script, nil, installSh, cfgDir, repoDir); code != 0 || !strings.Contains(out, "jj repo") {
			t.Fatalf("install_self_update_metadata failed: code=%d out=%q err=%q", code, out, errOut)
		}

		metaPath := filepath.Join(cfgDir, selfupdate.MetadataFileName)
		meta, err := selfupdate.LoadMetadata(metaPath)
		if err != nil {
			t.Fatalf("LoadMetadata failed: %v", err)
		}
		if meta.RepoDir != repoDir || meta.Prefix != "/opt/bin" || meta.ConfigDir != cfgDir || meta.Template != "server" || meta.Systemd != "server" {
			t.Fatalf("unexpected metadata: %+v", meta)
		}

		// Opt-out removes existing self-update.toml.
		disableScript := `
source "$1"
setup_traps
CONFIG_DIR="$2"
NO_SELF_UPDATE=1
install_self_update_metadata "$3"
`
		if code, _, errOut := runBash(t, disableScript, nil, installSh, cfgDir, repoDir); code != 0 {
			t.Fatalf("disable self-update failed: code=%d err=%q", code, errOut)
		}
		if _, err := os.Stat(metaPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected self-update.toml to be removed on --no-self-update, stat err=%v", err)
		}

		// Non-repo directory leaves self-update.toml absent.
		nonRepo := t.TempDir()
		if code, _, errOut := runBash(t, script, nil, installSh, cfgDir, nonRepo); code != 0 {
			t.Fatalf("non-repo install_self_update_metadata failed: code=%d err=%q", code, errOut)
		}
		if _, err := os.Stat(metaPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no self-update.toml for non-repo, stat err=%v", err)
		}
	})
}
