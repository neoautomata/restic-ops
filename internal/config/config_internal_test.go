package config

import (
	"runtime"
	"testing"
)

func TestDefaultConfigPathForOS(t *testing.T) {
	tests := []struct {
		goos string
		want string
	}{
		{goos: "linux", want: "/etc/restic/config.toml"},
		{goos: "darwin", want: "/etc/restic/config.toml"},
		{goos: "windows", want: `C:\restic\config.toml`},
	}

	for _, tc := range tests {
		t.Run(tc.goos, func(t *testing.T) {
			if got := defaultConfigPathForOS(tc.goos); got != tc.want {
				t.Fatalf("defaultConfigPathForOS(%q) = %q, want %q", tc.goos, got, tc.want)
			}
		})
	}

	if got, want := DefaultConfigPath(), defaultConfigPathForOS(runtime.GOOS); got != want {
		t.Fatalf("DefaultConfigPath() = %q, want %q", got, want)
	}
}

func TestCheckChownPathForwardSlashUNCSubpath(t *testing.T) {
	if err := checkChownPath("maintenance.chown.path", "//server/share/subdir"); err != nil {
		t.Fatalf("checkChownPath valid forward-slash UNC subpath returned error: %v", err)
	}
}
