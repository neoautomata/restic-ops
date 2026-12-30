package examples_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type grafanaDashboard struct {
	Title   string         `json:"title"`
	UID     string         `json:"uid"`
	Version int            `json:"version"`
	Panels  []grafanaPanel `json:"panels"`
}

type grafanaPanel struct {
	ID              int                     `json:"id"`
	Title           string                  `json:"title"`
	Type            string                  `json:"type"`
	GridPos         grafanaGridPos          `json:"gridPos"`
	Targets         []grafanaTarget         `json:"targets"`
	Transformations []grafanaTransformation `json:"transformations"`
	FieldConfig     grafanaFieldConfig      `json:"fieldConfig"`
}

type grafanaGridPos struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

type grafanaTarget struct {
	RefID   string `json:"refId"`
	Expr    string `json:"expr"`
	Format  string `json:"format"`
	Instant bool   `json:"instant"`
}

type grafanaTransformation struct {
	ID      string         `json:"id"`
	Options map[string]any `json:"options"`
}

type grafanaFieldConfig struct {
	Defaults struct {
		Custom struct {
			MinWidth int `json:"minWidth"`
		} `json:"custom"`
	} `json:"defaults"`
}

func loadGrafanaDashboard(t *testing.T) grafanaDashboard {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("grafana", "restic-ops-dashboard.json"))
	if err != nil {
		t.Fatalf("read dashboard JSON: %v", err)
	}
	var dash grafanaDashboard
	if err := json.Unmarshal(raw, &dash); err != nil {
		t.Fatalf("unmarshal dashboard JSON: %v", err)
	}
	return dash
}

func TestGrafanaDashboardLayoutAndQueries(t *testing.T) {
	dash := loadGrafanaDashboard(t)
	if len(dash.Panels) == 0 {
		t.Fatal("dashboard must define at least one panel")
	}

	seenIDs := make(map[int]string, len(dash.Panels))
	for i, p := range dash.Panels {
		if p.ID <= 0 {
			t.Errorf("panel %q has non-positive id %d", p.Title, p.ID)
		}
		if prev, exists := seenIDs[p.ID]; exists {
			t.Errorf("duplicate panel id %d used by %q and %q", p.ID, prev, p.Title)
		}
		seenIDs[p.ID] = p.Title

		g := p.GridPos
		if g.X < 0 || g.Y < 0 || g.W <= 0 || g.H <= 0 || g.X+g.W > 24 {
			t.Errorf("panel %q (id=%d) has out-of-bounds gridPos %+v", p.Title, p.ID, g)
		}

		for j := i + 1; j < len(dash.Panels); j++ {
			other := dash.Panels[j]
			if rectsOverlap(g, other.GridPos) {
				t.Errorf("panel %q (%+v) overlaps panel %q (%+v)", p.Title, g, other.Title, other.GridPos)
			}
		}

		for _, target := range p.Targets {
			if strings.TrimSpace(target.Expr) == "" {
				t.Errorf("panel %q target %s has empty expr", p.Title, target.RefID)
			}
			if !hasBalancedParens(target.Expr) {
				t.Errorf("panel %q target %s has unbalanced parentheses: %s", p.Title, target.RefID, target.Expr)
			}
		}

		if p.Type == "table" {
			minW := p.FieldConfig.Defaults.Custom.MinWidth
			if minW <= 0 || minW > 100 {
				t.Errorf("table panel %q must set compact custom.minWidth in (0, 100], got %d", p.Title, minW)
			}
			if len(p.Targets) > 1 {
				for _, target := range p.Targets {
					if !strings.Contains(target.Expr, "max by (") && !strings.Contains(target.Expr, "max without (") {
						t.Errorf("multi-target table panel %q target %s must aggregate to strip __name__/job before merge: %s", p.Title, target.RefID, target.Expr)
					}
				}
			}
		}
	}
}

func TestGrafanaDashboardDeduplicatesVersionsAndToolUpdates(t *testing.T) {
	dash := loadGrafanaDashboard(t)

	panelsByTitle := make(map[string]grafanaPanel, len(dash.Panels))
	for _, p := range dash.Panels {
		panelsByTitle[p.Title] = p
	}

	versions, ok := panelsByTitle["Active Versions per Host"]
	if !ok {
		t.Fatal("missing Active Versions per Host panel")
	}
	if versions.GridPos.W != 24 {
		t.Errorf("Active Versions per Host width = %d, want 24", versions.GridPos.W)
	}
	if len(versions.Targets) != 2 {
		t.Fatalf("Active Versions per Host target count = %d, want 2", len(versions.Targets))
	}
	for _, target := range versions.Targets {
		if !strings.Contains(target.Expr, "tlast_over_time(") {
			t.Errorf("Active Versions per Host target %s must use tlast_over_time to keep only the latest version: %s", target.RefID, target.Expr)
		}
		if !strings.Contains(target.Expr, "max without (version)") {
			t.Errorf("Active Versions per Host target %s must drop raw version label for single-row merge: %s", target.RefID, target.Expr)
		}
	}

	toolUpdates, ok := panelsByTitle["Managed Tool Update Status"]
	if !ok {
		t.Fatal("missing Managed Tool Update Status panel")
	}
	if len(toolUpdates.Targets) != 1 || !strings.Contains(toolUpdates.Targets[0].Expr, "tlast_over_time(") {
		t.Errorf("Managed Tool Update Status must deduplicate to latest status per host and tool using tlast_over_time")
	}

	if _, ok := panelsByTitle["Hook Status"]; !ok {
		t.Fatal("missing dedicated Hook Status panel")
	}
}

func rectsOverlap(a, b grafanaGridPos) bool {
	return a.X < b.X+b.W && a.X+a.W > b.X && a.Y < b.Y+b.H && a.Y+a.H > b.Y
}

func hasBalancedParens(expr string) bool {
	depth := 0
	inQuote := false
	escaped := false
	for _, r := range expr {
		if escaped {
			escaped = false
			continue
		}
		if r == '\\' && inQuote {
			escaped = true
			continue
		}
		if r == '"' {
			inQuote = !inQuote
			continue
		}
		if inQuote {
			continue
		}
		switch r {
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return depth == 0 && !inQuote
}
