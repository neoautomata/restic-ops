package lock

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFileLockerAcquireReleaseAndContention(t *testing.T) {
	locker := NewFileLocker(t.TempDir())
	locker.PollInterval = 10 * time.Millisecond

	ctx := context.Background()
	release1, err := locker.Acquire(ctx, "backup", time.Second)
	if err != nil {
		t.Fatalf("first acquire failed: %v", err)
	}

	// Second acquire must expire while first lock remains held.
	_, err = locker.Acquire(ctx, "backup", 50*time.Millisecond)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("expected ErrTimeout, got %v", err)
	}

	type acquireResult struct {
		rel ReleaseFunc
		err error
	}
	acquired := make(chan acquireResult, 1)
	go func() {
		rel, aErr := locker.Acquire(ctx, "backup", 5*time.Second)
		acquired <- acquireResult{rel: rel, err: aErr}
	}()

	// Verify the waiting caller stays blocked while the first lock remains held.
	select {
	case res := <-acquired:
		if res.rel != nil {
			// Ignore release error because the test fails immediately on the unexpected lock.
			_ = res.rel()
		}
		t.Fatalf("second acquire returned before first release: err=%v", res.err)
	case <-time.After(30 * time.Millisecond):
	}

	if err := release1(); err != nil {
		t.Fatalf("first release failed: %v", err)
	}

	var release2 ReleaseFunc
	select {
	case res := <-acquired:
		if res.err != nil {
			t.Fatalf("second acquire after release failed: %v", res.err)
		}
		release2 = res.rel
	case <-time.After(5 * time.Second):
		t.Fatal("second acquire did not succeed after first release")
	}

	if err := release2(); err != nil {
		t.Fatalf("second release failed: %v", err)
	}
	// Second release call must stay safe and idempotent.
	if err := release2(); err != nil {
		t.Fatalf("repeated release failed: %v", err)
	}
}

func TestFileLockerConcurrentRelease(t *testing.T) {
	locker := NewFileLocker(t.TempDir())
	rel, err := locker.Acquire(context.Background(), "concurrent-release", time.Second)
	if err != nil {
		t.Fatalf("acquire failed: %v", err)
	}

	const workers = 8
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- rel()
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	for rErr := range errs {
		if rErr != nil {
			t.Fatalf("concurrent release returned error: %v", rErr)
		}
	}
}

func TestFileLockerSharedAndExclusiveContention(t *testing.T) {
	locker := NewFileLocker(t.TempDir())
	locker.PollInterval = 10 * time.Millisecond
	ctx := context.Background()

	// Multiple callers can hold shared locks concurrently.
	sh1, err := locker.AcquireShared(ctx, "repo", time.Second)
	if err != nil {
		t.Fatalf("first shared acquire failed: %v", err)
	}
	t.Cleanup(func() {
		if rErr := sh1(); rErr != nil {
			t.Errorf("cleanup first shared lock failed: %v", rErr)
		}
	})
	sh2, err := locker.AcquireShared(ctx, "repo", time.Second)
	if err != nil {
		t.Fatalf("second shared acquire failed: %v", err)
	}
	t.Cleanup(func() {
		if rErr := sh2(); rErr != nil {
			t.Errorf("cleanup second shared lock failed: %v", rErr)
		}
	})

	// Exclusive lock must expire while shared locks remain held.
	_, err = locker.Acquire(ctx, "repo", 50*time.Millisecond)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("expected ErrTimeout for exclusive lock while shared held, got %v", err)
	}

	// Releasing only one shared lock still blocks exclusive acquisition.
	if err := sh1(); err != nil {
		t.Fatalf("release first shared lock failed: %v", err)
	}
	_, err = locker.Acquire(ctx, "repo", 50*time.Millisecond)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("expected ErrTimeout while second shared lock remains held, got %v", err)
	}

	// Releasing the last shared lock allows exclusive acquisition.
	if err := sh2(); err != nil {
		t.Fatalf("release second shared lock failed: %v", err)
	}
	ex, err := locker.Acquire(ctx, "repo", time.Second)
	if err != nil {
		t.Fatalf("exclusive acquire after shared release failed: %v", err)
	}
	defer func() {
		if rErr := ex(); rErr != nil {
			t.Errorf("release exclusive lock failed: %v", rErr)
		}
	}()

	// Shared lock must expire while exclusive lock remains held.
	_, err = locker.AcquireShared(ctx, "repo", 50*time.Millisecond)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("expected ErrTimeout for shared lock while exclusive held, got %v", err)
	}
}

func TestFileLockerContextCancel(t *testing.T) {
	locker := NewFileLocker(t.TempDir())
	locker.PollInterval = 10 * time.Millisecond

	rel, err := locker.Acquire(context.Background(), "forget", time.Second)
	if err != nil {
		t.Fatalf("acquire failed: %v", err)
	}
	defer func() {
		if rErr := rel(); rErr != nil {
			t.Errorf("release failed: %v", rErr)
		}
	}()

	t.Run("Acquire deadline exceeded while blocked", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		_, err := locker.Acquire(ctx, "forget", 5*time.Second)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
	})

	t.Run("AcquireShared canceled while blocked on exclusive lock", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, aErr := locker.AcquireShared(ctx, "forget", 5*time.Second)
			errCh <- aErr
		}()

		select {
		case aErr := <-errCh:
			t.Fatalf("AcquireShared returned before cancel: %v", aErr)
		case <-time.After(30 * time.Millisecond):
		}
		cancel()

		select {
		case aErr := <-errCh:
			if !errors.Is(aErr, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", aErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("AcquireShared did not return after cancel")
		}
	})
}

func TestFileLockerAlreadyCanceledContext(t *testing.T) {
	dir := t.TempDir()
	locker := NewFileLocker(dir)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := locker.Acquire(ctx, "backup", time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire expected context.Canceled, got %v", err)
	}
	if _, err := locker.AcquireShared(ctx, "backup", time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("AcquireShared expected context.Canceled, got %v", err)
	}
	// Verify no lock file exists because cancellation stopped before opening.
	if _, err := os.Stat(filepath.Join(dir, "backup.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no lock file for canceled context, stat err=%v", err)
	}

	// Pre-create an uncontended lock file and confirm canceled context still never acquires it.
	existing := filepath.Join(dir, "existing.lock")
	if err := os.WriteFile(existing, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := locker.Acquire(ctx, "existing", time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire on existing lock file expected context.Canceled, got %v", err)
	}
	if _, err := locker.AcquireShared(ctx, "existing", time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("AcquireShared on existing lock file expected context.Canceled, got %v", err)
	}
	// Verify the lock remains unheld after canceled attempts.
	rel, err := locker.Acquire(context.Background(), "existing", 0)
	if err != nil {
		t.Fatalf("expected existing lock to remain unheld: %v", err)
	}
	if err := rel(); err != nil {
		t.Fatalf("release existing lock failed: %v", err)
	}
}

func TestFileLockerNonPositiveTimeoutAndDefaultPoll(t *testing.T) {
	locker := &FileLocker{Dir: t.TempDir(), PollInterval: 0}
	ctx := context.Background()

	// Non-positive timeout still succeeds on an uncontended lock.
	rel, err := locker.Acquire(ctx, "zero", 0)
	if err != nil {
		t.Fatalf("uncontended Acquire with zero timeout failed: %v", err)
	}
	defer func() {
		if rErr := rel(); rErr != nil {
			t.Errorf("release failed: %v", rErr)
		}
	}()

	// Non-positive timeout fails immediately on a contended lock.
	for _, timeout := range []time.Duration{0, -time.Second} {
		start := time.Now()
		_, err := locker.Acquire(ctx, "zero", timeout)
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("timeout=%v expected ErrTimeout, got %v", timeout, err)
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Fatalf("timeout=%v blocked for %v", timeout, elapsed)
		}
	}
}

func TestFileLockerInvalidInputsAndSpecialFiles(t *testing.T) {
	ctx := context.Background()

	// Empty and whitespace directories must fail closed for both Acquire and AcquireShared.
	for _, dir := range []string{"", "   \t\n"} {
		badDirLocker := NewFileLocker(dir)
		if _, err := badDirLocker.Acquire(ctx, "backup", time.Second); err == nil {
			t.Fatalf("Acquire(%q) expected error for invalid lock directory", dir)
		}
		if _, err := badDirLocker.AcquireShared(ctx, "backup", time.Second); err == nil {
			t.Fatalf("AcquireShared(%q) expected error for invalid lock directory", dir)
		}
	}

	// Invalid lock names must fail closed via public Acquire and AcquireShared.
	validLocker := NewFileLocker(t.TempDir())
	for _, badName := range []string{"", "../escape", "CON", "bad name", "backup."} {
		if _, err := validLocker.Acquire(ctx, badName, time.Second); err == nil {
			t.Errorf("Acquire(%q) expected error for invalid lock name", badName)
		}
		if _, err := validLocker.AcquireShared(ctx, badName, time.Second); err == nil {
			t.Errorf("AcquireShared(%q) expected error for invalid lock name", badName)
		}
	}

	// Regular file used as lock directory must fail directory creation.
	blockingFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blockingFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	badLocker := NewFileLocker(blockingFile)
	if _, err := badLocker.Acquire(ctx, "backup", time.Second); err == nil {
		t.Fatal("expected error when lock directory path is a regular file")
	}

	if runtime.GOOS != "windows" {
		dir := t.TempDir()
		target := filepath.Join(dir, "target.txt")
		if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(dir, "sym.lock")
		if err := os.Symlink(target, linkPath); err != nil {
			t.Fatal(err)
		}
		symLocker := NewFileLocker(dir)
		if _, err := symLocker.Acquire(ctx, "sym", time.Second); err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("expected symbolic link rejection, got %v", err)
		}

		// Pre-created FIFO lock file must fail immediately without hanging.
		fifoPath := filepath.Join(dir, "pipe.lock")
		if out, err := exec.Command("mkfifo", fifoPath).CombinedOutput(); err != nil {
			t.Fatalf("mkfifo failed: %v (%s)", err, string(out))
		}
		start := time.Now()
		_, err := symLocker.Acquire(ctx, "pipe", time.Second)
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular file rejection for FIFO, got %v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("Acquire blocked on FIFO for %v", elapsed)
		}
	}
}

func TestSanitizeLockName(t *testing.T) {
	tests := []struct {
		name    string
		wantErr bool
	}{
		{"backup", false},
		{"check_1_of_7", false},
		{"mirror-cloud.v1", false},
		{"console", false},
		{"com10", false},
		{"lpt0", false},
		{"", true},
		{" ", true},
		{".", true},
		{"..", true},
		{"...", true},
		{"....", true},
		{"backup.", true},
		{"backup ", true},
		{" backup", true},
		{"../escape", true},
		{"bad name", true},
		{"a/b", true},
		{`a\b`, true},
		{"CON", true},
		{"con", true},
		{"Prn.txt", true},
		{"AUX", true},
		{"nul.v1", true},
		{"COM1", true},
		{"com9.log", true},
		{"LPT1", true},
		{"lpt9.part", true},
	}
	for _, tc := range tests {
		got, err := sanitizeLockName(tc.name)
		if (err != nil) != tc.wantErr {
			t.Errorf("sanitizeLockName(%q) got=%q err=%v wantErr=%v", tc.name, got, err, tc.wantErr)
		}
		if !tc.wantErr && got != tc.name {
			t.Errorf("sanitizeLockName(%q) got %q, want %q", tc.name, got, tc.name)
		}
	}
}

func TestLockHelperProcess(t *testing.T) {
	if os.Getenv("RESTIC_OPS_LOCK_HELPER") != "1" {
		return
	}
	dir := os.Getenv("RESTIC_OPS_LOCK_DIR")
	name := os.Getenv("RESTIC_OPS_LOCK_NAME")
	mode := os.Getenv("RESTIC_OPS_LOCK_MODE")

	locker := NewFileLocker(dir)
	var (
		rel ReleaseFunc
		err error
	)
	if mode == "shared" {
		rel, err = locker.AcquireShared(context.Background(), name, 2*time.Second)
	} else {
		rel, err = locker.Acquire(context.Background(), name, 2*time.Second)
	}
	if err != nil {
		// Ignore stderr write error before exiting with non-zero status.
		_, _ = fmt.Fprintf(os.Stderr, "helper acquire failed: %v\n", err)
		os.Exit(2)
	}

	if _, err := fmt.Fprintln(os.Stdout, "LOCKED"); err != nil {
		// Ignore release error before exiting with non-zero status.
		_ = rel()
		os.Exit(3)
	}

	// Block until parent closes stdin.
	// Ignore read error because EOF or broken pipe signals helper exit.
	_, _ = io.ReadAll(os.Stdin)
	if err := rel(); err != nil {
		// Ignore stderr write error before exiting with non-zero status.
		_, _ = fmt.Fprintf(os.Stderr, "helper release failed: %v\n", err)
		os.Exit(4)
	}
	os.Exit(0)
}

func startLockHelper(t *testing.T, dir, name, mode string) (*exec.Cmd, io.WriteCloser) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestLockHelperProcess$")
	cmd.Env = append(os.Environ(),
		"RESTIC_OPS_LOCK_HELPER=1",
		"RESTIC_OPS_LOCK_DIR="+dir,
		"RESTIC_OPS_LOCK_NAME="+name,
		"RESTIC_OPS_LOCK_MODE="+mode,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("create stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("create stdout pipe: %v", err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper process: %v", err)
	}

	ready := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if scanner.Text() == "LOCKED" {
				ready <- nil
				return
			}
		}
		if err := scanner.Err(); err != nil {
			ready <- err
			return
		}
		ready <- errors.New("helper exited before locking")
	}()

	select {
	case err := <-ready:
		if err != nil {
			// Ignore stdin close error because the helper startup failure takes precedence.
			_ = stdin.Close()
			// Ignore wait error because the helper startup failure takes precedence.
			_ = cmd.Wait()
			t.Fatalf("%v (stderr=%q)", err, stderr.String())
		}
	case <-time.After(5 * time.Second):
		// Ignore kill error because the helper timeout failure takes precedence.
		_ = cmd.Process.Kill()
		// Ignore wait error because the helper timeout failure takes precedence.
		_ = cmd.Wait()
		t.Fatalf("helper exceeded timeout before locking (stderr=%q)", stderr.String())
	}
	return cmd, stdin
}

func TestFileLockerMultiProcessContention(t *testing.T) {
	dir := t.TempDir()
	locker := NewFileLocker(dir)
	locker.PollInterval = 15 * time.Millisecond
	ctx := context.Background()

	// Verify exclusive lock held by another process blocks both exclusive and shared locks.
	cmd, stdin := startLockHelper(t, dir, "crossproc", "exclusive")
	if _, err := locker.Acquire(ctx, "crossproc", 60*time.Millisecond); !errors.Is(err, ErrTimeout) {
		// Ignore stdin close error because the contention failure takes precedence.
		_ = stdin.Close()
		// Ignore wait error because the contention failure takes precedence.
		_ = cmd.Wait()
		t.Fatalf("expected ErrTimeout for exclusive lock against helper, got %v", err)
	}
	if _, err := locker.AcquireShared(ctx, "crossproc", 60*time.Millisecond); !errors.Is(err, ErrTimeout) {
		// Ignore stdin close error because the contention failure takes precedence.
		_ = stdin.Close()
		// Ignore wait error because the contention failure takes precedence.
		_ = cmd.Wait()
		t.Fatalf("expected ErrTimeout for shared lock against exclusive helper, got %v", err)
	}

	if err := stdin.Close(); err != nil {
		t.Fatalf("close helper stdin: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper process failed: %v", err)
	}

	rel, err := locker.Acquire(ctx, "crossproc", time.Second)
	if err != nil {
		t.Fatalf("acquire after helper release failed: %v", err)
	}
	if err := rel(); err != nil {
		t.Fatalf("release after helper failed: %v", err)
	}

	// Verify parent blocks on Acquire while helper holds exclusive lock, then acquires when helper releases.
	cmdWait, stdinWait := startLockHelper(t, dir, "crossproc_wait", "exclusive")
	type acquireResult struct {
		rel ReleaseFunc
		err error
	}
	parentCh := make(chan acquireResult, 1)
	go func() {
		pRel, pErr := locker.Acquire(ctx, "crossproc_wait", 5*time.Second)
		parentCh <- acquireResult{rel: pRel, err: pErr}
	}()

	select {
	case res := <-parentCh:
		if res.rel != nil {
			// Ignore cleanup error before failing the test.
			_ = res.rel()
		}
		// Ignore stdin close error before failing the test.
		_ = stdinWait.Close()
		// Ignore wait error before failing the test.
		_ = cmdWait.Wait()
		t.Fatalf("parent acquired lock before helper released: err=%v", res.err)
	case <-time.After(40 * time.Millisecond):
	}

	if err := stdinWait.Close(); err != nil {
		t.Fatalf("close waiting helper stdin: %v", err)
	}
	if err := cmdWait.Wait(); err != nil {
		t.Fatalf("waiting helper process failed: %v", err)
	}

	select {
	case res := <-parentCh:
		if res.err != nil {
			t.Fatalf("parent blocking acquire failed after helper exit: %v", res.err)
		}
		if err := res.rel(); err != nil {
			t.Fatalf("release parent lock failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("parent blocking acquire did not complete after helper release")
	}

	// Verify shared lock held by another process permits shared lock but blocks exclusive lock.
	cmd2, stdin2 := startLockHelper(t, dir, "crossproc_sh", "shared")
	shRel, err := locker.AcquireShared(ctx, "crossproc_sh", time.Second)
	if err != nil {
		// Ignore stdin close error because the acquire failure takes precedence.
		_ = stdin2.Close()
		// Ignore wait error because the acquire failure takes precedence.
		_ = cmd2.Wait()
		t.Fatalf("shared acquire alongside shared helper failed: %v", err)
	}
	if _, err := locker.Acquire(ctx, "crossproc_sh", 60*time.Millisecond); !errors.Is(err, ErrTimeout) {
		// Ignore release error because the contention failure takes precedence.
		_ = shRel()
		// Ignore stdin close error because the contention failure takes precedence.
		_ = stdin2.Close()
		// Ignore wait error because the contention failure takes precedence.
		_ = cmd2.Wait()
		t.Fatalf("expected ErrTimeout for exclusive lock against shared helper, got %v", err)
	}
	if err := shRel(); err != nil {
		t.Fatalf("release shared lock failed: %v", err)
	}
	if err := stdin2.Close(); err != nil {
		t.Fatalf("close second helper stdin: %v", err)
	}
	if err := cmd2.Wait(); err != nil {
		t.Fatalf("second helper process failed: %v", err)
	}

	exRel, err := locker.Acquire(ctx, "crossproc_sh", time.Second)
	if err != nil {
		t.Fatalf("exclusive acquire after shared helper release failed: %v", err)
	}
	if err := exRel(); err != nil {
		t.Fatalf("release final exclusive lock failed: %v", err)
	}
}
