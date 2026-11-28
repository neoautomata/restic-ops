package examples_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/neoautomata/restic-ops/examples"
)

func TestTemplateNames(t *testing.T) {
	names := examples.TemplateNames()
	want := []string{"client", "proxmox", "server", "services", "windows"}
	if !slices.Equal(names, want) {
		t.Fatalf("TemplateNames() = %v, want %v", names, want)
	}
}

func TestTemplate(t *testing.T) {
	for _, name := range examples.TemplateNames() {
		t.Run(name, func(t *testing.T) {
			data, err := examples.Template(name)
			if err != nil {
				t.Fatalf("Template(%q) returned error: %v", name, err)
			}
			if len(data) == 0 {
				t.Fatalf("Template(%q) returned empty content", name)
			}
			if !strings.Contains(string(data), "[repository]") {
				t.Fatalf("Template(%q) does not contain [repository] section", name)
			}
		})
	}

	t.Run("unknown template returns error", func(t *testing.T) {
		_, err := examples.Template("nonexistent")
		if err == nil {
			t.Fatal("expected error for unknown template, got nil")
		}
		if !strings.Contains(err.Error(), "unknown template") {
			t.Fatalf("expected unknown template error, got %v", err)
		}
	})
}
