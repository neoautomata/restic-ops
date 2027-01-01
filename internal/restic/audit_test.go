package restic

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/runner"
)

func TestParseSnapshotsFlatAndGrouped(t *testing.T) {
	flat := `[
		{"id":"11111111aaaaaaaa","time":"2026-12-30T01:00:00Z","hostname":"alpha","paths":["/etc"]},
		{"id":"22222222bbbbbbbb","short_id":"22222222","time":"2026-12-30T02:00:00Z","hostname":"beta","paths":["/home"]}
	]`
	snaps, err := ParseSnapshots([]byte(flat))
	if err != nil {
		t.Fatalf("ParseSnapshots(flat) failed: %v", err)
	}
	if len(snaps) != 2 {
		t.Fatalf("got %d snapshots, want 2", len(snaps))
	}
	if snaps[0].ShortID != "11111111" || snaps[0].Hostname != "alpha" {
		t.Fatalf("unexpected first snapshot: %+v", snaps[0])
	}
	if snaps[1].ShortID != "22222222" || snaps[1].Hostname != "beta" {
		t.Fatalf("unexpected second snapshot: %+v", snaps[1])
	}

	grouped := `[
		{
			"group_key":{"hostname":"alpha"},
			"snapshots":[
				{"id":"33333333cccccccc","time":"2026-12-30T03:00:00Z"}
			]
		}
	]`
	gsnaps, err := ParseSnapshots([]byte(grouped))
	if err != nil {
		t.Fatalf("ParseSnapshots(grouped) failed: %v", err)
	}
	if len(gsnaps) != 1 || gsnaps[0].Hostname != "alpha" || gsnaps[0].ShortID != "33333333" {
		t.Fatalf("unexpected grouped snapshot: %+v", gsnaps)
	}
}

func TestParseStats(t *testing.T) {
	got, err := ParseStats([]byte(`{"total_size":1048576,"total_uncompressed_size":2097152,"total_file_count":42,"snapshots_count":3}`))
	if err != nil {
		t.Fatalf("ParseStats failed: %v", err)
	}
	if got.TotalSize != 1048576 || got.TotalUncompressedSize != 2097152 || got.TotalFileCount != 42 || got.SnapshotsCount != 3 {
		t.Fatalf("unexpected stats: %+v", got)
	}

	if _, err := ParseStats([]byte("")); err == nil {
		t.Fatalf("expected error on empty stats output")
	}
}

func TestParseByteSize(t *testing.T) {
	cases := []struct {
		in      string
		want    uint64
		wantErr bool
	}{
		{in: "0", want: 0},
		{in: "1024", want: 1024},
		{in: "1KB", want: 1000},
		{in: "1KiB", want: 1024},
		{in: "500MB", want: 500_000_000},
		{in: "500MiB", want: 500 * 1024 * 1024},
		{in: "1GB", want: 1_000_000_000},
		{in: "1GiB", want: 1024 * 1024 * 1024},
		{in: "1.5GiB", want: 1610612736},
		{in: "2T", want: 2_000_000_000_000},
		{in: "16383PiB", want: 16383 * 1024 * 1024 * 1024 * 1024 * 1024},
		{in: "16384PiB", wantErr: true},
		{in: "18446744073709551616", wantErr: true},
		{in: "18446744073709551615", wantErr: true},
		{in: "", wantErr: true},
		{in: "-1GiB", wantErr: true},
		{in: "1XB", wantErr: true},
		{in: "abc", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got, err := ParseByteSize(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseByteSize(%q) = %d, want error", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseByteSize(%q) failed: %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("ParseByteSize(%q) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestFormatBytes(t *testing.T) {
	cases := []struct {
		in   uint64
		want string
	}{
		{in: 0, want: "0 B"},
		{in: 512, want: "512 B"},
		{in: 1024, want: "1.00 KiB"},
		{in: 1024 * 1024, want: "1.00 MiB"},
		{in: 1024 * 1024 * 1024, want: "1.00 GiB"},
	}
	for _, tc := range cases {
		if got := FormatBytes(tc.in); got != tc.want {
			t.Fatalf("FormatBytes(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDirPrefix(t *testing.T) {
	cases := []struct {
		path  string
		depth int
		want  string
	}{
		{path: "/home/alice/Videos/movie.mkv", depth: 2, want: "/home/alice"},
		{path: "/home/alice/Videos/movie.mkv", depth: 3, want: "/home/alice/Videos"},
		{path: "/etc/hosts", depth: 2, want: "/etc"},
		{path: "/vmlinuz", depth: 2, want: "/"},
		{path: "/C/Users/alice/Downloads/iso.img", depth: 2, want: "/C/Users"},
		{path: `C:\Users\alice\big.bin`, depth: 2, want: "C:/Users"},
	}
	for _, tc := range cases {
		if got := DirPrefix(tc.path, tc.depth); got != tc.want {
			t.Fatalf("DirPrefix(%q, %d) = %q, want %q", tc.path, tc.depth, got, tc.want)
		}
	}
}

func TestStreamLSChunked(t *testing.T) {
	dir := t.TempDir()
	pw := filepath.Join(dir, "pass")
	if err := os.WriteFile(pw, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	fake := &chunkedRunner{
		chunks: []string{
			`{"struct_type":"snapshot","id":"abcd1234"}` + "\n" + `{"struct_type":"node","type":"fi`,
			`le","path":"/var/big.img","size":2147483648}` + "\n" + `{"struct_type":"node","type":"dir","path":"/var","size":0}`,
		},
	}

	client := NewClient(config.RepositoryConfig{
		ResticBinary:             "/usr/bin/restic",
		URI:                      "s3:https://example.invalid/bucket",
		PasswordFile:             pw,
		AllowInsecureSecretPerms: true,
	}, fake)

	var nodes []LSNode
	err := client.StreamLS(context.Background(), "abcd1234", nil, func(n LSNode) error {
		nodes = append(nodes, n)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamLS failed: %v", err)
	}
	if len(nodes) != 2 {
		t.Fatalf("got %d nodes, want 2: %+v", len(nodes), nodes)
	}
	if nodes[0].Type != "file" || nodes[0].Path != "/var/big.img" || nodes[0].Size != 2147483648 {
		t.Fatalf("unexpected first node: %+v", nodes[0])
	}
	if nodes[1].Type != "dir" || nodes[1].Path != "/var" {
		t.Fatalf("unexpected second node: %+v", nodes[1])
	}
}

func TestStreamLSMidLineCancelReturnsContextCanceled(t *testing.T) {
	dir := t.TempDir()
	pw := filepath.Join(dir, "pass")
	if err := os.WriteFile(pw, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	fake := &streamTestRunner{
		runFunc: func(runCtx context.Context, spec runner.CommandSpec) (int, error) {
			if _, err := spec.Stdout.Write([]byte(`{"struct_type":"node","type":"fi`)); err != nil {
				return 1, err
			}
			cancel()
			<-runCtx.Done()
			return -1, errors.New("signal: killed")
		},
	}

	client := NewClient(config.RepositoryConfig{
		ResticBinary:             "/usr/bin/restic",
		URI:                      "s3:https://example.invalid/bucket",
		PasswordFile:             pw,
		AllowInsecureSecretPerms: true,
	}, fake)

	err := client.StreamLS(ctx, "abcd1234", nil, func(LSNode) error {
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("StreamLS err = %v, want context.Canceled", err)
	}
}

func TestStreamLSNonZeroExitMidLinePrioritizesCommandError(t *testing.T) {
	dir := t.TempDir()
	pw := filepath.Join(dir, "pass")
	if err := os.WriteFile(pw, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	fake := &streamTestRunner{
		runFunc: func(_ context.Context, spec runner.CommandSpec) (int, error) {
			if _, err := spec.Stdout.Write([]byte(`{"struct_type":"node","type":"fi`)); err != nil {
				return 1, err
			}
			return 2, nil
		},
	}

	client := NewClient(config.RepositoryConfig{
		ResticBinary:             "/usr/bin/restic",
		URI:                      "s3:https://example.invalid/bucket",
		PasswordFile:             pw,
		AllowInsecureSecretPerms: true,
	}, fake)

	err := client.StreamLS(context.Background(), "abcd1234", nil, func(LSNode) error {
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "restic exited with code 2") {
		t.Fatalf("StreamLS err = %v, want exit code 2 error", err)
	}
}

func TestStreamLSCallbackErrorCancelsRunContext(t *testing.T) {
	dir := t.TempDir()
	pw := filepath.Join(dir, "pass")
	if err := os.WriteFile(pw, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	wantErr := errors.New("stop early")
	runCtxCanceled := false
	fake := &streamTestRunner{
		runFunc: func(runCtx context.Context, spec runner.CommandSpec) (int, error) {
			if _, err := spec.Stdout.Write([]byte(`{"struct_type":"node","type":"file","path":"/a","size":1}` + "\n")); err != nil {
				return 1, err
			}
			if runCtx.Err() != nil {
				runCtxCanceled = true
				return -1, runCtx.Err()
			}
			return 0, nil
		},
	}

	client := NewClient(config.RepositoryConfig{
		ResticBinary:             "/usr/bin/restic",
		URI:                      "s3:https://example.invalid/bucket",
		PasswordFile:             pw,
		AllowInsecureSecretPerms: true,
	}, fake)

	err := client.StreamLS(context.Background(), "abcd1234", nil, func(LSNode) error {
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("StreamLS err = %v, want %v", err, wantErr)
	}
	if !runCtxCanceled {
		t.Fatal("expected callback error to cancel child run context immediately")
	}
}

func TestBuildRewriteArgs(t *testing.T) {
	got := BuildRewriteArgs(RewriteArgs{
		Host:          "workstation",
		Tags:          []string{"daily", "nas"},
		Excludes:      []string{"/tmp/**"},
		IExcludes:     []string{"**/Cache/**"},
		ExcludeFiles:  []string{"/etc/restic/ex.txt"},
		IExcludeFiles: []string{"/etc/restic/iex.txt"},
		DryRun:        true,
		Verbose:       true,
		Forget:        false,
	})
	want := []string{
		"rewrite",
		"--dry-run",
		"--verbose",
		"--host", "workstation",
		"--tag", "daily",
		"--tag", "nas",
		"--exclude", "/tmp/**",
		"--iexclude", "**/Cache/**",
		"--exclude-file", "/etc/restic/ex.txt",
		"--iexclude-file", "/etc/restic/iex.txt",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("BuildRewriteArgs = %v, want %v", got, want)
	}
}

func TestClientStatsOmitsHostWithExplicitSnapshotID(t *testing.T) {
	dir := t.TempDir()
	pw := filepath.Join(dir, "pass")
	if err := os.WriteFile(pw, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotArgs [][]string
	fake := &streamTestRunner{
		runFunc: func(_ context.Context, spec runner.CommandSpec) (int, error) {
			gotArgs = append(gotArgs, append([]string(nil), spec.Args...))
			if _, err := spec.Stdout.Write([]byte(`{"total_size":123,"snapshots_count":1}`)); err != nil {
				return 1, err
			}
			return 0, nil
		},
	}
	client := NewClient(config.RepositoryConfig{
		ResticBinary:             "/usr/bin/restic",
		URI:                      "s3:https://example.invalid/bucket",
		PasswordFile:             pw,
		AllowInsecureSecretPerms: true,
	}, fake)

	if _, err := client.Stats(context.Background(), "raw-data", "alpha", "", nil); err != nil {
		t.Fatalf("Stats(raw-data, host) failed: %v", err)
	}
	if _, err := client.Stats(context.Background(), "restore-size", "alpha", "latest", nil); err != nil {
		t.Fatalf("Stats(restore-size, host, latest) failed: %v", err)
	}
	if _, err := client.Stats(context.Background(), "restore-size", "alpha", "abcd1234", nil); err != nil {
		t.Fatalf("Stats(restore-size, host, explicit id) failed: %v", err)
	}

	want := [][]string{
		{"--json", "stats", "--mode", "raw-data", "--host", "alpha"},
		{"--json", "stats", "--mode", "restore-size", "--host", "alpha", "latest"},
		{"--json", "stats", "--mode", "restore-size", "abcd1234"},
	}
	if !reflect.DeepEqual(gotArgs, want) {
		t.Fatalf("Stats args = %v, want %v", gotArgs, want)
	}
}

type chunkedRunner struct {
	chunks []string
}

func (r *chunkedRunner) Run(_ context.Context, spec runner.CommandSpec) (int, error) {
	if !strings.Contains(strings.Join(spec.Args, " "), "ls") {
		return 1, nil
	}
	for _, c := range r.chunks {
		if _, err := spec.Stdout.Write([]byte(c)); err != nil {
			return 1, err
		}
	}
	return 0, nil
}

type streamTestRunner struct {
	runFunc func(ctx context.Context, spec runner.CommandSpec) (int, error)
}

func (r *streamTestRunner) Run(ctx context.Context, spec runner.CommandSpec) (int, error) {
	return r.runFunc(ctx, spec)
}
