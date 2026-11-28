package hooks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/runner"
)

const (
	defaultSQLiteTimeout = 10 * time.Minute
	sqliteHeader         = "SQLite format 3\x00"
)

func (m *Manager) runSQLiteBackup(ctx context.Context, cfg config.SQLiteHookConfig, stdout, stderr io.Writer) error {
	if strings.TrimSpace(cfg.SourceDB) == "" {
		return errors.New("sqlite source_db is empty")
	}
	if strings.TrimSpace(cfg.BackupDir) == "" {
		return errors.New("sqlite backup_dir is empty")
	}
	if err := validateFilenameFragment("sqlite file_prefix", cfg.FilePrefix); err != nil {
		return err
	}
	if err := validateFilenameFragment("sqlite file_suffix", cfg.FileSuffix); err != nil {
		return err
	}

	srcPath, err := filepath.Abs(cfg.SourceDB)
	if err != nil {
		return fmt.Errorf("resolve sqlite source %q: %w", cfg.SourceDB, err)
	}
	srcInfo, err := os.Stat(srcPath)
	if err != nil {
		return fmt.Errorf("stat sqlite source %q: %w", srcPath, err)
	}
	if !srcInfo.Mode().IsRegular() {
		return fmt.Errorf("sqlite source %q is not a regular file", srcPath)
	}
	if srcInfo.Size() == 0 {
		return fmt.Errorf("sqlite source %q is empty", srcPath)
	}

	cleanDir := filepath.Clean(cfg.BackupDir)
	if err := os.MkdirAll(cleanDir, 0o750); err != nil {
		return fmt.Errorf("create backup directory %q: %w", cleanDir, err)
	}

	dateStr := m.now().Format("2006-01-02")
	dest := filepath.Join(cleanDir, cfg.FilePrefix+dateStr+cfg.FileSuffix)
	if err := validateSQLiteDest(dest); err != nil {
		return err
	}

	// Reserve a private temp file in the backup directory before sqlite3 writes to it.
	tmpFile, err := os.CreateTemp(cleanDir, ".sqlite-*.tmp")
	if err != nil {
		return fmt.Errorf("create sqlite temp file in %q: %w", cleanDir, err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			for _, p := range []string{tmpPath, tmpPath + "-journal", tmpPath + "-wal", tmpPath + "-shm"} {
				_ = os.Remove(p)
			}
		}
	}()
	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("set permissions on sqlite temp file %q: %w", tmpPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close sqlite temp file %q: %w", tmpPath, err)
	}
	if err := validateSQLiteDest(tmpPath); err != nil {
		return err
	}

	sqliteBin := cfg.SQLiteBinary
	if sqliteBin == "" {
		sqliteBin = "sqlite3"
	}

	_, _ = fmt.Fprintf(stdout, "[hook:sqlite] copying %s to %s\n", srcPath, dest)
	dotCmd := fmt.Sprintf(".backup '%s'", tmpPath)
	runCtx, cancel := withTimeout(ctx, 0, defaultSQLiteTimeout)
	defer cancel()
	code, err := m.runHookCommand(runCtx, runner.CommandSpec{
		Name:   sqliteBin,
		Args:   []string{"-bail", "-readonly", "-cmd", ".timeout 30000", srcPath, dotCmd},
		Stdout: stdout,
		Stderr: stderr,
	})
	if err != nil {
		return fmt.Errorf("sqlite3 backup failed (exit %d): %w", code, err)
	}
	if err := verifySQLiteBackupFile(tmpPath); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return fmt.Errorf("set permissions on sqlite backup %q: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		return fmt.Errorf("move sqlite backup to %q: %w", dest, err)
	}
	cleanup = false
	return nil
}

func verifySQLiteBackupFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat sqlite backup %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("sqlite backup %q is not a regular file", path)
	}
	if info.Size() < int64(len(sqliteHeader)) {
		return fmt.Errorf("sqlite backup %q is smaller than %d bytes", path, len(sqliteHeader))
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open sqlite backup %q: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	var header [len(sqliteHeader)]byte
	if _, err := io.ReadFull(f, header[:]); err != nil {
		return fmt.Errorf("read sqlite header from %q: %w", path, err)
	}
	if string(header[:]) != sqliteHeader {
		return fmt.Errorf("sqlite backup %q has an invalid SQLite header", path)
	}
	return nil
}

func (m *Manager) pruneSQLiteBackups(cfg config.SQLiteHookConfig, stdout io.Writer) error {
	if err := validateFilenameFragment("sqlite file_prefix", cfg.FilePrefix); err != nil {
		return err
	}
	if err := validateFilenameFragment("sqlite file_suffix", cfg.FileSuffix); err != nil {
		return err
	}
	_, err := PruneOldFiles(cfg.BackupDir, cfg.FilePrefix, cfg.FileSuffix, cfg.EffectiveRetentionDays(), m.now(), stdout)
	return err
}

func validateSQLiteDest(path string) error {
	if strings.ContainsAny(path, "'\"\r\n\x00") {
		return fmt.Errorf("sqlite destination path %q contains invalid characters", path)
	}
	return nil
}
