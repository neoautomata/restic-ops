//go:build unix

package restic

import (
	"net"
	"os"
	"path/filepath"
	"reflect"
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
	defer func() {
		// Ignore close errors during test teardown.
		_ = ln.Close()
	}()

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
		// Skip as root because root bypasses chmod 0000 read restrictions.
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
	t.Cleanup(func() {
		// Restore mode so t.TempDir can remove the directory.
		_ = os.Chmod(locked, 0o755)
	})

	valid, issues := InspectTargets([]string{locked})
	if len(valid) != 0 {
		t.Fatalf("expected no valid targets for unreadable dir, got %v", valid)
	}
	if len(issues) != 1 || !strings.HasPrefix(issues[0].Reason, "cannot read directory:") {
		t.Fatalf("expected cannot read directory issue, got %+v", issues)
	}
}

func TestInspectTargetsUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		// Skip as root because root bypasses chmod 0000 read restrictions.
		t.Skip("root ignores chmod 0000 read checks")
	}
	dir := t.TempDir()

	unreadableFile := filepath.Join(dir, "secret.dat")
	if err := os.WriteFile(unreadableFile, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unreadableFile, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Restore mode so t.TempDir can remove the file.
		_ = os.Chmod(unreadableFile, 0o600)
	})

	unreadableEmpty := filepath.Join(dir, "empty_secret.dat")
	if err := os.WriteFile(unreadableEmpty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unreadableEmpty, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Restore mode so t.TempDir can remove the file.
		_ = os.Chmod(unreadableEmpty, 0o600)
	})

	readableFile := filepath.Join(dir, "readable.txt")
	if err := os.WriteFile(readableFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	valid, issues := InspectTargets([]string{unreadableFile, unreadableEmpty, readableFile})
	if !reflect.DeepEqual(valid, []string{readableFile}) {
		t.Fatalf("valid got %v want [%s]", valid, readableFile)
	}
	if len(issues) != 2 {
		t.Fatalf("expected 2 issues for unreadable files, got %+v", issues)
	}
	for i, wantTarget := range []string{unreadableFile, unreadableEmpty} {
		if issues[i].Target != wantTarget || !strings.HasPrefix(issues[i].Reason, "cannot read file:") {
			t.Fatalf("issue[%d] got %+v want target %q with cannot read file reason", i, issues[i], wantTarget)
		}
	}
}

func TestInspectTargetsGlobWithBrokenSymlinkAndUnreadableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		// Skip as root because root bypasses chmod 0000 read restrictions.
		t.Skip("root ignores chmod 0000 read checks")
	}
	dir := t.TempDir()

	goodFile := filepath.Join(dir, "item_a_good.txt")
	if err := os.WriteFile(goodFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	brokenLink := filepath.Join(dir, "item_b_broken")
	if err := os.Symlink(filepath.Join(dir, "missing"), brokenLink); err != nil {
		t.Fatal(err)
	}
	lockedDir := filepath.Join(dir, "item_c_locked")
	if err := os.MkdirAll(lockedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lockedDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Restore mode so t.TempDir can remove the directory.
		_ = os.Chmod(lockedDir, 0o755)
	})

	valid, issues := InspectTargets([]string{filepath.Join(dir, "item_*")})
	if !reflect.DeepEqual(valid, []string{goodFile}) {
		t.Fatalf("valid got %v want [%s]", valid, goodFile)
	}
	if len(issues) != 2 {
		t.Fatalf("expected 2 issues, got %+v", issues)
	}
	if issues[0].Target != brokenLink || issues[0].Reason != "does not exist" {
		t.Fatalf("issue[0] got %+v want broken symlink does not exist", issues[0])
	}
	if issues[1].Target != lockedDir || !strings.HasPrefix(issues[1].Reason, "cannot read directory:") {
		t.Fatalf("issue[1] got %+v want unreadable dir issue", issues[1])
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

func TestInspectTargetsBrokenSymlinkWithGlobMetaAndTrailingSlash(t *testing.T) {
	dir := t.TempDir()
	brokenLink := filepath.Join(dir, "[broken]_link")
	if err := os.Symlink(filepath.Join(dir, "missing_target"), brokenLink); err != nil {
		t.Fatal(err)
	}

	valid, issues := InspectTargets([]string{brokenLink + "/"})
	if len(valid) != 0 {
		t.Fatalf("expected no valid targets for broken symlink with trailing slash, got %v", valid)
	}
	if len(issues) != 1 || issues[0].Target != brokenLink || issues[0].Reason != "does not exist" {
		t.Fatalf("expected does not exist issue for %q, got %+v", brokenLink, issues)
	}
}
