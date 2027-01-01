package ops

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/restic"
	"github.com/neoautomata/restic-ops/internal/runner"
)

type auditMockRunner struct {
	calls [][]string
	fn    func(args []string, stdout io.Writer) (int, error)
}

func (m *auditMockRunner) Run(_ context.Context, spec runner.CommandSpec) (int, error) {
	m.calls = append(m.calls, append([]string(nil), spec.Args...))
	if m.fn != nil {
		return m.fn(spec.Args, spec.Stdout)
	}
	return 0, nil
}

func newTestAuditService(t *testing.T, r runner.Runner, cfgMod func(*config.Config)) (*Service, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	pw := filepath.Join(dir, "repo_pass")
	if err := os.WriteFile(pw, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Repository: config.RepositoryConfig{
			ResticBinary:             "/usr/bin/restic",
			URI:                      "s3:https://example.invalid/bucket",
			PasswordFile:             pw,
			AllowInsecureSecretPerms: true,
		},
		Runtime: config.RuntimeConfig{
			LogDir:      filepath.Join(dir, "logs"),
			LockDir:     filepath.Join(dir, "locks"),
			LockTimeout: config.Duration{Duration: 5 * time.Second},
		},
	}
	if cfgMod != nil {
		cfgMod(cfg)
	}
	var outBuf, errBuf bytes.Buffer
	svc := NewService(Dependencies{
		Config:     cfg,
		Runner:     r,
		Restic:     restic.NewClient(cfg.Repository, r),
		ConsoleOut: &outBuf,
		ConsoleErr: &errBuf,
	})
	return svc, &outBuf, &errBuf
}

func writeMockOut(w io.Writer, s string) (int, error) {
	if _, err := io.WriteString(w, s); err != nil {
		return 1, err
	}
	return 0, nil
}

func TestAuditUsageAndByDir(t *testing.T) {
	snapsJSON := `[
		{"id":"aaaa1111aaaa1111","short_id":"aaaa1111","hostname":"alpha","time":"2026-12-29T01:00:00Z"},
		{"id":"aaaa2222aaaa2222","short_id":"aaaa2222","hostname":"alpha","time":"2026-12-30T01:00:00Z"},
		{"id":"bbbb1111bbbb1111","short_id":"bbbb1111","hostname":"beta","time":"2026-12-30T02:00:00Z"}
	]`

	mock := &auditMockRunner{
		fn: func(args []string, stdout io.Writer) (int, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "snapshots"):
				return writeMockOut(stdout, snapsJSON)
			case joined == "--json stats --mode raw-data":
				return writeMockOut(stdout, `{"total_size":5000,"snapshots_count":3}`)
			case joined == "--json stats --mode raw-data --host alpha":
				return writeMockOut(stdout, `{"total_size":2000,"snapshots_count":2}`)
			case joined == "--json stats --mode restore-size --host alpha aaaa2222aaaa2222":
				return writeMockOut(stdout, `{"total_size":4000,"snapshots_count":1}`)
			case joined == "--json stats --mode raw-data --host beta":
				return writeMockOut(stdout, `{"total_size":3500,"snapshots_count":1}`)
			case joined == "--json stats --mode restore-size --host beta bbbb1111bbbb1111":
				return writeMockOut(stdout, `{"total_size":7000,"snapshots_count":1}`)
			case strings.Contains(joined, "ls -- aaaa1111aaaa1111"):
				return writeMockOut(stdout,
					`{"struct_type":"node","type":"file","path":"/var/lib/old.bin","size":900}`+"\n"+
						`{"struct_type":"node","type":"file","path":"/home/u/same.bin","size":500}`+"\n",
				)
			case strings.Contains(joined, "ls -- aaaa2222aaaa2222"):
				return writeMockOut(stdout,
					`{"struct_type":"node","type":"file","path":"/home/u/same.bin","size":500}`+"\n",
				)
			case strings.Contains(joined, "ls -- bbbb1111bbbb1111"):
				return writeMockOut(stdout,
					`{"struct_type":"node","type":"file","path":"/srv/media/video.mkv","size":3000}`+"\n",
				)
			default:
				return 1, errors.New("unexpected command: " + joined)
			}
		},
	}

	svc, _, _ := newTestAuditService(t, mock, nil)

	// Default (--by-dir with latest only)
	rep, err := svc.AuditUsage(context.Background(), AuditUsageOptions{
		ByDir: true,
		Depth: 2,
		Top:   10,
	})
	if err != nil {
		t.Fatalf("AuditUsage failed: %v", err)
	}
	if rep.RepoTotalRawBytes != 5000 {
		t.Fatalf("RepoTotalRawBytes = %d, want 5000", rep.RepoTotalRawBytes)
	}
	if len(rep.Hosts) != 2 || rep.Hosts[0].Hostname != "beta" || rep.Hosts[1].Hostname != "alpha" {
		t.Fatalf("hosts not sorted by raw_bytes desc: %+v", rep.Hosts)
	}
	if len(rep.Directories) != 2 || rep.Directories[0].Directory != "/srv/media" || rep.Directories[0].Bytes != 3000 {
		t.Fatalf("unexpected latest-only directories: %+v", rep.Directories)
	}

	// With --all-snapshots, /var/lib/old.bin appears and /home/u/same.bin is not double-counted.
	repAll, err := svc.AuditUsage(context.Background(), AuditUsageOptions{
		ByDir:        true,
		Depth:        2,
		Top:          10,
		AllSnapshots: true,
	})
	if err != nil {
		t.Fatalf("AuditUsage(AllSnapshots) failed: %v", err)
	}
	if len(repAll.Directories) != 3 {
		t.Fatalf("got %d dirs, want 3: %+v", len(repAll.Directories), repAll.Directories)
	}
	if repAll.Directories[1].Directory != "/var/lib" || repAll.Directories[1].Bytes != 900 {
		t.Fatalf("expected /var/lib with 900 bytes second, got %+v", repAll.Directories)
	}
	if repAll.Directories[2].Directory != "/home/u" || repAll.Directories[2].Bytes != 500 {
		t.Fatalf("expected /home/u deduplicated to 500 bytes, got %+v", repAll.Directories)
	}
}

func TestAuditLargeFilesLatestVsAllSnapshots(t *testing.T) {
	snapsJSON := `[
		{"id":"aaaa1111aaaa1111","short_id":"aaaa1111","hostname":"alpha","time":"2026-12-29T01:00:00Z"},
		{"id":"aaaa2222aaaa2222","short_id":"aaaa2222","hostname":"alpha","time":"2026-12-30T01:00:00Z"}
	]`

	const gib = uint64(1024 * 1024 * 1024)
	mock := &auditMockRunner{
		fn: func(args []string, stdout io.Writer) (int, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "snapshots"):
				return writeMockOut(stdout, snapsJSON)
			case strings.Contains(joined, "ls -- aaaa1111aaaa1111"):
				return writeMockOut(stdout,
					`{"struct_type":"node","type":"file","path":"/vms/old.qcow2","size":3221225472}`+"\n"+
						`{"struct_type":"node","type":"file","path":"/vms/curr.qcow2","size":2147483648}`+"\n",
				)
			case strings.Contains(joined, "ls -- aaaa2222aaaa2222"):
				return writeMockOut(stdout,
					`{"struct_type":"node","type":"file","path":"/vms/curr.qcow2","size":2147483648}`+"\n"+
						`{"struct_type":"node","type":"file","path":"/etc/small.conf","size":100}`+"\n",
				)
			default:
				return 1, errors.New("unexpected command: " + joined)
			}
		},
	}

	svc, _, _ := newTestAuditService(t, mock, nil)

	latestRep, err := svc.AuditLargeFiles(context.Background(), AuditLargeFilesOptions{
		MinSize: gib,
		Top:     50,
	})
	if err != nil {
		t.Fatalf("AuditLargeFiles(latest) failed: %v", err)
	}
	if latestRep.SnapshotsScanned != 1 || len(latestRep.Files) != 1 || latestRep.Files[0].Path != "/vms/curr.qcow2" {
		t.Fatalf("unexpected latest-only report: %+v", latestRep)
	}

	allRep, err := svc.AuditLargeFiles(context.Background(), AuditLargeFilesOptions{
		MinSize:      gib,
		Top:          50,
		AllSnapshots: true,
	})
	if err != nil {
		t.Fatalf("AuditLargeFiles(all) failed: %v", err)
	}
	if allRep.SnapshotsScanned != 2 || len(allRep.Files) != 2 {
		t.Fatalf("unexpected all-snapshots report: %+v", allRep)
	}
	if allRep.Files[0].Path != "/vms/old.qcow2" || allRep.Files[0].SnapshotCount != 1 {
		t.Fatalf("expected /vms/old.qcow2 first, got %+v", allRep.Files[0])
	}
	if allRep.Files[1].Path != "/vms/curr.qcow2" || allRep.Files[1].SnapshotCount != 2 || allRep.Files[1].NewestSnapshotID != "aaaa2222" {
		t.Fatalf("expected /vms/curr.qcow2 deduplicated across 2 snaps, got %+v", allRep.Files[1])
	}
}

func TestRewriteDryRunAndApplyPruneChown(t *testing.T) {
	dir := t.TempDir()
	rewriteCfgPath := filepath.Join(dir, "rewrite.toml")
	if err := os.WriteFile(rewriteCfgPath, []byte(`
[global]
excludes = ["**/.cache/**"]

[hosts.beta]
inherit_global = false
excludes = ["/srv/tmp/**"]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	snapsJSON := `[
		{"id":"aaaa1111aaaa1111","short_id":"aaaa1111","hostname":"alpha","time":"2026-12-30T01:00:00Z"},
		{"id":"bbbb1111bbbb1111","short_id":"bbbb1111","hostname":"beta","time":"2026-12-30T02:00:00Z"}
	]`

	mock := &auditMockRunner{
		fn: func(args []string, stdout io.Writer) (int, error) {
			if strings.Contains(strings.Join(args, " "), "snapshots") {
				return writeMockOut(stdout, snapsJSON)
			}
			return 0, nil
		},
	}

	chownCalled := false
	svc, _, _ := newTestAuditService(t, mock, func(cfg *config.Config) {
		cfg.Maintenance.Rewrite.ConfigFile = rewriteCfgPath
		cfg.Maintenance.Chown = config.ChownConfig{
			Enabled: true,
			Path:    dir,
		}
	})
	svc.chown = func(_ context.Context, _ config.ChownConfig, _ io.Writer) error {
		chownCalled = true
		return nil
	}

	// Dry-run across all hosts.
	code, err := svc.Rewrite(context.Background(), RewriteOptions{
		AllHosts: true,
	})
	if err != nil || code != 0 {
		t.Fatalf("Rewrite dry-run failed: code=%d err=%v", code, err)
	}
	if chownCalled {
		t.Fatalf("chown must not run in dry-run")
	}
	if len(mock.calls) != 3 {
		t.Fatalf("got %d calls, want 3 (snapshots + 2 dry-run rewrites): %v", len(mock.calls), mock.calls)
	}
	wantAlphaDry := []string{"rewrite", "--dry-run", "--verbose", "--host", "alpha", "--exclude", "**/.cache/**"}
	wantBetaDry := []string{"rewrite", "--dry-run", "--verbose", "--host", "beta", "--exclude", "/srv/tmp/**"}
	if !reflect.DeepEqual(mock.calls[1], wantAlphaDry) {
		t.Fatalf("alpha dry-run args = %v, want %v", mock.calls[1], wantAlphaDry)
	}
	if !reflect.DeepEqual(mock.calls[2], wantBetaDry) {
		t.Fatalf("beta dry-run args = %v, want %v", mock.calls[2], wantBetaDry)
	}

	// Apply + forget + prune.
	mock.calls = nil
	code, err = svc.Rewrite(context.Background(), RewriteOptions{
		AllHosts: true,
		Apply:    true,
		Forget:   true,
		Prune:    true,
	})
	if err != nil || code != 0 {
		t.Fatalf("Rewrite apply failed: code=%d err=%v", code, err)
	}
	if !chownCalled {
		t.Fatalf("expected chown to run after rewrite prune")
	}
	if len(mock.calls) != 4 {
		t.Fatalf("got %d calls, want 4 (snapshots + 2 rewrites + prune): %v", len(mock.calls), mock.calls)
	}
	if !reflect.DeepEqual(mock.calls[3], []string{"prune"}) {
		t.Fatalf("expected final call to be prune, got %v", mock.calls[3])
	}
}

func TestRewriteValidationErrors(t *testing.T) {
	svc, _, _ := newTestAuditService(t, &auditMockRunner{}, nil)

	cases := []struct {
		name     string
		opts     RewriteOptions
		wantCode int
	}{
		{name: "no host", opts: RewriteOptions{Excludes: []string{"/tmp/**"}}, wantCode: 2},
		{name: "both host and all-hosts", opts: RewriteOptions{AllHosts: true, Hosts: []string{"a"}}, wantCode: 2},
		{name: "profile without use-config-excludes", opts: RewriteOptions{Hosts: []string{"a"}, Profile: "nas"}, wantCode: 2},
		{name: "forget without apply", opts: RewriteOptions{Hosts: []string{"a"}, Forget: true}, wantCode: 2},
		{name: "prune without forget", opts: RewriteOptions{Hosts: []string{"a"}, Apply: true, Prune: true}, wantCode: 2},
		{name: "no exclude rules", opts: RewriteOptions{Hosts: []string{"a"}}, wantCode: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, err := svc.Rewrite(context.Background(), tc.opts)
			if err == nil || code != tc.wantCode {
				t.Fatalf("Rewrite(%s) = (code=%d, err=%v), want code=%d and non-nil err", tc.name, code, err, tc.wantCode)
			}
		})
	}
}

func TestRewriteApplyWithoutPruneTriggersChown(t *testing.T) {
	dir := t.TempDir()
	mock := &auditMockRunner{}
	chownCalled := false
	svc, _, _ := newTestAuditService(t, mock, func(cfg *config.Config) {
		cfg.Maintenance.Chown = config.ChownConfig{
			Enabled: true,
			Path:    dir,
		}
	})
	svc.chown = func(_ context.Context, _ config.ChownConfig, _ io.Writer) error {
		chownCalled = true
		return nil
	}

	code, err := svc.Rewrite(context.Background(), RewriteOptions{
		Hosts:    []string{"alpha"},
		Excludes: []string{"/tmp/**"},
		Apply:    true,
	})
	if err != nil || code != 0 {
		t.Fatalf("Rewrite apply without prune failed: code=%d err=%v", code, err)
	}
	if !chownCalled {
		t.Fatalf("expected chown to run after --apply even without --prune")
	}
	if len(mock.calls) != 1 {
		t.Fatalf("got %d calls, want 1 (rewrite only): %v", len(mock.calls), mock.calls)
	}

	// Chown failure must return exit 1 wrapping errMaintenanceChown.
	svc.chown = func(_ context.Context, _ config.ChownConfig, _ io.Writer) error {
		return errors.New("chmod denied")
	}
	code, err = svc.Rewrite(context.Background(), RewriteOptions{
		Hosts:    []string{"alpha"},
		Excludes: []string{"/tmp/**"},
		Apply:    true,
	})
	if code != 1 || !errors.Is(err, errMaintenanceChown) {
		t.Fatalf("Rewrite chown failure = (code=%d, err=%v), want code=1 wrapping errMaintenanceChown", code, err)
	}
}

func TestRewriteApplyPartialFailureTriggersChownSkipsPrune(t *testing.T) {
	dir := t.TempDir()
	snapsJSON := `[
		{"id":"aaaa1111aaaa1111","short_id":"aaaa1111","hostname":"alpha","time":"2026-12-30T01:00:00Z"},
		{"id":"bbbb1111bbbb1111","short_id":"bbbb1111","hostname":"beta","time":"2026-12-30T02:00:00Z"}
	]`

	host2Err := errors.New("beta rewrite failed")
	mock := &auditMockRunner{
		fn: func(args []string, stdout io.Writer) (int, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "snapshots"):
				return writeMockOut(stdout, snapsJSON)
			case strings.Contains(joined, "--host beta"):
				return 3, host2Err
			case joined == "prune":
				return 1, errors.New("prune must not run after rewrite failure")
			default:
				return 0, nil
			}
		},
	}

	chownCalled := false
	chownErr := errors.New("chown failed")
	svc, _, _ := newTestAuditService(t, mock, func(cfg *config.Config) {
		cfg.Maintenance.Chown = config.ChownConfig{
			Enabled: true,
			Path:    dir,
		}
	})
	svc.chown = func(_ context.Context, _ config.ChownConfig, _ io.Writer) error {
		chownCalled = true
		return chownErr
	}

	code, err := svc.Rewrite(context.Background(), RewriteOptions{
		AllHosts: true,
		Excludes: []string{"**/.cache/**"},
		Apply:    true,
		Forget:   true,
		Prune:    true,
	})
	if code != 3 {
		t.Fatalf("code = %d, want 3 (err=%v)", code, err)
	}
	if !errors.Is(err, host2Err) {
		t.Fatalf("expected error to wrap host2Err, got %v", err)
	}
	if !errors.Is(err, errMaintenanceChown) {
		t.Fatalf("expected error to join errMaintenanceChown, got %v", err)
	}
	if !chownCalled {
		t.Fatalf("expected chown to run after host 1 succeeded and host 2 failed")
	}
	for _, call := range mock.calls {
		if len(call) > 0 && call[0] == "prune" {
			t.Fatalf("prune must not run after rewrite failure, calls=%v", mock.calls)
		}
	}
}

func TestRewriteUseConfigExcludesProfileMergesCLI(t *testing.T) {
	mock := &auditMockRunner{}
	svc, _, _ := newTestAuditService(t, mock, func(cfg *config.Config) {
		cfg.Backup.Excludes = []string{"/base/**"}
		cfg.Backup.Profiles = map[string]config.BackupProfile{
			"nas": {
				Targets:                []string{"/mnt/nas"},
				ExcludeCaseInsensitive: true,
				Excludes:               []string{"/mnt/nas/tmp/**"},
				ExtraExcludes:          []string{"/mnt/nas/.cache/**"},
			},
		}
	})

	code, err := svc.Rewrite(context.Background(), RewriteOptions{
		Hosts:             []string{"nas-host"},
		UseConfigExcludes: true,
		Profile:           "nas",
		Excludes:          []string{"/cli/cs/**"},
		IExcludes:         []string{"/cli/ci/**"},
	})
	if err != nil || code != 0 {
		t.Fatalf("Rewrite with profile excludes failed: code=%d err=%v", code, err)
	}
	if len(mock.calls) != 1 {
		t.Fatalf("got %d calls, want 1: %v", len(mock.calls), mock.calls)
	}
	want := []string{
		"rewrite", "--dry-run", "--verbose", "--host", "nas-host",
		"--exclude", "/cli/cs/**",
		"--iexclude", "/mnt/nas/tmp/**",
		"--iexclude", "/mnt/nas/.cache/**",
		"--iexclude", "/cli/ci/**",
	}
	if !reflect.DeepEqual(mock.calls[0], want) {
		t.Fatalf("rewrite args = %v, want %v", mock.calls[0], want)
	}
}
