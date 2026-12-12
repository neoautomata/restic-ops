package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestMergeEnv(t *testing.T) {
	tests := []struct {
		name      string
		base      []string
		unset     []string
		overrides map[string]string
		goos      string
		want      []string
	}{
		{
			name:      "unix unset override and sort",
			base:      []string{"Z=1", "RESTIC_PASSWORD=secret", "AWS_ACCESS_KEY_ID=old", "Path=a", "PATH=b"},
			unset:     []string{"RESTIC_PASSWORD", "aws_access_key_id"},
			overrides: map[string]string{"AWS_ACCESS_KEY_ID": "new", "A": "first"},
			goos:      "linux",
			want:      []string{"A=first", "AWS_ACCESS_KEY_ID=new", "PATH=b", "Path=a", "Z=1"},
		},
		{
			name:      "unix unset before override lets override win",
			base:      []string{"RESTIC_REPOSITORY=ambient"},
			unset:     []string{"RESTIC_REPOSITORY"},
			overrides: map[string]string{"RESTIC_REPOSITORY": "configured"},
			goos:      "linux",
			want:      []string{"RESTIC_REPOSITORY=configured"},
		},
		{
			name:      "windows deduplicates and unsets case-insensitively",
			base:      []string{"Path=C:\\a", "PATH=C:\\b", "RESTIC_PASSWORD=old", "KEEP=1"},
			unset:     []string{"restic_password"},
			overrides: map[string]string{"path": "C:\\new", "AWS_REGION": "us-east-1"},
			goos:      "windows",
			want:      []string{"AWS_REGION=us-east-1", "KEEP=1", "path=C:\\new"},
		},
		{
			name:      "malformed base entries and invalid override keys ignored",
			base:      []string{"=C:=C:\\tmp", "NOEQUALS", "OK=1"},
			unset:     []string{""},
			overrides: map[string]string{"": "ignored", "BAD=KEY": "v", "NULL\x00KEY": "v", "GOOD": "2"},
			goos:      "windows",
			want:      []string{"GOOD=2", "OK=1"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := mergeEnv(tc.base, tc.unset, tc.overrides, tc.goos)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestExecRunnerBasicsAndEnvUnset(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because this test runs /bin/sh commands.
		t.Skip("shell test is Unix-specific")
	}
	t.Setenv("RESTIC_AMBIENT_UNSET", "ambient-secret")
	r := ExecRunner{}

	dir := t.TempDir()
	var out, errBuf bytes.Buffer
	code, err := r.Run(context.Background(), CommandSpec{
		Name:     "/bin/sh",
		Args:     []string{"-c", `pwd; cat; printf "var=%s|unset=%s" "$RESTIC_TEST_VAR" "$RESTIC_AMBIENT_UNSET"; printf "err-out" >&2`},
		Dir:      dir,
		Stdin:    strings.NewReader("from-stdin\n"),
		Env:      map[string]string{"RESTIC_TEST_VAR": "hello-env"},
		UnsetEnv: []string{"RESTIC_AMBIENT_UNSET"},
		Stdout:   &out,
		Stderr:   &errBuf,
	})
	if err != nil || code != 0 {
		t.Fatalf("expected exit 0, got code=%d err=%v", code, err)
	}
	if !strings.Contains(out.String(), filepath.Base(dir)) {
		t.Fatalf("expected working directory %q in stdout %q", dir, out.String())
	}
	if !strings.Contains(out.String(), "from-stdin\n") {
		t.Fatalf("expected stdin content in stdout %q", out.String())
	}
	if !strings.Contains(out.String(), "var=hello-env|unset=") {
		t.Fatalf("expected env override and unset in stdout %q", out.String())
	}
	if errBuf.String() != "err-out" {
		t.Fatalf("expected stderr %q, got %q", "err-out", errBuf.String())
	}

	code, err = r.Run(context.Background(), CommandSpec{
		Name: "/bin/sh",
		Args: []string{"-c", "exit 7"},
	})
	if err == nil || code != 7 {
		t.Fatalf("expected exit 7, got code=%d err=%v", code, err)
	}

	code, err = r.Run(context.Background(), CommandSpec{
		Name: filepath.Join(t.TempDir(), "no-such-binary"),
	})
	if err == nil || code != 1 {
		t.Fatalf("expected missing binary code 1 and error, got code=%d err=%v", code, err)
	}
}

type firstLineWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	lineCh  chan string
	sent    bool
	newline bool
}

func newFirstLineWriter() *firstLineWriter {
	return &firstLineWriter{lineCh: make(chan string, 1)}
}

func (w *firstLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.buf.Write(p)
	if !w.sent {
		if idx := bytes.IndexByte(w.buf.Bytes(), '\n'); idx >= 0 {
			w.sent = true
			w.newline = true
			w.lineCh <- strings.TrimSpace(string(w.buf.Bytes()[:idx]))
		}
	}
	return n, err
}

func (w *firstLineWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func assertProcessTerminated(t *testing.T, pid int) {
	t.Helper()
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatalf("FindProcess(%d) failed: %v", pid, err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		sigErr := proc.Signal(syscall.Signal(0))
		if errors.Is(sigErr, os.ErrProcessDone) || errors.Is(sigErr, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			// Ignore kill error because the test process may have exited already.
			_ = proc.Kill()
			t.Fatalf("grandchild pid %d still alive after Run returned (signal 0 err=%v)", pid, sigErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestExecRunnerSignalCancellationAndWaitDelay(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because this test checks POSIX process-group signals.
		t.Skip("POSIX signal test is Unix-specific")
	}

	t.Run("graceful SIGTERM produces positive 128+sig exit code", func(t *testing.T) {
		r := ExecRunner{WaitDelay: 2 * time.Second}
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()

		code, err := r.Run(ctx, CommandSpec{
			Name: "/bin/sh",
			Args: []string{"-c", "exec sleep 10"},
		})
		if err == nil {
			t.Fatal("expected cancellation error")
		}
		wantCode := 128 + int(syscall.SIGTERM)
		if code != wantCode {
			t.Fatalf("got exit code %d, want %d (128+SIGTERM)", code, wantCode)
		}
	})

	t.Run("WaitDelay terminates background child holding pipe", func(t *testing.T) {
		r := ExecRunner{WaitDelay: 150 * time.Millisecond}
		out := newFirstLineWriter()
		start := time.Now()
		code, err := r.Run(context.Background(), CommandSpec{
			Name:   "/bin/sh",
			Args:   []string{"-c", "sleep 30 & echo $!; printf ready; exit 0"},
			Stdout: out,
		})
		elapsed := time.Since(start)
		if !errors.Is(err, exec.ErrWaitDelay) || code <= 0 {
			t.Fatalf("expected exec.ErrWaitDelay and positive code, got code=%d err=%v", code, err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("Run hung past WaitDelay: %v", elapsed)
		}
		if !strings.Contains(out.String(), "ready") {
			t.Fatalf("expected partial stdout before WaitDelay, got %q", out.String())
		}
		select {
		case line := <-out.lineCh:
			grandchildPID, pErr := strconv.Atoi(line)
			if pErr != nil || grandchildPID <= 0 {
				t.Fatalf("invalid grandchild PID %q: %v", line, pErr)
			}
			assertProcessTerminated(t, grandchildPID)
		default:
			t.Fatalf("missing grandchild PID in stdout %q", out.String())
		}
	})

	t.Run("WaitDelay kills SIGTERM-ignoring process group and grandchild", func(t *testing.T) {
		r := ExecRunner{WaitDelay: 150 * time.Millisecond}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		out := newFirstLineWriter()
		type runResult struct {
			code int
			err  error
		}
		done := make(chan runResult, 1)
		start := time.Now()
		go func() {
			code, err := r.Run(ctx, CommandSpec{
				Name:   "/bin/sh",
				Args:   []string{"-c", `trap "" TERM; sleep 30 & echo $!; wait`},
				Stdout: out,
			})
			done <- runResult{code: code, err: err}
		}()

		var grandchildPID int
		select {
		case line := <-out.lineCh:
			var err error
			grandchildPID, err = strconv.Atoi(line)
			if err != nil || grandchildPID <= 0 {
				cancel()
				<-done
				t.Fatalf("invalid grandchild PID %q: %v", line, err)
			}
		case <-time.After(2 * time.Second):
			cancel()
			<-done
			t.Fatal("command did not emit grandchild PID before timeout")
		}

		// Confirm grandchild is alive before cancelling ctx.
		proc, err := os.FindProcess(grandchildPID)
		if err != nil {
			cancel()
			<-done
			t.Fatalf("FindProcess(%d): %v", grandchildPID, err)
		}
		if sigErr := proc.Signal(syscall.Signal(0)); sigErr != nil {
			cancel()
			<-done
			t.Fatalf("expected grandchild pid %d to be alive before cancel, got %v", grandchildPID, sigErr)
		}

		cancel()
		var res runResult
		select {
		case res = <-done:
		case <-time.After(3 * time.Second):
			// Ignore kill error because the test process may have exited already.
			_ = proc.Kill()
			t.Fatal("Run hung past WaitDelay on SIGTERM-ignoring process group")
		}
		elapsed := time.Since(start)
		if res.err == nil {
			t.Fatal("expected forced termination error")
		}
		wantCode := 128 + int(syscall.SIGKILL)
		if res.code != wantCode {
			t.Fatalf("got exit code %d, want %d (128+SIGKILL), err=%v", res.code, wantCode, res.err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("Run exceeded WaitDelay on SIGTERM-ignoring process group: %v", elapsed)
		}
		assertProcessTerminated(t, grandchildPID)
	})

	t.Run("simultaneous exit and context cancellation stays race-free", func(t *testing.T) {
		r := ExecRunner{WaitDelay: 200 * time.Millisecond}
		for i := 0; i < 20; i++ {
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func(delay time.Duration) {
				defer close(done)
				time.Sleep(delay)
				cancel()
			}(time.Duration(i%5) * time.Millisecond)

			code, err := r.Run(ctx, CommandSpec{
				Name: "/bin/sh",
				Args: []string{"-c", "exit 0"},
			})
			cancel()
			<-done

			if err == nil && code != 0 {
				t.Fatalf("iteration %d: got code=%d with nil error", i, code)
			}
			if err != nil && code <= 0 {
				t.Fatalf("iteration %d: got non-positive code=%d with err=%v", i, code, err)
			}
		}
	})
}

func TestExecRunnerOrphanedGrandchildTermination(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because this test checks POSIX process-group signals.
		t.Skip("POSIX signal test is Unix-specific")
	}

	t.Run("cancellation kills SIGTERM-ignoring grandchild after leader obeys SIGTERM", func(t *testing.T) {
		r := ExecRunner{WaitDelay: 150 * time.Millisecond}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		out := newFirstLineWriter()
		type runResult struct {
			code int
			err  error
		}
		done := make(chan runResult, 1)
		start := time.Now()
		go func() {
			code, err := r.Run(ctx, CommandSpec{
				Name:   "/bin/sh",
				Args:   []string{"-c", `/bin/sh -c 'trap "" TERM; echo $$; exec sleep 30' & wait`},
				Stdout: out,
			})
			done <- runResult{code: code, err: err}
		}()

		var grandchildPID int
		select {
		case line := <-out.lineCh:
			var err error
			grandchildPID, err = strconv.Atoi(line)
			if err != nil || grandchildPID <= 0 {
				cancel()
				<-done
				t.Fatalf("invalid grandchild PID %q: %v", line, err)
			}
		case <-time.After(2 * time.Second):
			cancel()
			<-done
			t.Fatal("command did not emit grandchild PID before timeout")
		}

		proc, err := os.FindProcess(grandchildPID)
		if err != nil {
			cancel()
			<-done
			t.Fatalf("FindProcess(%d): %v", grandchildPID, err)
		}
		t.Cleanup(func() {
			// Ignore kill error because the grandchild should already be dead.
			_ = proc.Kill()
		})
		if sigErr := proc.Signal(syscall.Signal(0)); sigErr != nil {
			cancel()
			<-done
			t.Fatalf("expected grandchild pid %d to be alive before cancel, got %v", grandchildPID, sigErr)
		}

		cancel()
		var res runResult
		select {
		case res = <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("Run hung past WaitDelay when grandchild ignored SIGTERM")
		}
		elapsed := time.Since(start)
		if res.err == nil {
			t.Fatal("expected cancellation error")
		}
		wantCode := 128 + int(syscall.SIGTERM)
		if res.code != wantCode {
			t.Fatalf("got exit code %d, want %d (128+SIGTERM), err=%v", res.code, wantCode, res.err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("Run exceeded WaitDelay when grandchild ignored SIGTERM: %v", elapsed)
		}
		assertProcessTerminated(t, grandchildPID)
	})

	t.Run("non-zero leader exit kills grandchild holding stdout open", func(t *testing.T) {
		r := ExecRunner{WaitDelay: 150 * time.Millisecond}
		out := newFirstLineWriter()
		start := time.Now()
		code, err := r.Run(context.Background(), CommandSpec{
			Name:   "/bin/sh",
			Args:   []string{"-c", "sleep 30 & echo $!; exit 1"},
			Stdout: out,
		})
		elapsed := time.Since(start)
		if err == nil || code != 1 {
			t.Fatalf("expected exit 1, got code=%d err=%v", code, err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("Run hung past WaitDelay after non-zero leader exit: %v", elapsed)
		}

		select {
		case line := <-out.lineCh:
			grandchildPID, pErr := strconv.Atoi(line)
			if pErr != nil || grandchildPID <= 0 {
				t.Fatalf("invalid grandchild PID %q: %v", line, pErr)
			}
			proc, fErr := os.FindProcess(grandchildPID)
			if fErr != nil {
				t.Fatalf("FindProcess(%d): %v", grandchildPID, fErr)
			}
			t.Cleanup(func() {
				// Ignore kill error because the grandchild should already be dead.
				_ = proc.Kill()
			})
			assertProcessTerminated(t, grandchildPID)
		default:
			t.Fatalf("missing grandchild PID in stdout %q", out.String())
		}
	})
}

func TestNewSyncWriter(t *testing.T) {
	if NewSyncWriter(nil) != nil {
		t.Fatal("NewSyncWriter(nil) must return nil")
	}

	var buf bytes.Buffer
	sw := NewSyncWriter(&buf)
	if sw2 := NewSyncWriter(sw); sw2 != sw {
		t.Fatal("NewSyncWriter must not double-wrap an existing syncWriter")
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if n, err := sw.Write([]byte("x\n")); err != nil || n != 2 {
				t.Errorf("syncWriter.Write got n=%d err=%v", n, err)
			}
		}()
	}
	wg.Wait()

	if strings.Count(buf.String(), "x\n") != 16 {
		t.Fatalf("expected 16 writes, got %d", strings.Count(buf.String(), "x\n"))
	}
}

type failingWriter struct {
	err   error
	calls int
}

func (f *failingWriter) Write([]byte) (int, error) {
	f.calls++
	return 0, f.err
}

type mockShipperWriter struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	writeErr error
	closeErr error
	closed   bool
}

func (m *mockShipperWriter) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.writeErr != nil {
		return 0, m.writeErr
	}
	return m.buf.Write(p)
}

func (m *mockShipperWriter) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	return m.closeErr
}

type mockShipper struct {
	mu      sync.Mutex
	writers map[string]*mockShipperWriter
	makeErr func(stream string) (writeErr, closeErr error)
}

func (s *mockShipper) Writer(operation, stream string) io.WriteCloser {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writers == nil {
		s.writers = make(map[string]*mockShipperWriter)
	}
	w := &mockShipperWriter{}
	if s.makeErr != nil {
		w.writeErr, w.closeErr = s.makeErr(stream)
	}
	s.writers[operation+":"+stream] = w
	return w
}

type nilWriterShipper struct{}

func (nilWriterShipper) Writer(string, string) io.WriteCloser { return nil }

type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return len(p) - 1, nil
}

func (shortWriter) Close() error { return nil }

type shortShipper struct{}

func (shortShipper) Writer(string, string) io.WriteCloser { return shortWriter{} }

func TestNewStreamOutputsValidation(t *testing.T) {
	dir := t.TempDir()
	for _, badDir := range []string{"", "   \t\n"} {
		if _, err := NewStreamOutputs(badDir, "backup", nil, nil, nil); err == nil {
			t.Fatalf("expected error for invalid logDir %q", badDir)
		}
	}

	// Regular file path used as logDir must fail directory creation.
	blockingFile := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blockingFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStreamOutputs(blockingFile, "backup", nil, nil, nil); err == nil {
		t.Fatal("expected error when logDir is a regular file")
	}

	badOps := []string{
		"",
		" ",
		".",
		"..",
		"...",
		"backup.",
		"backup ",
		" backup",
		"a/b",
		`a\b`,
		"../escape",
		"bad name",
		"CON",
		"nul.log",
		"com1",
		"LPT9.txt",
	}
	for _, op := range badOps {
		if _, err := NewStreamOutputs(dir, op, nil, nil, nil); err == nil {
			t.Errorf("NewStreamOutputs(%q) expected error, got nil", op)
		}
	}
}

func TestStreamOutputsFaultIsolationShipperAndNilConsole(t *testing.T) {
	dir := t.TempDir()
	shipper := &mockShipper{}

	// Nil console writers must work cleanly alongside log files and shipper.
	so, err := NewStreamOutputs(dir, "check_1_of_7", shipper, nil, nil)
	if err != nil {
		t.Fatalf("NewStreamOutputs failed: %v", err)
	}
	if n, err := so.Stdout.Write([]byte("ok-out\n")); err != nil || n != 7 {
		t.Fatalf("Stdout.Write got n=%d err=%v", n, err)
	}
	if n, err := so.Stderr.Write([]byte("ok-err\n")); err != nil || n != 7 {
		t.Fatalf("Stderr.Write got n=%d err=%v", n, err)
	}
	if err := so.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	// Double Close must stay safe.
	if err := so.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if shipper.writers["check_1_of_7:stdout"].buf.String() != "ok-out\n" {
		t.Fatalf("unexpected shipped stdout: %q", shipper.writers["check_1_of_7:stdout"].buf.String())
	}
	if !shipper.writers["check_1_of_7:stdout"].closed || !shipper.writers["check_1_of_7:stderr"].closed {
		t.Fatal("expected shipper writers to be closed")
	}

	// Broken console pipe (EPIPE) must not break file or shipper writes or fail Write/Close.
	brokenOut := &failingWriter{err: syscall.EPIPE}
	brokenErr := &failingWriter{err: syscall.EPIPE}
	shipper2 := &mockShipper{}
	so2, err := NewStreamOutputs(dir, "backup", shipper2, brokenOut, brokenErr)
	if err != nil {
		t.Fatalf("NewStreamOutputs failed: %v", err)
	}
	for i := 0; i < 3; i++ {
		if n, err := so2.Stdout.Write([]byte("line\n")); err != nil || n != 5 {
			t.Fatalf("Stdout.Write returned n=%d err=%v on broken console", n, err)
		}
		if n, err := so2.Stderr.Write([]byte("err\n")); err != nil || n != 4 {
			t.Fatalf("Stderr.Write returned n=%d err=%v on broken console", n, err)
		}
	}
	if err := so2.Close(); err != nil {
		t.Fatalf("Close must ignore broken console pipe errors, got %v", err)
	}
	if brokenOut.calls != 1 || brokenErr.calls != 1 {
		t.Fatalf("expected broken console sinks to stop after first failure, got out=%d err=%d", brokenOut.calls, brokenErr.calls)
	}
	outData, err := os.ReadFile(filepath.Join(dir, "backup_stdout.log"))
	if err != nil {
		t.Fatal(err)
	}
	if string(outData) != "line\nline\nline\n" {
		t.Fatalf("file log corrupted after console EPIPE: %q", string(outData))
	}
	if shipper2.writers["backup:stdout"].buf.String() != "line\nline\nline\n" {
		t.Fatalf("shipper lost data after console EPIPE: %q", shipper2.writers["backup:stdout"].buf.String())
	}

	// Non-console shipper write/close failure must not abort file writes and must surface in Close.
	shipErr := errors.New("shipper write failed")
	closeErr := errors.New("shipper close failed")
	shipper3 := &mockShipper{
		makeErr: func(stream string) (error, error) {
			if stream == "stdout" {
				return shipErr, closeErr
			}
			return nil, nil
		},
	}
	so3, err := NewStreamOutputs(dir, "forget", shipper3, nil, nil)
	if err != nil {
		t.Fatalf("NewStreamOutputs failed: %v", err)
	}
	if n, err := so3.Stdout.Write([]byte("persisted\n")); err != nil || n != 10 {
		t.Fatalf("Stdout.Write must return len,nil even when shipper fails: n=%d err=%v", n, err)
	}
	gotCloseErr := so3.Close()
	if !errors.Is(gotCloseErr, shipErr) || !errors.Is(gotCloseErr, closeErr) {
		t.Fatalf("expected Close to return shipper write and close errors, got %v", gotCloseErr)
	}
	forgetOut, err := os.ReadFile(filepath.Join(dir, "forget_stdout.log"))
	if err != nil {
		t.Fatal(err)
	}
	if string(forgetOut) != "persisted\n" {
		t.Fatalf("local log file missed data when shipper failed: %q", string(forgetOut))
	}

	// Shipper returning nil writers must succeed cleanly without panicking.
	soNilShip, err := NewStreamOutputs(dir, "nilship", nilWriterShipper{}, nil, nil)
	if err != nil {
		t.Fatalf("NewStreamOutputs with nil shipper writers failed: %v", err)
	}
	if n, err := soNilShip.Stdout.Write([]byte("local-only\n")); err != nil || n != 11 {
		t.Fatalf("Stdout.Write with nil shipper writer got n=%d err=%v", n, err)
	}
	if n, err := soNilShip.Stderr.Write([]byte("local-err\n")); err != nil || n != 10 {
		t.Fatalf("Stderr.Write with nil shipper writer got n=%d err=%v", n, err)
	}
	if err := soNilShip.Close(); err != nil {
		t.Fatalf("Close with nil shipper writer failed: %v", err)
	}
	nilShipOut, err := os.ReadFile(filepath.Join(dir, "nilship_stdout.log"))
	if err != nil {
		t.Fatal(err)
	}
	if string(nilShipOut) != "local-only\n" {
		t.Fatalf("unexpected local stdout with nil shipper: %q", string(nilShipOut))
	}

	// Short write from a non-console sink must surface io.ErrShortWrite in Close.
	soShort, err := NewStreamOutputs(dir, "shortwrite", shortShipper{}, nil, nil)
	if err != nil {
		t.Fatalf("NewStreamOutputs with short shipper failed: %v", err)
	}
	if n, err := soShort.Stdout.Write([]byte("abc\n")); err != nil || n != 4 {
		t.Fatalf("Stdout.Write with short shipper got n=%d err=%v", n, err)
	}
	if err := soShort.Close(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("expected io.ErrShortWrite from Close, got %v", err)
	}

	// Local log file write failure must surface in Close while still writing to console and shipper.
	var cBuf bytes.Buffer
	shipper4 := &mockShipper{}
	soFileFail, err := NewStreamOutputs(dir, "filefail", shipper4, &cBuf, nil)
	if err != nil {
		t.Fatalf("NewStreamOutputs failed: %v", err)
	}
	logFile, ok := soFileFail.outFanOut.sinks[0].writer.(*os.File)
	if !ok {
		t.Fatalf("expected first stdout sink to be *os.File, got %T", soFileFail.outFanOut.sinks[0].writer)
	}
	if err := logFile.Close(); err != nil {
		t.Fatalf("pre-close stdout log file: %v", err)
	}
	if n, err := soFileFail.Stdout.Write([]byte("still-routed\n")); err != nil || n != 13 {
		t.Fatalf("Stdout.Write got n=%d err=%v", n, err)
	}
	if err := soFileFail.Close(); err == nil || !strings.Contains(err.Error(), "write stdout log file") {
		t.Fatalf("expected Close to surface stdout log file write error, got %v", err)
	}
	if cBuf.String() != "still-routed\n" {
		t.Fatalf("console lost data on log file failure: %q", cBuf.String())
	}
	if shipper4.writers["filefail:stdout"].buf.String() != "still-routed\n" {
		t.Fatalf("shipper lost data on log file failure: %q", shipper4.writers["filefail:stdout"].buf.String())
	}
}

func TestStreamOutputsConcurrentWrites(t *testing.T) {
	dir := t.TempDir()
	var cOut, cErr bytes.Buffer
	shipper := &mockShipper{}

	so, err := NewStreamOutputs(dir, "backup", shipper, &cOut, &cErr)
	if err != nil {
		t.Fatalf("NewStreamOutputs failed: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if n, wErr := so.Stdout.Write([]byte("out-line\n")); wErr != nil || n != 9 {
				t.Errorf("Stdout.Write got n=%d err=%v", n, wErr)
			}
		}()
		go func() {
			defer wg.Done()
			if n, wErr := so.Stderr.Write([]byte("err-line\n")); wErr != nil || n != 9 {
				t.Errorf("Stderr.Write got n=%d err=%v", n, wErr)
			}
		}()
	}
	wg.Wait()

	if err := so.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	outData, err := os.ReadFile(filepath.Join(dir, "backup_stdout.log"))
	if err != nil {
		t.Fatal(err)
	}
	errData, err := os.ReadFile(filepath.Join(dir, "backup_stderr.log"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(outData), "out-line\n") != 10 {
		t.Fatalf("expected 10 stdout file lines, got %q", string(outData))
	}
	if strings.Count(string(errData), "err-line\n") != 10 {
		t.Fatalf("expected 10 stderr file lines, got %q", string(errData))
	}
	if strings.Count(cOut.String(), "out-line\n") != 10 {
		t.Fatalf("expected 10 console stdout lines, got %q", cOut.String())
	}
	if strings.Count(cErr.String(), "err-line\n") != 10 {
		t.Fatalf("expected 10 console stderr lines, got %q", cErr.String())
	}
	if strings.Count(shipper.writers["backup:stdout"].buf.String(), "out-line\n") != 10 {
		t.Fatalf("expected 10 shipped stdout lines, got %q", shipper.writers["backup:stdout"].buf.String())
	}
	if strings.Count(shipper.writers["backup:stderr"].buf.String(), "err-line\n") != 10 {
		t.Fatalf("expected 10 shipped stderr lines, got %q", shipper.writers["backup:stderr"].buf.String())
	}
}

func TestStreamOutputsConcurrentWriteAndClose(t *testing.T) {
	dir := t.TempDir()
	var cOut, cErr bytes.Buffer
	shipper := &mockShipper{}

	so, err := NewStreamOutputs(dir, "raceclose", shipper, &cOut, &cErr)
	if err != nil {
		t.Fatalf("NewStreamOutputs failed: %v", err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 20; j++ {
				// Writes racing with Close may succeed before Close or return a closed error after Close.
				_, _ = so.Stdout.Write([]byte("out\n"))
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 20; j++ {
				// Writes racing with Close may succeed before Close or return a closed error after Close.
				_, _ = so.Stderr.Write([]byte("err\n"))
			}
		}()
	}

	closeErrCh := make(chan error, 1)
	go func() {
		<-start
		closeErrCh <- so.Close()
	}()

	close(start)
	wg.Wait()

	if err := <-closeErrCh; err != nil {
		t.Fatalf("concurrent Close failed: %v", err)
	}
	if _, err := so.Stdout.Write([]byte("after-close\n")); err == nil {
		t.Fatal("expected error writing to closed stdout stream")
	}
	if _, err := so.Stderr.Write([]byte("after-close\n")); err == nil {
		t.Fatal("expected error writing to closed stderr stream")
	}
}

func TestNewStreamOutputsRejectsSymlinkAndFIFOLogs(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Skip on Windows because this test checks Unix O_NOFOLLOW and FIFO behavior.
		t.Skip("O_NOFOLLOW and FIFO log tests are Unix-specific")
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(target, []byte("keep-me\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	outLink := filepath.Join(dir, "backup_stdout.log")
	if err := os.Symlink(target, outLink); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStreamOutputs(dir, "backup", nil, nil, nil); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("expected symbolic link rejection for stdout log, got %v", err)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "keep-me\n" {
		t.Fatalf("target file modified through stdout symbolic link: %q", string(data))
	}
	if err := os.Remove(outLink); err != nil {
		t.Fatal(err)
	}

	errLink := filepath.Join(dir, "backup_stderr.log")
	if err := os.Symlink(target, errLink); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStreamOutputs(dir, "backup", nil, nil, nil); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("expected symbolic link rejection for stderr log, got %v", err)
	}
	data, err = os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "keep-me\n" {
		t.Fatalf("target file modified through stderr symbolic link: %q", string(data))
	}

	// Pre-created readerless FIFOs must fail immediately without hanging.
	outFIFO := filepath.Join(dir, "fifo_stdout.log")
	if out, err := exec.Command("mkfifo", outFIFO).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo stdout failed: %v (%s)", err, string(out))
	}
	start := time.Now()
	_, err = NewStreamOutputs(dir, "fifo", nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected non-regular file rejection for stdout FIFO, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("NewStreamOutputs hung on stdout FIFO for %v", elapsed)
	}

	errFIFO := filepath.Join(dir, "fifo2_stderr.log")
	if out, err := exec.Command("mkfifo", errFIFO).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo stderr failed: %v (%s)", err, string(out))
	}
	start = time.Now()
	_, err = NewStreamOutputs(dir, "fifo2", nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected non-regular file rejection for stderr FIFO, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("NewStreamOutputs hung on stderr FIFO for %v", elapsed)
	}
}
