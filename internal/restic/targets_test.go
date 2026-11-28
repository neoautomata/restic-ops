package restic

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestTargetIssueError(t *testing.T) {
	issue := TargetIssue{Target: "/missing", Reason: "does not exist"}
	if got, want := issue.Error(), `target "/missing": does not exist`; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestInspectTargets(t *testing.T) {
	dir := t.TempDir()

	nonEmptyDir := filepath.Join(dir, "data")
	if err := os.MkdirAll(nonEmptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nonEmptyFile := filepath.Join(nonEmptyDir, "file.txt")
	if err := os.WriteFile(nonEmptyFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	emptyDir := filepath.Join(dir, "empty_dir")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}

	emptyFile := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(emptyFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	bracketDir := filepath.Join(dir, "[2025] Trip")
	if err := os.MkdirAll(bracketDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bracketDir, "photo.jpg"), []byte("img"), 0o644); err != nil {
		t.Fatal(err)
	}

	trailingSpaceFile := filepath.Join(dir, "trailing ")
	if err := os.WriteFile(trailingSpaceFile, []byte("spaced"), 0o644); err != nil {
		t.Fatal(err)
	}

	symlinkFile := filepath.Join(dir, "link_to_file")
	if err := os.Symlink(nonEmptyFile, symlinkFile); err != nil {
		t.Fatal(err)
	}

	brokenSymlink := filepath.Join(dir, "[broken]_link")
	if err := os.Symlink(filepath.Join(dir, "missing_target"), brokenSymlink); err != nil {
		t.Fatal(err)
	}

	globDirA := filepath.Join(dir, "glob_a")
	globDirB := filepath.Join(dir, "glob_b")
	for _, g := range []string{globDirA, globDirB} {
		if err := os.MkdirAll(g, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(g, "item"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	missingPath := filepath.Join(dir, "does_not_exist")
	unmatchedGlob := filepath.Join(dir, "nope_*")
	invalidGlob := filepath.Join(dir, "bad[glob")

	valid, issues := InspectTargets([]string{
		"",
		"   ",
		nonEmptyDir,
		nonEmptyDir + string(filepath.Separator), // duplicate after Clean
		"  " + nonEmptyFile + "  ",               // trimmed literal
		emptyDir,
		emptyFile,
		bracketDir,
		trailingSpaceFile,
		symlinkFile,
		brokenSymlink,
		filepath.Join(dir, "glob_*"),
		missingPath,
		unmatchedGlob,
		invalidGlob,
	})

	wantValid := []string{
		nonEmptyDir,
		nonEmptyFile,
		emptyDir,
		emptyFile,
		bracketDir,
		trailingSpaceFile,
		symlinkFile,
		globDirA,
		globDirB,
	}
	if !reflect.DeepEqual(valid, wantValid) {
		t.Fatalf("valid got %v\nwant %v", valid, wantValid)
	}

	issueByTarget := make(map[string][]string)
	for _, iss := range issues {
		issueByTarget[iss.Target] = append(issueByTarget[iss.Target], iss.Reason)
	}

	if got := issueByTarget[""]; len(got) != 1 || got[0] != "target path is empty" {
		t.Fatalf("expected empty target issue, got %v", got)
	}
	if got := issueByTarget["   "]; len(got) != 1 || got[0] != "target path is empty" {
		t.Fatalf("expected whitespace target issue, got %v", got)
	}
	if got := issueByTarget[emptyDir]; len(got) != 1 || got[0] != "directory is empty" {
		t.Fatalf("expected empty dir issue, got %v", got)
	}
	if got := issueByTarget[emptyFile]; len(got) != 1 || got[0] != "file is empty" {
		t.Fatalf("expected empty file issue, got %v", got)
	}
	if got := issueByTarget[brokenSymlink]; len(got) != 1 || got[0] != "does not exist" {
		t.Fatalf("expected broken symlink does not exist issue, got %v", got)
	}
	if got := issueByTarget[missingPath]; len(got) != 1 || got[0] != "does not exist" {
		t.Fatalf("expected missing path issue, got %v", got)
	}
	if got := issueByTarget[unmatchedGlob]; len(got) != 1 || got[0] != "glob matched no paths" {
		t.Fatalf("expected unmatched glob issue, got %v", got)
	}
	if got := issueByTarget[invalidGlob]; len(got) != 1 || !strings.HasPrefix(got[0], "invalid glob:") {
		t.Fatalf("expected invalid glob issue, got %v", got)
	}
	if len(issues) != 8 {
		t.Fatalf("expected 8 issues total, got %d: %+v", len(issues), issues)
	}
}

func TestIsDirEmpty(t *testing.T) {
	dir := t.TempDir()

	emptyDir := filepath.Join(dir, "empty")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	empty, err := isDirEmpty(emptyDir)
	if err != nil || !empty {
		t.Fatalf("expected empty=true, err=nil; got empty=%v err=%v", empty, err)
	}

	nonEmptyDir := filepath.Join(dir, "nonempty")
	if err := os.MkdirAll(nonEmptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nonEmptyDir, "a"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	empty, err = isDirEmpty(nonEmptyDir)
	if err != nil || empty {
		t.Fatalf("expected empty=false, err=nil; got empty=%v err=%v", empty, err)
	}

	_, err = isDirEmpty(filepath.Join(dir, "missing"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist, got %v", err)
	}
}
