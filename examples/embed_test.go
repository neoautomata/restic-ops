package examples_test

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/neoautomata/restic-ops/examples"
)

func TestTemplateNamesMatchExampleFiles(t *testing.T) {
	names := examples.TemplateNames()
	want := []string{"client", "proxmox", "server", "services", "windows"}
	if !slices.Equal(names, want) {
		t.Fatalf("TemplateNames() = %v, want %v", names, want)
	}

	diskFiles, err := filepath.Glob("*.toml")
	if err != nil {
		t.Fatalf("glob *.toml: %v", err)
	}
	if len(diskFiles) != len(names) {
		t.Fatalf("top-level *.toml count = %d (%v), TemplateNames() count = %d (%v)", len(diskFiles), diskFiles, len(names), names)
	}

	fileByName := map[string]string{
		"client":   "client.toml",
		"proxmox":  "proxmox.toml",
		"server":   "backup-server.toml",
		"services": "services-host.toml",
		"windows":  "windows.toml",
	}
	for _, name := range names {
		file, ok := fileByName[name]
		if !ok {
			t.Fatalf("template %q is missing expected file mapping", name)
		}
		if !slices.Contains(diskFiles, file) {
			t.Fatalf("expected file %q in %v", file, diskFiles)
		}
		wantBytes, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %q: %v", file, err)
		}
		gotBytes, err := examples.Template(name)
		if err != nil {
			t.Fatalf("Template(%q) returned error: %v", name, err)
		}
		if !bytes.Equal(gotBytes, wantBytes) {
			t.Fatalf("Template(%q) bytes differ from %q on disk", name, file)
		}
	}
}

func TestUnknownTemplateListsValidNames(t *testing.T) {
	_, err := examples.Template("nonexistent")
	if err == nil {
		t.Fatal("expected error for unknown template, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "unknown template") {
		t.Fatalf("expected unknown template error, got %q", msg)
	}
	for _, name := range examples.TemplateNames() {
		if !strings.Contains(msg, name) {
			t.Errorf("unknown template error %q must list valid name %q", msg, name)
		}
	}
}
