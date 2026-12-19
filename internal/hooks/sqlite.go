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
	"unicode"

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
	if _, err := validateSafeSQLiteSource(srcPath); err != nil {
		return err
	}

	cleanDir, err := filepath.Abs(cfg.BackupDir)
	if err != nil {
		return fmt.Errorf("resolve backup directory %q: %w", cfg.BackupDir, err)
	}

	dateStr := m.now().Format("2006-01-02")
	dest := filepath.Join(cleanDir, cfg.FilePrefix+dateStr+cfg.FileSuffix)
	if err := validateSQLiteDest(dest); err != nil {
		return err
	}
	if err := ensureSafeSQLiteBackupDir(cleanDir); err != nil {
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
				// Deleting temporary SQLite files on failure is best-effort cleanup.
				_ = os.Remove(p)
			}
		}
	}()
	if err := tmpFile.Chmod(0o600); err != nil {
		// Closing the temp file after a chmod error is best-effort cleanup.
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

	writeLogLine(stdout, "[hook:sqlite] copying %s to %s\n", srcPath, dest)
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
	if err := validateSQLiteBackupFile(tmpPath); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		return fmt.Errorf("rename sqlite backup to %q: %w", dest, err)
	}
	cleanup = false
	return syncDir(cleanDir)
}

func validateSQLiteBackupFile(path string) error {
	linfo, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("lstat sqlite backup %q: %w", path, err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("sqlite backup %q must not be a symlink", path)
	}
	if !linfo.Mode().IsRegular() {
		return fmt.Errorf("sqlite backup %q is not a regular file", path)
	}

	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open sqlite backup %q: %w", path, err)
	}
	closed := false
	defer func() {
		if !closed {
			// Closing the file handle on an error return is best-effort cleanup.
			_ = f.Close()
		}
	}()

	finfo, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat sqlite backup %q: %w", path, err)
	}
	if !os.SameFile(linfo, finfo) {
		return fmt.Errorf("sqlite backup %q changed during validation", path)
	}
	if !finfo.Mode().IsRegular() {
		return fmt.Errorf("sqlite backup %q is not a regular file", path)
	}
	if finfo.Size() < int64(len(sqliteHeader)) {
		return fmt.Errorf("sqlite backup %q is smaller than %d bytes", path, len(sqliteHeader))
	}

	var header [len(sqliteHeader)]byte
	if _, err := io.ReadFull(f, header[:]); err != nil {
		return fmt.Errorf("read sqlite header from %q: %w", path, err)
	}
	if string(header[:]) != sqliteHeader {
		return fmt.Errorf("sqlite backup %q has an invalid SQLite header", path)
	}
	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("set permissions on sqlite backup %q: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync sqlite backup %q: %w", path, err)
	}
	closed = true
	if err := f.Close(); err != nil {
		return fmt.Errorf("close sqlite backup %q: %w", path, err)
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
	if strings.ContainsAny(path, `'"`) {
		return fmt.Errorf("sqlite destination path %q contains invalid characters", path)
	}
	for _, r := range path {
		if unicode.IsControl(r) {
			return fmt.Errorf("sqlite destination path %q contains invalid characters", path)
		}
	}
	return nil
}

func pathPrefixes(absPath string) []string {
	cleaned := filepath.Clean(absPath)
	vol := filepath.VolumeName(cleaned)
	rest := cleaned[len(vol):]
	sep := string(filepath.Separator)
	root := vol + sep
	trimmed := strings.TrimPrefix(rest, sep)
	if trimmed == "" {
		return []string{root}
	}
	parts := strings.Split(trimmed, sep)
	prefixes := make([]string, 0, len(parts)+1)
	prefixes = append(prefixes, root)
	cur := root
	for _, part := range parts {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		prefixes = append(prefixes, cur)
	}
	return prefixes
}

func checkRealDirMode(label, path string, mode os.FileMode) error {
	if mode&os.ModeSymlink != 0 {
		return fmt.Errorf("%s %q must not be a symbolic link", label, path)
	}
	if mode&os.ModeType != os.ModeDir {
		if mode.IsDir() {
			return fmt.Errorf("%s %q must not be a symbolic link or junction", label, path)
		}
		return fmt.Errorf("%s %q is not a directory", label, path)
	}
	return nil
}

func validateSafeSQLiteSource(srcPath string) (os.FileInfo, error) {
	prefixes := pathPrefixes(srcPath)
	for _, cur := range prefixes[:len(prefixes)-1] {
		info, err := os.Lstat(cur)
		if err != nil {
			return nil, fmt.Errorf("stat sqlite source %q: %w", cur, err)
		}
		if err := checkRealDirMode("sqlite source ancestor", cur, info.Mode()); err != nil {
			return nil, err
		}
	}
	srcInfo, err := os.Lstat(srcPath)
	if err != nil {
		return nil, fmt.Errorf("stat sqlite source %q: %w", srcPath, err)
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("sqlite source %q must not be a symbolic link", srcPath)
	}
	if !srcInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("sqlite source %q is not a regular file", srcPath)
	}
	if srcInfo.Size() == 0 {
		return nil, fmt.Errorf("sqlite source %q is empty", srcPath)
	}
	return srcInfo, nil
}

func ensureSafeSQLiteBackupDir(dir string) error {
	prefixes := pathPrefixes(dir)
	for _, cur := range prefixes {
		label := "sqlite backup directory ancestor"
		if cur == dir {
			label = "sqlite backup directory"
		}
		info, err := os.Lstat(cur)
		if err == nil {
			if err := checkRealDirMode(label, cur, info.Mode()); err != nil {
				return err
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("stat backup directory %q: %w", cur, err)
		}
		mkErr := os.Mkdir(cur, 0o750)
		if mkErr != nil {
			if errors.Is(mkErr, os.ErrExist) {
				reInfo, lerr := os.Lstat(cur)
				if lerr != nil {
					return fmt.Errorf("stat backup directory %q: %w", cur, lerr)
				}
				if err := checkRealDirMode(label, cur, reInfo.Mode()); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("create backup directory %q: %w", cur, mkErr)
		}
	}
	finalInfo, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("stat backup directory %q: %w", dir, err)
	}
	return checkRealDirMode("sqlite backup directory", dir, finalInfo.Mode())
}
