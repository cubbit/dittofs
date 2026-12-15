package node

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var (
	processSeriesName = regexp.MustCompile(`\b(?:process|go)_[a-zA-Z0-9_:]+`)
	processCPURate    = regexp.MustCompile(`rate\(process_cpu_seconds_total\{[^}]*\}\[\$__rate_interval\]\)`)
)

// TestMetadataStoreDashboardDrawsProcessCPU fails when the Metadata Store
// dashboard loses its per-process CPU panel or starts charting host CPU.
func TestMetadataStoreDashboardDrawsProcessCPU(t *testing.T) {
	t.Parallel()
	d := readDashboard(t, "70-metadata-store.json")
	found := false
	walkPanels(d.Panels, func(p grafanaPanel) {
		for _, target := range p.Targets {
			expr := target.Expr
			if strings.Contains(expr, "node_cpu_seconds_total") {
				t.Errorf("panel %q charts host CPU: %s", p.Title, expr)
			}
			if !processCPURate.MatchString(expr) {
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
	check := func(where, expr string) {
		for _, loc := range processSeriesName.FindAllStringIndex(expr, -1) {
			checked++
			rest := expr[loc[1]:]
			if !strings.HasPrefix(rest, "{") {
				t.Errorf("%s selects %s without a selector: %s", where, expr[loc[0]:loc[1]], expr)
				continue
			}
			end := strings.IndexByte(rest, '}')
			if end < 0 || !strings.Contains(rest[:end], `job="dittofs"`) {
				t.Errorf("%s selects %s without job=\"dittofs\": %s", where, expr[loc[0]:loc[1]], expr)
			}
		}
	}
	for _, file := range files {
		name := filepath.Base(file)
		d := readDashboard(t, name)
		walkPanels(d.Panels, func(p grafanaPanel) {
			for _, target := range p.Targets {
				check(name+" panel "+p.Title, target.Expr)
			}
		})
		for i, v := range d.Templating.List {
			check(name+" variable "+strconv.Itoa(i), templatingQuery(v.Query))
		}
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
		t.Fatalf("Instances drawn has %d targets, want at least 2", len(panel.Targets))
	}
	agg := regexp.MustCompile(`by \(([^)]*)\)`)
	var keyArgs string
	for _, target := range panel.Targets {
		args, ok := labelJoinArgs(target.Expr)
		if !ok {
			t.Errorf("Instances drawn target %s has no label_join call: %s", target.RefID, target.Expr)
			continue
		}
		if len(args) != 7 || args[1] != `"`+byField+`"` ||
			args[3] != `"instance"` || args[4] != `"run"` || args[5] != `"cell"` || args[6] != `"pid"` {
			t.Errorf("Instances drawn target %s label_join args = %q, want destination %q over instance/run/cell/pid", target.RefID, args[1:], byField)
		}
		if keyArgs == "" {
			keyArgs = strings.Join(args[1:], ",")
		} else if strings.Join(args[1:], ",") != keyArgs {
			t.Errorf("Instances drawn target %s label_join key differs from the other target: %q != %q", target.RefID, strings.Join(args[1:], ","), keyArgs)
		}
		// The aggregation must keep the join key; without it the joined
		// frame has no field for joinByField to match on.
		m := agg.FindStringSubmatch(target.Expr)
		if m == nil || !containsWord(m[1], byField) {
			t.Errorf("Instances drawn target %s aggregates away join key %q: %s", target.RefID, byField, target.Expr)
			continue
		}
		// The build-info target carries the identity columns the table shows.
		if strings.Contains(target.Expr, "dittofs_build_info") {
			for _, label := range []string{"instance", "run", "cell", "pid", "version", "commit"} {
				if !containsWord(m[1], label) {
					t.Errorf("Instances drawn target %s aggregation drops column %q: %s", target.RefID, label, target.Expr)
				}
			}
		}
	}
}

// labelJoinArgs returns the top-level comma-separated arguments of the
// expression's first label_join(...) call, with surrounding whitespace
// trimmed. It fails when there is no call or its parentheses do not close.
func labelJoinArgs(expr string) ([]string, bool) {
	start := strings.Index(expr, "label_join(")
	if start < 0 {
		return nil, false
	}
	i := start + len("label_join(")
	depth, braces, brackets := 1, 0, 0
	var args []string
	argStart := i
	var quote byte
	for ; i < len(expr); i++ {
		c := expr[i]
		if quote != 0 {
			if c == '\\' {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				args = append(args, strings.TrimSpace(expr[argStart:i]))
				return args, true
			}
		case '{':
			braces++
		case '}':
			braces--
		case '[':
			brackets++
		case ']':
			brackets--
		case ',':
			if depth == 1 && braces == 0 && brackets == 0 {
				args = append(args, strings.TrimSpace(expr[argStart:i]))
				argStart = i + 1
			}
		}
	}
	return nil, false
}

func containsWord(list, word string) bool {
	for _, item := range strings.Split(list, ",") {
		if strings.TrimSpace(item) == word {
			return true
		}
	}
	return false
}
