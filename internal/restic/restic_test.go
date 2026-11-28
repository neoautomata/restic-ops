package restic

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/neoautomata/restic-ops/internal/config"
)

func TestBuildGlobalFlags(t *testing.T) {
	tests := []struct {
		name string
		repo config.RepositoryConfig
		want []string
	}{
		{
			name: "default empty",
			repo: config.RepositoryConfig{},
			want: nil,
		},
		{
			name: "ca cert uses equals syntax",
			repo: config.RepositoryConfig{CACertFile: "/etc/ssl/certs/-weird-ca.pem"},
			want: []string{"--cacert=/etc/ssl/certs/-weird-ca.pem"},
		},
		{
			name: "insecure tls",
			repo: config.RepositoryConfig{InsecureTLS: true},
			want: []string{"--insecure-tls"},
		},
		{
			name: "both flags",
			repo: config.RepositoryConfig{CACertFile: "/ca.pem", InsecureTLS: true},
			want: []string{"--cacert=/ca.pem", "--insecure-tls"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildGlobalFlags(tc.repo)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestBuildArgs(t *testing.T) {
	backupArgs := BuildBackupArgs(BackupOptions{
		Targets:                []string{"/etc", "-leading-dash"},
		OneFileSystem:          true,
		UseVSS:                 true,
		ExcludeCaches:          true,
		ExcludeCaseInsensitive: true,
		HostOverride:           "-nas",
		Tags:                   []string{"daily", "", "-tag"},
		ExcludeFiles:           []string{"/etc/restic/exclude", ""},
		Excludes:               []string{".cache/**", "", "-weird"},
	})
	wantBackup := []string{
		"backup", "--one-file-system", "--use-fs-snapshot", "--exclude-caches",
		"--host=-nas", "--tag=daily", "--tag=-tag",
		"--iexclude-file=/etc/restic/exclude",
		"--iexclude=.cache/**", "--iexclude=-weird",
		"--", "/etc", "-leading-dash",
	}
	if !reflect.DeepEqual(backupArgs, wantBackup) {
		t.Fatalf("backup args got %v want %v", backupArgs, wantBackup)
	}

	caseSensitiveArgs := BuildBackupArgs(BackupOptions{
		Targets:      []string{"/srv"},
		ExcludeFiles: []string{"/etc/restic/ex"},
		Excludes:     []string{"*.tmp"},
	})
	wantCS := []string{
		"backup",
		"--exclude-file=/etc/restic/ex",
		"--exclude=*.tmp",
		"--", "/srv",
	}
	if !reflect.DeepEqual(caseSensitiveArgs, wantCS) {
		t.Fatalf("case-sensitive backup args got %v want %v", caseSensitiveArgs, wantCS)
	}

	emptyTargetsArgs := BuildBackupArgs(BackupOptions{OneFileSystem: true})
	wantEmptyTargets := []string{"backup", "--one-file-system"}
	if !reflect.DeepEqual(emptyTargetsArgs, wantEmptyTargets) {
		t.Fatalf("empty targets args got %v want %v", emptyTargetsArgs, wantEmptyTargets)
	}

	pruneTrue := true
	forgetArgs := BuildForgetArgs(config.ForgetConfig{
		Prune:       &pruneTrue,
		KeepHourly:  6,
		KeepDaily:   6,
		KeepWeekly:  7,
		KeepMonthly: 15,
		KeepYearly:  24,
		KeepTags:    []string{"indef", "", "-tag"},
	})
	wantForget := []string{
		"forget", "--prune",
		"--keep-hourly", "6",
		"--keep-daily", "6",
		"--keep-weekly", "7",
		"--keep-monthly", "15",
		"--keep-yearly", "24",
		"--keep-tag=indef",
		"--keep-tag=-tag",
	}
	if !reflect.DeepEqual(forgetArgs, wantForget) {
		t.Fatalf("forget args got %v want %v", forgetArgs, wantForget)
	}

	checkArgs := BuildCheckArgs(3, 7, []string{"--with-cache"})
	wantCheck := []string{"check", "--read-data-subset", "3/7", "--with-cache"}
	if !reflect.DeepEqual(checkArgs, wantCheck) {
		t.Fatalf("check args got %v want %v", checkArgs, wantCheck)
	}
}

func TestExpandTargets(t *testing.T) {
	dir := t.TempDir()
	volA := filepath.Join(dir, "app_alpha")
	volB := filepath.Join(dir, "app_beta")
	spaced := filepath.Join(dir, "dir with spaces")
	bracketed := filepath.Join(dir, "[2025] Trip")
	trailingSpace := filepath.Join(dir, "trailing ")
	for _, p := range []string{volA, volB, spaced, bracketed, trailingSpace} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	got, err := ExpandTargets([]string{
		"",
		"   ",
		spaced,
		spaced + string(filepath.Separator),
		bracketed,
		trailingSpace,
		"  " + volA + "  ",
		filepath.Join(dir, "*_*"),
	})
	if err != nil {
		t.Fatalf("ExpandTargets failed: %v", err)
	}
	want := []string{spaced, bracketed, trailingSpace, volA, volB}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}

	if _, err := ExpandTargets([]string{filepath.Join(dir, "nope_*")}); err == nil {
		t.Fatalf("expected error on unmatched glob")
	}
	if _, err := ExpandTargets([]string{filepath.Join(dir, "bad[glob")}); err == nil {
		t.Fatalf("expected error on invalid glob")
	}
	if _, err := ExpandTargets([]string{"", "   "}); err == nil {
		t.Fatalf("expected error on empty targets")
	}
}
