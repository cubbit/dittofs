package node

import (
	"regexp"
	"strings"
	"testing"
)

const vfsProtocolPickerQuery = `label_values(dittofs_adapter_requests_in_flight{instance=~"$instance",pid=~"$node"}, protocol)`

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

	var found bool
	for _, v := range d.Templating.List {
		if v.Name != "protocol" {
			continue
		}
		found = true
		query := templatingQuery(v.Query)
		if query != vfsProtocolPickerQuery {
			t.Errorf("protocol variable query = %q, want %q", query, vfsProtocolPickerQuery)
		}
		matchesAllProtocols(t, "protocol", v.Regex)
		matchesAllProtocols(t, "allValue", v.AllValue)
	}
	if !found {
		t.Fatal(`80-vfs-nfs.json has no "protocol" template variable`)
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

func matchesAllProtocols(t *testing.T, name, pattern string) {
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
		t.Fatalf("%s regex %q does not compile: %v", name, pattern, err)
	}
	for _, protocol := range []string{"nfs3", "nfs4", "smb"} {
		if !re.MatchString(protocol) {
			t.Errorf("%s regex %q does not match %q", name, pattern, protocol)
		}
	}
}
