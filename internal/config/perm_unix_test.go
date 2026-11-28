//go:build unix

package config

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestCheckOwnerRootEnforcement(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "secret")
	if err := os.WriteFile(f, []byte("val\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(f)
	if err != nil {
		t.Fatal(err)
	}

	if err := checkOwner(info, 1000, "secret file", f); err != nil {
		t.Fatalf("non-root euid must skip root owner check, got %v", err)
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("expected *syscall.Stat_t on unix")
	}
	if stat.Uid != 0 {
		err := checkOwner(info, 0, "secret file", f)
		if err == nil || !strings.Contains(err.Error(), "must be owned by root") {
			t.Fatalf("expected root ownership error when euid is 0, got %v", err)
		}
	}
}

func TestOpenRegularNoFollowRejectsFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe.toml")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	if err := CheckSecretFilePerm(fifo); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected non-regular file rejection for FIFO, got %v", err)
	}
	if err := CheckDropInFilePerm(fifo); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected non-regular file rejection for drop-in FIFO, got %v", err)
	}
}
