package node

import (
	"regexp"
	"strings"
	"testing"
)

const protocolPickerQuery = `label_values(dittofs_adapter_requests_in_flight{instance=~"$instance",pid=~"$node"}, protocol)`

// TestDashboardProtocolPicker guards that each dashboard with a protocol
// selector lists every adapter protocol and its All includes them.
func TestDashboardProtocolPicker(t *testing.T) {
	t.Parallel()
	for _, file := range []string{"05-server-overview.json", "80-vfs-nfs.json"} {
		t.Run(file, func(t *testing.T) {
			t.Parallel()
			assertProtocolPicker(t, file, readDashboard(t, file))
		})
	}
}

func assertProtocolPicker(t *testing.T, file string, d grafanaDashboard) {
	t.Helper()
	var found bool
	for _, v := range d.Templating.List {
		if v.Name != "protocol" {
			continue
		}
		found = true
		query := templatingQuery(v.Query)
		if query != protocolPickerQuery {
			t.Errorf("%s: protocol variable query = %q, want %q", file, query, protocolPickerQuery)
		}
		matchesAllProtocols(t, file, v.Regex)
		if v.AllValue != ".*" {
			t.Errorf("%s: allValue = %q, want %q", file, v.AllValue, ".*")
		}
	}
	if !found {
		t.Fatalf(`%s has no "protocol" template variable`, file)
	}
}

var dashboardSelector = regexp.MustCompile(`dittofs_[a-z0-9_]+(?:\{[^}]*\})?`)

// TestServerOverviewProtocolScope guards that the server overview's
// protocol-filtered panels filter every series selector (except build_info
// zero-fill arms) on the protocol picker.
func TestServerOverviewProtocolScope(t *testing.T) {
	t.Parallel()
	const file = "05-server-overview.json"
	d := readDashboard(t, file)

	want := map[string]bool{
		"Requests/s":                                false,
		"Service error ratio":                       false,
		"Established connections":                   false,
		"Service latency by protocol (p50/p90/p99)": false,
		"Service error ratio by protocol":           false,
		"Unmapped errors and handler panics":        false,
	}
	walkPanels(d.Panels, func(p grafanaPanel) {
		filtersProtocol := false
		for _, target := range p.Targets {
			if strings.Contains(target.Expr, `protocol=~"$protocol"`) {
				filtersProtocol = true
				break
			}
		}
		if !filtersProtocol {
			return
		}
		if _, ok := want[p.Title]; !ok {
			t.Errorf("%s: panel %q filters on $protocol but is not in the expected set", file, p.Title)
			return
		}
		want[p.Title] = true
		for _, target := range p.Targets {
			for _, selector := range dashboardSelector.FindAllString(target.Expr, -1) {
				if strings.Contains(selector, "dittofs_build_info") {
					continue
				}
				if !strings.Contains(selector, `protocol=~"$protocol"`) {
					t.Errorf("%s: panel %q selector does not filter on $protocol: %s", file, p.Title, selector)
				}
			}
		}
	})
	for title, seen := range want {
		if !seen {
			t.Errorf("%s: panel %q does not filter on $protocol", file, title)
		}
	}
}

// TestVFSDashboardProtocolScope guards the VFS dashboard's NFS and SMB
// protocol scope: the title and uid, and the marks identifying the NFS-only
// and SMB-only series on the replay panel.
func TestVFSDashboardProtocolScope(t *testing.T) {
	t.Parallel()
	d := readDashboard(t, "80-vfs-nfs.json")
	if d.UID != "dittofs-vfs-nfs" {
		t.Errorf("dashboard uid = %q, want %q", d.UID, "dittofs-vfs-nfs")
	}
	if !strings.Contains(d.Title, "NFS") || !strings.Contains(d.Title, "SMB") {
		t.Errorf("dashboard title = %q, want it to name NFS and SMB", d.Title)
	}

	var replayPanel *grafanaPanel
	walkPanels(d.Panels, func(p grafanaPanel) {
		if replayPanel != nil {
			return
		}
		for _, target := range p.Targets {
			if strings.Contains(target.Expr, "dittofs_adapter_replay_hits_total") {
				replayPanel = &p
				return
			}
		}
	})
	if replayPanel == nil {
		t.Fatal(`80-vfs-nfs.json has no panel querying dittofs_adapter_replay_hits_total`)
	}
	desc := strings.ToLower(replayPanel.Description)
	for _, want := range []string{
		"replay hits",
		"shortened reads",
		"nfs-only",
		"chain splits",
		"smb-only",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("replays panel description = %q, want it to contain %q", replayPanel.Description, want)
		}
	}
}

func matchesAllProtocols(t *testing.T, file, pattern string) {
	t.Helper()
	if pattern == "" {
		// An empty regex filters nothing, so every protocol passes.
		return
	}
	expr := pattern
	if strings.HasPrefix(expr, "/") {
		if end := strings.LastIndex(expr[1:], "/"); end >= 0 {
			expr = expr[1 : 1+end]
		}
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		t.Fatalf("%s: protocol regex %q does not compile: %v", file, pattern, err)
	}
	for _, protocol := range []string{"nfs3", "nfs4", "smb"} {
		if !re.MatchString(protocol) {
			t.Errorf("%s: protocol regex %q does not match %q", file, pattern, protocol)
		}
	}
}
