//go:build unix

package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/neoautomata/restic-ops/internal/config"
)

// ChownRecursive updates ownership under cfg.Path without following symbolic links.
func ChownRecursive(ctx context.Context, cfg config.ChownConfig, stdout io.Writer) error {
	if !cfg.Enabled {
		return nil
	}
	uid := cfg.EffectiveUID()
	gid := cfg.EffectiveGID()
	if uid < -1 {
		return fmt.Errorf("chown uid %d must be at least -1", uid)
	}
	if gid < -1 {
		return fmt.Errorf("chown gid %d must be at least -1", gid)
	}
	if uid < 0 && gid < 0 {
		return errors.New("chown requires uid or gid to be at least 0")
	}

	if strings.TrimSpace(cfg.Path) == "" {
		return errors.New("chown path is empty")
	}
	if strings.ContainsRune(cfg.Path, 0) {
		return errors.New("chown path contains a null byte")
	}
	cleaned := filepath.Clean(cfg.Path)
	if !filepath.IsAbs(cleaned) || cleaned == "/" {
		return fmt.Errorf("refuse recursive chown on unsafe path %q", cfg.Path)
	}

	info, err := os.Lstat(cleaned)
	if err != nil {
		return fmt.Errorf("stat chown root %q: %w", cleaned, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refuse recursive chown on symbolic link %q", cleaned)
	}
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return fmt.Errorf("resolve chown root %q: %w", cleaned, err)
	}
	if resolved != cleaned {
		return fmt.Errorf("refuse recursive chown on path %q with symbolic link component", cleaned)
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	var count int
	if !info.IsDir() {
		count, err = chownSingleFile(cleaned, info, uid, gid)
	} else {
		count, err = chownDirTree(ctx, cleaned, info, uid, gid)
	}
	if err != nil {
		return fmt.Errorf("recursive chown %q failed: %w", cleaned, err)
	}

	writeLogLine(stdout, "[chown] updated ownership on %d entries under %s (uid=%d gid=%d)\n", count, cleaned, uid, gid)
	return nil
}

func chownSingleFile(cleaned string, expected os.FileInfo, uid, gid int) (int, error) {
	parentRoot, err := os.OpenRoot(filepath.Dir(cleaned))
	if err != nil {
		return 0, fmt.Errorf("open parent directory for %q: %w", cleaned, err)
	}
	defer func() {
		// Closing a read-only parent directory root after lchown is best-effort cleanup.
		_ = parentRoot.Close()
	}()

	base := filepath.Base(cleaned)
	curInfo, err := parentRoot.Lstat(base)
	if err != nil {
		return 0, fmt.Errorf("stat chown target %q: %w", cleaned, err)
	}
	if curInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(expected, curInfo) {
		return 0, fmt.Errorf("chown target %q changed while opening", cleaned)
	}
	if err := parentRoot.Lchown(base, uid, gid); err != nil {
		return 0, fmt.Errorf("lchown %q: %w", cleaned, err)
	}
	return 1, nil
}

func chownDirTree(ctx context.Context, cleaned string, expected os.FileInfo, uid, gid int) (int, error) {
	root, err := os.OpenRoot(cleaned)
	if err != nil {
		return 0, fmt.Errorf("open chown root %q: %w", cleaned, err)
	}
	defer func() {
		// Closing a read-only directory root after traversal is best-effort cleanup.
		_ = root.Close()
	}()

	rootInfo, err := root.Lstat(".")
	if err != nil {
		return 0, fmt.Errorf("stat open chown root %q: %w", cleaned, err)
	}
	if !os.SameFile(expected, rootInfo) {
		return 0, fmt.Errorf("chown root %q changed while opening", cleaned)
	}

	count := 0
	err = fs.WalkDir(root.FS(), ".", func(rel string, _ fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := root.Lchown(rel, uid, gid); err != nil {
			return fmt.Errorf("lchown %q: %w", filepath.Join(cleaned, filepath.FromSlash(rel)), err)
		}
		count++
		return nil
	})
	return count, err
}
