package node_test

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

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

// RFC 13 §9's §2.4 rows, each through the API of the node node.New builds,
// signed in as its administrator, over Badger on disk.

// rowsCredentialEnv is the environment variable the rows' file names its
// remote store's credential by.
const rowsCredentialEnv = "ROWS_CREDENTIAL"

// rowsFile is the file the rows start from: source site at revision 1,
// declaring an installation setting, a remote store whose credential is
// rowsCredentialEnv's value, a namespace on it, and two shares in it.
const rowsFile = `source: site
revision: 1
settings:
  open_state.lease: 20s
stores:
  main:
    credential: {env: ` + rowsCredentialEnv + `}
    settings:
      remote.endpoint: "https://store.invalid"
      remote.bucket: bucket
      remote.materials: {key_file: /etc/dittofs/master.key}
namespaces:
  ns1:
    store: main
    settings:
      remote.prefix: p1/
      encrypts: false
shares:
  photos:
    namespace: ns1
    path: /photos
    export_policy: {flavors: [sys], clients: [{cidr: 10.0.0.0/8, access: read-write}]}
  music:
    namespace: ns1
    path: /music
    export_policy: {flavors: [sys], clients: [{cidr: 10.0.0.0/8, access: read-write}]}
`

// atRevision is file at revision n.
func atRevision(file string, n int) string {
	return strings.Replace(file, "revision: 1\n", "revision: "+strconv.Itoa(n)+"\n", 1)
}

// withoutShare is file with the share item of name, an item of shares at
// two spaces' indent, taken out.
func withoutShare(t *testing.T, file, name string) string {
	t.Helper()
	start := strings.Index(file, "\n  "+name+":\n") + 1
	if start == 0 {
		t.Fatalf("withoutShare: the file declares no share %s", name)
	}
	end := start + len("  "+name+":\n")
	for end < len(file) && strings.HasPrefix(file[end:], "    ") {
		end += strings.IndexByte(file[end:], '\n') + 1
	}
	return file[:start] + file[end:]
}

// provisioned is the wired node over Badger on disk, its bootstrap naming
// a provisioning file: the file's path, the credential its store's
// environment variable holds and the secret access key in it, generated for
// the run, and every line the node logged, at Debug and above.
type provisioned struct {
	*wired
	path               string
	credential, secret string
	logged             *syncBuffer
}

// newProvisioned writes file, sets rowsCredentialEnv and starts the wired
// node over them, calling prep, when set, on the harness before the start.
func newProvisioned(t *testing.T, file string, prep func(*nodetest.Harness)) *provisioned {
	t.Helper()
	p := &provisioned{path: filepath.Join(t.TempDir(), "provisioning.yaml"), logged: &syncBuffer{}, secret: rand.Text()}
	p.credential = `{"access_key_id":"AKIDROWS","secret_access_key":"` + p.secret + `"}`
	t.Setenv(rowsCredentialEnv, p.credential)
	writeProvisioning(t, p.path, file)
	p.wired = newWiredThen(t, false, func(cfg node.Config) (*node.Node, error) {
		cfg.Bootstrap.Provisioning.File = p.path
		cfg.Logger = slog.New(slog.NewMultiHandler(cfg.Logger.Handler(),
			slog.NewTextHandler(p.logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
		return node.New(cfg)
	}, prep)
	return p
}

// get GETs path as the admin, wanting 200, and decodes the body into v.
func (p *provisioned) get(t *testing.T, path string, v any) authReply {
	t.Helper()
	r := p.send(t, http.MethodGet, path, p.admin.token, nil)
	if r.status != http.StatusOK {
		t.Fatalf("GET %s: answered %d %s, want 200", path, r.status, r.body)
	}
	if err := json.Unmarshal(r.body, v); err != nil {
		t.Fatalf("GET %s: decode %s: %v", path, r.body, err)
	}
	return r
}

// share is the share of name GET /api/v1/shares lists, false for none.
func (p *provisioned) share(t *testing.T, name string) (apiv1.Share, bool) {
	t.Helper()
	var page apiv1.Page[apiv1.Share]
	p.get(t, "/api/v1/shares", &page)
	for _, s := range page.Items {
		if s.Spec.Name == name {
			return s, true
		}
	}
	return apiv1.Share{}, false
}

// mustShare is the share of name, failing the test when none is listed.
func (p *provisioned) mustShare(t *testing.T, name string) apiv1.Share {
	t.Helper()
	s, ok := p.share(t, name)
	if !ok {
		t.Fatalf("GET /api/v1/shares: no share %s, want it", name)
	}
	return s
}

// refused is the provisioning_refused conditions GET /api/v1/health answers
// the admin.
func (p *provisioned) refusedConditions(t *testing.T) []apiv1.Condition {
	t.Helper()
	var hl apiv1.Health
	p.get(t, "/api/v1/health", &hl)
	var out []apiv1.Condition
	for _, c := range hl.Conditions {
		if c.Name == "provisioning_refused" {
			out = append(out, c)
		}
	}
	return out
}

// reload writes file over the provisioning file, starts its reload through
// POST :reload-provisioning as the admin, drives the runner until the
// operation ends, and returns it as GET /api/v1/operations/{id} answers.
func (p *provisioned) reload(t *testing.T, file string) apiv1.Operation {
	t.Helper()
	writeProvisioning(t, p.path, file)
	r := p.send(t, http.MethodPost, reloadPath(p.h.NodeID()), p.admin.token, nil, idemKey()...)
	var op apiv1.Operation
	if r.status != http.StatusAccepted || json.Unmarshal(r.body, &op) != nil {
		t.Fatalf("POST :reload-provisioning as the admin: answered %d %s, want 202 with the operation", r.status, r.body)
	}
	ended(t, p.h, operationID(t, op.ID))
	p.get(t, "/api/v1/operations/"+op.ID, &op)
	return op
}

// operationID is the operation ID id spells.
func operationID(t *testing.T, id string) entity.OperationID {
	t.Helper()
	u, err := uuid.Parse(id)
	if err != nil {
		t.Fatalf("operation ID %q: %v", id, err)
	}
	return entity.OperationID(u)
}

// wantApplied fails the test unless op, a reload, succeeded at revision.
func wantApplied(t *testing.T, what string, op apiv1.Operation, revision uint64) {
	t.Helper()
	var got apiv1.Provisioned
	if op.State != apiv1.OpSucceeded || json.Unmarshal(op.Result, &got) != nil || got.Source != "site" || got.Revision != revision {
		t.Fatalf("%s: %s with result %s (error %+v), want succeeded applying site at revision %d", what, op.State, op.Result, op.Error, revision)
	}
}

// wantRefusedReload fails the test unless op, a reload, failed with code
// at field.
func wantRefusedReload(t *testing.T, what string, op apiv1.Operation, code, field string) {
	t.Helper()
	if op.State != apiv1.OpFailed || op.Error == nil || string(op.Error.Code) != code || op.Error.Field != field {
		t.Fatalf("%s: %s with error %+v, want failed %s at %s", what, op.State, op.Error, code, field)
	}
}

// managedBy fails the test unless m names source site at revision.
func managedBy(t *testing.T, what string, m *apiv1.Managed, revision uint64) {
	t.Helper()
	if m == nil || m.Source != "site" || m.Revision != revision {
		t.Errorf("%s: managed %+v, want source site at revision %d", what, m, revision)
	}
}

// §2.4 provisioning. A start over a file declaring a namespace, two shares
// and a setting creates all four, each marked managed by the file's source;
// a share's edit and its delete through the API are refused 409 managed,
// the edit naming the source; the file changed and reloaded is applied; the
// first share taken out of the file without prune stays, unmanaged, so the
// API edits it again; and the second taken out with
// prune set in the same edit is removed, gone once its removal ends.
func TestRowProvisioning(t *testing.T) {
	p := newProvisioned(t, rowsFile, nil)

	photos, music := p.mustShare(t, "photos"), p.mustShare(t, "music")
	managedBy(t, "share photos after the start", photos.Managed, 1)
	managedBy(t, "share music after the start", music.Managed, 1)
	var ns apiv1.Namespace
	p.get(t, "/api/v1/namespaces/"+photos.Spec.Namespace, &ns)
	managedBy(t, "namespace ns1 after the start", ns.Managed, 1)
	if music.Spec.Namespace != photos.Spec.Namespace {
		t.Errorf("shares photos and music: namespaces %s and %s, want both in ns1", photos.Spec.Namespace, music.Spec.Namespace)
	}
	var lease apiv1.Setting
	p.get(t, "/api/v1/settings/open_state.lease", &lease)
	managedBy(t, "setting open_state.lease after the start", lease.Managed, 1)
	if string(lease.Spec.Value) != `"20s"` {
		t.Errorf("setting open_state.lease after the start: %s, want the file's \"20s\"", lease.Spec.Value)
	}

	loc := "/api/v1/shares/" + photos.ID
	tag := p.send(t, http.MethodGet, loc, p.admin.token, nil).header.Get("ETag")
	r := p.send(t, http.MethodPatch, loc, p.admin.token, json.RawMessage(`{"spec":{"path":"/elsewhere"}}`), append([]string{"If-Match", tag}, idemKey()...)...)
	if r.status != http.StatusConflict || r.problem(t).Code != apiv1.CodeManaged || !slices.Equal(r.problem(t).Names, []string{"site"}) {
		t.Errorf("PATCH a provisioned share: answered %d %s, want 409 managed naming the source site", r.status, r.body)
	}
	r = p.send(t, http.MethodDelete, loc, p.admin.token, nil, append([]string{"If-Match", tag}, idemKey()...)...)
	if r.status != http.StatusConflict || r.problem(t).Code != apiv1.CodeManaged {
		t.Errorf("DELETE a provisioned share: answered %d %s, want 409 managed", r.status, r.body)
	}

	second := atRevision(strings.Replace(rowsFile, "path: /photos", "path: /pictures", 1), 2)
	wantApplied(t, "the reload of revision 2", p.reload(t, second), 2)
	if got := p.mustShare(t, "photos"); got.Spec.Path != "/pictures" {
		t.Errorf("share photos after revision 2: path %s, want the file's /pictures", got.Spec.Path)
	}

	third := atRevision(withoutShare(t, rowsFile, "photos"), 3)
	wantApplied(t, "the reload without photos", p.reload(t, third), 3)
	if got, ok := p.share(t, "photos"); !ok || got.Managed != nil {
		t.Errorf("share photos taken out of the file without prune: found %v, managed %+v; want it kept, unmanaged", ok, got.Managed)
	}
	tag = p.send(t, http.MethodGet, loc, p.admin.token, nil).header.Get("ETag")
	if r := p.send(t, http.MethodPatch, loc, p.admin.token, json.RawMessage(`{"spec":{"path":"/elsewhere"}}`), append([]string{"If-Match", tag}, idemKey()...)...); r.status != http.StatusOK {
		t.Errorf("PATCH share photos once unmanaged: answered %d %s, want 200", r.status, r.body)
	}

	fourth := strings.Replace(withoutShare(t, withoutShare(t, rowsFile, "photos"), "music"), "revision: 1\n", "revision: 4\nprune: true\n", 1)
	wantApplied(t, "the reload pruning music", p.reload(t, fourth), 4)
	var removal string
	for after := ""; ; {
		var ops apiv1.Page[apiv1.Operation]
		p.get(t, "/api/v1/operations"+after, &ops)
		for _, op := range ops.Items {
			if op.Kind == apiv1.OpShareDelete && op.Target.ID == music.ID {
				removal = op.ID
			}
		}
		if ops.Next == "" {
			break
		}
		after = "?after=" + ops.Next
	}
	if removal == "" {
		t.Fatal("GET /api/v1/operations after the prune: no share.delete of music, want its removal started")
	}
	ended(t, p.h, operationID(t, removal))
	if r := p.send(t, http.MethodGet, "/api/v1/shares/"+music.ID, p.admin.token, nil); r.status != http.StatusNotFound {
		t.Errorf("GET share music once its removal ended: answered %d %s, want 404", r.status, r.body)
	}
	if _, ok := p.share(t, "photos"); !ok {
		t.Error("share photos after the prune: gone, want it kept, as no file declares it")
	}
}

// userListed reports whether GET /api/v1/users lists a user of name.
func (p *provisioned) userListed(t *testing.T, name string) bool {
	t.Helper()
	var page apiv1.Page[apiv1.User]
	p.get(t, "/api/v1/users", &page)
	return slices.ContainsFunc(page.Items, func(u apiv1.User) bool { return u.Spec.Name == name })
}

// auxStore is a second store a file may declare, ahead of main in name
// order, so a plan writes it before it judges main.
const auxStore = `  aux:
    credential: {env: ` + rowsCredentialEnv + `}
    settings:
      remote.endpoint: "https://aux.invalid"
      remote.bucket: aux
      remote.materials: {key_file: /etc/dittofs/master.key}
`

// §2.4 all or nothing. A reload of a file with valid changes, a new store
// and a new user, beside an invalid record, then beside a bound setting
// changed on a store a namespace names, which holds content behind it, fails,
// the reload's error and the health condition naming the record. The new
// store is written before either refusal is judged, so neither file leaves
// it, nor the user, nor changes the share, the store's bound setting or the
// installation's setting from revision 1. The valid changes alone then
// apply and clear the condition, and the bound change at start refuses the
// start. The bound setting is the stand-in section's tune.floor, since the
// store's own bound keys are its location's, which the API refuses with or
// without content. The invalid record at start is
// TestARefusedProvisioningFileStopsTheStart's.
func TestRowProvisioningAllOrNothing(t *testing.T) {
	file := strings.Replace(rowsFile, "      remote.bucket: bucket\n", "      remote.bucket: bucket\n      tune.floor: 7\n", 1)
	p := newProvisioned(t, file, standIns)
	photos := p.mustShare(t, "photos")
	valid := strings.Replace(file, "shares:\n", "users:\n  bob: {}\nshares:\n", 1)
	valid = atRevision(strings.Replace(valid, "stores:\n", "stores:\n"+auxStore, 1), 2)
	bound := strings.Replace(valid, "tune.floor: 7", "tune.floor: 8", 1)
	for _, tc := range []struct{ what, file, code, field string }{
		{"an invalid record", strings.Replace(valid, "open_state.lease: 20s", "open_state.lease: banana", 1), "invalid", "settings.open_state.lease"},
		{"a bound setting with content", bound, "refused", "stores.main"},
	} {
		wantRefusedReload(t, "the reload of "+tc.what, p.reload(t, tc.file), tc.code, tc.field)
		if p.userListed(t, "bob") {
			t.Errorf("user bob after the reload of %s: listed, want the valid change not applied", tc.what)
		}
		if got := p.mustShare(t, "photos"); got.Generation != photos.Generation || got.Managed == nil || got.Managed.Revision != 1 {
			t.Errorf("share photos after the reload of %s: generation %d, managed %+v; want revision 1's, generation %d", tc.what, got.Generation, got.Managed, photos.Generation)
		}
		var stores apiv1.Page[apiv1.Store]
		p.get(t, "/api/v1/stores", &stores)
		if len(stores.Items) != 1 || string(stores.Items[0].Spec.Settings["tune.floor"]) != "7" {
			t.Errorf("the stores after the reload of %s: %+v, want main alone with revision 1's tune.floor 7", tc.what, stores.Items)
		}
		var lease apiv1.Setting
		p.get(t, "/api/v1/settings/open_state.lease", &lease)
		if string(lease.Spec.Value) != `"20s"` {
			t.Errorf("open_state.lease after the reload of %s: %s, want revision 1's \"20s\"", tc.what, lease.Spec.Value)
		}
		if conds := p.refusedConditions(t); len(conds) != 1 || !strings.Contains(conds[0].Detail, tc.field) {
			t.Errorf("GET /api/v1/health after the reload of %s: provisioning_refused %+v, want one naming %s", tc.what, conds, tc.field)
		}
	}

	wantApplied(t, "the reload of the valid changes alone", p.reload(t, valid), 2)
	var stores apiv1.Page[apiv1.Store]
	p.get(t, "/api/v1/stores", &stores)
	if !p.userListed(t, "bob") || len(stores.Items) != 2 {
		t.Errorf("after the valid changes applied: bob listed %v, %d stores; want bob, main and aux", p.userListed(t, "bob"), len(stores.Items))
	}
	if conds := p.refusedConditions(t); len(conds) != 0 {
		t.Errorf("GET /api/v1/health after the valid changes applied: provisioning_refused %+v, want it cleared", conds)
	}

	writeProvisioning(t, p.path, strings.Replace(bound, "revision: 2\n", "revision: 3\n", 1))
	p.h.Restart(t)
	standIns(p.h)
	refusedStart(t, p.h, "refused", "stores.main", "bound setting changed while its scope holds content")
}

// §2.4 secrets. The file names its store's credential by an environment
// variable and holds no value; the store's record references a sealed
// Secret of the remote credential's kind, owned by the store's credential
// key, whose sealed bytes do not hold the value. A reload with the variable
// unchanged keeps that version, the Secret opening to the same value, and
// one after it changed is refused as a credential change not yet proven, so
// the Secret holds the variable's value, not its name or a constant. No API
// answer the admin reads of the store, the reload, the node, health and the
// audit log, nor the metrics scrape, nor any line the node logged at Debug,
// shows either value.
func TestRowProvisioningSecrets(t *testing.T) {
	p := newProvisioned(t, rowsFile, nil)
	cans := []leakCanary{canaryOf("the store's credential", []byte(p.credential)), canaryOf("its secret access key", []byte(p.secret))}
	file, err := os.ReadFile(p.path)
	if err != nil {
		t.Fatalf("read the provisioning file: %v", err)
	}
	if found := scan(leakPlaces{show: file}, cans); len(found) != 0 {
		t.Fatalf("the provisioning file: %v, want the credential named by reference alone", found)
	}

	var places leakPlaces
	ask := func(path string, v any) {
		t.Helper()
		places.responses = append(places.responses, pin{what: "GET " + path, r: p.get(t, path, v)})
	}
	var stores apiv1.Page[apiv1.Store]
	ask("/api/v1/stores", &stores)
	if len(stores.Items) != 1 {
		t.Fatalf("GET /api/v1/stores: %d stores, want the file's main alone", len(stores.Items))
	}
	var st apiv1.Store
	ask("/api/v1/stores/"+stores.Items[0].ID, &st)
	if st.Spec.Credential == nil || st.Spec.Credential.Ref == "" || len(st.Spec.Credential.Value) != 0 {
		t.Fatalf("GET the provisioned store: credential %+v, want a reference and no value", st.Spec.Credential)
	}
	ref, err := uuid.Parse(st.Spec.Credential.Ref)
	if err != nil {
		t.Fatalf("the store's credential reference %q: %v", st.Spec.Credential.Ref, err)
	}
	id, err := uuid.Parse(st.ID)
	if err != nil {
		t.Fatalf("the store's ID %q: %v", st.ID, err)
	}
	// The API answers no Secret's sealed bytes, so the Secret is read below it.
	sec, err := p.h.Store().ControlPlane().Secret(t.Context(), entity.SecretRef(ref), 0)
	if err != nil {
		t.Fatalf("the Secret the store references: %v, want it sealed in the store", err)
	}
	owner := entity.SecretOwner{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: id}, Key: "remote.credential"}
	if sec.Kind != entity.SecretRemoteCredential || !sec.Owner.Equal(owner) || len(sec.Value) == 0 {
		t.Errorf("the Secret the store references: kind %v, owner %+v, %d bytes; want a remote credential owned by %+v, sealed", sec.Kind, sec.Owner, len(sec.Value), owner)
	}
	if found := scan(leakPlaces{show: sec.Value}, cans); len(found) != 0 {
		t.Errorf("the Secret's sealed bytes hold the value: %v", found)
	}

	op := p.reload(t, atRevision(rowsFile, 2))
	wantApplied(t, "the reload of revision 2", op, 2)
	var kept apiv1.Store
	ask("/api/v1/stores/"+st.ID, &kept)
	if kept.Spec.Credential == nil || kept.Spec.Credential.Version != st.Spec.Credential.Version {
		t.Errorf("the store's credential after a reload with the variable unchanged: %+v, want version %d kept", kept.Spec.Credential, st.Spec.Credential.Version)
	}
	rotated := `{"access_key_id":"AKIDROWS","secret_access_key":"` + rand.Text() + `"}`
	cans = append(cans, canaryOf("the rotated credential", []byte(rotated)))
	t.Setenv(rowsCredentialEnv, rotated)
	op = p.reload(t, atRevision(rowsFile, 3))
	wantRefusedReload(t, "the reload after the variable changed", op, "refused", "stores.main.settings.remote.credential")
	var turned apiv1.Store
	ask("/api/v1/stores/"+st.ID, &turned)
	if turned.Spec.Credential == nil || turned.Spec.Credential.Version != st.Spec.Credential.Version {
		t.Errorf("the store's credential after the refused change: %+v, want version %d kept", turned.Spec.Credential, st.Spec.Credential.Version)
	}
	var v any
	for _, path := range []string{"/api/v1/operations/" + op.ID, "/api/v1/nodes", "/api/v1/health", "/api/v1/namespaces"} {
		ask(path, &v)
	}
	for after := ""; ; {
		var page apiv1.Page[json.RawMessage]
		ask("/api/v1/audit?limit=500"+after, &page)
		for _, a := range page.Items {
			places.audit = append(places.audit, a)
		}
		if page.Next == "" {
			break
		}
		after = "&after=" + page.Next
	}
	if len(places.audit) == 0 {
		t.Fatal("GET /api/v1/audit after the applies: no record, want the applies' own")
	}
	places.logger = []byte(p.logged.String())
	if !bytes.Contains(places.logger, []byte("node: listening")) {
		t.Fatal("the node's log: no node: listening line captured, want the run's lines, which the scan reads")
	}
	_, met := p.h.Node().Addrs()
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get("http://" + met + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	places.metrics, err = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || !bytes.Contains(places.metrics, []byte("config_provisioning_applied_timestamp_seconds")) {
		t.Fatalf("GET /metrics: answered %d (%v), want 200 with the provisioning series", resp.StatusCode, err)
	}
	if found := scan(places, cans); len(found) != 0 {
		t.Errorf("the credential's value outside its Secret: %s", strings.Join(found, "; "))
	}
}

// §2.4 source, not hash. The file edited with its revision raised and
// reloaded applies: a design owning a record by the hash that wrote it would
// refuse this, the next version of its own file. The same revision with
// other content is refused same_revision; a restart on the earlier revision
// is refused stale; and neither reverts a record.
func TestRowProvisioningSourceNotHash(t *testing.T) {
	p := newProvisioned(t, rowsFile, nil)
	second := atRevision(strings.Replace(rowsFile, "path: /photos", "path: /pictures", 1), 2)
	wantApplied(t, "the reload of the edit at revision 2", p.reload(t, second), 2)
	photos := p.mustShare(t, "photos")
	if photos.Spec.Path != "/pictures" {
		t.Fatalf("share photos after the edit at revision 2: path %s, want /pictures", photos.Spec.Path)
	}
	managedBy(t, "share photos after the edit at revision 2", photos.Managed, 2)

	other := strings.Replace(second, "path: /pictures", "path: /other", 1)
	wantRefusedReload(t, "the reload of revision 2 with other content", p.reload(t, other), "same_revision", "revision")
	if got := p.mustShare(t, "photos"); got.Spec.Path != "/pictures" || got.Generation != photos.Generation {
		t.Errorf("share photos after revision 2 with other content: path %s, generation %d; want revision 2's /pictures at %d", got.Spec.Path, got.Generation, photos.Generation)
	}

	writeProvisioning(t, p.path, rowsFile)
	p.h.Restart(t)
	refusedStart(t, p.h, "stale", "revision 1 is below 2")
	// The refused start serves no API, so the share is read below it.
	sh, found, err := p.h.Store().ControlPlane().ShareNamed(t.Context(), "photos")
	if err != nil || !found || sh.Path != "/pictures" || sh.Managed.Revision != 2 {
		t.Errorf("share photos after the stale restart: found %v, path %q, mark %+v, %v; want revision 2's /pictures", found, sh.Path, sh.Managed, err)
	}
}

// §2.4 system fields, its single-node part. A system write to a provisioned
// share, its state through :quiesce, is accepted, and the next reload,
// which replaces the share, reports nothing and leaves it quiesced: a design
// refusing every write to a managed record fails at the quiesce. The share's namespace
// changed in the file, a create-only field, is not applied but reported,
// naming the field and both values. A status declared in the file is
// refused at validation.
func TestRowProvisioningSystemFields(t *testing.T) {
	p := newProvisioned(t, rowsFile, nil)
	photos := p.mustShare(t, "photos")
	loc := "/api/v1/shares/" + photos.ID
	if r := p.send(t, http.MethodPost, loc+":quiesce", p.admin.token, nil, idemKey()...); r.status != http.StatusOK {
		t.Fatalf("POST :quiesce of a provisioned share: answered %d %s, want 200", r.status, r.body)
	}
	if got := p.mustShare(t, "photos"); got.Status.State != "quiesced" {
		t.Fatalf("share photos after :quiesce: state %s, want quiesced", got.Status.State)
	}
	// The reload replaces the share, its path changed, so the replace is
	// what must keep the state the system wrote.
	second := atRevision(strings.Replace(rowsFile, "path: /photos", "path: /pictures", 1), 2)
	wantApplied(t, "the reload after the quiesce", p.reload(t, second), 2)
	if got := p.mustShare(t, "photos"); got.Status.State != "quiesced" || got.Spec.Path != "/pictures" {
		t.Errorf("share photos after the reload: state %s, path %s; want quiesced, the system's write kept, at the file's /pictures", got.Status.State, got.Spec.Path)
	}
	if conds := p.refusedConditions(t); len(conds) != 0 {
		t.Errorf("GET /api/v1/health after the reload: provisioning_refused %+v, want nothing reported", conds)
	}

	moved := strings.Replace(second, "shares:\n", "  ns2:\n    store: main\n    settings:\n      remote.prefix: p2/\n      encrypts: false\nshares:\n", 1)
	moved = strings.Replace(strings.Replace(moved, "    namespace: ns1\n    path: /pictures", "    namespace: ns2\n    path: /pictures", 1), "revision: 2\n", "revision: 3\n", 1)
	wantApplied(t, "the reload moving photos to ns2", p.reload(t, moved), 3)
	var spaces apiv1.Page[apiv1.Namespace]
	p.get(t, "/api/v1/namespaces", &spaces)
	i := slices.IndexFunc(spaces.Items, func(n apiv1.Namespace) bool { return n.ID != photos.Spec.Namespace })
	if len(spaces.Items) != 2 || i < 0 {
		t.Fatalf("GET /api/v1/namespaces after the file named ns2: %d namespaces, want ns1 and ns2", len(spaces.Items))
	}
	ns2 := spaces.Items[i].ID
	if got := p.mustShare(t, "photos"); got.Spec.Namespace != photos.Spec.Namespace {
		t.Errorf("share photos after the file named ns2: namespace %s, want ns1's %s kept", got.Spec.Namespace, photos.Spec.Namespace)
	}
	if conds := p.refusedConditions(t); len(conds) != 1 || !strings.Contains(conds[0].Detail, "spec.namespace") ||
		!strings.Contains(conds[0].Detail, photos.Spec.Namespace) || !strings.Contains(conds[0].Detail, ns2) {
		t.Errorf("GET /api/v1/health after the file named ns2: provisioning_refused %+v, want one naming spec.namespace, ns2's %s and ns1's %s", conds, ns2, photos.Spec.Namespace)
	}

	status := atRevision(strings.Replace(rowsFile, "    path: /music\n", "    path: /music\n    status: {state: enabled}\n", 1), 4)
	wantRefusedReload(t, "the reload declaring a share's status", p.reload(t, status), "invalid", "shares.music.status")
}

// guideExample is how the configuration guide marks its example provisioning
// file: the comment, then the YAML fence the example sits in.
const guideExample = "<!-- provisioning-example -->\n```yaml\n"

// The configuration guide's example provisioning file starts a node, and
// every record it declares exists, managed by its source, read through the
// API: the store, the namespace, the user, the share, the grant and the
// setting. An example the decoder or the apply refuses, or one that drops a
// kind the guide says it declares, fails here, so the guide cannot drift
// from the file's shape.
func TestTheGuidesProvisioningExampleApplies(t *testing.T) {
	guide, err := os.ReadFile("../../docs/guide/configuration.md")
	if err != nil {
		t.Fatalf("read the configuration guide: %v", err)
	}
	_, rest, found := strings.Cut(string(guide), guideExample)
	example, _, closed := strings.Cut(rest, "```\n")
	if !found || !closed {
		t.Fatalf("the configuration guide: no fenced YAML after %q, want the example provisioning file", guideExample)
	}
	t.Setenv("STORE_CREDENTIAL", `{"access_key_id":"AKIDGUIDE","secret_access_key":"`+rand.Text()+`"}`)
	p := newProvisioned(t, example, nil)

	var stores apiv1.Page[apiv1.Store]
	p.get(t, "/api/v1/stores", &stores)
	if len(stores.Items) != 1 {
		t.Fatalf("GET /api/v1/stores: %d stores, want the example's main", len(stores.Items))
	}
	managedBy(t, "the example's store", stores.Items[0].Managed, 1)
	photos := p.mustShare(t, "photos")
	managedBy(t, "the example's share", photos.Managed, 1)
	var ns apiv1.Namespace
	p.get(t, "/api/v1/namespaces/"+photos.Spec.Namespace, &ns)
	managedBy(t, "the example's namespace", ns.Managed, 1)
	if ns.Spec.Store != stores.Items[0].ID {
		t.Errorf("the example's namespace: store %s, want the example's main %s", ns.Spec.Store, stores.Items[0].ID)
	}
	var users apiv1.Page[apiv1.User]
	p.get(t, "/api/v1/users", &users)
	i := slices.IndexFunc(users.Items, func(u apiv1.User) bool { return u.Spec.Name == "alice" })
	if i < 0 {
		t.Fatal("GET /api/v1/users: no alice, want the example's user")
	}
	managedBy(t, "the example's user", users.Items[i].Managed, 1)
	var grants apiv1.Page[apiv1.Grant]
	p.get(t, "/api/v1/shares/"+photos.ID+"/grants", &grants)
	if len(grants.Items) != 1 || grants.Items[0].Spec.Access != "read-write" || !strings.Contains(grants.Items[0].ID, users.Items[i].ID) {
		t.Fatalf("GET the example share's grants: %+v, want alice's (%s) read-write alone", grants.Items, users.Items[i].ID)
	}
	managedBy(t, "the example's grant", grants.Items[0].Managed, 1)
	var lease apiv1.Setting
	p.get(t, "/api/v1/settings/open_state.lease", &lease)
	managedBy(t, "the example's setting", lease.Managed, 1)
	if string(lease.Spec.Value) != `"20s"` {
		t.Errorf("the example's open_state.lease: %s, want \"20s\"", lease.Spec.Value)
	}
}
