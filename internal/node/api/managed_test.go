package api_test

import (
	"bytes"
	"cmp"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/node/api"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// markRevision is the revision of the provisioning file these tests mark
// records as written by.
const markRevision = 7

// markOf is the mark these tests put on the record read at path: a source
// and a declaring name both the path itself, so a reader that reads
// another record's mark names the wrong source.
func markOf(path string) entity.Managed {
	return entity.Managed{Source: path, Name: path, Revision: markRevision, Hash: [32]byte{1}}
}

// mark runs fn in a write of its own through the store, as only a
// provisioning apply writes a mark.
func (s *served) mark(t *testing.T, fn func(tx entity.ControlPlaneTx) error) {
	t.Helper()
	if err := s.store.Write(t.Context(), entity.WriteMeta{}, fn); err != nil {
		t.Fatalf("mark: %v", err)
	}
}

// markScope marks every setting at scope with m, as an apply marks a
// declared store's.
func (s *served) markScope(t *testing.T, scope entity.SettingScope, m entity.Managed) {
	t.Helper()
	var keys []string
	for st, err := range s.store.Settings(t.Context(), scope) {
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, st.Key)
	}
	s.mark(t, func(tx entity.ControlPlaneTx) error {
		for _, k := range keys {
			st, _, err := tx.Setting(scope, k)
			if err != nil {
				return err
			}
			st.Managed = m
			st.Managed.Name = m.Name + "/" + k // one declaring name per setting
			if _, err := tx.PutSetting(st, st.Generation); err != nil {
				return err
			}
		}
		return nil
	})
}

// markSetting writes key at scope as value through the store, marked m.
func (s *served) markSetting(t *testing.T, scope entity.SettingScope, key, value string, m entity.Managed) {
	t.Helper()
	s.putSetting(t, scope, key, value)
	s.mark(t, func(tx entity.ControlPlaneTx) error {
		st, _, err := tx.Setting(scope, key)
		if err != nil {
			return err
		}
		st.Managed = m
		_, err = tx.PutSetting(st, st.Generation)
		return err
	})
}

// managedIn is the managed part of a resource's body, failing when the body
// carries none.
func managedIn(t *testing.T, r reply) *apiv1.Managed {
	t.Helper()
	var body struct {
		Managed *apiv1.Managed `json:"managed"`
	}
	if err := json.Unmarshal(r.body, &body); err != nil {
		t.Fatalf("%s: body %s: %v", r.req, r.body, err)
	}
	if !bytes.Contains(r.body, []byte(`"managed":`)) {
		t.Errorf("%s: body %s carries no managed part", r.req, r.body)
	}
	return body.Managed
}

// settingKey is the key every fixture setting is written at.
const settingKey = "gc.schedule"

// scoped is a setting of the fixture: the pattern of its routes, its path
// and its scope.
type scoped struct {
	pattern, path string
	scope         entity.SettingScope
}

// managedFixture is one record of each declared kind, written through the
// API or the store, with the path each is read at.
type managedFixture struct {
	share, user, group, grant, quota, userQuota, namespace, store string
	adapter                                                       string
	shareID                                                       entity.ShareID
	userID, groupID, nsID, storeID, nodeID                        uuid.UUID
	// escrowCopy is the store's key file, as an operator hands it back.
	escrowCopy []byte
	settings   []scoped
}

func newManagedFixture(t *testing.T, s *served) managedFixture {
	t.Helper()
	var f managedFixture
	ns := s.namespace(t)
	f.nsID = uuid.MustParse(ns)
	f.namespace = "/api/v1/namespaces/" + ns
	f.shareID, f.share = s.createShare(t, "docs", ns)
	u, _ := s.createUser(t, apiv1.UserSpec{Name: "alice"}, "alice")
	f.userID = uuid.MustParse(u.ID)
	f.user = "/api/v1/users/" + u.ID
	g := s.createGroup(t, apiv1.GroupSpec{Name: "staff"}, "staff")
	f.groupID = uuid.MustParse(g.ID)
	f.group = "/api/v1/groups/" + g.ID
	f.grant = f.share + "/grants/" + u.ID
	f.quota = f.share + "/quota"
	f.userQuota = f.share + "/quotas/" + u.ID
	for _, w := range [][2]string{
		{f.grant, `{"spec":{"access":"read"}}`},
		{f.quota, `{"spec":{"hard":{"bytes":1048576}}}`},
		{f.userQuota, `{"spec":{"hard":{"bytes":1048576}}}`},
	} {
		if r := s.do(t, http.MethodPut, w[0], w[1], "If-None-Match", "*"); r.status != http.StatusOK {
			t.Fatalf("%s: answered %d %s, want 200", r.req, r.status, r.body)
		}
	}
	st, _, escrowCopy := escrowStore(t, s)
	f.escrowCopy = escrowCopy
	f.store = "/api/v1/stores/" + st
	f.storeID = uuid.MustParse(st)
	f.nodeID = uuid.New()
	if _, err := s.nodes.RegisterNode(t.Context(), entity.Node{ID: entity.NodeID(f.nodeID), Address: "10.0.0.1:12049", Roles: entity.NodeRoleProtocol | entity.NodeRoleStorage, Binary: "v0.20.0"}); err != nil {
		t.Fatal(err)
	}
	f.adapter = "/api/v1/adapters/nfs"
	f.settings = []scoped{
		{"/api/v1/settings/{sub}", "/api/v1/settings/" + settingKey, entity.SettingScope{Kind: entity.ScopeInstallation}},
		{"/api/v1/nodes/{id}/settings/{sub}", "/api/v1/nodes/" + f.nodeID.String() + "/settings/" + settingKey, entity.SettingScope{Kind: entity.ScopeNode, ID: f.nodeID}},
		{"/api/v1/namespaces/{id}/settings/{sub}", f.namespace + "/settings/" + settingKey, entity.SettingScope{Kind: entity.ScopeNamespace, ID: f.nsID}},
		{"/api/v1/shares/{id}/settings/{sub}", f.share + "/settings/" + settingKey, entity.SettingScope{Kind: entity.ScopeShare, ID: f.shareID}},
		{"/api/v1/stores/{id}/settings/{sub}", f.store + "/settings/" + settingKey, entity.SettingScope{Kind: entity.ScopeRemote, ID: f.storeID}},
	}
	for _, sc := range f.settings {
		s.putSetting(t, sc.scope, settingKey, `"x"`)
	}
	s.putSetting(t, entity.SettingScope{Kind: entity.ScopeInstallation}, "adapters.nfs.enabled", "true")
	return f
}

// source is the source the record read at path is refused by: every
// setting at the store's scope carries the store's mark, as an apply
// marks a declared store's, and an unmarked setting at the namespace's
// scope is refused by the namespace's.
func (f managedFixture) source(path string) string {
	if strings.HasPrefix(path, f.store) {
		return f.store
	}
	if strings.HasPrefix(path, f.namespace+"/settings/") && !strings.HasSuffix(path, settingKey) {
		return f.namespace // an unmarked key takes its namespace's mark
	}
	return path
}

// markAll marks every record of f with markOf the path it is read at.
func (f managedFixture) markAll(t *testing.T, s *served) {
	t.Helper()
	user := entity.Principal{Kind: entity.PrincipalUser, ID: entity.PrincipalID(f.userID)}
	s.mark(t, func(tx entity.ControlPlaneTx) error {
		sh, _, err := tx.Share(f.shareID)
		if err != nil {
			return err
		}
		sh.Managed = markOf(f.share)
		if _, err := tx.PutShare(sh, sh.Generation); err != nil {
			return err
		}
		u, _, err := tx.User(user)
		if err != nil {
			return err
		}
		u.Managed = markOf(f.user)
		if _, err := tx.PutUser(u, u.Generation, entity.Alloc{}); err != nil {
			return err
		}
		g, _, err := tx.Group(entity.Principal{Kind: entity.PrincipalGroup, ID: entity.PrincipalID(f.groupID)})
		if err != nil {
			return err
		}
		g.Managed = markOf(f.group)
		if _, err := tx.PutGroup(g, g.Generation, entity.Alloc{}); err != nil {
			return err
		}
		gr, _, err := tx.Grant(f.shareID, user)
		if err != nil {
			return err
		}
		gr.Managed = markOf(f.grant)
		if _, err := tx.SetGrant(gr, gr.Version); err != nil {
			return err
		}
		for p, path := range map[entity.Principal]string{{}: f.quota, user: f.userQuota} {
			q, _, err := tx.Quota(f.shareID, p)
			if err != nil {
				return err
			}
			q.Managed = markOf(path)
			if _, err := tx.SetQuota(f.shareID, q, q.Version); err != nil {
				return err
			}
		}
		n, _, err := tx.Namespace(entity.NamespaceID(f.nsID))
		if err != nil {
			return err
		}
		n.Managed = markOf(f.namespace)
		_, err = tx.PutNamespace(n, n.Generation)
		return err
	})
	s.markScope(t, entity.SettingScope{Kind: entity.ScopeRemote, ID: f.storeID}, markOf(f.store))
	s.markSetting(t, entity.SettingScope{Kind: entity.ScopeInstallation}, "adapters.nfs.enabled", "true", markOf(f.adapter))
	for _, sc := range f.settings {
		if sc.scope.Kind == entity.ScopeRemote {
			continue
		}
		s.mark(t, func(tx entity.ControlPlaneTx) error {
			st, _, err := tx.Setting(sc.scope, settingKey)
			if err != nil {
				return err
			}
			st.Managed = markOf(sc.path)
			_, err = tx.PutSetting(st, st.Generation)
			return err
		})
	}
}

// reads is every path f's records are read at.
func (f managedFixture) reads() []string {
	out := []string{f.share, f.user, f.group, f.grant, f.quota, f.userQuota, f.namespace, f.store, f.adapter}
	for _, sc := range f.settings {
		out = append(out, sc.path)
	}
	return out
}

// listed is a listing's item as these tests read it.
type listed struct {
	ID      string         `json:"id"`
	Managed *apiv1.Managed `json:"managed"`
}

// lists is each listing holding a record of f, with the record's ID there
// and the path it is read at.
func (f managedFixture) lists() [][3]string {
	return [][3]string{
		{"/api/v1/shares", f.shareID.String(), f.share},
		{"/api/v1/users", f.userID.String(), f.user},
		{"/api/v1/groups", f.groupID.String(), f.group},
		{f.share + "/grants", f.userID.String(), f.grant},
		{f.share + "/quotas", f.userID.String(), f.userQuota},
		{"/api/v1/namespaces", f.nsID.String(), f.namespace},
		{"/api/v1/stores", f.storeID.String(), f.store},
	}
}

// Every resource's GET, and each listing, carries managed: null on a record
// no provisioning file declares, and its own source and revision once one
// does.
func TestReadsCarryTheirManagedPart(t *testing.T) {
	s, _ := escrowServe(t, entity.RoleAdmin)
	f := newManagedFixture(t, s)
	check := func(marked bool) {
		t.Helper()
		for _, path := range f.reads() {
			r := s.do(t, http.MethodGet, path, "")
			if r.status != http.StatusOK {
				t.Fatalf("%s: answered %d %s, want 200", r.req, r.status, r.body)
			}
			want := &apiv1.Managed{Source: f.source(path), Revision: markRevision}
			if !marked {
				want = nil
			}
			if got := managedIn(t, r); !sameMark(got, want) {
				t.Errorf("%s: managed %+v, want %+v", r.req, got, want)
			}
		}
		for _, l := range f.lists() {
			want := &apiv1.Managed{Source: l[2], Revision: markRevision}
			if !marked {
				want = nil
			}
			items := page[listed](t, s, l[0]).Items
			i := slices.IndexFunc(items, func(it listed) bool { return it.ID == l[1] })
			if i < 0 {
				t.Fatalf("GET %s: no item %s", l[0], l[1])
			}
			if got := items[i].Managed; !sameMark(got, want) {
				t.Errorf("GET %s: item %s managed %+v, want %+v", l[0], l[1], got, want)
			}
		}
	}
	check(false)
	f.markAll(t, s)
	check(true)
}

// sameMark reports whether a and b are both nil or point at equal
// values.
func sameMark(a, b *apiv1.Managed) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// A spec write of a managed record, of every kind a provisioning file
// declares, and its delete, is refused 409 managed naming the record's
// source, and commits nothing: the record reads as it did, no operation
// starts, and the one audit record is the refusal's. A setting at a managed
// store's scope is refused even unmarked, since the store's file declares
// every setting there. Every production row writing a declared kind has a
// row here or is among the accepted writes.
func TestManagedRecordsRefuseSpecWrites(t *testing.T) {
	s, _ := escrowServe(t, entity.RoleAdmin)
	f := newManagedFixture(t, s)
	f.markAll(t, s)
	unmarked := f.store + "/settings/extra.key"
	s.putSetting(t, entity.SettingScope{Kind: entity.ScopeRemote, ID: f.storeID}, "extra.key", `"x"`)
	nsUnmarked := f.namespace + "/settings/extra.key"
	s.putSetting(t, entity.SettingScope{Kind: entity.ScopeNamespace, ID: f.nsID}, "extra.key", `"x"`)
	// An adapter whose enabled setting no file declares, and whose port one
	// does, which a PUT of the adapter that leaves it out would remove.
	const smb = "/api/v1/adapters/smb"
	s.markSetting(t, installation, "adapters.smb.port", "12445", markOf(smb))
	// The keytab, which a file declares as a setting naming its secret.
	keytab := entity.SecretRef(uuid.New())
	s.markSetting(t, installation, "identity.keytab", refRow(t, keytab), markOf("/api/v1/settings/identity.keytab"))
	if err := s.store.PutSecret(t.Context(), entity.Secret{ID: keytab, Kind: entity.SecretKeytab, Version: 1,
		Owner: entity.SecretOwner{Scope: installation, Key: "identity.keytab"}, Value: []byte("sealed")}, 0); err != nil {
		t.Fatal(err)
	}
	type row struct {
		op, path, body string
		read           string // where the record is read; path when empty
		// code is the refusal's, managed when empty: the credential's PUT
		// is refused by its pre-write step, which runs before the managed
		// check, since its step refuses a PUT over a held credential.
		code apiv1.Code
	}
	rows := []row{
		{op: "PATCH /api/v1/shares/{id}", path: f.share, body: `{"spec":{"path":"/other"}}`},
		{op: "DELETE /api/v1/shares/{id}", path: f.share},
		{op: "PUT /api/v1/shares/{id}/grants/{sub}", path: f.grant, body: `{"spec":{"access":"admin"}}`},
		{op: "DELETE /api/v1/shares/{id}/grants/{sub}", path: f.grant},
		{op: "PUT /api/v1/shares/{id}/quota", path: f.quota, body: `{"spec":{"hard":{"bytes":1}}}`},
		{op: "PUT /api/v1/shares/{id}/quotas/{sub}", path: f.userQuota, body: `{"spec":{"hard":{"bytes":1}}}`},
		{op: "PUT /api/v1/users/{id}", path: f.user, body: `{"spec":{"name":"alice","disabled":true}}`},
		{op: "PATCH /api/v1/users/{id}", path: f.user, body: `{"spec":{"disabled":true}}`},
		{op: "DELETE /api/v1/users/{id}", path: f.user},
		{op: "PUT /api/v1/groups/{id}", path: f.group, body: `{"spec":{"name":"others"}}`},
		{op: "PATCH /api/v1/groups/{id}", path: f.group, body: `{"spec":{"name":"others"}}`},
		{op: "DELETE /api/v1/groups/{id}", path: f.group},
		{op: "PATCH /api/v1/stores/{id}", path: f.store, body: `{"spec":{"settings":{"remote.bucket":"b2"}}}`},
		{op: "DELETE /api/v1/stores/{id}", path: f.store},
		{op: "DELETE /api/v1/stores/{id}/credential", path: f.store + "/credential", read: f.store},
		{op: "PUT /api/v1/stores/{id}/credential", path: f.store + "/credential", read: f.store, body: `{"spec":{"value":"` + testCredential + `"}}`, code: "exist"},
		{op: "DELETE /api/v1/namespaces/{id}", path: f.namespace},
		{op: "PUT /api/v1/stores/{id}/settings/{sub}", path: unmarked, body: `{"spec":{"value":"y"}}`},
		{op: "PUT /api/v1/adapters/{sub}", path: f.adapter, body: `{"spec":{"enabled":false,"settings":{}}}`},
		{op: "PUT /api/v1/adapters/{sub}", path: smb, body: `{"spec":{"enabled":false,"settings":{}}}`},
		{op: "PUT /api/v1/namespaces/{id}/settings/{sub}", path: nsUnmarked, body: `{"spec":{"value":"y"}}`},
		{op: "DELETE /api/v1/installation/keytab", path: keytabPath, read: "/api/v1/settings/identity.keytab"},
		{op: "PUT /api/v1/installation/keytab", path: keytabPath, read: "/api/v1/settings/identity.keytab", body: putKeytab([]byte("keytab")), code: "exist"},
	}
	for _, sc := range f.settings {
		rows = append(rows,
			row{op: "PUT " + sc.pattern, path: sc.path, body: `{"spec":{"value":"y"}}`},
			row{op: "DELETE " + sc.pattern, path: sc.path})
	}
	// The writes a managed record accepts, each tested below or, for
	// :set-password, through a node that signs its callers in.
	accepted := []string{
		"POST /api/v1/shares/{id}:quiesce", "POST /api/v1/shares/{id}:resume",
		"PUT /api/v1/shares/{id}/export-policy", "PATCH /api/v1/shares/{id}/export-policy",
		"POST /api/v1/users/{id}:set-password", "POST /api/v1/stores/{id}:verify-escrow",
	}
	for _, op := range api.DeclaredWrites() {
		if !slices.ContainsFunc(rows, func(r row) bool { return r.op == op }) && !slices.Contains(accepted, op) {
			t.Errorf("%s writes a kind a provisioning file declares, and no row here tests it", op)
		}
	}
	for _, tc := range rows {
		read := cmp.Or(tc.read, tc.path)
		method, _, _ := strings.Cut(tc.op, " ")
		before := s.do(t, http.MethodGet, read, "")
		if before.status != http.StatusOK {
			t.Fatalf("%s: GET %s answered %d %s, want 200", tc.op, read, before.status, before.body)
		}
		tag := before.header.Get("ETag")
		if strings.HasSuffix(tc.path, "/credential") || tc.path == keytabPath {
			tag = `"1"` // a secret's tag is its version
		}
		hdr := []string{"If-Match", tag}
		if method == http.MethodDelete {
			hdr = append(hdr, "Idempotency-Key", "delete "+tc.path)
		}
		audits, ops := len(s.audits(t)), len(s.operations(t))
		r := s.do(t, method, tc.path, tc.body, hdr...)
		if r.status != http.StatusConflict {
			t.Errorf("%s %s: answered %d %s, want 409", tc.op, tc.path, r.status, r.body)
			continue
		}
		code, names := cmp.Or(tc.code, apiv1.CodeManaged), []string{f.source(read)}
		if code != apiv1.CodeManaged {
			names = nil
		}
		if p := r.problem(t); p.Code != code || !slices.Equal(p.Names, names) {
			t.Errorf("%s %s: problem code %q names %v, want %q naming %v", tc.op, tc.path, p.Code, p.Names, code, names)
		}
		if after := s.do(t, http.MethodGet, read, ""); after.status != before.status || !bytes.Equal(after.body, before.body) || after.header.Get("ETag") != before.header.Get("ETag") {
			t.Errorf("%s %s: %s reads %d %s after the refusal, want %d %s", tc.op, tc.path, read, after.status, after.body, before.status, before.body)
		}
		if got, want := outcomes(s.audits(t)[audits:]), []string{"refused: " + string(code)}; !slices.Equal(got, want) {
			t.Errorf("%s %s: audit records %v after the refusal, want %v", tc.op, tc.path, got, want)
		}
		if got := len(s.operations(t)); got != ops {
			t.Errorf("%s %s: %d operations after the refusal, want %d", tc.op, tc.path, got, ops)
		}
	}
}

// The writes a managed record accepts: the system's own, a share's quiesce
// and resume, which change its state alone and keep its mark, and a store's
// escrow pass; a share's export policy, which after the create is the API's
// to write; and a write of an unmarked record beside managed ones, a grant
// on a managed share to a user no file declares.
func TestManagedRecordsAcceptSystemWrites(t *testing.T) {
	s, _ := escrowServe(t, entity.RoleAdmin)
	f := newManagedFixture(t, s)
	f.markAll(t, s)
	for _, verb := range []string{"quiesce", "resume"} {
		if r := s.do(t, http.MethodPost, f.share+":"+verb, "", "Idempotency-Key", verb); r.status != http.StatusOK {
			t.Errorf("%s: answered %d %s, want 200", r.req, r.status, r.body)
		}
	}
	if sh, _ := s.share(t, f.shareID); sh.State != entity.ShareEnabled || sh.Managed != markOf(f.share) {
		t.Errorf("share after :quiesce and :resume: state %v, mark %+v; want enabled and %+v", sh.State, sh.Managed, markOf(f.share))
	}
	pol := s.do(t, http.MethodGet, f.share+"/export-policy", "")
	if r := s.do(t, http.MethodPut, f.share+"/export-policy", jsonOf(t, map[string]any{"spec": policy}), "If-Match", pol.header.Get("ETag")); r.status != http.StatusOK {
		t.Errorf("%s: answered %d %s, want 200", r.req, r.status, r.body)
	}
	pol = s.do(t, http.MethodGet, f.share+"/export-policy", "")
	if r := s.do(t, http.MethodPatch, f.share+"/export-policy", `{"spec":{"read_only":true}}`, "If-Match", pol.header.Get("ETag")); r.status != http.StatusOK {
		t.Errorf("%s: answered %d %s, want 200", r.req, r.status, r.body)
	}
	if r := verifyEscrow(t, s, f.storeID.String(), f.escrowCopy); r.status != http.StatusOK {
		t.Errorf("%s: answered %d %s, want 200", r.req, r.status, r.body)
	}
	bob, _ := s.createUser(t, apiv1.UserSpec{Name: "bob"}, "bob")
	if r := s.do(t, http.MethodPut, f.share+"/grants/"+bob.ID, `{"spec":{"access":"read"}}`, "If-None-Match", "*"); r.status != http.StatusOK {
		t.Errorf("%s: answered %d %s, want 200", r.req, r.status, r.body)
	}
}

// An account hidden from an operator answers 404 to the operator's write
// though a provisioning file declares it, as one naming no user does: the
// write's hidden check runs ahead of the managed check, so the refusal
// never names the account's source to a caller that may not know of it.
func TestManagedAccountHiddenFromOperator(t *testing.T) {
	s := serve(t, as(entity.RoleOperator, false))
	u := entity.User{Principal: entity.NewUser(), Name: "acct", Role: entity.RoleAdmin, Managed: entity.Managed{Source: "site", Name: "acct", Revision: 1}}
	s.mark(t, func(tx entity.ControlPlaneTx) error { _, err := tx.PutUser(u, 0, entity.Alloc{}); return err })
	path := "/api/v1/users/" + entity.ShareID(u.Principal.ID).String()
	for _, m := range []string{http.MethodPatch, http.MethodDelete} {
		body := ""
		if m == http.MethodPatch {
			body = `{"spec":{"disabled":true}}`
		}
		stored, _, err := s.store.User(t.Context(), u.Principal)
		if err != nil {
			t.Fatal(err)
		}
		tag := `"` + strconv.FormatUint(stored.Generation, 10) + `"` // the account's own tag, so only hiding answers 404
		if r := s.do(t, m, path, body, "If-Match", tag, "Idempotency-Key", "k"+m); r.status != http.StatusNotFound {
			t.Errorf("%s %s as operator on a managed account: answered %d %s, want 404", m, path, r.status, r.body)
		}
	}
}
