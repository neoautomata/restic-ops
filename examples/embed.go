package examples

import (
	"embed"
	"fmt"
	"sort"
	"strings"
)

//go:embed client.toml windows.toml proxmox.toml services-host.toml backup-server.toml
var templateFS embed.FS

var templateFiles = map[string]string{
	"client":   "client.toml",
	"windows":  "windows.toml",
	"proxmox":  "proxmox.toml",
	"services": "services-host.toml",
	"server":   "backup-server.toml",
}

// TemplateNames returns all supported starter template names in sorted order.
func TemplateNames() []string {
	names := make([]string, 0, len(templateFiles))
	for k := range templateFiles {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// Template returns the embedded TOML starter configuration for name.
func Template(name string) ([]byte, error) {
	file, ok := templateFiles[name]
	if !ok {
		return nil, fmt.Errorf("unknown template %q (available: %s)", name, strings.Join(TemplateNames(), ", "))
	}
	return templateFS.ReadFile(file)
}
