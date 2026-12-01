package restic

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
)

const defaultUnixRootCacheDir = "/var/cache/restic-ops"

type cacheEnv struct {
	goos           string
	configuredDir  string
	resticCacheDir string
	xdgCacheHome   string
	home           string
	localAppData   string
	euid           int
	passwdHome     string
	tempDir        string
}

// resolveCacheDir returns the RESTIC_CACHE_DIR value to inject, or empty when restic can use the ambient environment.
func resolveCacheDir(e cacheEnv) string {
	if configured := strings.TrimSpace(e.configuredDir); configured != "" {
		return filepath.Clean(configured)
	}
	if strings.TrimSpace(e.resticCacheDir) != "" {
		return ""
	}

	switch e.goos {
	case "windows":
		if strings.TrimSpace(e.localAppData) != "" {
			return ""
		}
		if tmp := strings.TrimSpace(e.tempDir); tmp != "" {
			return filepath.Join(tmp, "restic-ops-cache")
		}
		return ""

	case "darwin":
		if strings.TrimSpace(e.xdgCacheHome) != "" || strings.TrimSpace(e.home) != "" {
			return ""
		}
		if home := strings.TrimSpace(e.passwdHome); home != "" {
			return filepath.Join(home, "Library", "Caches", "restic")
		}
		if tmp := strings.TrimSpace(e.tempDir); tmp != "" {
			return filepath.Join(tmp, fmt.Sprintf("restic-ops-cache-%d", e.euid))
		}
		return ""

	default:
		if strings.TrimSpace(e.xdgCacheHome) != "" || strings.TrimSpace(e.home) != "" {
			return ""
		}
		if e.euid == 0 {
			return defaultUnixRootCacheDir
		}
		if home := strings.TrimSpace(e.passwdHome); home != "" {
			return filepath.Join(home, ".cache", "restic")
		}
		if tmp := strings.TrimSpace(e.tempDir); tmp != "" {
			return filepath.Join(tmp, fmt.Sprintf("restic-ops-cache-%d", e.euid))
		}
		return ""
	}
}

type cacheDetectDeps struct {
	goos        string
	getenv      func(string) string
	geteuid     func() int
	currentUser func() (*user.User, error)
	tempDir     func() string
}

func detectCacheDir(configuredDir string) string {
	return detectCacheDirWithDeps(configuredDir, cacheDetectDeps{
		goos:        runtime.GOOS,
		getenv:      os.Getenv,
		geteuid:     os.Geteuid,
		currentUser: user.Current,
		tempDir:     os.TempDir,
	})
}

func detectCacheDirWithDeps(configuredDir string, deps cacheDetectDeps) string {
	env := cacheEnv{
		goos:           deps.goos,
		configuredDir:  configuredDir,
		resticCacheDir: deps.getenv("RESTIC_CACHE_DIR"),
		xdgCacheHome:   deps.getenv("XDG_CACHE_HOME"),
		home:           deps.getenv("HOME"),
		localAppData:   deps.getenv("LocalAppData"),
		euid:           deps.geteuid(),
	}
	// Resolve passwd and temp paths only when ambient cache variables are absent.
	if strings.TrimSpace(env.configuredDir) == "" && strings.TrimSpace(env.resticCacheDir) == "" {
		needFallback := false
		if env.goos == "windows" {
			needFallback = strings.TrimSpace(env.localAppData) == ""
		} else {
			needFallback = strings.TrimSpace(env.xdgCacheHome) == "" && strings.TrimSpace(env.home) == ""
		}
		if needFallback {
			if env.goos != "windows" && (env.euid != 0 || env.goos == "darwin") {
				if u, err := deps.currentUser(); err == nil && u != nil {
					env.passwdHome = u.HomeDir
				}
			}
			env.tempDir = deps.tempDir()
		}
	}
	return resolveCacheDir(env)
}

func hasBlankAmbientCacheDir() bool {
	val, ok := os.LookupEnv("RESTIC_CACHE_DIR")
	return ok && strings.TrimSpace(val) == ""
}
