package detect

import (
	"strings"
	"testing"

	"github.com/neoautomata/restic-ops/examples"
	"github.com/neoautomata/restic-ops/internal/config"
)

func TestSuggestConfig(t *testing.T) {
	t.Run("suggests missing keys, uncovered directories, proxmox hook, and security hints", func(t *testing.T) {
		raw := `
[repository]
uri = "local:/srv/repo"
password_file = "/etc/restic/pass"
insecure_tls = true
auto_update = true

[backup]
targets = ["/etc", "/var/lib/docker/volumes/*_*"]
excludes = ["/var/mail/**"]
`
		cfg, err := config.Parse([]byte(raw), "linux")
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}

		host := Result{
			GOOS:            "linux",
			Template:        "proxmox",
			ExistingTargets: []string{"/etc", "/opt", "/var/mail", "/var/lib/docker/volumes"},
		}
		suggestions := SuggestConfig(cfg, host)
		formatted := FormatSuggestions(suggestions)

		for _, want := range []string{
			"backup.expected_max_age",
			"backup.exclude_caches",
			"runtime.network_wait_timeout",
			"tools.managed",
			"telemetry.metrics",
			`Non-empty directory "/opt"`,
			"This host runs Proxmox VE, but hooks.proxmox is disabled.",
			"repository.insecure_tls",
		} {
			if !strings.Contains(formatted, want) {
				t.Fatalf("expected suggestion containing %q, got:\n%s", want, formatted)
			}
		}
		for _, forbidden := range []string{
			`"/etc"`,
			`"/var/mail"`,
			`"/var/lib/docker/volumes"`,
		} {
			if strings.Contains(formatted, forbidden) {
				t.Fatalf("must not suggest covered or excluded directory %s, got:\n%s", forbidden, formatted)
			}
		}
	})

	t.Run("returns empty when config is fully populated and clean", func(t *testing.T) {
		raw := `
[repository]
uri = "local:/srv/repo"
password_file = "/etc/restic/pass"
auto_update = false

[runtime]
network_wait_timeout = "5m"

[tools]
managed = true

[telemetry.metrics]
enabled = true
endpoint = "https://vmetrics.example/api/v1/import/prometheus"

[backup]
targets = ["/etc", "/opt"]
exclude_caches = true
expected_max_age = "26h"
`
		cfg, err := config.Parse([]byte(raw), "linux")
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		tmplData, err := examples.Template("client")
		if err != nil {
			t.Fatalf("Template(client) failed: %v", err)
		}
		starterExcludes, _, err := config.ExtractStarterExcludes(tmplData)
		if err != nil {
			t.Fatalf("ExtractStarterExcludes failed: %v", err)
		}
		cfg.Backup.Excludes = starterExcludes

		host := Result{
			GOOS:            "linux",
			Template:        "client",
			ExistingTargets: []string{"/etc", "/opt/quadlet_data"},
		}
		suggestions := SuggestConfig(cfg, host)
		if len(suggestions) != 0 {
			t.Fatalf("expected zero suggestions, got:\n%s", FormatSuggestions(suggestions))
		}
		if got := FormatSuggestions(nil); got != "No configuration suggestions.\n" {
			t.Fatalf("unexpected empty FormatSuggestions output: %q", got)
		}
	})

	t.Run("suggests missing starter excludes and respects extra_excludes", func(t *testing.T) {
		raw := `
[repository]
uri = "local:/srv/repo"
password_file = "/etc/restic/pass"
auto_update = false

[runtime]
network_wait_timeout = "5m"

[tools]
managed = true

[telemetry.metrics]
enabled = true
endpoint = "https://vmetrics.example/api/v1/import/prometheus"

[backup]
targets = ["/etc"]
exclude_caches = true
expected_max_age = "26h"
excludes = ["**/.cache/**"]
extra_excludes = ["**/*.qcow2"]
`
		cfg, err := config.Parse([]byte(raw), "linux")
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		formatted := FormatSuggestions(SuggestConfig(cfg, Result{GOOS: "linux", Template: "client"}))
		if !strings.Contains(formatted, "[exclude]") || !strings.Contains(formatted, `**/*.iso`) {
			t.Fatalf("expected missing starter excludes suggestion, got:\n%s", formatted)
		}
		if strings.Contains(formatted, `**/.cache/**`) || strings.Contains(formatted, `**/*.qcow2`) {
			t.Fatalf("must not suggest excludes already present in excludes or extra_excludes, got:\n%s", formatted)
		}
	})

	t.Run("flags auto_update when tools.managed is true", func(t *testing.T) {
		raw := `
[repository]
uri = "local:/srv/repo"
password_file = "/etc/restic/pass"
auto_update = true

[runtime]
network_wait_timeout = "5m"

[tools]
managed = true

[telemetry.metrics]
enabled = true
endpoint = "https://vmetrics.example/api/v1/import/prometheus"

[backup]
targets = ["/etc"]
exclude_caches = true
expected_max_age = "7d"
`
		cfg, err := config.Parse([]byte(raw), "linux")
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		formatted := FormatSuggestions(SuggestConfig(cfg, Result{GOOS: "linux", Template: "client"}))
		if !strings.Contains(formatted, "restic-ops ignores repository.auto_update when tools.managed is true") {
			t.Fatalf("expected auto_update hygiene suggestion, got:\n%s", formatted)
		}
	})
}
