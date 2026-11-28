package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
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
			name:      "malformed base entries ignored",
			base:      []string{"=C:=C:\\tmp", "NOEQUALS", "OK=1"},
			unset:     []string{""},
			overrides: map[string]string{"": "ignored"},
			goos:      "windows",
			want:      []string{"OK=1"},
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

func TestExecRunnerSignalCancellationAndWaitDelay(t *testing.T) {
	if runtime.GOOS == "windows" {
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
		var out bytes.Buffer
		start := time.Now()
		code, err := r.Run(context.Background(), CommandSpec{
			Name:   "/bin/sh",
			Args:   []string{"-c", "sleep 10 & printf ready; exit 0"},
			Stdout: &out,
		})
		elapsed := time.Since(start)
		if err == nil || code <= 0 {
			t.Fatalf("expected WaitDelay error and positive code, got code=%d err=%v", code, err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("Run hung past WaitDelay: %v", elapsed)
		}
		if !strings.Contains(out.String(), "ready") {
			t.Fatalf("expected partial stdout before WaitDelay, got %q", out.String())
		}
	})

	t.Run("WaitDelay kills process ignoring SIGTERM", func(t *testing.T) {
		r := ExecRunner{WaitDelay: 150 * time.Millisecond}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		start := time.Now()
		code, err := r.Run(ctx, CommandSpec{
			Name: "/bin/sh",
			Args: []string{"-c", `trap "" TERM; while true; do sleep 1; done`},
		})
		elapsed := time.Since(start)
		if err == nil || code <= 0 {
			t.Fatalf("expected forced termination error and positive code, got code=%d err=%v", code, err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("Run hung past WaitDelay on SIGTERM-ignoring process: %v", elapsed)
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
			_, _ = sw.Write([]byte("x\n"))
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

func TestNewStreamOutputsValidation(t *testing.T) {
	dir := t.TempDir()
	if _, err := NewStreamOutputs("", "backup", nil, nil, nil); err == nil {
		t.Fatal("expected error for empty logDir")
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
			_, _ = so.Stdout.Write([]byte("out-line\n"))
		}()
		go func() {
			defer wg.Done()
			_, _ = so.Stderr.Write([]byte("err-line\n"))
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
		t.Fatalf("expected 10 stdout lines, got %q", string(outData))
	}
	if strings.Count(string(errData), "err-line\n") != 10 {
		t.Fatalf("expected 10 stderr lines, got %q", string(errData))
	}
	if strings.Count(shipper.writers["backup:stdout"].buf.String(), "out-line\n") != 10 {
		t.Fatalf("expected 10 shipped stdout lines, got %q", shipper.writers["backup:stdout"].buf.String())
	}
}

func TestNewStreamOutputsRejectsSymlinkLogs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("O_NOFOLLOW symbolic link test is Unix-specific")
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
		t.Fatalf("target file modified through stdout symlink: %q", string(data))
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
		t.Fatalf("target file modified through stderr symlink: %q", string(data))
	}
}
