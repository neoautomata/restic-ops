package lock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const defaultPollInterval = 200 * time.Millisecond

// ErrTimeout reports that the lock timeout expired.
var ErrTimeout = errors.New("lock timeout expired")

// ReleaseFunc unlocks and closes a held lock.
type ReleaseFunc func() error

// Locker acquires exclusive or shared named locks across processes.
type Locker interface {
	Acquire(ctx context.Context, name string, timeout time.Duration) (ReleaseFunc, error)
	AcquireShared(ctx context.Context, name string, timeout time.Duration) (ReleaseFunc, error)
}

// FileLocker implements Locker with OS file locks inside Dir.
type FileLocker struct {
	Dir          string
	PollInterval time.Duration
}

// NewFileLocker returns a FileLocker rooted at dir.
func NewFileLocker(dir string) *FileLocker {
	return &FileLocker{
		Dir:          dir,
		PollInterval: defaultPollInterval,
	}
}

// Acquire obtains an exclusive lock for name.
// It waits until timeout expires or ctx cancels.
func (l *FileLocker) Acquire(ctx context.Context, name string, timeout time.Duration) (ReleaseFunc, error) {
	return l.acquire(ctx, name, timeout, true)
}

// AcquireShared obtains a shared lock for name.
// Multiple callers can hold shared locks at the same time.
func (l *FileLocker) AcquireShared(ctx context.Context, name string, timeout time.Duration) (ReleaseFunc, error) {
	return l.acquire(ctx, name, timeout, false)
}

func (l *FileLocker) acquire(ctx context.Context, name string, timeout time.Duration, exclusive bool) (ReleaseFunc, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(l.Dir) == "" {
		return nil, errors.New("lock directory is empty")
	}
	safeName, err := sanitizeLockName(name)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(l.Dir, 0o750); err != nil {
		return nil, fmt.Errorf("create lock directory %q: %w", l.Dir, err)
	}

	lockPath := filepath.Join(l.Dir, safeName+".lock")
	f, err := openLockFile(lockPath)
	if err != nil {
		return nil, fmt.Errorf("open lock file %q: %w", lockPath, err)
	}

	poll := l.PollInterval
	if poll <= 0 {
		poll = defaultPollInterval
	}
	deadline := time.Now().Add(timeout)

	for {
		if err := ctx.Err(); err != nil {
			// Ignore close error because context cancellation takes precedence.
			_ = f.Close()
			return nil, err
		}
		locked, err := tryLockFile(f, exclusive)
		if err != nil {
			// Ignore close error because the lock error takes precedence.
			_ = f.Close()
			return nil, fmt.Errorf("lock file %q: %w", lockPath, err)
		}
		if locked {
			var once sync.Once
			var releaseErr error
			return func() error {
				once.Do(func() {
					uErr := unlockFile(f)
					cErr := f.Close()
					releaseErr = errors.Join(uErr, cErr)
				})
				return releaseErr
			}, nil
		}

		if timeout <= 0 {
			// Ignore close error because the timeout error takes precedence.
			_ = f.Close()
			return nil, fmt.Errorf("%w: %s", ErrTimeout, safeName)
		}

		wait := time.Until(deadline)
		if wait <= 0 {
			// Ignore close error because the timeout error takes precedence.
			_ = f.Close()
			return nil, fmt.Errorf("%w: %s", ErrTimeout, safeName)
		}
		if wait > poll {
			wait = poll
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			// Ignore close error because context cancellation takes precedence.
			_ = f.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func sanitizeLockName(name string) (string, error) {
	if name == "" {
		return "", errors.New("lock name is empty")
	}
	if strings.Trim(name, ".") == "" {
		return "", fmt.Errorf("lock name %q is invalid", name)
	}
	if strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return "", fmt.Errorf("lock name %q must not end with a dot or space", name)
	}
	for _, r := range name {
		valid := (r >= 'a' && r <= 'z') ||
			(r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.'
		if !valid {
			return "", fmt.Errorf("lock name %q contains invalid character %q", name, r)
		}
	}
	base := name
	if idx := strings.IndexByte(base, '.'); idx >= 0 {
		base = base[:idx]
	}
	if isWindowsReservedName(base) {
		return "", fmt.Errorf("lock name %q uses a reserved device name", name)
	}
	return name, nil
}

func isWindowsReservedName(base string) bool {
	switch strings.ToUpper(base) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}
