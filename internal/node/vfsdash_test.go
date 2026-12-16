package node

import (
	"regexp"
	"strings"
	"testing"
)

const vfsProtocolPickerQuery = `label_values(dittofs_adapter_requests_in_flight{instance=~"$instance",pid=~"$node"}, protocol)`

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
		if query != vfsProtocolPickerQuery {
			t.Errorf("%s: protocol variable query = %q, want %q", file, query, vfsProtocolPickerQuery)
		}
		matchesAllProtocols(t, file, "protocol", v.Regex)
		// An empty allValue makes All expand to the options present when the
		// variable last refreshed; require the explicit wildcard instead.
		if v.AllValue == "" {
			t.Errorf("%s: allValue = %q, want it to match every protocol", file, v.AllValue)
		}
		matchesAllProtocols(t, file, "allValue", v.AllValue)
	}
	if !found {
		t.Fatalf(`%s has no "protocol" template variable`, file)
	}
}

// TestServerOverviewProtocolScope guards that the server overview's
// protocol-filtered panels filter every target on the protocol picker.
func TestServerOverviewProtocolScope(t *testing.T) {
	t.Parallel()
	d := readDashboard(t, "05-server-overview.json")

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
			t.Errorf("panel %q filters on $protocol but is not in the expected set", p.Title)
			return
		}
		want[p.Title] = true
		for _, target := range p.Targets {
			if !strings.Contains(target.Expr, `protocol=~"$protocol"`) {
				t.Errorf("panel %q target does not filter on $protocol: %s", p.Title, target.Expr)
			}
		}
	})
	for title, seen := range want {
		if !seen {
			t.Errorf("panel %q does not filter on $protocol", title)
		}
	}
}

// TestVFSDashboardProtocolScope guards the VFS dashboard's NFS and SMB
// protocol scope: the title and uid, a protocol selector that lists every
// adapter protocol and All that includes them, and the marks identifying the
// NFS-only and SMB-only series on the replay panel.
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

func matchesAllProtocols(t *testing.T, file, name, pattern string) {
	t.Helper()
	if pattern == "" {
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
		t.Fatalf("%s: %s regex %q does not compile: %v", file, name, pattern, err)
	}
	for _, protocol := range []string{"nfs3", "nfs4", "smb"} {
		if !re.MatchString(protocol) {
			t.Errorf("%s: %s regex %q does not match %q", file, name, pattern, protocol)
		}
	}
}
