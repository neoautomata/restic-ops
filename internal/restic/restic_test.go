package restic

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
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
		{
			name: "whitespace ca cert omitted",
			repo: config.RepositoryConfig{CACertFile: "   ", InsecureTLS: true},
			want: []string{"--insecure-tls"},
		},
		{
			name: "padded ca cert trimmed",
			repo: config.RepositoryConfig{CACertFile: "  /etc/ssl/ca.pem  "},
			want: []string{"--cacert=/etc/ssl/ca.pem"},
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

func TestBuildBackupArgs(t *testing.T) {
	tests := []struct {
		name string
		opts BackupOptions
		want []string
	}{
		{
			name: "all flags and case-insensitive excludes",
			opts: BackupOptions{
				Targets:                []string{"/etc", "-leading-dash"},
				OneFileSystem:          true,
				UseVSS:                 true,
				ExcludeCaches:          true,
				ExcludeCaseInsensitive: true,
				HostOverride:           "-nas",
				Tags:                   []string{"daily", "", "-tag"},
				ExcludeFiles:           []string{"/etc/restic/exclude", ""},
				Excludes:               []string{".cache/**", "", "-weird"},
			},
			want: []string{
				"backup", "--one-file-system", "--use-fs-snapshot", "--exclude-caches",
				"--host=-nas", "--tag=daily", "--tag=-tag",
				"--iexclude-file=/etc/restic/exclude",
				"--iexclude=.cache/**", "--iexclude=-weird",
				"--", "/etc", "-leading-dash",
			},
		},
		{
			name: "case-sensitive excludes",
			opts: BackupOptions{
				Targets:      []string{"/srv"},
				ExcludeFiles: []string{"/etc/restic/ex"},
				Excludes:     []string{"*.tmp"},
			},
			want: []string{
				"backup",
				"--exclude-file=/etc/restic/ex",
				"--exclude=*.tmp",
				"--", "/srv",
			},
		},
		{
			name: "empty targets omits separator",
			opts: BackupOptions{OneFileSystem: true},
			want: []string{"backup", "--one-file-system"},
		},
		{
			name: "zero value options",
			opts: BackupOptions{},
			want: []string{"backup"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := BuildBackupArgs(tc.opts); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestBuildForgetArgs(t *testing.T) {
	pruneTrue := true
	pruneFalse := false

	tests := []struct {
		name string
		cfg  config.ForgetConfig
		want []string
	}{
		{
			name: "nil prune and zero retention counts",
			cfg:  config.ForgetConfig{},
			want: []string{"forget"},
		},
		{
			name: "prune false omits prune flag",
			cfg: config.ForgetConfig{
				Prune:     &pruneFalse,
				KeepDaily: 7,
			},
			want: []string{"forget", "--keep-daily", "7"},
		},
		{
			name: "prune true with full retention and keep tags",
			cfg: config.ForgetConfig{
				Prune:       &pruneTrue,
				KeepHourly:  6,
				KeepDaily:   6,
				KeepWeekly:  7,
				KeepMonthly: 15,
				KeepYearly:  24,
				KeepTags:    []string{"indef", "", "-tag"},
			},
			want: []string{
				"forget", "--prune",
				"--keep-hourly", "6",
				"--keep-daily", "6",
				"--keep-weekly", "7",
				"--keep-monthly", "15",
				"--keep-yearly", "24",
				"--keep-tag=indef",
				"--keep-tag=-tag",
			},
		},
		{
			name: "negative retention counts omitted",
			cfg: config.ForgetConfig{
				KeepHourly:  -1,
				KeepDaily:   0,
				KeepWeekly:  -2,
				KeepMonthly: 0,
				KeepYearly:  -3,
				KeepTags:    []string{""},
			},
			want: []string{"forget"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := BuildForgetArgs(tc.cfg); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestBuildCheckArgs(t *testing.T) {
	tests := []struct {
		name        string
		subsetNum   int
		subsetCount int
		extra       []string
		want        []string
	}{
		{
			name:        "single extra flag",
			subsetNum:   3,
			subsetCount: 7,
			extra:       []string{"--with-cache"},
			want:        []string{"check", "--read-data-subset", "3/7", "--with-cache"},
		},
		{
			name:        "nil extra flags",
			subsetNum:   1,
			subsetCount: 1,
			extra:       nil,
			want:        []string{"check", "--read-data-subset", "1/1"},
		},
		{
			name:        "empty extra slice",
			subsetNum:   2,
			subsetCount: 10,
			extra:       []string{},
			want:        []string{"check", "--read-data-subset", "2/10"},
		},
		{
			name:        "multiple extra flags preserve order",
			subsetNum:   4,
			subsetCount: 5,
			extra:       []string{"--no-cache", "--verbose"},
			want:        []string{"check", "--read-data-subset", "4/5", "--no-cache", "--verbose"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := BuildCheckArgs(tc.subsetNum, tc.subsetCount, tc.extra); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestExpandTargets(t *testing.T) {
	dir := t.TempDir()
	volA := filepath.Join(dir, "app_alpha")
	volB := filepath.Join(dir, "app_beta")
	spaced := filepath.Join(dir, "dir with spaces")
	bracketed := filepath.Join(dir, "[2025] Trip")
	trailingSpace := filepath.Join(dir, "trailing ")
	missingLiteral := filepath.Join(dir, "not_created_yet")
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
		missingLiteral,
	})
	if err != nil {
		t.Fatalf("ExpandTargets failed: %v", err)
	}
	want := []string{spaced, bracketed, trailingSpace, volA, volB, missingLiteral}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}

	if _, err := ExpandTargets([]string{filepath.Join(dir, "nope_*")}); err == nil {
		t.Fatalf("expected error on unmatched glob")
	}
	if _, err := ExpandTargets([]string{filepath.Join(dir, "bad[glob")}); err == nil {
		t.Fatalf("expected error on invalid glob")
	}
	if _, err := ExpandTargets([]string{"", "   "}); err == nil || !strings.Contains(err.Error(), "target expansion returned no paths") {
		t.Fatalf("expected target expansion error on empty targets, got %v", err)
	}
}
