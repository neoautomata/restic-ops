package hooks

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/runner"
)

type recordedCall struct {
	spec        runner.CommandSpec
	hasDeadline bool
	deadline    time.Time
}

type fakeRunner struct {
	calls []recordedCall
	fn    func(ctx context.Context, spec runner.CommandSpec) (int, error)
}

func (f *fakeRunner) Run(ctx context.Context, spec runner.CommandSpec) (int, error) {
	deadline, hasDeadline := ctx.Deadline()
	f.calls = append(f.calls, recordedCall{
		spec:        spec,
		hasDeadline: hasDeadline,
		deadline:    deadline,
	})
	if f.fn != nil {
		return f.fn(ctx, spec)
	}
	return 0, nil
}

func TestSQLiteHookRealIntegrationAndPrune(t *testing.T) {
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not installed")
	}

	dir := t.TempDir()
	srcDB := filepath.Join(dir, "app.sqlite3")
	backupDir := filepath.Join(dir, "backups")

	// Create a real WAL-mode SQLite database with one table and row.
	cmd := exec.Command(sqliteBin, srcDB, "PRAGMA journal_mode=WAL; CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT); INSERT INTO items VALUES (1, 'ok');")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create test sqlite db: %v (%s)", err, string(out))
	}

	if err := os.MkdirAll(backupDir, 0o750); err != nil {
		t.Fatal(err)
	}
	oldFile := filepath.Join(backupDir, "backup-2026-01-01.sqlite3")
	if err := os.WriteFile(oldFile, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(oldFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	outsideFile := filepath.Join(dir, "do-not-delete.txt")
	if err := os.WriteFile(outsideFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	symLink := filepath.Join(backupDir, "backup-2025-01-01.sqlite3")
	if err := os.Symlink(outsideFile, symLink); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	mgr := NewManager(nil, func() time.Time { return now }, true, nil)
	hooksCfg := config.HooksConfig{
		SQLite: []config.SQLiteHookConfig{{
			Name:          "vaultwarden",
			SourceDB:      srcDB,
			BackupDir:     backupDir,
			FilePrefix:    "backup-",
			FileSuffix:    ".sqlite3",
			RetentionDays: config.IntPtr(10),
			SQLiteBinary:  sqliteBin,
		}},
	}

	var out, errBuf bytes.Buffer
	if err := mgr.RunPre(context.Background(), hooksCfg, &out, &errBuf); err != nil {
		t.Fatalf("RunPre failed: %v (stderr=%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "[hook:sqlite] copying ") {
		t.Fatalf("expected copying log message, got %q", out.String())
	}

	newBackup := filepath.Join(backupDir, "backup-2026-11-27.sqlite3")
	info, err := os.Stat(newBackup)
	if err != nil {
		t.Fatalf("expected backup file %q: %v", newBackup, err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("backup file mode got %o want 0600", info.Mode().Perm())
	}

	// Verify the backed-up database contains the committed row.
	verifyCmd := exec.Command(sqliteBin, newBackup, "SELECT name FROM items WHERE id=1;")
	gotRow, err := verifyCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("query backup db: %v (%s)", err, string(gotRow))
	}
	if strings.TrimSpace(string(gotRow)) != "ok" {
		t.Fatalf("backup db row got %q want %q", strings.TrimSpace(string(gotRow)), "ok")
	}

	// Verify no leftover temp files remain in backupDir.
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".sqlite-") {
			t.Fatalf("leftover temp file %q in backupDir", e.Name())
		}
	}

	if err := mgr.RunPost(context.Background(), hooksCfg, &out, &errBuf); err != nil {
		t.Fatalf("RunPost failed: %v", err)
	}
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("expected old backup file to be removed")
	}
	if _, err := os.Stat(newBackup); err != nil {
		t.Fatalf("expected new backup file to remain: %v", err)
	}
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("expected symlink target outside backupDir to remain untouched: %v", err)
	}
}

func TestSQLiteHookValidationAndErrorCleanup(t *testing.T) {
	dir := t.TempDir()
	validDB := filepath.Join(dir, "valid.db")
	if err := os.WriteFile(validDB, []byte("sqlite-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	emptyDB := filepath.Join(dir, "empty.db")
	if err := os.WriteFile(emptyDB, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	backupDir := filepath.Join(dir, "out")

	tests := []struct {
		name    string
		cfg     config.SQLiteHookConfig
		wantErr string
	}{
		{
			name:    "empty source_db",
			cfg:     config.SQLiteHookConfig{BackupDir: backupDir, FilePrefix: "b-"},
			wantErr: "source_db is empty",
		},
		{
			name:    "missing source_db",
			cfg:     config.SQLiteHookConfig{SourceDB: filepath.Join(dir, "missing.db"), BackupDir: backupDir, FilePrefix: "b-"},
			wantErr: "stat sqlite source",
		},
		{
			name:    "empty 0-byte source_db",
			cfg:     config.SQLiteHookConfig{SourceDB: emptyDB, BackupDir: backupDir, FilePrefix: "b-"},
			wantErr: "is empty",
		},
		{
			name:    "directory source_db",
			cfg:     config.SQLiteHookConfig{SourceDB: dir, BackupDir: backupDir, FilePrefix: "b-"},
			wantErr: "not a regular file",
		},
		{
			name:    "prefix traversal",
			cfg:     config.SQLiteHookConfig{SourceDB: validDB, BackupDir: backupDir, FilePrefix: "../evil-"},
			wantErr: "invalid path characters",
		},
		{
			name:    "suffix slash",
			cfg:     config.SQLiteHookConfig{SourceDB: validDB, BackupDir: backupDir, FilePrefix: "ok-", FileSuffix: "/bad.db"},
			wantErr: "invalid path characters",
		},
		{
			name:    "dest with double quote",
			cfg:     config.SQLiteHookConfig{SourceDB: validDB, BackupDir: backupDir, FilePrefix: `bad"-`},
			wantErr: "contains invalid characters",
		},
		{
			name:    "dest with single quote",
			cfg:     config.SQLiteHookConfig{SourceDB: validDB, BackupDir: backupDir, FilePrefix: `bad'-`},
			wantErr: "contains invalid characters",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fr := &fakeRunner{}
			mgr := NewManager(fr, func() time.Time { return time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC) }, true, nil)
			err := mgr.RunPre(context.Background(), config.HooksConfig{SQLite: []config.SQLiteHookConfig{tc.cfg}}, nil, nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got err=%v want substring %q", err, tc.wantErr)
			}
			if len(fr.calls) != 0 {
				t.Fatalf("expected runner not to be invoked on validation failure, got %d calls", len(fr.calls))
			}
		})
	}

	t.Run("runner args and temp file plus sidecar cleanup on sqlite error", func(t *testing.T) {
		failDir := filepath.Join(dir, "fail-out")
		fr := &fakeRunner{
			fn: func(ctx context.Context, spec runner.CommandSpec) (int, error) {
				if _, ok := ctx.Deadline(); !ok {
					t.Errorf("expected bounded timeout deadline on sqlite3 context")
				}
				wantArgsPrefix := []string{"-bail", "-readonly", "-cmd", ".timeout 30000", validDB}
				if len(spec.Args) != 6 || !reflect.DeepEqual(spec.Args[:5], wantArgsPrefix) {
					t.Errorf("unexpected sqlite3 args: %v", spec.Args)
				}
				if !strings.HasPrefix(spec.Args[5], ".backup '") || !strings.Contains(spec.Args[5], ".sqlite-") {
					t.Errorf("expected temp file in .backup dot command, got %q", spec.Args[5])
				}
				tmpPath := extractSQLiteBackupPath(t, spec.Args[5])
				for _, suffix := range []string{"-journal", "-wal", "-shm"} {
					if err := os.WriteFile(tmpPath+suffix, []byte("sidecar"), 0o600); err != nil {
						t.Errorf("write sidecar %s: %v", suffix, err)
					}
				}
				return 1, errors.New("database is locked")
			},
		}
		mgr := NewManager(fr, func() time.Time { return time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC) }, true, nil)
		err := mgr.RunPre(context.Background(), config.HooksConfig{
			SQLite: []config.SQLiteHookConfig{{
				Name:       "locked",
				SourceDB:   validDB,
				BackupDir:  failDir,
				FilePrefix: "snap-",
				FileSuffix: ".db",
			}},
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "database is locked") {
			t.Fatalf("expected sqlite3 error, got %v", err)
		}
		entries, err := os.ReadDir(failDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected temp file and sidecars to be removed on failure, found %d entries", len(entries))
		}
	})

	t.Run("non-zero exit with nil error synthesizes error and cleans up", func(t *testing.T) {
		failDir := filepath.Join(dir, "nonzero-out")
		fr := &fakeRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				tmpPath := extractSQLiteBackupPath(t, spec.Args[len(spec.Args)-1])
				_ = os.WriteFile(tmpPath, []byte(sqliteHeader+"payload"), 0o600)
				_ = os.WriteFile(tmpPath+"-wal", []byte("wal"), 0o600)
				return 5, nil
			},
		}
		mgr := NewManager(fr, func() time.Time { return time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC) }, true, nil)
		err := mgr.RunPre(context.Background(), config.HooksConfig{
			SQLite: []config.SQLiteHookConfig{{
				Name:       "nonzero",
				SourceDB:   validDB,
				BackupDir:  failDir,
				FilePrefix: "snap-",
				FileSuffix: ".db",
			}},
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "exit 5") {
			t.Fatalf("expected synthesized exit 5 error, got %v", err)
		}
		entries, err := os.ReadDir(failDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected cleanup on non-zero exit, found %d entries", len(entries))
		}
	})

	t.Run("rejects 0-byte output when sqlite3 exits 0", func(t *testing.T) {
		emptyOutDir := filepath.Join(dir, "zero-out")
		fr := &fakeRunner{
			fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
				return 0, nil
			},
		}
		mgr := NewManager(fr, func() time.Time { return time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC) }, true, nil)
		err := mgr.RunPre(context.Background(), config.HooksConfig{
			SQLite: []config.SQLiteHookConfig{{
				Name:       "zero-output",
				SourceDB:   validDB,
				BackupDir:  emptyOutDir,
				FilePrefix: "snap-",
				FileSuffix: ".db",
			}},
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "smaller than 16 bytes") {
			t.Fatalf("expected size rejection error, got %v", err)
		}
		entries, err := os.ReadDir(emptyOutDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected temp file cleanup on 0-byte output, found %d entries", len(entries))
		}
	})

	t.Run("rejects invalid SQLite header when sqlite3 exits 0", func(t *testing.T) {
		badHdrDir := filepath.Join(dir, "bad-header-out")
		fr := &fakeRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				tmpPath := extractSQLiteBackupPath(t, spec.Args[len(spec.Args)-1])
				if err := os.WriteFile(tmpPath, []byte("not a valid sqlite file header!!"), 0o600); err != nil {
					t.Errorf("write fake output: %v", err)
				}
				return 0, nil
			},
		}
		mgr := NewManager(fr, func() time.Time { return time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC) }, true, nil)
		err := mgr.RunPre(context.Background(), config.HooksConfig{
			SQLite: []config.SQLiteHookConfig{{
				Name:       "bad-header",
				SourceDB:   validDB,
				BackupDir:  badHdrDir,
				FilePrefix: "snap-",
				FileSuffix: ".db",
			}},
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "invalid SQLite header") {
			t.Fatalf("expected invalid SQLite header error, got %v", err)
		}
		entries, err := os.ReadDir(badHdrDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected temp file cleanup on invalid header, found %d entries", len(entries))
		}
	})
}

func extractSQLiteBackupPath(t *testing.T, dotCmd string) string {
	t.Helper()
	const prefix = ".backup '"
	if !strings.HasPrefix(dotCmd, prefix) || !strings.HasSuffix(dotCmd, "'") {
		t.Fatalf("unexpected sqlite dot command %q", dotCmd)
	}
	return dotCmd[len(prefix) : len(dotCmd)-1]
}

func TestParseQMList(t *testing.T) {
	tests := []struct {
		name    string
		input   []byte
		want    []string
		wantErr string
	}{
		{
			name: "standard table with header",
			input: []byte(`
      VMID NAME                 STATUS     MEM(MB)    BOOTDISK(GB) PID
       100 web-server           running    4096              32.00 1234
       105 db-node              stopped    8192              64.00 0
`),
			want: []string{"100", "105"},
		},
		{
			name:  "no header and non-numeric lines ignored",
			input: []byte("200 app running\nwarning line\n300 worker stopped\n"),
			want:  []string{"200", "300"},
		},
		{
			name:  "empty output",
			input: nil,
			want:  nil,
		},
		{
			name:    "line exceeding scanner max buffer",
			input:   bytes.Repeat([]byte("a"), maxQMListLineBytes+128),
			wantErr: "scan qm list output",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseQMList(tc.input)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ParseQMList err=%v want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseQMList unexpected err: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ParseQMList got %v want %v", got, tc.want)
			}
		})
	}
}

func TestProxmoxHookDumpAndPostPrune(t *testing.T) {
	sample := `
      VMID NAME                 STATUS     MEM(MB)    BOOTDISK(GB) PID
       100 web-server           running    4096              32.00 1234
       105 db-node              stopped    8192              64.00 0
`
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "config.db")
	if err := os.WriteFile(srcDB, []byte("pve-sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	backupDir := filepath.Join(dir, "pve_backups")
	if err := os.MkdirAll(backupDir, 0o750); err != nil {
		t.Fatal(err)
	}

	// Place a symlink at vm-config destination to verify atomic rename replaces the symlink without following it.
	victim := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	symDest := filepath.Join(backupDir, "vm-config-100-2026-11-27")
	if err := os.Symlink(victim, symDest); err != nil {
		t.Fatal(err)
	}

	fr := &fakeRunner{
		fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
			switch {
			case spec.Name == "sqlite3":
				tmpPath := extractSQLiteBackupPath(t, spec.Args[len(spec.Args)-1])
				if err := os.WriteFile(tmpPath, []byte(sqliteHeader+"pve-db"), 0o600); err != nil {
					t.Errorf("write fake sqlite backup: %v", err)
				}
			case spec.Name == "qm" && len(spec.Args) == 1 && spec.Args[0] == "list":
				_, _ = spec.Stdout.Write([]byte(sample))
			case spec.Name == "qm" && len(spec.Args) == 2 && spec.Args[0] == "config":
				_, _ = spec.Stdout.Write([]byte("memory: 4096\nvmid: " + spec.Args[1] + "\n"))
			}
			return 0, nil
		},
	}

	now := time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC)
	mgr := NewManager(fr, func() time.Time { return now }, true, nil)
	pveCfg := config.HooksConfig{
		Proxmox: config.ProxmoxHookConfig{
			Enabled:       true,
			ConfigDB:      srcDB,
			BackupDir:     backupDir,
			RetentionDays: config.IntPtr(30),
			DumpVMConfigs: true,
			SQLiteBinary:  "sqlite3",
			QMBinary:      "qm",
		},
	}

	if err := mgr.RunPre(context.Background(), pveCfg, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("proxmox pre-hook failed: %v", err)
	}
	for i, c := range fr.calls {
		if !c.hasDeadline {
			t.Fatalf("proxmox call[%d] (%s) missing context deadline", i, c.spec.Name)
		}
	}

	for _, id := range []string{"100", "105"} {
		p := filepath.Join(backupDir, "vm-config-"+id+"-2026-11-27")
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatalf("lstat vm config %s: %v", id, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("expected symlink at %q to be replaced by regular file", p)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("vm config mode got %o want 0600", info.Mode().Perm())
		}
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read vm config %s: %v", id, err)
		}
		if !strings.Contains(string(data), "vmid: "+id) {
			t.Fatalf("unexpected vm config content: %s", string(data))
		}
	}
	victimData, err := os.ReadFile(victim)
	if err != nil || string(victimData) != "untouched" {
		t.Fatalf("symlink target was modified: %q err=%v", string(victimData), err)
	}

	// Verify RunPost prunes old pve-config and vm-config files.
	oldDB := filepath.Join(backupDir, "pve-config-2026-01-01.db")
	oldVM := filepath.Join(backupDir, "vm-config-100-2026-01-01")
	oldTS := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, f := range []string{oldDB, oldVM} {
		if err := os.WriteFile(f, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(f, oldTS, oldTS); err != nil {
			t.Fatal(err)
		}
	}
	if err := mgr.RunPost(context.Background(), pveCfg, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("proxmox post-hook failed: %v", err)
	}
	for _, f := range []string{oldDB, oldVM} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("expected old file %q to be pruned", f)
		}
	}

	// Verify DumpVMConfigs: false skips qm entirely.
	fr2 := &fakeRunner{
		fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
			tmpPath := extractSQLiteBackupPath(t, spec.Args[len(spec.Args)-1])
			if err := os.WriteFile(tmpPath, []byte(sqliteHeader+"pve-db"), 0o600); err != nil {
				t.Errorf("write fake sqlite backup: %v", err)
			}
			return 0, nil
		},
	}
	mgr2 := NewManager(fr2, func() time.Time { return now }, true, nil)
	noDumpCfg := pveCfg
	noDumpCfg.Proxmox.DumpVMConfigs = false
	if err := mgr2.RunPre(context.Background(), noDumpCfg, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("proxmox pre-hook (DumpVMConfigs=false) failed: %v", err)
	}
	if len(fr2.calls) != 1 || fr2.calls[0].spec.Name != "sqlite3" {
		t.Fatalf("expected only sqlite3 call when DumpVMConfigs=false, got %v", fr2.calls)
	}

	// Verify RetentionDays=0 disables pruning in RunPost.
	t.Run("retention_days=0 keeps all files", func(t *testing.T) {
		keepDir := filepath.Join(dir, "pve_keep_zero")
		if err := os.MkdirAll(keepDir, 0o750); err != nil {
			t.Fatal(err)
		}
		ancientDB := filepath.Join(keepDir, "pve-config-2020-01-01.db")
		ancientVM := filepath.Join(keepDir, "vm-config-100-2020-01-01")
		ancientTS := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		for _, f := range []string{ancientDB, ancientVM} {
			if err := os.WriteFile(f, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(f, ancientTS, ancientTS); err != nil {
				t.Fatal(err)
			}
		}
		zeroCfg := config.HooksConfig{
			Proxmox: config.ProxmoxHookConfig{
				Enabled:       true,
				BackupDir:     keepDir,
				RetentionDays: config.IntPtr(0),
			},
		}
		if err := mgr.RunPost(context.Background(), zeroCfg, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
			t.Fatalf("RunPost with retention_days=0 failed: %v", err)
		}
		for _, f := range []string{ancientDB, ancientVM} {
			if _, err := os.Stat(f); err != nil {
				t.Fatalf("expected %q to remain when retention_days=0: %v", f, err)
			}
		}
	})

	t.Run("qm list and qm config failure paths", func(t *testing.T) {
		failCases := []struct {
			name    string
			fn      func(context.Context, runner.CommandSpec) (int, error)
			wantErr string
		}{
			{
				name: "qm list returns error",
				fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
					if spec.Name == "sqlite3" {
						tmpPath := extractSQLiteBackupPath(t, spec.Args[len(spec.Args)-1])
						_ = os.WriteFile(tmpPath, []byte(sqliteHeader+"db"), 0o600)
						return 0, nil
					}
					return 1, errors.New("qm unavailable")
				},
				wantErr: "qm list failed",
			},
			{
				name: "qm list non-zero nil err",
				fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
					if spec.Name == "sqlite3" {
						tmpPath := extractSQLiteBackupPath(t, spec.Args[len(spec.Args)-1])
						_ = os.WriteFile(tmpPath, []byte(sqliteHeader+"db"), 0o600)
						return 0, nil
					}
					return 2, nil
				},
				wantErr: "qm list failed (exit 2)",
			},
			{
				name: "qm config returns error",
				fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
					switch {
					case spec.Name == "sqlite3":
						tmpPath := extractSQLiteBackupPath(t, spec.Args[len(spec.Args)-1])
						_ = os.WriteFile(tmpPath, []byte(sqliteHeader+"db"), 0o600)
						return 0, nil
					case spec.Args[0] == "list":
						_, _ = spec.Stdout.Write([]byte(sample))
						return 0, nil
					default:
						return 1, errors.New("permission denied")
					}
				},
				wantErr: "qm config 100 failed",
			},
			{
				name: "qm config non-zero nil err",
				fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
					switch {
					case spec.Name == "sqlite3":
						tmpPath := extractSQLiteBackupPath(t, spec.Args[len(spec.Args)-1])
						_ = os.WriteFile(tmpPath, []byte(sqliteHeader+"db"), 0o600)
						return 0, nil
					case spec.Args[0] == "list":
						_, _ = spec.Stdout.Write([]byte(sample))
						return 0, nil
					default:
						return 3, nil
					}
				},
				wantErr: "qm config 100 failed (exit 3)",
			},
		}

		for _, tc := range failCases {
			t.Run(tc.name, func(t *testing.T) {
				failMgr := NewManager(&fakeRunner{fn: tc.fn}, func() time.Time { return now }, true, nil)
				failCfg := pveCfg
				failCfg.Proxmox.BackupDir = filepath.Join(dir, "pve_fail_"+strings.ReplaceAll(tc.name, " ", "_"))
				err := failMgr.RunPre(context.Background(), failCfg, nil, nil)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got err=%v want substring %q", err, tc.wantErr)
				}
			})
		}
	})
}

func TestOPNsenseHookTLSAuthValidationAndErrors(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "key")
	secFile := filepath.Join(dir, "secret")
	if err := os.WriteFile(keyFile, []byte("api-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secFile, []byte("api-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 11, 27, 2, 47, 0, 0, time.UTC)

	t.Run("valid TLS XML download and post prune", func(t *testing.T) {
		var gotAuth string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/core/backup/download/this" {
				t.Errorf("unexpected path %q", r.URL.Path)
			}
			gotAuth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`<?xml version="1.0"?><opnsense><version>25.1</version></opnsense>`))
		}))
		defer srv.Close()

		backupDir := filepath.Join(dir, "opnsense-ok")
		mgr := NewManager(nil, func() time.Time { return now }, true, func(string, bool, time.Duration) (*http.Client, error) {
			return srv.Client(), nil
		})
		opnCfg := config.HooksConfig{
			OPNsense: config.OPNsenseHookConfig{
				Enabled:       true,
				Host:          srv.URL,
				KeyFile:       keyFile,
				SecretFile:    secFile,
				BackupDir:     backupDir,
				FilePrefix:    "opnsense-router-config-",
				RetentionDays: config.IntPtr(30),
				Timeout:       config.Duration{Duration: 5 * time.Second},
			},
		}
		if err := mgr.RunPre(context.Background(), opnCfg, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
			t.Fatalf("OPNsense pre-hook failed: %v", err)
		}

		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("api-key:api-secret"))
		if gotAuth != wantAuth {
			t.Fatalf("Authorization got %q want %q", gotAuth, wantAuth)
		}
		dest := filepath.Join(backupDir, "opnsense-router-config-2026-11-27.xml")
		info, err := os.Stat(dest)
		if err != nil {
			t.Fatalf("stat saved xml: %v", err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("saved xml mode got %o want 0600", info.Mode().Perm())
		}
		saved, err := os.ReadFile(dest)
		if err != nil || !strings.Contains(string(saved), "<opnsense>") {
			t.Fatalf("unexpected xml content: %q err=%v", string(saved), err)
		}

		oldXML := filepath.Join(backupDir, "opnsense-router-config-2026-01-01.xml")
		if err := os.WriteFile(oldXML, []byte("<opnsense/>"), 0o600); err != nil {
			t.Fatal(err)
		}
		oldTS := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := os.Chtimes(oldXML, oldTS, oldTS); err != nil {
			t.Fatal(err)
		}
		if err := mgr.RunPost(context.Background(), opnCfg, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
			t.Fatalf("OPNsense post-hook failed: %v", err)
		}
		if _, err := os.Stat(oldXML); !os.IsNotExist(err) {
			t.Fatalf("expected old xml to be pruned")
		}
	})

	t.Run("rejects plaintext http host", func(t *testing.T) {
		mgr := NewManager(nil, func() time.Time { return now }, true, nil)
		err := mgr.RunPre(context.Background(), config.HooksConfig{
			OPNsense: config.OPNsenseHookConfig{
				Enabled:    true,
				Host:       "http://router.example.internal",
				KeyFile:    keyFile,
				SecretFile: secFile,
				BackupDir:  filepath.Join(dir, "opnsense-http"),
				FilePrefix: "cfg-",
			},
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "https scheme") {
			t.Fatalf("expected https scheme error, got %v", err)
		}
	})

	t.Run("rejects invalid file_prefix", func(t *testing.T) {
		mgr := NewManager(nil, func() time.Time { return now }, true, nil)
		err := mgr.RunPre(context.Background(), config.HooksConfig{
			OPNsense: config.OPNsenseHookConfig{
				Enabled:    true,
				Host:       "router.example.internal",
				KeyFile:    keyFile,
				SecretFile: secFile,
				BackupDir:  filepath.Join(dir, "opnsense-prefix"),
				FilePrefix: "../escape-",
			},
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "invalid path characters") {
			t.Fatalf("expected invalid path characters error, got %v", err)
		}
	})

	t.Run("rejects HTTP redirects", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://"+r.Host+"/login", http.StatusFound)
		}))
		defer srv.Close()

		mgr := NewManager(nil, func() time.Time { return now }, true, func(string, bool, time.Duration) (*http.Client, error) {
			return srv.Client(), nil
		})
		err := mgr.RunPre(context.Background(), config.HooksConfig{
			OPNsense: config.OPNsenseHookConfig{
				Enabled:    true,
				Host:       srv.URL,
				KeyFile:    keyFile,
				SecretFile: secFile,
				BackupDir:  filepath.Join(dir, "opnsense-redir"),
				FilePrefix: "cfg-",
			},
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "OPNsense hook rejects HTTP redirects") {
			t.Fatalf("expected redirect error, got %v", err)
		}
	})

	t.Run("rejects host with userinfo, query, or fragment", func(t *testing.T) {
		mgr := NewManager(nil, func() time.Time { return now }, true, nil)
		badHosts := []string{
			"https://user:pass@router.example.internal",
			"https://router.example.internal?foo=bar",
			"https://router.example.internal#frag",
			"user:pass@router.example.internal",
		}
		for _, host := range badHosts {
			err := mgr.RunPre(context.Background(), config.HooksConfig{
				OPNsense: config.OPNsenseHookConfig{
					Enabled:    true,
					Host:       host,
					KeyFile:    keyFile,
					SecretFile: secFile,
					BackupDir:  filepath.Join(dir, "opnsense-bad-host"),
					FilePrefix: "cfg-",
				},
			}, nil, nil)
			if err == nil {
				t.Fatalf("expected error for host %q", host)
			}
		}
	})

	t.Run("accepts case-insensitive OPNsense root element", func(t *testing.T) {
		if err := validateXMLDocument([]byte(`<?xml version="1.0"?><OPNsense><version>25.1</version></OPNsense>`)); err != nil {
			t.Fatalf("expected case-insensitive OPNsense XML to pass, got %v", err)
		}
	})

	t.Run("rejects invalid XML and empty body without writing files", func(t *testing.T) {
		cases := []struct {
			name    string
			body    string
			status  int
			wantErr string
		}{
			{
				name:    "empty body",
				body:    "   \n",
				status:  http.StatusOK,
				wantErr: "response body is empty",
			},
			{
				name:    "HTML login page",
				body:    `<!DOCTYPE html><html><head><meta charset="utf-8"></head><body>Login</body></html>`,
				status:  http.StatusOK,
				wantErr: `root element is "html", want opnsense`,
			},
			{
				name:    "malformed XML inside opnsense",
				body:    `<opnsense><unclosed></opnsense>`,
				status:  http.StatusOK,
				wantErr: "invalid OPNsense XML",
			},
			{
				name:    "well-formed XHTML login page",
				body:    `<?xml version="1.0"?><html><body>Login</body></html>`,
				status:  http.StatusOK,
				wantErr: `root element is "html", want opnsense`,
			},
			{
				name:    "multiple root elements",
				body:    `<opnsense/><extra/>`,
				status:  http.StatusOK,
				wantErr: "multiple root elements",
			},
			{
				name:    "trailing text after root element",
				body:    `<opnsense/>trailing`,
				status:  http.StatusOK,
				wantErr: "unexpected text outside the root element",
			},
			{
				name:    "leading text before root element",
				body:    `leading<opnsense/>`,
				status:  http.StatusOK,
				wantErr: "unexpected text outside the root element",
			},
			{
				name:    "XML declaration without root element",
				body:    `<?xml version="1.0" encoding="UTF-8"?>`,
				status:  http.StatusOK,
				wantErr: "no root element",
			},
			{
				name:    "non-2xx status",
				body:    strings.Repeat("E", 1024),
				status:  http.StatusUnauthorized,
				wantErr: "returned status 401",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()

				backupDir := filepath.Join(dir, "opnsense-bad-"+strings.ReplaceAll(tc.name, " ", "-"))
				mgr := NewManager(nil, func() time.Time { return now }, true, func(string, bool, time.Duration) (*http.Client, error) {
					return &http.Client{
						Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
					}, nil
				})
				err := mgr.RunPre(context.Background(), config.HooksConfig{
					OPNsense: config.OPNsenseHookConfig{
						Enabled:    true,
						Host:       srv.URL,
						KeyFile:    keyFile,
						SecretFile: secFile,
						BackupDir:  backupDir,
						FilePrefix: "cfg-",
					},
				}, nil, nil)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got err=%v want substring %q", err, tc.wantErr)
				}
				if _, statErr := os.Stat(backupDir); !os.IsNotExist(statErr) {
					t.Fatalf("expected backupDir not to be created on invalid response")
				}
			})
		}
	})

	t.Run("rejects response exceeding maxOPNsenseBytes", func(t *testing.T) {
		backupDir := filepath.Join(dir, "opnsense-oversized")
		mgr := NewManager(nil, func() time.Time { return now }, true, func(string, bool, time.Duration) (*http.Client, error) {
			return &http.Client{
				Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(io.LimitReader(repeatByteReader{chunk: bytes.Repeat([]byte("a"), 64*1024)}, maxOPNsenseBytes+1)),
						Header:     make(http.Header),
					}, nil
				}),
			}, nil
		})
		err := mgr.RunPre(context.Background(), config.HooksConfig{
			OPNsense: config.OPNsenseHookConfig{
				Enabled:    true,
				Host:       "https://router.example.internal",
				KeyFile:    keyFile,
				SecretFile: secFile,
				BackupDir:  backupDir,
				FilePrefix: "cfg-",
			},
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("expected size limit error, got %v", err)
		}
		if _, statErr := os.Stat(backupDir); !os.IsNotExist(statErr) {
			t.Fatalf("expected backupDir not to be created on oversized response")
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type repeatByteReader struct {
	chunk []byte
}

func (r repeatByteReader) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		n += copy(p[n:], r.chunk)
	}
	return n, nil
}

func TestVictoriaMetricsAndLogsHooksDirectHTTPAndPodman(t *testing.T) {
	t.Run("direct HTTP skips empty snapshot paths and uses GET for list", func(t *testing.T) {
		var calls []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls = append(calls, r.Method+" "+r.URL.RequestURI())
			if r.URL.Path == "/internal/partition/snapshot/list" {
				_, _ = w.Write([]byte(`["/data/snap-1", "", "   ", "/data/snap 2"]`))
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		mgr := NewManager(nil, time.Now, true, nil)
		hooksCfg := config.HooksConfig{
			VictoriaMetrics: config.VMetricsHookConfig{
				Enabled:  true,
				Endpoint: srv.URL,
				Timeout:  config.Duration{Duration: 5 * time.Second},
			},
			VictoriaLogs: config.VLogsHookConfig{
				Enabled:  true,
				Endpoint: srv.URL,
				Timeout:  config.Duration{Duration: 5 * time.Second},
			},
		}

		if err := mgr.RunPre(context.Background(), hooksCfg, nil, nil); err != nil {
			t.Fatalf("RunPre failed: %v", err)
		}
		if err := mgr.RunPost(context.Background(), hooksCfg, nil, nil); err != nil {
			t.Fatalf("RunPost failed: %v", err)
		}

		want := []string{
			"POST /snapshot/create",
			"POST /internal/partition/snapshot/create",
			"POST /snapshot/delete_all",
			"GET /internal/partition/snapshot/list",
			"POST /internal/partition/snapshot/delete?path=%2Fdata%2Fsnap-1",
			"POST /internal/partition/snapshot/delete?path=%2Fdata%2Fsnap+2",
		}
		if !reflect.DeepEqual(calls, want) {
			t.Fatalf("HTTP calls got %v want %v", calls, want)
		}
	})

	t.Run("direct HTTP rejects oversized snapshot list and non-2xx errors", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/internal/partition/snapshot/list":
				_, _ = w.Write(bytes.Repeat([]byte("a"), maxVLogsListBytes+10))
			default:
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("boom"))
			}
		}))
		defer srv.Close()

		mgr := NewManager(nil, time.Now, true, nil)
		err := mgr.RunPost(context.Background(), config.HooksConfig{
			VictoriaLogs: config.VLogsHookConfig{
				Enabled:  true,
				Endpoint: srv.URL,
				Timeout:  config.Duration{Duration: 5 * time.Second},
			},
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("expected size limit error, got %v", err)
		}

		err = mgr.RunPre(context.Background(), config.HooksConfig{
			VictoriaMetrics: config.VMetricsHookConfig{
				Enabled:  true,
				Endpoint: srv.URL,
				Timeout:  config.Duration{Duration: 5 * time.Second},
			},
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "status 500") {
			t.Fatalf("expected HTTP 500 error, got %v", err)
		}
	})

	t.Run("podman mode uses BusyBox-compatible wget flags and timeout", func(t *testing.T) {
		fr := &fakeRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				for _, a := range spec.Args {
					if a == "-it" || a == "-t" || a == "-i" || a == "--no-verbose" || a == "--tries=1" || a == "--spider" {
						t.Errorf("podman invocation passed forbidden flag %q: %v", a, spec.Args)
					}
				}
				if strings.Contains(strings.Join(spec.Args, " "), "/snapshot/list") {
					_, _ = spec.Stdout.Write([]byte(`["snapA","","snapB"]`))
				}
				return 0, nil
			},
		}
		podMgr := NewManager(fr, time.Now, true, nil)
		podCfg := config.HooksConfig{
			VictoriaMetrics: config.VMetricsHookConfig{
				Enabled:         true,
				Endpoint:        "http://127.0.0.1:8428",
				PodmanContainer: "vmetrics-db",
				PodmanBinary:    "podman",
			},
			VictoriaLogs: config.VLogsHookConfig{
				Enabled:      true,
				Endpoint:     "http://127.0.0.1:9428",
				PodmanPod:    "vmetrics",
				HelperImage:  "alpine",
				PodmanBinary: "podman",
				Timeout:      config.Duration{Duration: 15 * time.Second},
			},
		}
		if err := podMgr.RunPre(context.Background(), podCfg, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
			t.Fatalf("podman RunPre failed: %v", err)
		}
		if err := podMgr.RunPost(context.Background(), podCfg, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
			t.Fatalf("podman RunPost failed: %v", err)
		}

		wantCalls := [][]string{
			{"exec", "vmetrics-db", "wget", "-q", "-O", "/dev/null", "--post-data=", "--", "http://127.0.0.1:8428/snapshot/create"},
			{"run", "--rm", "--pod", "vmetrics", "alpine", "wget", "-q", "-O", "-", "--post-data=", "--", "http://127.0.0.1:9428/internal/partition/snapshot/create"},
			{"exec", "vmetrics-db", "wget", "-q", "-O", "/dev/null", "--post-data=", "--", "http://127.0.0.1:8428/snapshot/delete_all"},
			{"run", "--rm", "--pod", "vmetrics", "alpine", "wget", "-q", "-O", "-", "--", "http://127.0.0.1:9428/internal/partition/snapshot/list"},
			{"run", "--rm", "--pod", "vmetrics", "alpine", "wget", "-q", "-O", "-", "--post-data=", "--", "http://127.0.0.1:9428/internal/partition/snapshot/delete?path=snapA"},
			{"run", "--rm", "--pod", "vmetrics", "alpine", "wget", "-q", "-O", "-", "--post-data=", "--", "http://127.0.0.1:9428/internal/partition/snapshot/delete?path=snapB"},
		}
		if len(fr.calls) != len(wantCalls) {
			t.Fatalf("expected %d podman calls, got %d", len(wantCalls), len(fr.calls))
		}
		for i, wantArgs := range wantCalls {
			if !reflect.DeepEqual(fr.calls[i].spec.Args, wantArgs) {
				t.Errorf("call[%d] args got %v want %v", i, fr.calls[i].spec.Args, wantArgs)
			}
			if !fr.calls[i].hasDeadline {
				t.Errorf("call[%d] expected context deadline to be set", i)
			}
		}
	})

	t.Run("podman and endpoint validation errors", func(t *testing.T) {
		tests := []struct {
			name    string
			cfg     config.HooksConfig
			wantErr string
		}{
			{
				name: "bad VM endpoint scheme",
				cfg: config.HooksConfig{
					VictoriaMetrics: config.VMetricsHookConfig{Enabled: true, Endpoint: "ftp://127.0.0.1:8428"},
				},
				wantErr: "http or https scheme",
			},
			{
				name: "VM container leading dash",
				cfg: config.HooksConfig{
					VictoriaMetrics: config.VMetricsHookConfig{Enabled: true, Endpoint: "http://127.0.0.1:8428", PodmanContainer: "-bad"},
				},
				wantErr: "must not start with '-'",
			},
			{
				name: "VL pod whitespace",
				cfg: config.HooksConfig{
					VictoriaLogs: config.VLogsHookConfig{Enabled: true, Endpoint: "http://127.0.0.1:9428", PodmanPod: "bad pod", HelperImage: "alpine"},
				},
				wantErr: "must not contain whitespace",
			},
			{
				name: "VL missing helper image",
				cfg: config.HooksConfig{
					VictoriaLogs: config.VLogsHookConfig{Enabled: true, Endpoint: "http://127.0.0.1:9428", PodmanPod: "vmetrics"},
				},
				wantErr: "helper_image is empty",
			},
			{
				name: "VL bad endpoint missing host",
				cfg: config.HooksConfig{
					VictoriaLogs: config.VLogsHookConfig{Enabled: true, Endpoint: "http:///no-host"},
				},
				wantErr: "must include a host",
			},
			{
				name: "VM endpoint with query string rejected",
				cfg: config.HooksConfig{
					VictoriaMetrics: config.VMetricsHookConfig{Enabled: true, Endpoint: "http://127.0.0.1:8428?foo=bar"},
				},
				wantErr: "must not include userinfo, query, or fragment",
			},
			{
				name: "VL endpoint with userinfo rejected",
				cfg: config.HooksConfig{
					VictoriaLogs: config.VLogsHookConfig{Enabled: true, Endpoint: "http://user:pass@127.0.0.1:9428"},
				},
				wantErr: "must not include userinfo, query, or fragment",
			},
			{
				name: "VL endpoint with fragment rejected",
				cfg: config.HooksConfig{
					VictoriaLogs: config.VLogsHookConfig{Enabled: true, Endpoint: "http://127.0.0.1:9428#frag"},
				},
				wantErr: "must not include userinfo, query, or fragment",
			},
			{
				name: "VM podman with ca_cert_file rejected",
				cfg: config.HooksConfig{
					VictoriaMetrics: config.VMetricsHookConfig{
						Enabled:         true,
						Endpoint:        "http://127.0.0.1:8428",
						PodmanContainer: "vmetrics-db",
						CACertFile:      "/etc/ssl/ca.pem",
					},
				},
				wantErr: "cannot use ca_cert_file or insecure_tls with podman_container",
			},
			{
				name: "VM podman with insecure_tls rejected",
				cfg: config.HooksConfig{
					VictoriaMetrics: config.VMetricsHookConfig{
						Enabled:         true,
						Endpoint:        "http://127.0.0.1:8428",
						PodmanContainer: "vmetrics-db",
						InsecureTLS:     true,
					},
				},
				wantErr: "cannot use ca_cert_file or insecure_tls with podman_container",
			},
			{
				name: "VL podman with ca_cert_file rejected",
				cfg: config.HooksConfig{
					VictoriaLogs: config.VLogsHookConfig{
						Enabled:     true,
						Endpoint:    "http://127.0.0.1:9428",
						PodmanPod:   "vmetrics",
						HelperImage: "alpine",
						CACertFile:  "/etc/ssl/ca.pem",
					},
				},
				wantErr: "cannot use ca_cert_file or insecure_tls with podman_pod",
			},
			{
				name: "VL podman with insecure_tls rejected",
				cfg: config.HooksConfig{
					VictoriaLogs: config.VLogsHookConfig{
						Enabled:     true,
						Endpoint:    "http://127.0.0.1:9428",
						PodmanPod:   "vmetrics",
						HelperImage: "alpine",
						InsecureTLS: true,
					},
				},
				wantErr: "cannot use ca_cert_file or insecure_tls with podman_pod",
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				fr := &fakeRunner{}
				mgr := NewManager(fr, time.Now, true, nil)
				err := mgr.RunPre(context.Background(), tc.cfg, nil, nil)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("RunPre got err=%v want substring %q", err, tc.wantErr)
				}
				errPost := mgr.RunPost(context.Background(), tc.cfg, nil, nil)
				if errPost == nil || !strings.Contains(errPost.Error(), tc.wantErr) {
					t.Fatalf("RunPost got err=%v want substring %q", errPost, tc.wantErr)
				}
				if len(fr.calls) != 0 {
					t.Fatalf("expected runner not to run on validation error")
				}
			})
		}
	})

	t.Run("podman mode rejects oversized snapshot list and non-zero nil err", func(t *testing.T) {
		frOversized := &fakeRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				_, _ = spec.Stdout.Write(bytes.Repeat([]byte("a"), maxVLogsListBytes+1))
				return 0, nil
			},
		}
		mgrOversized := NewManager(frOversized, time.Now, true, nil)
		err := mgrOversized.RunPost(context.Background(), config.HooksConfig{
			VictoriaLogs: config.VLogsHookConfig{
				Enabled:     true,
				Endpoint:    "http://127.0.0.1:9428",
				PodmanPod:   "vmetrics",
				HelperImage: "alpine",
			},
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("expected oversized podman snapshot list error, got %v", err)
		}

		frNonZero := &fakeRunner{
			fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
				return 4, nil
			},
		}
		mgrNonZero := NewManager(frNonZero, time.Now, true, nil)
		err = mgrNonZero.RunPre(context.Background(), config.HooksConfig{
			VictoriaMetrics: config.VMetricsHookConfig{
				Enabled:         true,
				Endpoint:        "http://127.0.0.1:8428",
				PodmanContainer: "vmetrics-db",
			},
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "exit 4") {
			t.Fatalf("expected synthesized exit 4 error, got %v", err)
		}
	})
}

func TestParseVLogsSnapshotList(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    []string
		wantErr bool
	}{
		{name: "empty", raw: "  ", want: nil},
		{name: "null", raw: "null", want: nil},
		{name: "valid array", raw: `["a","b"]`, want: []string{"a", "b"}},
		{name: "invalid JSON", raw: `{not-an-array}`, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseVLogsSnapshotList([]byte(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestPruneOldFilesBoundaries(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	t.Run("rejects empty prefix and suffix", func(t *testing.T) {
		_, err := PruneOldFiles(t.TempDir(), "", "", 10, now, nil)
		if err == nil || !strings.Contains(err.Error(), "non-empty prefix or suffix") {
			t.Fatalf("expected empty affix error, got %v", err)
		}
	})

	t.Run("disabled when retentionDays <= 0", func(t *testing.T) {
		dir := t.TempDir()
		f := filepath.Join(dir, "snap-2000-01-01.db")
		if err := os.WriteFile(f, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		removed, err := PruneOldFiles(dir, "snap-", ".db", 0, now, nil)
		if err != nil || removed != 0 {
			t.Fatalf("got removed=%d err=%v want 0, nil", removed, err)
		}
	})

	t.Run("non-existent directory succeeds with 0 removed", func(t *testing.T) {
		removed, err := PruneOldFiles(filepath.Join(t.TempDir(), "does-not-exist"), "snap-", ".db", 10, now, nil)
		if err != nil || removed != 0 {
			t.Fatalf("got removed=%d err=%v want 0, nil", removed, err)
		}
	})

	t.Run("large retentionDays does not overflow and overlapping affixes are skipped", func(t *testing.T) {
		dir := t.TempDir()
		oldTS := time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
		recentTS := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

		// "abc" has prefix "ab" and suffix "bc", but len("abc") < len("ab")+len("bc").
		overlap := filepath.Join(dir, "abc")
		veryOld := filepath.Join(dir, "ab-old-bc")
		stillKept := filepath.Join(dir, "ab-keep-bc")

		for _, item := range []struct {
			path string
			ts   time.Time
		}{
			{overlap, oldTS},
			{veryOld, oldTS},
			{stillKept, recentTS},
		} {
			if err := os.WriteFile(item.path, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(item.path, item.ts, item.ts); err != nil {
				t.Fatal(err)
			}
		}

		// 36500 days (~100 years) overflows int64 time.Duration nanoseconds if multiplied directly.
		removed, err := PruneOldFiles(dir, "ab", "bc", 36500, now, &bytes.Buffer{})
		if err != nil {
			t.Fatalf("PruneOldFiles failed: %v", err)
		}
		if removed != 1 {
			t.Fatalf("removed got %d want 1", removed)
		}
		if _, err := os.Stat(veryOld); !os.IsNotExist(err) {
			t.Fatalf("expected %q to be removed", veryOld)
		}
		if _, err := os.Stat(overlap); err != nil {
			t.Fatalf("expected overlapping affix file %q to remain: %v", overlap, err)
		}
		if _, err := os.Stat(stillKept); err != nil {
			t.Fatalf("expected %q to remain: %v", stillKept, err)
		}
	})
}

func TestCustomHooksTimeoutNilWritersAndPostContinues(t *testing.T) {
	fr := &fakeRunner{
		fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
			if spec.Name == "fail-first" {
				return 2, errors.New("failed")
			}
			return 0, nil
		},
	}

	mgr := NewManager(fr, time.Now, true, nil)
	hooksCfg := config.HooksConfig{
		Pre: []config.CustomHookConfig{
			{Name: "default-timeout", Command: "echo", Args: []string{"hi"}},
			{Name: "explicit-timeout", Command: "echo", Args: []string{"bye"}, Timeout: config.Duration{Duration: 10 * time.Second}},
		},
		Post: []config.CustomHookConfig{
			{Name: "post-1", Command: "fail-first"},
			{Name: "post-2", Command: "run-second"},
		},
	}

	if err := mgr.RunPre(context.Background(), hooksCfg, nil, nil); err != nil {
		t.Fatalf("RunPre failed: %v", err)
	}
	if len(fr.calls) != 2 {
		t.Fatalf("expected 2 pre calls, got %d", len(fr.calls))
	}
	if !fr.calls[0].hasDeadline || !fr.calls[1].hasDeadline {
		t.Fatalf("expected both custom hooks to have deadlines")
	}
	if !fr.calls[1].deadline.Before(fr.calls[0].deadline) {
		t.Fatalf("expected explicit 10s deadline before default 5m deadline")
	}

	err := mgr.RunPost(context.Background(), hooksCfg, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "post-1") {
		t.Fatalf("expected post-1 error, got %v", err)
	}
	if len(fr.calls) != 4 || fr.calls[3].spec.Name != "run-second" {
		t.Fatalf("expected second post-hook to run after first failed, calls=%v", fr.calls)
	}

	// Custom hook non-zero exit with nil error must fail via runHookCommand.
	frNonZero := &fakeRunner{
		fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
			return 9, nil
		},
	}
	mgrNonZero := NewManager(frNonZero, time.Now, true, nil)
	err = mgrNonZero.RunPre(context.Background(), config.HooksConfig{
		Pre: []config.CustomHookConfig{{Name: "nonzero-hook", Command: "check-script"}},
	}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "exit 9") {
		t.Fatalf("expected synthesized exit 9 error for custom hook, got %v", err)
	}
}
