package completion

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
)

func TestBuildTemplateList(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want string
	}{
		{
			name: "nil input keeps auto",
			in:   nil,
			want: "auto",
		},
		{
			name: "sorts and deduplicates templates",
			in:   []string{"windows", "client", "auto", "server", "client", "  ", "proxmox", "services"},
			want: "auto client proxmox server services windows",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildTemplateList(tc.in); got != tc.want {
				t.Fatalf("buildTemplateList(%v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestBashScriptContainsExpectedRegistration(t *testing.T) {
	script := Bash([]string{"client", "proxmox", "server", "services", "windows"})
	if strings.Contains(script, "__INIT_CONFIG_TEMPLATES__") {
		t.Fatal("generated bash completion still contains template placeholder")
	}
	for _, want := range []string{
		"_restic_ops()",
		"complete -F _restic_ops restic-ops",
		"auto client proxmox server services windows",
		"completion",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("generated bash completion missing %q", want)
		}
	}
}

func TestBashCompletionBehavior(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash completion integration tests require Unix bash")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not found in PATH")
	}

	dir := t.TempDir()
	script := Bash([]string{"client", "proxmox", "server", "services", "windows"})
	compFile := filepath.Join(dir, "restic-ops.bash")
	if err := os.WriteFile(compFile, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}

	// Verify bash syntax check passes.
	if out, err := exec.Command("bash", "-n", compFile).CombinedOutput(); err != nil {
		t.Fatalf("bash -n failed: %v\n%s", err, out)
	}

	// Verify shellcheck passes when installed.
	if sc, err := exec.LookPath("shellcheck"); err == nil {
		if out, err := exec.Command(sc, "-s", "bash", compFile).CombinedOutput(); err != nil {
			t.Fatalf("shellcheck failed: %v\n%s", err, out)
		}
	}

	// Create a fake restic-ops binary that responds to __complete queries.
	fakeBin := filepath.Join(dir, "restic-ops")
	fakeScript := `#!/usr/bin/env bash
set -euo pipefail
cfg=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --config)
      cfg="$2"
      shift 2
      ;;
    __complete)
      shift
      break
      ;;
    *)
      shift
      ;;
  esac
done
kind="${1-}"
profile="${2-}"
case "${kind}" in
  profiles)
    if [[ "${cfg}" == "/custom/config.toml" ]]; then
      printf '%s\n' custom-prof
    else
      printf '%s\n' nas photos
    fi
    ;;
  mirrors)
    printf '%s\n' b2 s3-offsite
    ;;
  targets)
    if [[ "${profile}" == "nas" ]]; then
      printf '%s\n' "/mnt/nas/media" "/mnt/nas/my docs"
    else
      printf '%s\n' "/etc" "/var/lib/app"
    fi
    ;;
  hooks)
    if [[ "${profile}" == "nas" ]]; then
      printf '%s\n' nas-sync
    else
      printf '%s\n' proxmox sqlite-main
    fi
    ;;
  dropins)
    printf '%s\n' 10-app.toml 20-db.toml
    ;;
esac
`
	if err := os.WriteFile(fakeBin, []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Create sample files/dirs for path completion tests.
	sampleDir := filepath.Join(dir, "sampledir")
	if err := os.MkdirAll(sampleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sampleFile := filepath.Join(dir, "sample.toml")
	if err := os.WriteFile(sampleFile, []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	runComplete := func(t *testing.T, words []string, cword int) []string {
		t.Helper()
		var b strings.Builder
		b.WriteString("set -euo pipefail\n")
		b.WriteString("source \"$1\"\n")
		b.WriteString("shift\n")
		b.WriteString("COMP_CWORD=\"$1\"\n")
		b.WriteString("shift\n")
		b.WriteString("COMP_WORDS=(\"$@\")\n")
		b.WriteString("_restic_ops\n")
		b.WriteString("printf '%s\\n' \"${COMPREPLY[@]}\"\n")

		args := []string{"-c", b.String(), "_", compFile, strconvItoa(cword)}
		args = append(args, words...)
		cmd := exec.Command("bash", args...)
		cmd.Dir = dir
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("bash completion failed for words=%v cword=%d: %v (stderr=%q)", words, cword, err, stderr.String())
		}
		if stderr.Len() > 0 {
			t.Fatalf("unexpected stderr for words=%v cword=%d: %q", words, cword, stderr.String())
		}
		raw := strings.TrimRight(stdout.String(), "\n")
		if raw == "" {
			return nil
		}
		lines := strings.Split(raw, "\n")
		sort.Strings(lines)
		return lines
	}

	tests := []struct {
		name  string
		words []string
		cword int
		want  []string
	}{
		{
			name:  "top-level subcommands",
			words: []string{fakeBin, ""},
			cword: 1,
			want: []string{
				"audit", "backup", "check", "completion", "daily", "export-metrics",
				"forget", "help", "init-config", "inspect", "mirror",
				"restic", "rewrite", "self-update", "tools", "unlock-stale", "update", "validate",
			},
		},
		{
			name:  "audit actions",
			words: []string{fakeBin, "audit", ""},
			cword: 2,
			want:  []string{"large-files", "usage"},
		},
		{
			name:  "audit --host value does not suggest actions",
			words: []string{fakeBin, "audit", "--host", ""},
			cword: 3,
			want:  nil,
		},
		{
			name:  "audit --host large-files does not switch action",
			words: []string{fakeBin, "audit", "--host", "large-files", "-"},
			cword: 4,
			want:  []string{"--all-snapshots", "--by-dir", "--depth", "--help", "--host", "--json", "--top", "-h"},
		},
		{
			name:  "audit large-files flags",
			words: []string{fakeBin, "audit", "large-files", "-"},
			cword: 3,
			want:  []string{"--all-snapshots", "--help", "--host", "--json", "--min-size", "--top", "-h"},
		},
		{
			name:  "rewrite init-config action",
			words: []string{fakeBin, "rewrite", "init"},
			cword: 2,
			want:  []string{"init-config"},
		},
		{
			name:  "rewrite --host init-config does not switch action",
			words: []string{fakeBin, "rewrite", "--host", "init-config", "-"},
			cword: 4,
			want: []string{
				"--all-hosts", "--apply", "--exclude", "--exclude-file", "--forget",
				"--help", "--host", "--iexclude", "--iexclude-file", "--profile",
				"--prune", "--rewrite-config", "--tag", "--use-config-excludes", "-h",
			},
		},
		{
			name:  "rewrite --rewrite-config file completion",
			words: []string{fakeBin, "rewrite", "--rewrite-config", "sample."},
			cword: 3,
			want:  []string{"sample.toml"},
		},
		{
			name:  "top-level global flags",
			words: []string{fakeBin, "-"},
			cword: 1,
			want:  []string{"--config", "--help", "--quiet", "--version", "-h"},
		},
		{
			name:  "global flags after --config omit --config and --version",
			words: []string{fakeBin, "--config", "/etc/restic/config.toml", "-"},
			cword: 3,
			want:  []string{"--help", "--quiet", "-h"},
		},
		{
			name:  "no completions after --version",
			words: []string{fakeBin, "--version", ""},
			cword: 2,
			want:  nil,
		},
		{
			name:  "global --config file completion",
			words: []string{fakeBin, "--config", "sample."},
			cword: 2,
			want:  []string{"sample.toml"},
		},
		{
			name:  "global --config= file completion",
			words: []string{fakeBin, "--config=sample."},
			cword: 1,
			want:  []string{"--config=sample.toml"},
		},
		{
			name:  "backup dynamic profiles",
			words: []string{fakeBin, "backup", "--profile", ""},
			cword: 3,
			want:  []string{"nas", "photos"},
		},
		{
			name:  "backup dynamic profiles with custom --config",
			words: []string{fakeBin, "--config", "/custom/config.toml", "backup", "--profile", ""},
			cword: 5,
			want:  []string{"custom-prof"},
		},
		{
			name:  "backup --profile= syntax",
			words: []string{fakeBin, "backup", "--profile=n"},
			cword: 2,
			want:  []string{"--profile=nas"},
		},
		{
			name:  "backup flags hide --profile once set",
			words: []string{fakeBin, "backup", "--profile", "nas", "-"},
			cword: 4,
			want:  []string{"--help", "-h"},
		},
		{
			name:  "daily rejects positional args",
			words: []string{fakeBin, "daily", ""},
			cword: 2,
			want:  nil,
		},
		{
			name:  "check flags initial",
			words: []string{fakeBin, "check", "-"},
			cword: 2,
			want:  []string{"--", "--count", "--help", "--shards", "--subset", "-h"},
		},
		{
			name:  "check hides --shards and --count after --subset",
			words: []string{fakeBin, "check", "--subset", "1/7", "-"},
			cword: 4,
			want:  []string{"--", "--help", "-h"},
		},
		{
			name:  "check hides --subset after --shards",
			words: []string{fakeBin, "check", "--shards", "1,3", "-"},
			cword: 4,
			want:  []string{"--", "--count", "--help", "-h"},
		},
		{
			name:  "check extra restic flags after --",
			words: []string{fakeBin, "check", "--", "--read-"},
			cword: 3,
			want:  []string{"--read-data", "--read-data-subset"},
		},
		{
			name:  "mirror dynamic targets",
			words: []string{fakeBin, "mirror", "--target", ""},
			cword: 3,
			want:  []string{"b2", "s3-offsite"},
		},
		{
			name:  "tools actions",
			words: []string{fakeBin, "tools", ""},
			cword: 2,
			want:  []string{"status", "sync", "update"},
		},
		{
			name:  "tools status flags",
			words: []string{fakeBin, "tools", "status", "-"},
			cword: 3,
			want:  []string{"--help", "--json", "-h"},
		},
		{
			name:  "tools sync --tool values",
			words: []string{fakeBin, "tools", "sync", "--tool", ""},
			cword: 4,
			want:  []string{"mc", "rclone", "restic"},
		},
		{
			name:  "tools update --tool= syntax",
			words: []string{fakeBin, "tools", "update", "--tool=r"},
			cword: 3,
			want:  []string{"--tool=rclone", "--tool=restic"},
		},
		{
			name:  "restic subcommand completion after --",
			words: []string{fakeBin, "restic", "--", "snap"},
			cword: 3,
			want:  []string{"snapshots"},
		},
		{
			name:  "inspect dynamic targets for named profile including spaces",
			words: []string{fakeBin, "inspect", "--profile", "nas", "--has-target", "/mnt/nas/"},
			cword: 5,
			want:  []string{"/mnt/nas/media", "/mnt/nas/my docs"},
		},
		{
			name:  "inspect dynamic hooks for named profile",
			words: []string{fakeBin, "inspect", "--profile", "nas", "--has-hook", ""},
			cword: 5,
			want:  []string{"nas-sync"},
		},
		{
			name:  "inspect dynamic dropins",
			words: []string{fakeBin, "inspect", "--has-dropin", ""},
			cword: 3,
			want:  []string{"10-app.toml", "20-db.toml"},
		},
		{
			name:  "inspect repeatable flags stay available",
			words: []string{fakeBin, "inspect", "--profile", "nas", "--json", "--has-hook", "nas-sync", "-"},
			cword: 7,
			want:  []string{"--has-dropin", "--has-hook", "--has-target", "--help", "-h"},
		},
		{
			name:  "validate flags",
			words: []string{fakeBin, "validate", "-"},
			cword: 2,
			want:  []string{"--apply-excludes", "--help", "--suggest", "-h"},
		},
		{
			name:  "update flags",
			words: []string{fakeBin, "update", "-"},
			cword: 2,
			want:  []string{"--force", "--help", "-h"},
		},
		{
			name:  "update hides --force once set",
			words: []string{fakeBin, "update", "--force", "-"},
			cword: 3,
			want:  []string{"--help", "-h"},
		},
		{
			name:  "init-config --template values",
			words: []string{fakeBin, "init-config", "--template", ""},
			cword: 3,
			want:  []string{"auto", "client", "proxmox", "server", "services", "windows"},
		},
		{
			name:  "init-config --config-dir completes directories only",
			words: []string{fakeBin, "init-config", "--config-dir", "sample"},
			cword: 3,
			want:  []string{"sampledir"},
		},
		{
			name:  "init-config --output completes files",
			words: []string{fakeBin, "init-config", "--output", "sample."},
			cword: 3,
			want:  []string{"sample.toml"},
		},
		{
			name:  "completion shells",
			words: []string{fakeBin, "completion", ""},
			cword: 2,
			want:  []string{"bash"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runComplete(t, tc.words, tc.cword)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("COMPREPLY = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func strconvItoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}
