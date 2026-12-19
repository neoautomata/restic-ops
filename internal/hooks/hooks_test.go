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

func mustWriteBytes(t *testing.T, w io.Writer, data []byte) {
	t.Helper()
	if _, err := w.Write(data); err != nil {
		t.Errorf("write test bytes: %v", err)
	}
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

func TestRunHookCommandExitAndErrorNormalization(t *testing.T) {
	tests := []struct {
		name     string
		retCode  int
		retErr   error
		wantCode int
		wantErr  string
	}{
		{
			name:     "zero exit with nil error succeeds",
			retCode:  0,
			retErr:   nil,
			wantCode: 0,
		},
		{
			name:     "non-zero exit with nil error synthesizes error",
			retCode:  5,
			retErr:   nil,
			wantCode: 5,
			wantErr:  `command "probe" exited with code 5`,
		},
		{
			name:     "zero exit with error coerces exit code to 1",
			retCode:  0,
			retErr:   errors.New("exec failure"),
			wantCode: 1,
			wantErr:  "exec failure",
		},
		{
			name:     "non-zero exit with error preserves exit code",
			retCode:  7,
			retErr:   errors.New("process failed"),
			wantCode: 7,
			wantErr:  "process failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mgr := NewManager(&fakeRunner{
				fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
					return tc.retCode, tc.retErr
				},
			}, time.Now, true, nil)
			code, err := mgr.runHookCommand(context.Background(), runner.CommandSpec{Name: "probe"})
			if code != tc.wantCode {
				t.Fatalf("code got %d want %d", code, tc.wantCode)
			}
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err got %v want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestSQLiteHookRealIntegrationAndPrune(t *testing.T) {
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		// Skip this integration test when the host does not provide sqlite3.
		t.Skip("sqlite3 not installed")
	}

	dir := t.TempDir()
	srcDB := filepath.Join(dir, "app.sqlite3")
	backupDir := filepath.Join(dir, "backups")

	createTestSQLiteDB(t, sqliteBin, srcDB, "ok")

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

	// Check that the backed-up database contains the committed row.
	queryCmd := exec.Command(sqliteBin, newBackup, "SELECT name FROM items WHERE id=1;")
	gotRow, err := queryCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("query backup db: %v (%s)", err, string(gotRow))
	}
	if strings.TrimSpace(string(gotRow)) != "ok" {
		t.Fatalf("backup db row got %q want %q", strings.TrimSpace(string(gotRow)), "ok")
	}

	// Check that no temporary files remain in backupDir.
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
		t.Fatalf("expected old backup file to be deleted")
	}
	if _, err := os.Stat(newBackup); err != nil {
		t.Fatalf("expected new backup file to remain: %v", err)
	}
	if _, err := os.Lstat(symLink); err != nil {
		t.Fatalf("expected matching symlink to remain untouched: %v", err)
	}
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("expected symlink target outside backupDir to remain untouched: %v", err)
	}
}

func TestSQLiteHookValidationSymlinkRejectionAndFailFast(t *testing.T) {
	dir := t.TempDir()
	validDB := filepath.Join(dir, "valid.db")
	if err := os.WriteFile(validDB, []byte(sqliteHeader+"payload"), 0o600); err != nil {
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
			name:    "empty backup_dir",
			cfg:     config.SQLiteHookConfig{SourceDB: validDB, BackupDir: "  ", FilePrefix: "b-"},
			wantErr: "backup_dir is empty",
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
			name:    "prefix control character",
			cfg:     config.SQLiteHookConfig{SourceDB: validDB, BackupDir: backupDir, FilePrefix: "bad\t-"},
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
		{
			name:    "backup_dir with control character",
			cfg:     config.SQLiteHookConfig{SourceDB: validDB, BackupDir: filepath.Join(dir, "bad\x1bdir"), FilePrefix: "ok-"},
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
				t.Fatalf("expected runner not to run on validation failure, got %d calls", len(fr.calls))
			}
		})
	}

	t.Run("runner args and sidecar cleanup on sqlite error", func(t *testing.T) {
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
			t.Fatalf("expected temp file and sidecars to be deleted on failure, found %d entries", len(entries))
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

	t.Run("rejects symlink swap and preserves target permissions", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			// Skip this test on Windows because POSIX file permissions require Unix.
			t.Skip("POSIX permission check requires Unix")
		}
		swapDir := filepath.Join(dir, "symlink-swap-out")
		target := filepath.Join(dir, "sensitive-target.db")
		if err := os.WriteFile(target, []byte(sqliteHeader+"victim-data"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, 0o644); err != nil {
			t.Fatal(err)
		}
		fr := &fakeRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				tmpPath := extractSQLiteBackupPath(t, spec.Args[len(spec.Args)-1])
				if err := os.Remove(tmpPath); err != nil {
					t.Errorf("remove temp file: %v", err)
				}
				if err := os.Symlink(target, tmpPath); err != nil {
					t.Errorf("create symlink swap: %v", err)
				}
				return 0, nil
			},
		}
		mgr := NewManager(fr, func() time.Time { return time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC) }, true, nil)
		err := mgr.RunPre(context.Background(), config.HooksConfig{
			SQLite: []config.SQLiteHookConfig{{
				Name:       "symlink-swap",
				SourceDB:   validDB,
				BackupDir:  swapDir,
				FilePrefix: "snap-",
				FileSuffix: ".db",
			}},
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "must not be a symlink") {
			t.Fatalf("expected symlink rejection error, got %v", err)
		}
		dest := filepath.Join(swapDir, "snap-2026-11-27.db")
		if _, statErr := os.Lstat(dest); !os.IsNotExist(statErr) {
			t.Fatalf("expected destination %q not to exist", dest)
		}
		targetInfo, err := os.Stat(target)
		if err != nil {
			t.Fatalf("stat target: %v", err)
		}
		if targetInfo.Mode().Perm() != 0o644 {
			t.Fatalf("target permissions changed to %o want 0644", targetInfo.Mode().Perm())
		}
	})

	t.Run("RunPre stops at first failing SQLite hook", func(t *testing.T) {
		fr := &fakeRunner{
			fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
				return 1, errors.New("first sqlite failed")
			},
		}
		mgr := NewManager(fr, func() time.Time { return time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC) }, true, nil)
		err := mgr.RunPre(context.Background(), config.HooksConfig{
			SQLite: []config.SQLiteHookConfig{
				{Name: "db1", SourceDB: validDB, BackupDir: filepath.Join(dir, "ff1"), FilePrefix: "a-", FileSuffix: ".db"},
				{Name: "db2", SourceDB: validDB, BackupDir: filepath.Join(dir, "ff2"), FilePrefix: "b-", FileSuffix: ".db"},
			},
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "first sqlite failed") {
			t.Fatalf("expected first sqlite error, got %v", err)
		}
		if len(fr.calls) != 1 {
			t.Fatalf("expected fail-fast after 1 call, got %d calls", len(fr.calls))
		}
	})

	t.Run("rejects symlinked source_db and ancestor directories", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			// Skip symlink tests on Windows because symlink creation requires elevated privileges.
			t.Skip("symlink tests require Unix permissions")
		}

		realParent := filepath.Join(dir, "real-src-parent")
		realNested := filepath.Join(realParent, "nested")
		if err := os.MkdirAll(realNested, 0o755); err != nil {
			t.Fatal(err)
		}
		realDB := filepath.Join(realNested, "app.db")
		if err := os.WriteFile(realDB, []byte(sqliteHeader+"payload"), 0o600); err != nil {
			t.Fatal(err)
		}

		symFile := filepath.Join(dir, "symlink-app.db")
		if err := os.Symlink(realDB, symFile); err != nil {
			t.Fatal(err)
		}
		symParent := filepath.Join(dir, "symlink-src-parent")
		if err := os.Symlink(realNested, symParent); err != nil {
			t.Fatal(err)
		}
		symGrandparent := filepath.Join(dir, "symlink-src-grandparent")
		if err := os.Symlink(realParent, symGrandparent); err != nil {
			t.Fatal(err)
		}

		symBackupTarget := filepath.Join(dir, "real-backup-target")
		if err := os.MkdirAll(symBackupTarget, 0o750); err != nil {
			t.Fatal(err)
		}
		symBackupDir := filepath.Join(dir, "symlink-backup-dir")
		if err := os.Symlink(symBackupTarget, symBackupDir); err != nil {
			t.Fatal(err)
		}

		fileAsBackupDir := filepath.Join(dir, "file-not-dir")
		if err := os.WriteFile(fileAsBackupDir, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name      string
			sourceDB  string
			backupDir string
			wantErr   string
		}{
			{
				name:      "symlinked source_db file",
				sourceDB:  symFile,
				backupDir: filepath.Join(dir, "out-sym-src"),
				wantErr:   "must not be a symbolic link",
			},
			{
				name:      "symlinked source_db parent directory",
				sourceDB:  filepath.Join(symParent, "app.db"),
				backupDir: filepath.Join(dir, "out-sym-parent"),
				wantErr:   "must not be a symbolic link",
			},
			{
				name:      "symlinked source_db grandparent directory",
				sourceDB:  filepath.Join(symGrandparent, "nested", "app.db"),
				backupDir: filepath.Join(dir, "out-sym-grandparent"),
				wantErr:   "must not be a symbolic link",
			},
			{
				name:      "symlinked backup_dir",
				sourceDB:  validDB,
				backupDir: symBackupDir,
				wantErr:   "must not be a symbolic link",
			},
			{
				name:      "symlinked ancestor of non-existent backup_dir",
				sourceDB:  validDB,
				backupDir: filepath.Join(symBackupDir, "nested", "child"),
				wantErr:   "must not be a symbolic link",
			},
			{
				name:      "regular file at backup_dir",
				sourceDB:  validDB,
				backupDir: fileAsBackupDir,
				wantErr:   "is not a directory",
			},
			{
				name:      "regular file at backup_dir ancestor",
				sourceDB:  validDB,
				backupDir: filepath.Join(fileAsBackupDir, "child"),
				wantErr:   "is not a directory",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fr := &fakeRunner{}
				mgr := NewManager(fr, func() time.Time { return time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC) }, true, nil)
				err := mgr.RunPre(context.Background(), config.HooksConfig{
					SQLite: []config.SQLiteHookConfig{{
						Name:       tc.name,
						SourceDB:   tc.sourceDB,
						BackupDir:  tc.backupDir,
						FilePrefix: "snap-",
						FileSuffix: ".db",
					}},
				}, nil, nil)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got err=%v want substring %q", err, tc.wantErr)
				}
				if len(fr.calls) != 0 {
					t.Fatalf("expected runner not to run, got %d calls", len(fr.calls))
				}
			})
		}

		if _, err := os.Lstat(filepath.Join(symBackupTarget, "nested")); !os.IsNotExist(err) {
			t.Fatalf("expected no subdirectory created through symlinked backup_dir ancestor")
		}
	})

	t.Run("checkRealDirMode rejects NTFS directory junction mode", func(t *testing.T) {
		modeCases := []struct {
			name    string
			mode    os.FileMode
			wantErr string
		}{
			{name: "regular directory", mode: os.ModeDir | 0o750},
			{name: "symbolic link", mode: os.ModeSymlink | 0o777, wantErr: "must not be a symbolic link"},
			{name: "NTFS directory junction", mode: os.ModeDir | os.ModeIrregular | 0o755, wantErr: "must not be a symbolic link or junction"},
			{name: "regular file", mode: 0o600, wantErr: "is not a directory"},
		}
		for _, tc := range modeCases {
			t.Run(tc.name, func(t *testing.T) {
				err := checkRealDirMode("sqlite backup directory", "/tmp/example", tc.mode)
				if tc.wantErr == "" {
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got err=%v want substring %q", err, tc.wantErr)
				}
			})
		}
	})
}

func createTestSQLiteDB(t *testing.T, sqliteBin, path, rowValue string) {
	t.Helper()
	cmd := exec.Command(sqliteBin, path, "PRAGMA journal_mode=WAL; CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT); INSERT INTO items VALUES (1, '"+rowValue+"');")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create test sqlite db: %v (%s)", err, string(out))
	}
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
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		// Skip this integration test when the host does not provide sqlite3.
		t.Skip("sqlite3 not installed")
	}
	if runtime.GOOS == "windows" {
		// Skip this test on Windows because the shell stub requires POSIX /bin/sh.
		t.Skip("POSIX shell stub requires Unix")
	}

	dir := t.TempDir()
	srcDB := filepath.Join(dir, "config.db")
	createTestSQLiteDB(t, sqliteBin, srcDB, "pve-row")
	backupDir := filepath.Join(dir, "pve_backups")
	if err := os.MkdirAll(backupDir, 0o750); err != nil {
		t.Fatal(err)
	}

	// Write a real executable qm stub script so ExecRunner exercises real subprocess pipes.
	qmLog := filepath.Join(dir, "qm.log")
	qmStub := filepath.Join(dir, "qm")
	qmScript := `#!/bin/sh
printf '%s\n' "$*" >> "$QM_LOG"
case "$1" in
  list)
    cat <<'EOF'
      VMID NAME                 STATUS     MEM(MB)    BOOTDISK(GB) PID
       100 web-server           running    4096              32.00 1234
       105 db-node              stopped    8192              64.00 0
EOF
    ;;
  config)
    printf 'memory: 4096\nvmid: %s\n' "$2"
    ;;
  *)
    exit 2
    ;;
esac
`
	if err := os.WriteFile(qmStub, []byte(qmScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QM_LOG", qmLog)

	// Place a symlink at a VM config path to confirm atomic rename replaces it without following it.
	victim := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	symDest := filepath.Join(backupDir, "vm-config-100-2026-11-27")
	if err := os.Symlink(victim, symDest); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC)
	mgr := NewManager(runner.ExecRunner{}, func() time.Time { return now }, true, nil)
	pveCfg := config.HooksConfig{
		Proxmox: config.ProxmoxHookConfig{
			Enabled:       true,
			ConfigDB:      srcDB,
			BackupDir:     backupDir,
			RetentionDays: config.IntPtr(30),
			DumpVMConfigs: true,
			SQLiteBinary:  sqliteBin,
			QMBinary:      qmStub,
		},
	}

	if err := mgr.RunPre(context.Background(), pveCfg, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("proxmox pre-hook failed: %v", err)
	}

	pveDB := filepath.Join(backupDir, "pve-config-2026-11-27.db")
	if _, err := os.Stat(pveDB); err != nil {
		t.Fatalf("expected pve config db %q: %v", pveDB, err)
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
		if info.Mode().Perm() != 0o600 {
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
		t.Fatalf("symlink target changed: %q err=%v", string(victimData), err)
	}

	// Check that RunPost prunes old pve-config and vm-config files, and honors EffectiveRetentionDays.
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
	disabledPruneCfg := pveCfg
	disabledPruneCfg.Proxmox.RetentionDays = config.IntPtr(0)
	if err := mgr.RunPost(context.Background(), disabledPruneCfg, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("proxmox post-hook with retention_days=0 failed: %v", err)
	}
	for _, f := range []string{oldDB, oldVM} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("expected %q to remain when retention_days=0: %v", f, err)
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

	// Check that DumpVMConfigs=false skips qm.
	failQM := filepath.Join(dir, "qm-fail")
	if err := os.WriteFile(failQM, []byte("#!/bin/sh\necho unexpected >&2\nexit 99\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	noDumpCfg := pveCfg
	noDumpCfg.Proxmox.BackupDir = filepath.Join(dir, "pve_no_dump")
	noDumpCfg.Proxmox.DumpVMConfigs = false
	noDumpCfg.Proxmox.QMBinary = failQM
	if err := mgr.RunPre(context.Background(), noDumpCfg, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("proxmox pre-hook (DumpVMConfigs=false) failed: %v", err)
	}

	t.Run("qm list and qm config error and output cap paths", func(t *testing.T) {
		sample := "VMID NAME STATUS\n100 web running\n"
		failCases := []struct {
			name    string
			fn      func(context.Context, runner.CommandSpec) (int, error)
			wantErr string
		}{
			{
				name: "qm list returns error",
				fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
					if spec.Name == sqliteBin {
						tmpPath := extractSQLiteBackupPath(t, spec.Args[len(spec.Args)-1])
						if err := os.WriteFile(tmpPath, []byte(sqliteHeader+"db"), 0o600); err != nil {
							return 1, err
						}
						return 0, nil
					}
					return 1, errors.New("qm unavailable")
				},
				wantErr: "qm list failed",
			},
			{
				name: "qm list exceeds output cap",
				fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
					if spec.Name == sqliteBin {
						tmpPath := extractSQLiteBackupPath(t, spec.Args[len(spec.Args)-1])
						if err := os.WriteFile(tmpPath, []byte(sqliteHeader+"db"), 0o600); err != nil {
							return 1, err
						}
						return 0, nil
					}
					mustWriteBytes(t, spec.Stdout, bytes.Repeat([]byte("a"), maxQMOutputBytes+1))
					return 0, nil
				},
				wantErr: "qm list output exceeds",
			},
			{
				name: "qm config returns error",
				fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
					switch {
					case spec.Name == sqliteBin:
						tmpPath := extractSQLiteBackupPath(t, spec.Args[len(spec.Args)-1])
						if err := os.WriteFile(tmpPath, []byte(sqliteHeader+"db"), 0o600); err != nil {
							return 1, err
						}
						return 0, nil
					case spec.Args[0] == "list":
						mustWriteBytes(t, spec.Stdout, []byte(sample))
						return 0, nil
					default:
						return 1, errors.New("permission denied")
					}
				},
				wantErr: "qm config 100 failed",
			},
			{
				name: "qm config exceeds output cap",
				fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
					switch {
					case spec.Name == sqliteBin:
						tmpPath := extractSQLiteBackupPath(t, spec.Args[len(spec.Args)-1])
						if err := os.WriteFile(tmpPath, []byte(sqliteHeader+"db"), 0o600); err != nil {
							return 1, err
						}
						return 0, nil
					case spec.Args[0] == "list":
						mustWriteBytes(t, spec.Stdout, []byte(sample))
						return 0, nil
					default:
						mustWriteBytes(t, spec.Stdout, bytes.Repeat([]byte("x"), maxQMOutputBytes+1))
						return 0, nil
					}
				},
				wantErr: "qm config 100 output exceeds",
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

func TestValidateXMLDocument(t *testing.T) {
	tests := []struct {
		name    string
		xml     string
		wantErr string
	}{
		{
			name: "lowercase opnsense root",
			xml:  `<?xml version="1.0"?><opnsense><version>25.1</version></opnsense>`,
		},
		{
			name: "case-insensitive OPNsense root",
			xml:  `<?xml version="1.0"?><OPNsense><version>25.1</version></OPNsense>`,
		},
		{
			name: "XML comments around root",
			xml:  `<?xml version="1.0"?><!-- header --><opnsense><!-- body --><v>1</v></opnsense><!-- footer -->`,
		},
		{
			name: "namespaced opnsense root",
			xml:  `<cfg:opnsense xmlns:cfg="urn:opnsense:test"><cfg:version>25.1</cfg:version></cfg:opnsense>`,
		},
		{
			name:    "empty body",
			xml:     "   \n",
			wantErr: "response body is empty",
		},
		{
			name:    "DOCTYPE directive rejected",
			xml:     `<!DOCTYPE opnsense SYSTEM "http://example.invalid/x.dtd"><opnsense/>`,
			wantErr: "must not contain XML directives",
		},
		{
			name:    "ENTITY directive rejected",
			xml:     `<!DOCTYPE opnsense [<!ENTITY xxe SYSTEM "file:///etc/passwd">]><opnsense>&xxe;</opnsense>`,
			wantErr: "must not contain XML directives",
		},
		{
			name:    "HTML login page with DOCTYPE rejected",
			xml:     `<!DOCTYPE html><html><head><meta charset="utf-8"></head><body>Login</body></html>`,
			wantErr: "must not contain XML directives",
		},
		{
			name:    "well-formed XHTML login page rejected",
			xml:     `<?xml version="1.0"?><html><body>Login</body></html>`,
			wantErr: `root element is "html" instead of opnsense`,
		},
		{
			name:    "malformed XML inside opnsense",
			xml:     `<opnsense><unclosed></opnsense>`,
			wantErr: "invalid OPNsense XML",
		},
		{
			name:    "multiple root elements",
			xml:     `<opnsense/><extra/>`,
			wantErr: "multiple root elements",
		},
		{
			name:    "trailing text after root element",
			xml:     `<opnsense/>trailing`,
			wantErr: "unexpected text outside the root element",
		},
		{
			name:    "leading text before root element",
			xml:     `leading<opnsense/>`,
			wantErr: "unexpected text outside the root element",
		},
		{
			name:    "XML declaration without root element",
			xml:     `<?xml version="1.0" encoding="UTF-8"?>`,
			wantErr: "no root element",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateXMLDocument([]byte(tc.xml))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got err=%v want substring %q", err, tc.wantErr)
			}
		})
	}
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

	t.Run("valid TLS XML download with leading UTF-8 BOM", func(t *testing.T) {
		bomXML := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`<?xml version="1.0"?><opnsense><version>25.1</version></opnsense>`)...)
		if err := validateXMLDocument(bomXML); err != nil {
			t.Fatalf("validateXMLDocument rejected valid XML with UTF-8 BOM: %v", err)
		}
	})

	t.Run("valid TLS XML download and post prune", func(t *testing.T) {
		var gotAuth string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/core/backup/download/this" {
				t.Errorf("unexpected path %q", r.URL.Path)
			}
			gotAuth = r.Header.Get("Authorization")
			mustWriteBytes(t, w, []byte(`<?xml version="1.0"?><opnsense><version>25.1</version></opnsense>`))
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

	t.Run("rejects insecure secret file permissions when enforceSecretPerm is true", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			// Skip this test on Windows because POSIX file permissions require Unix.
			t.Skip("POSIX permission check requires Unix")
		}
		wideKey := filepath.Join(dir, "wide-key")
		if err := os.WriteFile(wideKey, []byte("api-key\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(wideKey, 0o644); err != nil {
			t.Fatal(err)
		}
		mgr := NewManager(nil, func() time.Time { return now }, true, nil)
		err := mgr.RunPre(context.Background(), config.HooksConfig{
			OPNsense: config.OPNsenseHookConfig{
				Enabled:    true,
				Host:       "router.example.internal",
				KeyFile:    wideKey,
				SecretFile: secFile,
				BackupDir:  filepath.Join(dir, "opnsense-perm"),
				FilePrefix: "cfg-",
			},
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "read OPNsense key") {
			t.Fatalf("expected key permission error, got %v", err)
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

	t.Run("rejects invalid file_prefix in RunPre and RunPost and empty backup_dir in RunPost", func(t *testing.T) {
		mgr := NewManager(nil, func() time.Time { return now }, true, nil)
		badPrefixCfg := config.HooksConfig{
			OPNsense: config.OPNsenseHookConfig{
				Enabled:    true,
				Host:       "router.example.internal",
				KeyFile:    keyFile,
				SecretFile: secFile,
				BackupDir:  filepath.Join(dir, "opnsense-prefix"),
				FilePrefix: "../escape-",
			},
		}
		if err := mgr.RunPre(context.Background(), badPrefixCfg, nil, nil); err == nil || !strings.Contains(err.Error(), "invalid path characters") {
			t.Fatalf("RunPre expected invalid path characters error, got %v", err)
		}
		if err := mgr.RunPost(context.Background(), badPrefixCfg, nil, nil); err == nil || !strings.Contains(err.Error(), "invalid path characters") {
			t.Fatalf("RunPost expected invalid path characters error, got %v", err)
		}

		emptyDirPostCfg := config.HooksConfig{
			OPNsense: config.OPNsenseHookConfig{
				Enabled:       true,
				BackupDir:     "  ",
				FilePrefix:    "cfg-",
				RetentionDays: config.IntPtr(10),
			},
		}
		if err := mgr.RunPost(context.Background(), emptyDirPostCfg, nil, nil); err == nil || !strings.Contains(err.Error(), "prune directory is empty") {
			t.Fatalf("RunPost expected empty prune directory error, got %v", err)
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

	t.Run("truncates error body to maxErrorBodyBytes and skips writing files on invalid responses", func(t *testing.T) {
		cases := []struct {
			name        string
			body        string
			status      int
			wantErr     string
			checkCapErr bool
		}{
			{
				name:    "DOCTYPE directive rejected",
				body:    `<!DOCTYPE opnsense><opnsense/>`,
				status:  http.StatusOK,
				wantErr: "must not contain XML directives",
			},
			{
				name:    "wrong root element rejected",
				body:    `<?xml version="1.0"?><html><body>Login</body></html>`,
				status:  http.StatusOK,
				wantErr: `root element is "html" instead of opnsense`,
			},
			{
				name:        "non-2xx status truncates error body",
				body:        strings.Repeat("E", 1024),
				status:      http.StatusUnauthorized,
				wantErr:     "returned status 401",
				checkCapErr: true,
			},
			{
				name:    "UTF-8 BOM only is empty",
				body:    "\xEF\xBB\xBF   ",
				status:  http.StatusOK,
				wantErr: "response body is empty",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tc.status)
					// The client may stop reading early on truncated error responses.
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
				if tc.checkCapErr {
					if !strings.Contains(err.Error(), strings.Repeat("E", maxErrorBodyBytes)) {
						t.Fatalf("expected truncated error body of %d bytes", maxErrorBodyBytes)
					}
					if strings.Contains(err.Error(), strings.Repeat("E", maxErrorBodyBytes+1)) {
						t.Fatalf("error body exceeded %d byte cap", maxErrorBodyBytes)
					}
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

func TestURLValidationBoundaries(t *testing.T) {
	httpCases := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{name: "valid http endpoint", raw: "http://127.0.0.1:8428"},
		{name: "valid https endpoint with path", raw: "https://metrics.example.internal/vm"},
		{name: "trailing question mark rejected", raw: "http://127.0.0.1:8428?", wantErr: "userinfo, query, or fragment"},
		{name: "trailing hash rejected", raw: "http://127.0.0.1:8428#", wantErr: "userinfo, query, or fragment"},
		{name: "slash trailing question mark rejected", raw: "http://127.0.0.1:8428/?", wantErr: "userinfo, query, or fragment"},
		{name: "slash trailing hash rejected", raw: "http://127.0.0.1:8428/#", wantErr: "userinfo, query, or fragment"},
		{name: "query string rejected", raw: "https://127.0.0.1:8428?foo=1", wantErr: "userinfo, query, or fragment"},
		{name: "fragment rejected", raw: "https://127.0.0.1:8428#frag", wantErr: "userinfo, query, or fragment"},
		{name: "userinfo rejected", raw: "http://u:p@127.0.0.1:8428", wantErr: "userinfo, query, or fragment"},
		{name: "unsupported scheme rejected", raw: "ftp://127.0.0.1:8428", wantErr: "http or https scheme"},
	}
	for _, tc := range httpCases {
		t.Run("http_"+tc.name, func(t *testing.T) {
			err := validateHTTPURL("endpoint", tc.raw)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error for %q: %v", tc.raw, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("raw=%q got err=%v want substring %q", tc.raw, err, tc.wantErr)
			}
		})
	}

	opnCases := []struct {
		name    string
		host    string
		wantURL string
		wantErr string
	}{
		{name: "bare hostname", host: "router.example.internal", wantURL: "https://router.example.internal/api/core/backup/download/this"},
		{name: "https URL with trailing slash", host: "https://router.example.internal/", wantURL: "https://router.example.internal/api/core/backup/download/this"},
		{name: "https URL with port", host: "https://router.example.internal:8443", wantURL: "https://router.example.internal:8443/api/core/backup/download/this"},
		{name: "https URL with path rejected", host: "https://router.example.internal/subpath", wantErr: "must not include a path"},
		{name: "https URL with nested path rejected", host: "https://router.example.internal/a/b/", wantErr: "must not include a path"},
		{name: "https URL with trailing question mark rejected", host: "https://router.example.internal?", wantErr: "userinfo, query, or fragment"},
		{name: "https URL with trailing hash rejected", host: "https://router.example.internal#", wantErr: "userinfo, query, or fragment"},
		{name: "bare host with path rejected", host: "router.example.internal/subpath", wantErr: "not a valid hostname"},
		{name: "bare host with trailing question mark rejected", host: "router.example.internal?", wantErr: "not a valid hostname"},
		{name: "bare host with trailing hash rejected", host: "router.example.internal#", wantErr: "not a valid hostname"},
		{name: "https URL with userinfo rejected", host: "https://user:pass@router.example.internal", wantErr: "userinfo, query, or fragment"},
	}
	for _, tc := range opnCases {
		t.Run("opnsense_"+tc.name, func(t *testing.T) {
			got, err := buildOPNsenseURL(tc.host)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error for %q: %v", tc.host, err)
				}
				if got != tc.wantURL {
					t.Fatalf("got %q want %q", got, tc.wantURL)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("host=%q got err=%v want substring %q", tc.host, err, tc.wantErr)
			}
		})
	}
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

func TestVictoriaMetricsAndLogsHooksDirectHTTP(t *testing.T) {
	t.Run("direct HTTP validates JSON responses and skips empty snapshot paths", func(t *testing.T) {
		var calls []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls = append(calls, r.Method+" "+r.URL.RequestURI())
			switch r.URL.Path {
			case "/snapshot/create":
				mustWriteBytes(t, w, []byte(`{"status":"ok","snapshot":"20261201-snap1"}`))
			case "/snapshot/delete_all":
				mustWriteBytes(t, w, []byte(`{"status":"ok"}`))
			case "/internal/partition/snapshot/create":
				mustWriteBytes(t, w, []byte(`["/data/snap-1"]`))
			case "/internal/partition/snapshot/list":
				if r.Method != http.MethodPost {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				mustWriteBytes(t, w, []byte(`["/data/snap-1", "", "   ", "/data/snap 2"]`))
			case "/internal/partition/snapshot/delete":
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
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
			"POST /internal/partition/snapshot/list",
			"POST /internal/partition/snapshot/delete?path=%2Fdata%2Fsnap-1",
			"POST /internal/partition/snapshot/delete?path=%2Fdata%2Fsnap+2",
			"POST /snapshot/delete_all",
		}
		if !reflect.DeepEqual(calls, want) {
			t.Fatalf("HTTP calls got %v want %v", calls, want)
		}
	})

	t.Run("rejects HTTP redirects on all VictoriaMetrics and VictoriaLogs endpoints", func(t *testing.T) {
		redirectCodes := []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther}
		for _, statusCode := range redirectCodes {
			t.Run(http.StatusText(statusCode), func(t *testing.T) {
				targetHit := false
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/redirected" {
						targetHit = true
						w.WriteHeader(http.StatusOK)
						return
					}
					http.Redirect(w, r, "/redirected", statusCode)
				}))
				defer srv.Close()

				mgr := NewManager(nil, time.Now, true, nil)
				vmCfg := config.HooksConfig{
					VictoriaMetrics: config.VMetricsHookConfig{Enabled: true, Endpoint: srv.URL, Timeout: config.Duration{Duration: 5 * time.Second}},
				}
				if err := mgr.RunPre(context.Background(), vmCfg, nil, nil); err == nil || !strings.Contains(err.Error(), "VictoriaMetrics hook rejects HTTP redirects") {
					t.Fatalf("VM create expected redirect error, got %v", err)
				}
				if err := mgr.RunPost(context.Background(), vmCfg, nil, nil); err == nil || !strings.Contains(err.Error(), "VictoriaMetrics hook rejects HTTP redirects") {
					t.Fatalf("VM delete_all expected redirect error, got %v", err)
				}

				vlCfg := config.HooksConfig{
					VictoriaLogs: config.VLogsHookConfig{Enabled: true, Endpoint: srv.URL, Timeout: config.Duration{Duration: 5 * time.Second}},
				}
				if err := mgr.RunPre(context.Background(), vlCfg, nil, nil); err == nil || !strings.Contains(err.Error(), "VictoriaLogs hook rejects HTTP redirects") {
					t.Fatalf("VL create expected redirect error, got %v", err)
				}
				if err := mgr.RunPost(context.Background(), vlCfg, nil, nil); err == nil || !strings.Contains(err.Error(), "VictoriaLogs hook rejects HTTP redirects") {
					t.Fatalf("VL list expected redirect error, got %v", err)
				}

				// Serve a valid list and redirect on /delete to test delete redirect rejection.
				delSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/internal/partition/snapshot/list":
						mustWriteBytes(t, w, []byte(`["/data/snap-1"]`))
					case "/internal/partition/snapshot/delete":
						http.Redirect(w, r, "/redirected", statusCode)
					default:
						targetHit = true
					}
				}))
				defer delSrv.Close()
				vlDelCfg := config.HooksConfig{
					VictoriaLogs: config.VLogsHookConfig{Enabled: true, Endpoint: delSrv.URL, Timeout: config.Duration{Duration: 5 * time.Second}},
				}
				if err := mgr.RunPost(context.Background(), vlDelCfg, nil, nil); err == nil || !strings.Contains(err.Error(), "VictoriaLogs hook rejects HTTP redirects") {
					t.Fatalf("VL delete expected redirect error, got %v", err)
				}
				if targetHit {
					t.Fatalf("redirect target must never receive a request")
				}
			})
		}
	})

	t.Run("validates VictoriaMetrics JSON responses on HTTP 200", func(t *testing.T) {
		cases := []struct {
			name    string
			phase   string
			body    string
			wantErr string
		}{
			{name: "create ok", phase: "pre", body: `{"status":"ok","snapshot":"s1"}`},
			{name: "delete_all ok", phase: "post", body: `{"status":"ok"}`},
			{name: "create status error with msg", phase: "pre", body: `{"status":"error","msg":"disk full"}`, wantErr: "disk full"},
			{name: "delete_all status error with msg", phase: "post", body: `{"status":"error","msg":"busy"}`, wantErr: "busy"},
			{name: "create missing snapshot field", phase: "pre", body: `{"status":"ok"}`, wantErr: "missing a snapshot ID"},
			{name: "create blank snapshot field", phase: "pre", body: `{"status":"ok","snapshot":"   "}`, wantErr: "missing a snapshot ID"},
			{name: "create HTML error page", phase: "pre", body: `<html><body>502 Bad Gateway</body></html>`, wantErr: "parse VictoriaMetrics snapshot response JSON"},
			{name: "delete_all empty body", phase: "post", body: "  ", wantErr: "response is empty"},
			{name: "create trailing JSON token", phase: "pre", body: `{"status":"ok","snapshot":"s1"} {"extra":1}`, wantErr: "unexpected trailing JSON token"},
			{name: "delete_all trailing JSON token", phase: "post", body: `{"status":"ok"} trailing`, wantErr: "unexpected trailing data"},
			{name: "create oversized response", phase: "pre", body: strings.Repeat("a", maxVMetricsResponseBytes+1), wantErr: "exceeds"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
					// The client may stop reading early on oversized responses.
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()

				mgr := NewManager(nil, time.Now, true, nil)
				cfg := config.HooksConfig{
					VictoriaMetrics: config.VMetricsHookConfig{
						Enabled:  true,
						Endpoint: srv.URL,
						Timeout:  config.Duration{Duration: 5 * time.Second},
					},
				}
				var err error
				if tc.phase == "pre" {
					err = mgr.RunPre(context.Background(), cfg, nil, nil)
				} else {
					err = mgr.RunPost(context.Background(), cfg, nil, nil)
				}
				if tc.wantErr == "" {
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got err=%v want substring %q", err, tc.wantErr)
				}
			})
		}
	})

	t.Run("validates VictoriaLogs create and list JSON responses on HTTP 200", func(t *testing.T) {
		cases := []struct {
			name    string
			phase   string
			body    string
			wantErr string
		}{
			{name: "create accepts array", phase: "pre", body: `["/data/s1"]`},
			{name: "create accepts null for zero partitions", phase: "pre", body: `null`},
			{name: "create accepts empty array", phase: "pre", body: `[]`},
			{name: "create rejects empty body", phase: "pre", body: "", wantErr: "response is empty"},
			{name: "create rejects HTML page", phase: "pre", body: `<html>login</html>`, wantErr: "parse VictoriaLogs snapshot list JSON"},
			{name: "create rejects trailing token", phase: "pre", body: `["s1"] ["s2"]`, wantErr: "unexpected trailing JSON token"},
			{name: "list accepts null", phase: "post", body: `null`},
			{name: "list accepts empty array", phase: "post", body: `[]`},
			{name: "list rejects empty body", phase: "post", body: "   ", wantErr: "response is empty"},
			{name: "list rejects HTML page", phase: "post", body: `<html>error</html>`, wantErr: "parse VictoriaLogs snapshot list JSON"},
			{name: "list rejects trailing token", phase: "post", body: `null extra`, wantErr: "unexpected trailing data"},
			{name: "list rejects oversized body", phase: "post", body: strings.Repeat("a", maxVLogsListBytes+10), wantErr: "exceeds"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
					// The client may stop reading early on oversized responses.
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()

				mgr := NewManager(nil, time.Now, true, nil)
				cfg := config.HooksConfig{
					VictoriaLogs: config.VLogsHookConfig{
						Enabled:  true,
						Endpoint: srv.URL,
						Timeout:  config.Duration{Duration: 5 * time.Second},
					},
				}
				var err error
				if tc.phase == "pre" {
					err = mgr.RunPre(context.Background(), cfg, nil, nil)
				} else {
					err = mgr.RunPost(context.Background(), cfg, nil, nil)
				}
				if tc.wantErr == "" {
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got err=%v want substring %q", err, tc.wantErr)
				}
			})
		}
	})

	t.Run("VictoriaLogs RunPost continues deleting remaining snapshots after partial failure", func(t *testing.T) {
		var deletedPaths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/internal/partition/snapshot/list":
				mustWriteBytes(t, w, []byte(`["/data/snap-1","/data/snap-2","/data/snap-3"]`))
			case "/internal/partition/snapshot/delete":
				p := r.URL.Query().Get("path")
				deletedPaths = append(deletedPaths, p)
				if p == "/data/snap-2" {
					w.WriteHeader(http.StatusInternalServerError)
					mustWriteBytes(t, w, []byte("delete failed"))
					return
				}
				w.WriteHeader(http.StatusNoContent)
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
		if err == nil || !strings.Contains(err.Error(), "/data/snap-2") {
			t.Fatalf("expected error for snap-2, got %v", err)
		}
		wantDeleted := []string{"/data/snap-1", "/data/snap-2", "/data/snap-3"}
		if !reflect.DeepEqual(deletedPaths, wantDeleted) {
			t.Fatalf("deletedPaths got %v want %v", deletedPaths, wantDeleted)
		}
	})

	t.Run("direct HTTP reports non-2xx errors", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			mustWriteBytes(t, w, []byte("boom"))
		}))
		defer srv.Close()

		mgr := NewManager(nil, time.Now, true, nil)
		err := mgr.RunPre(context.Background(), config.HooksConfig{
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
}

func TestVictoriaMetricsAndLogsHooksPodmanIntegration(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip this test on Windows because the shell stub requires POSIX /bin/sh.
		t.Skip("POSIX shell stub requires Unix")
	}

	dir := t.TempDir()
	argsLog := filepath.Join(dir, "podman-args.log")
	podmanStub := filepath.Join(dir, "podman")
	stubScript := `#!/bin/sh
printf '%s\n' "$*" >> "$PODMAN_LOG"
for arg in "$@"; do
  case "$arg" in
    -it|-t|-i|-q|--no-verbose|--tries=1|--spider)
      printf 'forbidden flag: %s\n' "$arg" >&2
      exit 91
      ;;
  esac
done

case "${PODMAN_MODE:-ok}" in
  sleep)
    sleep 5
    ;;
  fail)
    printf 'wget: server returned error: HTTP/1.1 500 Internal Server Error\n' >&2
    exit 1
    ;;
  badjson)
    printf '<html>bad gateway</html>'
    exit 0
    ;;
esac

case "$*" in
  *"/internal/partition/snapshot/create")
    printf '["snapA"]'
    ;;
  *"/internal/partition/snapshot/list")
    printf '["snapA","","snapB"]'
    ;;
  *"/internal/partition/snapshot/delete"*)
    printf ''
    ;;
  *"/snapshot/create")
    printf '{"status":"ok","snapshot":"pod-snap-1"}'
    ;;
  *"/snapshot/delete_all")
    printf '{"status":"ok"}'
    ;;
  *)
    printf 'unexpected args: %s\n' "$*" >&2
    exit 92
    ;;
esac
`
	if err := os.WriteFile(podmanStub, []byte(stubScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PODMAN_LOG", argsLog)

	podMgr := NewManager(runner.ExecRunner{WaitDelay: 200 * time.Millisecond}, time.Now, true, nil)
	podCfg := config.HooksConfig{
		VictoriaMetrics: config.VMetricsHookConfig{
			Enabled:         true,
			Endpoint:        "http://127.0.0.1:8428",
			PodmanContainer: "vmetrics-db",
			PodmanBinary:    podmanStub,
			Timeout:         config.Duration{Duration: 5 * time.Second},
		},
		VictoriaLogs: config.VLogsHookConfig{
			Enabled:      true,
			Endpoint:     "http://127.0.0.1:9428",
			PodmanPod:    "vmetrics",
			HelperImage:  "alpine",
			PodmanBinary: podmanStub,
			Timeout:      config.Duration{Duration: 5 * time.Second},
		},
	}

	t.Run("executes full pre and post lifecycle with JSON body checks", func(t *testing.T) {
		t.Setenv("PODMAN_MODE", "ok")
		var out, errBuf bytes.Buffer
		if err := podMgr.RunPre(context.Background(), podCfg, &out, &errBuf); err != nil {
			t.Fatalf("podman RunPre failed: %v (stderr=%s)", err, errBuf.String())
		}
		if err := podMgr.RunPost(context.Background(), podCfg, &out, &errBuf); err != nil {
			t.Fatalf("podman RunPost failed: %v (stderr=%s)", err, errBuf.String())
		}

		logged, err := os.ReadFile(argsLog)
		if err != nil {
			t.Fatalf("read args log: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(logged)), "\n")
		wantLines := []string{
			"exec vmetrics-db wget -O - --post-data= -- http://127.0.0.1:8428/snapshot/create",
			"run --rm --pod vmetrics alpine wget -O - --post-data= -- http://127.0.0.1:9428/internal/partition/snapshot/create",
			"run --rm --pod vmetrics alpine wget -O - --post-data= -- http://127.0.0.1:9428/internal/partition/snapshot/list",
			"run --rm --pod vmetrics alpine wget -O - --post-data= -- http://127.0.0.1:9428/internal/partition/snapshot/delete?path=snapA",
			"run --rm --pod vmetrics alpine wget -O - --post-data= -- http://127.0.0.1:9428/internal/partition/snapshot/delete?path=snapB",
			"exec vmetrics-db wget -O - --post-data= -- http://127.0.0.1:8428/snapshot/delete_all",
		}
		if !reflect.DeepEqual(lines, wantLines) {
			t.Fatalf("podman invocations got:\n%v\nwant:\n%v", lines, wantLines)
		}
	})

	t.Run("captures real stderr and non-zero exit code on failure", func(t *testing.T) {
		t.Setenv("PODMAN_MODE", "fail")
		var errBuf bytes.Buffer
		err := podMgr.RunPre(context.Background(), config.HooksConfig{VictoriaMetrics: podCfg.VictoriaMetrics}, nil, &errBuf)
		if err == nil || !strings.Contains(err.Error(), "exit 1") {
			t.Fatalf("expected exit 1 error, got %v", err)
		}
		if !strings.Contains(errBuf.String(), "HTTP/1.1 500") {
			t.Fatalf("expected stderr diagnostic from wget, got %q", errBuf.String())
		}
	})

	t.Run("rejects invalid JSON stdout from podman wget", func(t *testing.T) {
		t.Setenv("PODMAN_MODE", "badjson")
		err := podMgr.RunPre(context.Background(), config.HooksConfig{VictoriaMetrics: podCfg.VictoriaMetrics}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "parse VictoriaMetrics snapshot response JSON") {
			t.Fatalf("expected JSON parse error for VM, got %v", err)
		}
		err = podMgr.RunPre(context.Background(), config.HooksConfig{VictoriaLogs: podCfg.VictoriaLogs}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "parse VictoriaLogs snapshot list JSON") {
			t.Fatalf("expected JSON parse error for VL, got %v", err)
		}
	})

	t.Run("enforces timeout on hung podman subprocess", func(t *testing.T) {
		t.Setenv("PODMAN_MODE", "sleep")
		shortCfg := podCfg.VictoriaMetrics
		shortCfg.Timeout = config.Duration{Duration: 80 * time.Millisecond}
		start := time.Now()
		err := podMgr.RunPre(context.Background(), config.HooksConfig{VictoriaMetrics: shortCfg}, nil, nil)
		if err == nil {
			t.Fatalf("expected timeout error")
		}
		if time.Since(start) > 3*time.Second {
			t.Fatalf("timeout took too long: %v", time.Since(start))
		}
	})

	t.Run("rejects oversized podman response", func(t *testing.T) {
		frOversized := &fakeRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				mustWriteBytes(t, spec.Stdout, bytes.Repeat([]byte("a"), maxVLogsListBytes+1))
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
}

func TestRunPreTrackedAndRunPostTrackedScoping(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	oldTS := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("SQLite 1 succeeds and SQLite 2 fails prunes only SQLite 1", func(t *testing.T) {
		dir := t.TempDir()
		src1 := filepath.Join(dir, "db1.sqlite")
		src2 := filepath.Join(dir, "db2.sqlite")
		for _, p := range []string{src1, src2} {
			if err := os.WriteFile(p, []byte(sqliteHeader+"data"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		dir1 := filepath.Join(dir, "b1")
		dir2 := filepath.Join(dir, "b2")
		for _, d := range []string{dir1, dir2} {
			if err := os.MkdirAll(d, 0o750); err != nil {
				t.Fatal(err)
			}
		}
		old1 := filepath.Join(dir1, "one-2026-01-01.db")
		old2 := filepath.Join(dir2, "two-2026-01-01.db")
		for _, f := range []string{old1, old2} {
			if err := os.WriteFile(f, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(f, oldTS, oldTS); err != nil {
				t.Fatal(err)
			}
		}

		var httpCalls []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpCalls = append(httpCalls, r.Method+" "+r.URL.Path)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		var postRan bool
		fr := &fakeRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "post-cmd" {
					postRan = true
					return 0, nil
				}
				dotCmd := spec.Args[len(spec.Args)-1]
				tmpPath := extractSQLiteBackupPath(t, dotCmd)
				if strings.HasPrefix(tmpPath, dir1) {
					if err := os.WriteFile(tmpPath, []byte(sqliteHeader+"backup1"), 0o600); err != nil {
						return 1, err
					}
					return 0, nil
				}
				return 1, errors.New("sqlite 2 failed")
			},
		}
		mgr := NewManager(fr, func() time.Time { return now }, true, nil)
		cfg := config.HooksConfig{
			SQLite: []config.SQLiteHookConfig{
				{Name: "db1", SourceDB: src1, BackupDir: dir1, FilePrefix: "one-", FileSuffix: ".db", RetentionDays: config.IntPtr(10)},
				{Name: "db2", SourceDB: src2, BackupDir: dir2, FilePrefix: "two-", FileSuffix: ".db", RetentionDays: config.IntPtr(10)},
			},
			VictoriaMetrics: config.VMetricsHookConfig{Enabled: true, Endpoint: srv.URL, Timeout: config.Duration{Duration: 5 * time.Second}},
			VictoriaLogs:    config.VLogsHookConfig{Enabled: true, Endpoint: srv.URL, Timeout: config.Duration{Duration: 5 * time.Second}},
			Post:            []config.CustomHookConfig{{Name: "post-1", Command: "post-cmd"}},
		}

		state, err := mgr.RunPreTracked(context.Background(), cfg, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "sqlite 2 failed") {
			t.Fatalf("expected sqlite 2 failure, got %v", err)
		}
		if state.SQLiteCount != 1 || !state.AnyStarted() || state.VictoriaMetricsStarted || state.VictoriaLogsStarted || state.AllPreSucceeded {
			t.Fatalf("unexpected PreState: %+v", state)
		}

		if err := mgr.RunPostTracked(context.Background(), cfg, state, nil, nil); err != nil {
			t.Fatalf("RunPostTracked failed: %v", err)
		}
		if _, err := os.Stat(old1); !os.IsNotExist(err) {
			t.Fatalf("expected SQLite 1 old backup to be pruned")
		}
		if _, err := os.Stat(old2); err != nil {
			t.Fatalf("expected SQLite 2 old backup to remain untouched: %v", err)
		}
		if len(httpCalls) != 0 {
			t.Fatalf("expected no VictoriaMetrics/VictoriaLogs post calls, got %v", httpCalls)
		}
		if postRan {
			t.Fatalf("expected custom Post hook not to run")
		}
	})

	t.Run("VictoriaMetrics failure after start still deletes VM snapshots and skips VL and custom Post", func(t *testing.T) {
		var httpCalls []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpCalls = append(httpCalls, r.Method+" "+r.URL.Path)
			switch r.URL.Path {
			case "/snapshot/create":
				w.WriteHeader(http.StatusInternalServerError)
				mustWriteBytes(t, w, []byte("timeout after create"))
			case "/snapshot/delete_all":
				mustWriteBytes(t, w, []byte(`{"status":"ok"}`))
			}
		}))
		defer srv.Close()

		var postRan bool
		fr := &fakeRunner{
			fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
				postRan = true
				return 0, nil
			},
		}
		mgr := NewManager(fr, func() time.Time { return now }, true, nil)
		cfg := config.HooksConfig{
			VictoriaMetrics: config.VMetricsHookConfig{Enabled: true, Endpoint: srv.URL, Timeout: config.Duration{Duration: 5 * time.Second}},
			VictoriaLogs:    config.VLogsHookConfig{Enabled: true, Endpoint: srv.URL, Timeout: config.Duration{Duration: 5 * time.Second}},
			Post:            []config.CustomHookConfig{{Name: "post-1", Command: "post-cmd"}},
		}

		state, err := mgr.RunPreTracked(context.Background(), cfg, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "status 500") {
			t.Fatalf("expected VM pre error, got %v", err)
		}
		if !state.VictoriaMetricsStarted || state.VictoriaLogsStarted || !state.AnyStarted() || state.AllPreSucceeded {
			t.Fatalf("unexpected PreState: %+v", state)
		}

		if err := mgr.RunPostTracked(context.Background(), cfg, state, nil, nil); err != nil {
			t.Fatalf("RunPostTracked failed: %v", err)
		}
		wantCalls := []string{"POST /snapshot/create", "POST /snapshot/delete_all"}
		if !reflect.DeepEqual(httpCalls, wantCalls) {
			t.Fatalf("httpCalls got %v want %v", httpCalls, wantCalls)
		}
		if postRan {
			t.Fatalf("expected custom Post hook not to run")
		}
	})

	t.Run("VictoriaMetrics and VictoriaLogs static config errors do not trigger duplicate post errors", func(t *testing.T) {
		mgr := NewManager(&fakeRunner{}, func() time.Time { return now }, true, nil)

		vmBadCfg := config.HooksConfig{
			VictoriaMetrics: config.VMetricsHookConfig{
				Enabled:  true,
				Endpoint: "ftp://invalid.example",
			},
		}
		state, err := mgr.RunPreTracked(context.Background(), vmBadCfg, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "victoriametrics pre-hook") {
			t.Fatalf("expected VM static validation error, got %v", err)
		}
		if state.VictoriaMetricsStarted || state.AnyStarted() {
			t.Fatalf("expected VictoriaMetricsStarted=false on static error, got %+v", state)
		}
		if err := mgr.RunPostTracked(context.Background(), vmBadCfg, state, nil, nil); err != nil {
			t.Fatalf("expected nil from RunPostTracked after static VM error, got %v", err)
		}

		vlBadCfg := config.HooksConfig{
			VictoriaLogs: config.VLogsHookConfig{
				Enabled:     true,
				Endpoint:    "http://127.0.0.1:9428",
				PodmanPod:   "-bad-pod",
				HelperImage: "alpine",
			},
		}
		state, err = mgr.RunPreTracked(context.Background(), vlBadCfg, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "victorialogs pre-hook") {
			t.Fatalf("expected VL static validation error, got %v", err)
		}
		if state.VictoriaLogsStarted || state.AnyStarted() {
			t.Fatalf("expected VictoriaLogsStarted=false on static error, got %+v", state)
		}
		if err := mgr.RunPostTracked(context.Background(), vlBadCfg, state, nil, nil); err != nil {
			t.Fatalf("expected nil from RunPostTracked after static VL error, got %v", err)
		}
	})

	t.Run("zero hooks started reports AnyStarted false", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "db.sqlite")
		if err := os.WriteFile(src, []byte(sqliteHeader+"x"), 0o600); err != nil {
			t.Fatal(err)
		}
		fr := &fakeRunner{
			fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
				return 1, errors.New("immediate fail")
			},
		}
		mgr := NewManager(fr, func() time.Time { return now }, true, nil)
		state, err := mgr.RunPreTracked(context.Background(), config.HooksConfig{
			SQLite: []config.SQLiteHookConfig{{Name: "db", SourceDB: src, BackupDir: filepath.Join(dir, "out"), FilePrefix: "a-"}},
		}, nil, nil)
		if err == nil {
			t.Fatalf("expected error")
		}
		if state.AnyStarted() {
			t.Fatalf("expected AnyStarted false when first SQLite failed, got %+v", state)
		}

		emptyState, err := mgr.RunPreTracked(context.Background(), config.HooksConfig{}, nil, nil)
		if err != nil {
			t.Fatalf("unexpected error for empty config: %v", err)
		}
		if emptyState.AnyStarted() {
			t.Fatalf("expected AnyStarted false when 0 hooks configured, got %+v", emptyState)
		}
		if !emptyState.AllPreSucceeded {
			t.Fatalf("expected AllPreSucceeded true for empty config")
		}
	})

	t.Run("custom Pre failure still triggers custom Post", func(t *testing.T) {
		fr := &fakeRunner{
			fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
				if spec.Name == "pre-fail" {
					return 1, errors.New("pre broke")
				}
				return 0, nil
			},
		}
		mgr := NewManager(fr, func() time.Time { return now }, true, nil)
		cfg := config.HooksConfig{
			Pre:  []config.CustomHookConfig{{Name: "p1", Command: "pre-fail"}},
			Post: []config.CustomHookConfig{{Name: "post1", Command: "post-ok"}},
		}
		state, err := mgr.RunPreTracked(context.Background(), cfg, nil, nil)
		if err == nil || !state.CustomPreStarted || state.AllPreSucceeded || !state.AnyStarted() {
			t.Fatalf("unexpected result err=%v state=%+v", err, state)
		}
		if err := mgr.RunPostTracked(context.Background(), cfg, state, nil, nil); err != nil {
			t.Fatalf("RunPostTracked failed: %v", err)
		}
		if len(fr.calls) != 2 || fr.calls[1].spec.Name != "post-ok" {
			t.Fatalf("expected post-ok to run, calls=%v", fr.calls)
		}
	})
}

func TestParseVLogsSnapshotList(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    []string
		wantErr string
	}{
		{name: "empty string rejected", raw: "", wantErr: "response is empty"},
		{name: "whitespace only rejected", raw: "  \n\t ", wantErr: "response is empty"},
		{name: "null returns nil slice", raw: "null", want: nil},
		{name: "empty array returns empty slice", raw: "[]", want: []string{}},
		{name: "valid array", raw: `["a","b"]`, want: []string{"a", "b"}},
		{name: "invalid JSON", raw: `{not-an-array}`, wantErr: "parse VictoriaLogs snapshot list JSON"},
		{name: "trailing JSON token rejected", raw: `["a"] ["b"]`, wantErr: "unexpected trailing JSON token"},
		{name: "trailing text after null rejected", raw: `null trailing`, wantErr: "unexpected trailing data"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseVLogsSnapshotList([]byte(tc.raw))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got err=%v want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %#v want %#v", got, tc.want)
			}
		})
	}
}

func TestPruneOldFilesBoundaries(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	t.Run("rejects empty or whitespace dir without touching CWD", func(t *testing.T) {
		cwdDir := t.TempDir()
		t.Chdir(cwdDir)
		cwdFile := filepath.Join(cwdDir, "snap-2000-01-01.db")
		if err := os.WriteFile(cwdFile, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		ancient := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := os.Chtimes(cwdFile, ancient, ancient); err != nil {
			t.Fatal(err)
		}

		for _, badDir := range []string{"", "   ", "\t\n"} {
			if _, err := PruneOldFiles(badDir, "snap-", ".db", 10, now, nil); err == nil || !strings.Contains(err.Error(), "prune directory is empty") {
				t.Fatalf("dir=%q expected empty dir error, got %v", badDir, err)
			}
		}
		if _, err := PruneOldFiles(cwdDir+"\x00bad", "snap-", ".db", 10, now, nil); err == nil || !strings.Contains(err.Error(), "null byte") {
			t.Fatalf("expected null byte error, got %v", err)
		}
		if _, err := os.Stat(cwdFile); err != nil {
			t.Fatalf("expected CWD file to remain untouched: %v", err)
		}
	})

	t.Run("rejects empty prefix and suffix and control characters", func(t *testing.T) {
		dir := t.TempDir()
		if _, err := PruneOldFiles(dir, "", "", 10, now, nil); err == nil || !strings.Contains(err.Error(), "non-empty prefix or suffix") {
			t.Fatalf("expected empty affix error, got %v", err)
		}
		for _, bad := range []string{"bad\n-", "bad\t-", "bad\x1b-", "bad\x00-"} {
			if _, err := PruneOldFiles(dir, bad, ".db", 10, now, nil); err == nil || !strings.Contains(err.Error(), "invalid path characters") {
				t.Fatalf("prefix=%q expected invalid path characters error, got %v", bad, err)
			}
			if _, err := PruneOldFiles(dir, "ok-", bad, 10, now, nil); err == nil || !strings.Contains(err.Error(), "invalid path characters") {
				t.Fatalf("suffix=%q expected invalid path characters error, got %v", bad, err)
			}
		}
	})

	t.Run("disabled when retentionDays <= 0", func(t *testing.T) {
		dir := t.TempDir()
		f := filepath.Join(dir, "snap-2000-01-01.db")
		if err := os.WriteFile(f, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, days := range []int{0, -5} {
			deleted, err := PruneOldFiles(dir, "snap-", ".db", days, now, nil)
			if err != nil || deleted != 0 {
				t.Fatalf("days=%d got deleted=%d err=%v want 0, nil", days, deleted, err)
			}
		}
	})

	t.Run("non-existent directory succeeds with 0 deleted", func(t *testing.T) {
		deleted, err := PruneOldFiles(filepath.Join(t.TempDir(), "does-not-exist"), "snap-", ".db", 10, now, nil)
		if err != nil || deleted != 0 {
			t.Fatalf("got deleted=%d err=%v want 0, nil", deleted, err)
		}
	})

	t.Run("exact cutoff keeps equal timestamp and skips matching subdir and symlink", func(t *testing.T) {
		dir := t.TempDir()
		cutoff := now.AddDate(0, 0, -10)

		atCutoff := filepath.Join(dir, "snap-exact.db")
		beforeCutoff := filepath.Join(dir, "snap-older.db")
		matchingSubdir := filepath.Join(dir, "snap-dir.db")
		target := filepath.Join(dir, "outside.txt")
		matchingSymlink := filepath.Join(dir, "snap-link.db")

		for _, item := range []struct {
			path string
			ts   time.Time
		}{
			{atCutoff, cutoff},
			{beforeCutoff, cutoff.Add(-time.Second)},
			{target, cutoff.Add(-24 * time.Hour)},
		} {
			if err := os.WriteFile(item.path, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(item.path, item.ts, item.ts); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Mkdir(matchingSubdir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(matchingSubdir, cutoff.Add(-24*time.Hour), cutoff.Add(-24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, matchingSymlink); err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer
		deleted, err := PruneOldFiles(dir, "snap-", ".db", 10, now, &out)
		if err != nil {
			t.Fatalf("PruneOldFiles failed: %v", err)
		}
		if deleted != 1 {
			t.Fatalf("deleted got %d want 1", deleted)
		}
		if !strings.Contains(out.String(), "[prune] deleted ") {
			t.Fatalf("expected prune log line, got %q", out.String())
		}
		if _, err := os.Stat(beforeCutoff); !os.IsNotExist(err) {
			t.Fatalf("expected file older than cutoff to be deleted")
		}
		if _, err := os.Stat(atCutoff); err != nil {
			t.Fatalf("expected file at exact cutoff to remain: %v", err)
		}
		if info, err := os.Lstat(matchingSubdir); err != nil || !info.IsDir() {
			t.Fatalf("expected matching subdirectory to remain untouched: %v", err)
		}
		if info, err := os.Lstat(matchingSymlink); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected matching symlink to remain untouched: %v", err)
		}
	})

	t.Run("large retentionDays does not overflow and overlapping affixes are skipped", func(t *testing.T) {
		dir := t.TempDir()
		oldTS := time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
		recentTS := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

		// "abc" starts with "ab" and ends with "bc", but len("abc") is less than len("ab")+len("bc").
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

		// 36500 days (~100 years) overflows int64 time.Duration nanoseconds when multiplied directly.
		deleted, err := PruneOldFiles(dir, "ab", "bc", 36500, now, &bytes.Buffer{})
		if err != nil {
			t.Fatalf("PruneOldFiles failed: %v", err)
		}
		if deleted != 1 {
			t.Fatalf("deleted got %d want 1", deleted)
		}
		if _, err := os.Stat(veryOld); !os.IsNotExist(err) {
			t.Fatalf("expected %q to be deleted", veryOld)
		}
		if _, err := os.Stat(overlap); err != nil {
			t.Fatalf("expected overlapping affix file %q to remain: %v", overlap, err)
		}
		if _, err := os.Stat(stillKept); err != nil {
			t.Fatalf("expected %q to remain: %v", stillKept, err)
		}
	})
}

func TestLimitedBufferBoundaries(t *testing.T) {
	b := limitedBuffer{limit: 5}
	n, err := b.Write([]byte("ab"))
	if err != nil || n != 2 || b.exceeded {
		t.Fatalf("chunk 1 got n=%d err=%v exceeded=%v", n, err, b.exceeded)
	}
	n, err = b.Write([]byte("cde"))
	if err != nil || n != 3 || b.exceeded {
		t.Fatalf("exact limit chunk got n=%d err=%v exceeded=%v", n, err, b.exceeded)
	}
	n, err = b.Write(nil)
	if err != nil || n != 0 || b.exceeded {
		t.Fatalf("empty write at limit got n=%d err=%v exceeded=%v", n, err, b.exceeded)
	}
	if b.buf.String() != "abcde" {
		t.Fatalf("buffer got %q want %q", b.buf.String(), "abcde")
	}
	n, err = b.Write([]byte("fgh"))
	if err != nil || n != 3 || !b.exceeded {
		t.Fatalf("overflow chunk got n=%d err=%v exceeded=%v", n, err, b.exceeded)
	}
	if b.buf.String() != "abcde" {
		t.Fatalf("buffer after overflow got %q want %q", b.buf.String(), "abcde")
	}
}

func TestCustomHooksTimeoutFailFastAndPostContinues(t *testing.T) {
	t.Run("deadlines nil writers fail-fast pre and best-effort post", func(t *testing.T) {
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

		// Failing first custom pre-hook stops before running the second custom pre-hook.
		frFailFast := &fakeRunner{
			fn: func(_ context.Context, _ runner.CommandSpec) (int, error) {
				return 1, errors.New("pre 1 failed")
			},
		}
		mgrFF := NewManager(frFailFast, time.Now, true, nil)
		err = mgrFF.RunPre(context.Background(), config.HooksConfig{
			Pre: []config.CustomHookConfig{
				{Name: "pre-1", Command: "cmd1"},
				{Name: "pre-2", Command: "cmd2"},
			},
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "pre 1 failed") {
			t.Fatalf("expected pre 1 error, got %v", err)
		}
		if len(frFailFast.calls) != 1 {
			t.Fatalf("expected fail-fast after 1 pre-hook, got %d calls", len(frFailFast.calls))
		}
	})

	t.Run("real ExecRunner enforces custom hook timeout", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			// Skip this test on Windows because the timeout test requires POSIX /bin/sh.
			t.Skip("POSIX /bin/sh sleep requires Unix")
		}
		mgr := NewManager(runner.ExecRunner{WaitDelay: 200 * time.Millisecond}, time.Now, true, nil)
		start := time.Now()
		err := mgr.RunPre(context.Background(), config.HooksConfig{
			Pre: []config.CustomHookConfig{{
				Name:    "slow-hook",
				Command: "/bin/sh",
				Args:    []string{"-c", "sleep 5"},
				Timeout: config.Duration{Duration: 50 * time.Millisecond},
			}},
		}, nil, nil)
		if err == nil {
			t.Fatalf("expected timeout error")
		}
		if time.Since(start) > 3*time.Second {
			t.Fatalf("timeout took too long: %v", time.Since(start))
		}
	})
}

func TestHookStreamWriter(t *testing.T) {
	t.Run("lazy mode stays silent when nothing is written", func(t *testing.T) {
		var buf bytes.Buffer
		w := newHookStreamWriter(&buf, "=== begin ===\n", true)
		n, err := w.Write(nil)
		if err != nil || n != 0 {
			t.Fatalf("empty write got (%d, %v), want (0, nil)", n, err)
		}
		w.Finish("=== end ===\n")
		if buf.Len() != 0 {
			t.Fatalf("expected empty buffer, got %q", buf.String())
		}
	})

	t.Run("lazy mode emits header on first write and ensures newline before footer", func(t *testing.T) {
		var buf bytes.Buffer
		w := newHookStreamWriter(&buf, "=== begin ===\n", true)
		n, err := w.Write([]byte("partial line"))
		if err != nil || n != len("partial line") {
			t.Fatalf("Write got (%d, %v), want (%d, nil)", n, err, len("partial line"))
		}
		w.Finish("=== end ===\n")
		want := "=== begin ===\npartial line\n=== end ===\n"
		if buf.String() != want {
			t.Fatalf("got %q want %q", buf.String(), want)
		}
	})

	t.Run("eager mode frames empty and trailing-newline bodies cleanly", func(t *testing.T) {
		var emptyBuf bytes.Buffer
		wEmpty := newHookStreamWriter(&emptyBuf, "=== begin ===\n", false)
		wEmpty.WriteHeader()
		wEmpty.Finish("=== end ===\n")
		if want := "=== begin ===\n=== end ===\n"; emptyBuf.String() != want {
			t.Fatalf("empty eager got %q want %q", emptyBuf.String(), want)
		}

		var bodyBuf bytes.Buffer
		wBody := newHookStreamWriter(&bodyBuf, "=== begin ===\n", false)
		wBody.WriteHeader()
		mustWriteBytes(t, wBody, []byte("line 1\n"))
		wBody.Finish("=== end ===\n")
		if want := "=== begin ===\nline 1\n=== end ===\n"; bodyBuf.String() != want {
			t.Fatalf("body eager got %q want %q", bodyBuf.String(), want)
		}
	})
}

func TestHookLogFraming(t *testing.T) {
	fr := &fakeRunner{
		fn: func(_ context.Context, spec runner.CommandSpec) (int, error) {
			joined := strings.Join(spec.Args, " ")
			switch {
			case strings.Contains(joined, "/internal/partition/snapshot/create"):
				mustWriteBytes(t, spec.Stdout, []byte(`["/data/s1"]`))
				return 0, nil
			case strings.Contains(joined, "/internal/partition/snapshot/list"):
				mustWriteBytes(t, spec.Stderr, []byte("wget: HTTP/1.1 500"))
				return 1, errors.New("exit status 1")
			case strings.Contains(joined, "/snapshot/create"):
				mustWriteBytes(t, spec.Stderr, []byte("Connecting to 127.0.0.1:8428\n"))
				mustWriteBytes(t, spec.Stdout, []byte(`{"status":"ok","snapshot":"s1"}`))
				return 0, nil
			case strings.Contains(joined, "/snapshot/delete_all"):
				mustWriteBytes(t, spec.Stderr, []byte("Connecting to 127.0.0.1:8428\n"))
				mustWriteBytes(t, spec.Stdout, []byte(`{"status":"ok"}`))
				return 0, nil
			default:
				return 1, errors.New("unexpected args: " + joined)
			}
		},
	}

	mgr := NewManager(fr, time.Now, true, nil)
	cfg := config.HooksConfig{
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
		},
	}

	var outBuf, errBuf bytes.Buffer
	if err := mgr.RunPre(context.Background(), cfg, &outBuf, &errBuf); err != nil {
		t.Fatalf("RunPre failed: %v", err)
	}
	if err := mgr.RunPost(context.Background(), cfg, &outBuf, &errBuf); err == nil {
		t.Fatalf("expected RunPost to fail on snapshot list")
	}

	gotOut := outBuf.String()
	wantOutSnippets := []string{
		"=== [hook:pre:victoriametrics] begin ===\n[hook:victoriametrics] creating snapshot via http://127.0.0.1:8428/snapshot/create\n=== [hook:pre:victoriametrics] end (ok) ===\n",
		"=== [hook:pre:victorialogs] begin ===\n[hook:victorialogs] creating snapshot via http://127.0.0.1:9428/internal/partition/snapshot/create\n=== [hook:pre:victorialogs] end (ok) ===\n",
		"=== [hook:post:victorialogs] begin ===\n[hook:victorialogs] listing snapshots via http://127.0.0.1:9428/internal/partition/snapshot/list\n=== [hook:post:victorialogs] end (failed) ===\n",
		"=== [hook:post:victoriametrics] begin ===\n[hook:victoriametrics] deleting snapshots via http://127.0.0.1:8428/snapshot/delete_all\n=== [hook:post:victoriametrics] end (ok) ===\n",
	}
	for _, want := range wantOutSnippets {
		if !strings.Contains(gotOut, want) {
			t.Fatalf("stdout missing framed block:\nwant:\n%s\ngot:\n%s", want, gotOut)
		}
	}

	gotErr := errBuf.String()
	// Pre victorialogs wrote nothing to stderr, so stderr must not contain a block for it.
	if strings.Contains(gotErr, "hook:pre:victorialogs") {
		t.Fatalf("stderr must omit hooks with no stderr output, got:\n%s", gotErr)
	}
	wantErr := "" +
		"=== [hook:pre:victoriametrics] stderr begin ===\n" +
		"Connecting to 127.0.0.1:8428\n" +
		"=== [hook:pre:victoriametrics] stderr end (ok) ===\n" +
		"=== [hook:post:victorialogs] stderr begin ===\n" +
		"wget: HTTP/1.1 500\n" +
		"=== [hook:post:victorialogs] stderr end (failed) ===\n" +
		"=== [hook:post:victoriametrics] stderr begin ===\n" +
		"Connecting to 127.0.0.1:8428\n" +
		"=== [hook:post:victoriametrics] stderr end (ok) ===\n"
	if gotErr != wantErr {
		t.Fatalf("stderr got:\n%s\nwant:\n%s", gotErr, wantErr)
	}
}

type closeIdleTrackingTransport struct {
	base            http.RoundTripper
	closeIdleCalled int
}

func (c *closeIdleTrackingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return c.base.RoundTrip(req)
}

func (c *closeIdleTrackingTransport) CloseIdleConnections() {
	c.closeIdleCalled++
}

func TestHTTPClientReuseAndCloseIdleConnections(t *testing.T) {
	t.Run("VictoriaLogs RunPost reuses one client and closes idle connections", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/internal/partition/snapshot/list":
				mustWriteBytes(t, w, []byte(`["/data/snap-1","/data/snap-2","/data/snap-3"]`))
			case "/internal/partition/snapshot/delete":
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		factoryCalls := 0
		tracker := &closeIdleTrackingTransport{base: srv.Client().Transport}
		mgr := NewManager(nil, time.Now, true, func(string, bool, time.Duration) (*http.Client, error) {
			factoryCalls++
			return &http.Client{Transport: tracker}, nil
		})

		err := mgr.RunPost(context.Background(), config.HooksConfig{
			VictoriaLogs: config.VLogsHookConfig{
				Enabled:  true,
				Endpoint: srv.URL,
				Timeout:  config.Duration{Duration: 5 * time.Second},
			},
		}, nil, nil)
		if err != nil {
			t.Fatalf("RunPost failed: %v", err)
		}
		if factoryCalls != 1 {
			t.Fatalf("httpFactory calls got %d want 1", factoryCalls)
		}
		if tracker.closeIdleCalled != 1 {
			t.Fatalf("CloseIdleConnections calls got %d want 1", tracker.closeIdleCalled)
		}
	})

	t.Run("OPNsense and VictoriaMetrics close idle connections", func(t *testing.T) {
		dir := t.TempDir()
		keyFile := filepath.Join(dir, "key")
		secFile := filepath.Join(dir, "secret")
		if err := os.WriteFile(keyFile, []byte("k\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(secFile, []byte("s\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/core/backup/download/this":
				mustWriteBytes(t, w, []byte(`<?xml version="1.0"?><opnsense><version>1</version></opnsense>`))
			case "/snapshot/create":
				mustWriteBytes(t, w, []byte(`{"status":"ok","snapshot":"s1"}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		tracker := &closeIdleTrackingTransport{base: srv.Client().Transport}
		mgr := NewManager(nil, time.Now, false, func(string, bool, time.Duration) (*http.Client, error) {
			return &http.Client{Transport: tracker}, nil
		})

		err := mgr.RunPre(context.Background(), config.HooksConfig{
			OPNsense: config.OPNsenseHookConfig{
				Enabled:    true,
				Host:       srv.URL,
				KeyFile:    keyFile,
				SecretFile: secFile,
				BackupDir:  filepath.Join(dir, "opn-out"),
				FilePrefix: "cfg-",
			},
			VictoriaMetrics: config.VMetricsHookConfig{
				Enabled:  true,
				Endpoint: srv.URL,
				Timeout:  config.Duration{Duration: 5 * time.Second},
			},
		}, nil, nil)
		if err != nil {
			t.Fatalf("RunPre failed: %v", err)
		}
		if tracker.closeIdleCalled != 2 {
			t.Fatalf("CloseIdleConnections calls got %d want 2", tracker.closeIdleCalled)
		}
	})
}
