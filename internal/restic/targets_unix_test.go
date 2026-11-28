//go:build unix

package restic

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestInspectTargetsNonRegularFiles(t *testing.T) {
	dir := t.TempDir()

	fifoPath := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo failed: %v", err)
	}

	sockPath := filepath.Join(dir, "sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix socket failed: %v", err)
	}
	defer func() { _ = ln.Close() }()

	validFile := filepath.Join(dir, "regular.txt")
	if err := os.WriteFile(validFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	valid, issues := InspectTargets([]string{fifoPath, sockPath, validFile})
	if len(valid) != 1 || valid[0] != validFile {
		t.Fatalf("expected only regular file in validTargets, got %v", valid)
	}
	if len(issues) != 2 {
		t.Fatalf("expected 2 issues for fifo and socket, got %+v", issues)
	}
	for _, iss := range issues {
		if iss.Reason != "not a regular file or directory" {
			t.Fatalf("unexpected issue reason for %q: %q", iss.Target, iss.Reason)
		}
	}
}

func TestInspectTargetsUnreadableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores chmod 0000 read checks")
	}
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	valid, issues := InspectTargets([]string{locked})
	if len(valid) != 0 {
		t.Fatalf("expected no valid targets for unreadable dir, got %v", valid)
	}
	if len(issues) != 1 || !strings.HasPrefix(issues[0].Reason, "cannot read directory:") {
		t.Fatalf("expected cannot read directory issue, got %+v", issues)
	}
}

func TestInspectTargetsSymlinkLoop(t *testing.T) {
	dir := t.TempDir()
	loopA := filepath.Join(dir, "loop_a")
	loopB := filepath.Join(dir, "loop_b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatal(err)
	}

	valid, issues := InspectTargets([]string{loopA})
	if len(valid) != 0 {
		t.Fatalf("expected no valid targets for symlink loop, got %v", valid)
	}
	if len(issues) != 1 || !strings.HasPrefix(issues[0].Reason, "cannot access:") {
		t.Fatalf("expected cannot access issue for symlink loop, got %+v", issues)
	}
}
