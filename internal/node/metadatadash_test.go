package node

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var processSeriesName = regexp.MustCompile(`\b(?:process|go)_[a-z_]+`)

// TestMetadataStoreDashboardDrawsProcessCPU fails when the Metadata Store
// dashboard loses its per-process CPU panel or starts charting host CPU.
func TestMetadataStoreDashboardDrawsProcessCPU(t *testing.T) {
	t.Parallel()
	d := readDashboard(t, "70-metadata-store.json")
	cpu := regexp.MustCompile(`rate\(process_cpu_seconds_total\{[^}]*\}\[\$__rate_interval\]\)`)
	found := false
	walkPanels(d.Panels, func(p grafanaPanel) {
		for _, target := range p.Targets {
			expr := target.Expr
			if strings.Contains(expr, "node_cpu_seconds_total") {
				t.Errorf("panel %q charts host CPU: %s", p.Title, expr)
			}
			if !cpu.MatchString(expr) {
				continue
			}
			found = true
			if !strings.Contains(expr, `job="dittofs"`) {
				t.Errorf("panel %q: process CPU query lacks job=\"dittofs\": %s", p.Title, expr)
			}
		}
	})
	if !found {
		t.Error("70-metadata-store.json has no rate(process_cpu_seconds_total{...}[$__rate_interval]) query")
	}
}

// TestDashboardProcessSeriesAreDittofsOnly fails when a dashboard selects
// process_* or go_* series exported by every process (node-exporter, the
// metrics agent) without restricting it to the DittoFS job.
func TestDashboardProcessSeriesAreDittofsOnly(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob(filepath.Join(dashboardDir, "*.json"))
	if err != nil {
		t.Fatalf("list dashboards: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("no dashboards found")
	}
	checked := 0
	for _, file := range files {
		name := filepath.Base(file)
		d := readDashboard(t, name)
		walkPanels(d.Panels, func(p grafanaPanel) {
			for _, target := range p.Targets {
				for _, loc := range processSeriesName.FindAllStringIndex(target.Expr, -1) {
					rest := target.Expr[loc[1]:]
					if !strings.HasPrefix(rest, "{") {
						t.Errorf("%s: panel %q selects %s without a selector: %s", name, p.Title, target.Expr[loc[0]:loc[1]], target.Expr)
						checked++
						continue
					}
					end := strings.IndexByte(rest, '}')
					if end < 0 || !strings.Contains(rest[:end], `job="dittofs"`) {
						t.Errorf("%s: panel %q selects %s without job=\"dittofs\": %s", name, p.Title, target.Expr[loc[0]:loc[1]], target.Expr)
					}
					checked++
				}
			}
		})
	}
	if checked == 0 {
		t.Error("no process_* or go_* selectors found; the check would be vacuous")
	}
}

// TestMetadataStoreDashboardJoinsInstancesPerProcess fails unless the
// Instances drawn table builds a per-process join key carrying the node
// identity labels and keeps those columns in its output.
func TestMetadataStoreDashboardJoinsInstancesPerProcess(t *testing.T) {
	t.Parallel()
	d := readDashboard(t, "70-metadata-store.json")
	var panel *grafanaPanel
	walkPanels(d.Panels, func(p grafanaPanel) {
		if p.Title == "Instances drawn" {
			cp := p
			panel = &cp
		}
	})
	if panel == nil {
		t.Fatal("70-metadata-store.json has no \"Instances drawn\" panel")
	}

	var byField string
	var includePattern string
	for _, tr := range panel.Transformations {
		switch tr.ID {
		case "joinByField":
			var opts struct {
				ByField string `json:"byField"`
			}
			if err := json.Unmarshal(tr.Options, &opts); err != nil {
				t.Fatalf("parse joinByField options: %v", err)
			}
			byField = opts.ByField
		case "filterFieldsByName":
			var opts struct {
				Include struct {
					Pattern string `json:"pattern"`
				} `json:"include"`
			}
			if err := json.Unmarshal(tr.Options, &opts); err != nil {
				t.Fatalf("parse filterFieldsByName options: %v", err)
			}
			includePattern = opts.Include.Pattern
		}
	}
	if byField == "" {
		t.Fatal("Instances drawn has no joinByField transformation")
	}
	if byField == "instance" {
		t.Fatalf("Instances drawn joins on %q alone; it must identify one process", byField)
	}
	if includePattern == "" {
		t.Fatal("Instances drawn has no filterFieldsByName transformation")
	}
	re, err := regexp.Compile(includePattern)
	if err != nil {
		t.Fatalf("filterFieldsByName pattern %q does not compile: %v", includePattern, err)
	}
	for _, field := range []string{"instance", "run", "cell", "pid", "version", "commit", "Value #B"} {
		if !re.MatchString(field) {
			t.Errorf("filterFieldsByName pattern %q drops column %q", includePattern, field)
		}
	}

	if len(panel.Targets) < 2 {
		t.Fatalf("Instances drawn has %d targets, want 2", len(panel.Targets))
	}
	keyJoin := regexp.MustCompile(`label_join\([^)]*"` + regexp.QuoteMeta(byField) + `"[^)]*"instance", "run", "cell", "pid"`)
	for _, target := range panel.Targets {
		if !keyJoin.MatchString(target.Expr) {
			t.Errorf("Instances drawn target %s does not label_join onto %q with instance/run/cell/pid: %s", target.RefID, byField, target.Expr)
		}
	}
}
