package node_test

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// siteFile is a provisioning file of source site at revision 1 declaring the
// open state's lease and a user.
const siteFile = `source: site
revision: 1
settings:
  open_state.lease: 20s
users:
  alice: {}
`

// siteLease is the lease siteFile declares.
const siteLease = 20 * time.Second

// provisionedNode is a harness whose bootstrap names a provisioning file
// holding file, its API serving every caller as an admin, and the file's
// path, which the test may rewrite between starts.
func provisionedNode(t *testing.T, file string, opts ...nodetest.Option) (*nodetest.Harness, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "provisioning.yaml")
	writeProvisioning(t, path, file)
	h := nodetest.New(t, append(opts, nodetest.WithNew(func(cfg node.Config) (*node.Node, error) {
		cfg.Bootstrap.Provisioning.File = path
		return node.NewAuthenticating(admin)(cfg)
	}))...)
	return h, path
}

// writeProvisioning writes file at path.
func writeProvisioning(t *testing.T, path, file string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
		t.Fatalf("write the provisioning file: %v", err)
	}
}

// refusedStart starts h's node, wanting the start refused at its apply step
// with an error holding each of want.
func refusedStart(t *testing.T, h *nodetest.Harness, want ...string) {
	t.Helper()
	err := h.Node().Start(t.Context())
	t.Cleanup(func() { h.Stop(t) })
	if err == nil {
		t.Fatal("Start over the refused provisioning file: succeeded, want it refused")
	}
	for _, w := range append([]string{"start step apply"}, want...) {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("Start over the refused provisioning file: %v, want it naming %q", err, w)
		}
	}
}

// provisionedOf is this harness's node's provisioned file as GET
// /api/v1/nodes answers it, nil when it shows none.
func provisionedOf(t *testing.T, h *nodetest.Harness) *apiv1.Provisioned {
	t.Helper()
	addr, _ := h.Node().Addrs()
	var got apiv1.Page[apiv1.Node]
	getJSON(t, addr, "/api/v1/nodes", &got)
	for _, n := range got.Items {
		if n.ID == entity.ShareID(h.NodeID()).String() {
			return n.Status.Provisioned
		}
	}
	t.Fatalf("GET /api/v1/nodes: %+v, want this node among them", got.Items)
	return nil
}

// refusedCount is config_provisioning_refused_total's samples, by reason.
func refusedCount(t *testing.T, h *nodetest.Harness) map[string]float64 {
	t.Helper()
	out := map[string]float64{}
	for _, s := range configSeries(t, h.Metrics(), "config_provisioning_refused_total") {
		if len(s.labels) != 2 || s.labels[0] != "reason" {
			t.Fatalf("a config_provisioning_refused_total sample's labels: %v, want reason alone", s.labels)
		}
		out[s.labels[1]] = s.value
	}
	return out
}

// healthConditions is the conditions GET /api/v1/health answers of name.
func healthConditions(t *testing.T, h *nodetest.Harness, name string) []apiv1.Condition {
	t.Helper()
	addr, _ := h.Node().Addrs()
	var out []apiv1.Condition
	for _, c := range healthNow(t, addr) {
		if c.Name == name {
			out = append(out, c)
		}
	}
	return out
}

// hostAudits is every audit record the store holds whose credential is a
// host's.
func hostAudits(t *testing.T, h *nodetest.Harness) []entity.AuditRecord {
	t.Helper()
	var out []entity.AuditRecord
	for a, err := range h.Store().ControlPlane().AuditRecords(t.Context(), entity.AuditFilter{}, nil) {
		if err != nil {
			t.Fatalf("read the audit records: %v", err)
		}
		if strings.HasPrefix(a.Credential, entity.HostCredential) {
			out = append(out, a)
		}
	}
	return out
}

// sourceRecord is the record of what source last applied, as the store
// holds it.
func sourceRecord(t *testing.T, h *nodetest.Harness, source string) entity.ProvisionSource {
	t.Helper()
	var src entity.ProvisionSource
	var found bool
	err := h.Store().ControlPlane().Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		var err error
		src, found, err = tx.ProvisionSource(source)
		return err
	})
	if err != nil || !found {
		t.Fatalf("the source record of %s: found %v, %v", source, found, err)
	}
	return src
}

// leaseRow is the open_state.lease row the store holds, empty when none.
func leaseRow(t *testing.T, h *nodetest.Harness) string {
	t.Helper()
	s, found, err := h.Store().ControlPlane().Setting(t.Context(), entity.SettingScope{Kind: entity.ScopeInstallation}, "open_state.lease")
	if err != nil {
		t.Fatalf("read open_state.lease: %v", err)
	}
	if !found {
		return ""
	}
	return string(s.Value)
}

// A start over a provisioning file applies it before the first Apply: the
// open state runs the file's lease, which it reads only at the start, so a
// file applied after the records were read fails here; GET /api/v1/nodes
// shows the file's source, revision and hash; the gauge holds the apply's
// time and no refusal counted or raised; and every audit record of the apply
// names the host as actor, the file's path and the revision.
func TestStartAppliesTheProvisioningFile(t *testing.T) {
	h, path := provisionedNode(t, siteFile, nodetest.Watch())
	before := h.Clock().Now()
	started(t, h)

	if got := h.Node().OpenState().Lease(); got != siteLease {
		t.Errorf("the open state's lease after a start over the file: %v, want the file's %v", got, siteLease)
	}
	got := provisionedOf(t, h)
	if got == nil || got.Source != "site" || got.Revision != 1 {
		t.Fatalf("GET /api/v1/nodes: provisioned %+v, want source site at revision 1", got)
	}
	src := sourceRecord(t, h, "site")
	if want := hex.EncodeToString(src.Hash[:]); got.Hash != want {
		t.Errorf("GET /api/v1/nodes: provisioned hash %s, want the source record's %s", got.Hash, want)
	}
	at := gaugeValue(t, h, "dittofs_config_provisioning_applied_timestamp_seconds")
	if from, to := float64(before.UnixNano())/1e9, float64(h.Clock().Now().UnixNano())/1e9; at < from || at > to {
		t.Errorf("config_provisioning_applied_timestamp_seconds after the apply: %v, want the node clock's time of the apply, in [%v, %v]", at, from, to)
	}
	if got := refusedCount(t, h); len(got) != 0 {
		t.Errorf("config_provisioning_refused_total after an applied file: %v, want no sample", got)
	}
	if got := healthConditions(t, h, "provisioning_refused"); len(got) != 0 {
		t.Errorf("GET /api/v1/health after an applied file: %+v, want no provisioning_refused", got)
	}

	host, err := os.Hostname()
	if err != nil || host == "" {
		t.Fatalf("the host's name: %q, %v; want one, which the audit records name", host, err)
	}
	recs := hostAudits(t, h)
	if len(recs) == 0 {
		t.Fatal("the audit records after the apply: none of the host's, want one per record written")
	}
	for _, a := range recs {
		if a.Credential != entity.HostCredential+host || a.ActorName != host || a.Actor != (entity.Principal{}) {
			t.Errorf("an apply's audit record: actor %v %q credential %q, want the host %q", a.Actor, a.ActorName, a.Credential, host)
		}
		if a.Node != h.NodeID() {
			t.Errorf("an apply's audit record: node %v, want this node %v", a.Node, h.NodeID())
		}
		var req struct {
			Command, Path, Host, Source string
			Revision                    uint64
		}
		if err := json.Unmarshal(a.Request, &req); err != nil || req.Path != path || req.Host != host || req.Command != "dfs start" ||
			req.Source != "site" || req.Revision != 1 {
			t.Errorf("an apply's audit request %s (%v), want dfs start naming the path %s, the host %s and source site at revision 1", a.Request, err, path, host)
		}
		var change struct {
			Provisioning struct {
				Source   string
				Revision uint64
			}
		}
		if err := json.Unmarshal(a.Change, &change); err != nil || change.Provisioning.Source != "site" || change.Provisioning.Revision != 1 {
			t.Errorf("an apply's audit change %s (%v), want it naming source site and revision 1", a.Change, err)
		}
	}
}

// A file the apply refuses stops the start at its apply step, naming the
// item and the reason, and changes no record: no counter moved, nothing the
// file declares in the store, no audit record of the host's. The refusal is
// counted by its reason, and provisioning_refused names it on
// /api/v1/health beside start_failed.
func TestARefusedProvisioningFileStopsTheStart(t *testing.T) {
	file := strings.Replace(siteFile, "open_state.lease: 20s", "open_state.lease: banana", 1)
	h, _ := provisionedNode(t, file, nodetest.Watch())
	before := counters(t, h)

	refusedStart(t, h, "invalid", "open_state.lease")

	if after := counters(t, h); after.Settings != before.Settings || after.Principals != before.Principals || after.ShareList != before.ShareList {
		t.Errorf("the counters after the refused start: %+v, want them as before, %+v", after, before)
	}
	if _, found, err := h.Store().ControlPlane().UserNamed(t.Context(), "alice"); err != nil || found {
		t.Errorf("user alice after the refused start: found %v, %v; want none", found, err)
	}
	if got := leaseRow(t, h); got != "" {
		t.Errorf("open_state.lease after the refused start: %s, want no row", got)
	}
	if got := hostAudits(t, h); len(got) != 0 {
		t.Errorf("the host's audit records after the refused start: %d, want none", len(got))
	}
	if got := refusedCount(t, h); got["invalid"] != 1 || len(got) != 1 {
		t.Errorf("config_provisioning_refused_total after the refused start: %v, want invalid once alone", got)
	}
	conds := healthConditions(t, h, "provisioning_refused")
	if len(conds) != 1 || conds[0].Scope != "node" || conds[0].ID != nodeID(h) ||
		!strings.Contains(conds[0].Detail, "invalid") || !strings.Contains(conds[0].Detail, "open_state.lease") {
		t.Errorf("GET /api/v1/health after the refused start: provisioning_refused %+v, want one on node %s naming invalid and open_state.lease", conds, nodeID(h))
	}
	if got := healthConditions(t, h, "start_failed"); len(got) != 1 {
		t.Errorf("GET /api/v1/health after the refused start: start_failed %+v, want it beside provisioning_refused", got)
	}
}

// A provisioning file the node cannot read stops the start, refused invalid
// at provisioning.file, counted and raised as the apply's refusals are.
func TestAnUnreadableProvisioningFileStopsTheStart(t *testing.T) {
	h, path := provisionedNode(t, siteFile, nodetest.Watch())
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	refusedStart(t, h, "read the provisioning file")

	if got := refusedCount(t, h); got["invalid"] != 1 || len(got) != 1 {
		t.Errorf("config_provisioning_refused_total after the unreadable file: %v, want invalid once alone", got)
	}
	conds := healthConditions(t, h, "provisioning_refused")
	if len(conds) != 1 || !strings.Contains(conds[0].Detail, "provisioning.file") {
		t.Errorf("GET /api/v1/health after the unreadable file: provisioning_refused %+v, want one naming provisioning.file", conds)
	}
}

// A restart over the same Badger directory with the file's revision lowered
// is refused as stale, and the store keeps the newer revision's record: a
// node restarted with an older copy never reverts a newer edit.
func TestARestartOnALowerRevisionIsRefusedStale(t *testing.T) {
	h, path := provisionedNode(t, strings.Replace(siteFile, "revision: 1", "revision: 2", 1), nodetest.Watch())
	started(t, h)
	applied, audits := leaseRow(t, h), len(hostAudits(t, h))

	writeProvisioning(t, path, strings.Replace(siteFile, "open_state.lease: 20s", "open_state.lease: 30s", 1))
	h.Restart(t)
	refusedStart(t, h, "stale", "revision 1 is below 2")

	if got := leaseRow(t, h); got != applied {
		t.Errorf("open_state.lease after the stale restart: %s, want revision 2's %s", got, applied)
	}
	if got := refusedCount(t, h); got["stale"] != 1 {
		t.Errorf("config_provisioning_refused_total after the stale restart: %v, want stale once", got)
	}
	conds := healthConditions(t, h, "provisioning_refused")
	if len(conds) != 1 || !strings.Contains(conds[0].Cause, "revision 1 is below 2") {
		t.Errorf("GET /api/v1/health after the stale restart: provisioning_refused %+v, want one naming both revisions", conds)
	}
	if got := len(hostAudits(t, h)); got != audits {
		t.Errorf("the host's audit records after the stale restart: %d, want the first start's %d", got, audits)
	}
}

// A restart over a store where the user a grant names, a user the file does
// not declare, was deleted since the last apply refuses the start
// unresolved, naming the user, and writes nothing. The user and the grant go
// in one write below the API, as a user's deletion leaves the store: the
// API's own deletion of a referent is the plan's test.
func TestARestartRefusesAGrantWhoseUserWasDeleted(t *testing.T) {
	file := "source: site\nrevision: 1\ngrants:\n  a:\n    - user: bob\n      access: read\n"
	h, _ := provisionedNode(t, file, nodetest.Watch())
	sh := addShare(t, h)
	bob := h.Account(t, "bob", "bob's password", entity.RoleNone)
	started(t, h)

	err := h.Store().ControlPlane().Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		g, _, err := tx.Grant(sh.ID, bob)
		if err != nil {
			return err
		}
		if err := tx.DeleteGrant(sh.ID, bob, g.Version); err != nil {
			return err
		}
		u, _, err := tx.User(bob)
		if err != nil {
			return err
		}
		return tx.DeleteUser(bob, u.Generation)
	})
	if err != nil {
		t.Fatalf("delete bob and his grant: %v", err)
	}

	audits := len(hostAudits(t, h))
	h.Restart(t)
	refusedStart(t, h, "unresolved", `user "bob"`)
	if got := len(hostAudits(t, h)); got != audits {
		t.Errorf("the host's audit records after the refused restart: %d, want the first start's %d", got, audits)
	}
}

// With identity.directory.realm recorded, a file declaring a new user whose
// Kerberos name is in that realm refuses the start unavailable, naming the
// user and the directory: the directory that would link the name has not
// started at the apply, and the start does not wait for it.
func TestAKerberosNameInTheRealmRefusesTheStartUnavailable(t *testing.T) {
	file := "source: site\nrevision: 1\nusers:\n  carol: {kerberos: carol@CORP.EXAMPLE}\n"
	h, _ := provisionedNode(t, file, nodetest.Watch())
	putSetting(t, h, "identity.directory.realm", `"CORP.EXAMPLE"`)

	refusedStart(t, h, "unavailable", "users.carol", "the directory, asked for carol@CORP.EXAMPLE")

	if _, found, err := h.Store().ControlPlane().UserNamed(t.Context(), "carol"); err != nil || found {
		t.Errorf("user carol after the refused start: found %v, %v; want none", found, err)
	}
}
