package node

import (
	"strings"
	"testing"
)

const signInAttemptsQuery = `sum by (protocol, mechanism, outcome) (rate(dittofs_identity_authentications_total{instance=~"$instance",pid=~"$node"}[$__rate_interval]))`

// TestSignInAttemptsDashboardPanel fails when the VFS dashboard drops the
// sign-in attempts panel or its query, legend or required description content
// changes.
func TestSignInAttemptsDashboardPanel(t *testing.T) {
	t.Parallel()
	var panel *grafanaPanel
	walkPanels(readDashboard(t, "80-vfs-nfs.json").Panels, func(p grafanaPanel) {
		if panel != nil {
			return
		}
		for _, target := range p.Targets {
			if strings.Contains(target.Expr, "dittofs_identity_authentications_total") {
				panel = &p
				return
			}
		}
	})
	if panel == nil {
		t.Fatal(`80-vfs-nfs.json has no panel querying dittofs_identity_authentications_total`)
	}
	if panel.Type != "timeseries" {
		t.Errorf("panel type = %q, want %q", panel.Type, "timeseries")
	}
	if panel.Title != "Sign-in attempts by protocol, mechanism and outcome" {
		t.Errorf("panel title = %q, want %q", panel.Title, "Sign-in attempts by protocol, mechanism and outcome")
	}
	if len(panel.Targets) != 1 {
		t.Fatalf("panel has %d targets, want 1", len(panel.Targets))
	}
	target := panel.Targets[0]
	if target.Expr != signInAttemptsQuery {
		t.Errorf("query = %q, want %q", target.Expr, signInAttemptsQuery)
	}
	if target.LegendFormat != "{{protocol}} {{mechanism}} {{outcome}}" {
		t.Errorf("legendFormat = %q, want %q", target.LegendFormat, "{{protocol}} {{mechanism}} {{outcome}}")
	}
	desc := strings.ToLower(panel.Description)
	for _, want := range []string{"attempts", "client", "directory", "credential", "protocol", "label"} {
		if !strings.Contains(desc, want) {
			t.Errorf("description does not mention %q: %q", want, panel.Description)
		}
	}
}
