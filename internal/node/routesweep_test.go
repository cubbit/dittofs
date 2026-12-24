package node_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jcmturner/gokrb5/v8/iana/etypeID"
	"github.com/jcmturner/gokrb5/v8/keytab"

	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/settings"
)

// storeD is a remote store the applied sweep configures with no credential.
var storeD = [16]byte{0: 'd', 15: 1}

// configureJSON configures store by its endpoint and its bucket, each value
// JSON as the API writes one: every key its section requires but the
// credential, so a first credential written to it leaves the store whole.
//
// decision: it writes through the store, as the API's create refuses a store
// with no credential and a first credential is set only on such a store.
// Withdrawn when a store's credential can be replaced through the API, and
// the rows that set one set it on a store the API created.
func configureJSON(t *testing.T, h *nodetest.Harness, store [16]byte) {
	t.Helper()
	for key, value := range map[string]string{"remote.endpoint": `"https://store.invalid"`, "remote.bucket": `"bucket"`, "remote.materials": `{"key_file":"/etc/dittofs/master.key"}`} {
		s := entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: store}, Key: key, Value: []byte(value)}
		if _, err := h.Store().ControlPlane().PutSetting(t.Context(), s, 0); err != nil {
			t.Fatalf("configure the remote store's %s: %v", key, err)
		}
	}
}

// sweepSetting is the setting the sweeps write at every scope.
const sweepSetting = "gc.schedule"

// sweepFixture is the records the sweeps' paths name, each existing, so a
// read by a role that holds its right answers 200.
type sweepFixture struct {
	share, namespace, emptyNamespace, group, op, store string
	user, member                                       entity.Principal
}

// fill names a route's {id} and {sub} by the records of f, the caller's own
// account for a route on the caller's own tokens.
func (f sweepFixture) fill(path string, own entity.Principal, node string) string {
	ids := map[string]string{"shares": f.share, "namespaces": f.namespace, "groups": f.group, "operations": f.op,
		"users": uuid.UUID(f.user.ID).String(), "stores": f.store, "nodes": node}
	subs := map[string]string{"grants": uuid.UUID(f.member.ID).String(), "quotas": uuid.UUID(f.member.ID).String(),
		"members": uuid.UUID(f.member.ID).String(), "netgroups": "labs", "adapters": "nfs", "settings": sweepSetting,
		"api-tokens": uuid.NewString()}
	parts := strings.Split(path, "/")
	for i, p := range parts {
		switch {
		case strings.HasPrefix(p, "{id}"):
			id := ids[parts[i-1]]
			if strings.HasPrefix(path, "/api/v1/users/{id}/api-tokens") {
				id = uuid.UUID(own.ID).String()
			}
			parts[i] = id + strings.TrimPrefix(p, "{id}")
		case p == "{sub}":
			parts[i] = subs[parts[i-1]]
		}
	}
	return strings.Join(parts, "/")
}

// seedSweep creates, as setup through the API, the records the sweeps'
// paths name: a remote store holding every key its section requires, a
// share in a namespace of its own on it, a second namespace holding nothing,
// two users, a group, a netgroup, a grant and quotas; and writes through the
// store a setting at every scope, each value JSON as the API writes one, and
// a user deletion pending.
//
// decision: the setting at every scope and the pending deletion are written
// through the store, as the API refuses both: the role sweep fills each
// scope's setting route with one key, which no section declares at every
// scope kind, so the key is one no section declares; and no route makes an
// operation that stays pending, as the runner takes every deletion a route
// starts. Withdrawn for the setting once the sweep names a declared key per
// scope, and for the operation once one stays pending through the API.
func (w *wired) seedSweep(t *testing.T, setup string) sweepFixture {
	t.Helper()
	cp := w.h.Store().ControlPlane()
	node := entity.NodeID(w.h.NodeID())
	store := w.apiStore(t, setup)
	sh := w.apiShare(t, setup, "a", store)
	for _, sc := range []entity.SettingScope{
		{Kind: entity.ScopeRemote, ID: store},
		{Kind: entity.ScopeInstallation},
		{Kind: entity.ScopeNode, ID: node},
		{Kind: entity.ScopeNamespace, ID: sh.Namespaces[0].Namespace},
		{Kind: entity.ScopeShare, ID: sh.ID},
	} {
		if _, err := cp.PutSetting(t.Context(), entity.Setting{Scope: sc, Key: sweepSetting, Value: []byte(`"daily"`)}, 0); err != nil {
			t.Fatalf("put setting %s: %v", sweepSetting, err)
		}
	}
	userID := func(name string) entity.Principal {
		t.Helper()
		r := w.send(t, http.MethodPost, "/api/v1/users", setup, map[string]any{"spec": apiv1.UserSpec{Name: name}}, idemKey()...)
		id, err := entity.ParsePrincipalID(strings.TrimPrefix(r.header.Get("Location"), "/api/v1/users/"))
		if r.status != http.StatusCreated || err != nil {
			t.Fatalf("create user %s: answered %d %s, want 201 with its Location", name, r.status, r.body)
		}
		return entity.Principal{Kind: entity.PrincipalUser, ID: id}
	}
	member := userID("carol")
	f := sweepFixture{share: sh.ID.String(), namespace: uuid.UUID(sh.Namespaces[0].Namespace).String(), member: member,
		store: uuid.UUID(store).String(), emptyNamespace: uuid.UUID(w.apiNamespace(t, setup, store)).String()}
	f.user = userID("dave")
	op := entity.Operation{ID: entity.OperationID(uuid.New()), Kind: string(apiv1.OpUserDelete),
		Target: entity.ResourceRef{Kind: entity.ResourceUser, ID: make([]byte, len(entity.PrincipalID{}))}, State: entity.OpPending}
	if _, err := cp.PutOperation(t.Context(), op, 0); err != nil {
		t.Fatalf("create the operation: %v", err)
	}
	f.op = uuid.UUID(op.ID).String()
	r := w.send(t, http.MethodPost, "/api/v1/groups", setup, map[string]any{"spec": apiv1.GroupSpec{Name: "staff"}}, idemKey()...)
	var g apiv1.Group
	if r.status != http.StatusCreated || json.Unmarshal(r.body, &g) != nil {
		t.Fatalf("create group staff: answered %d %s, want 201", r.status, r.body)
	}
	f.group = g.ID
	m := uuid.UUID(member.ID).String()
	for _, c := range []struct{ path, body string }{
		{"/api/v1/groups/" + f.group + "/members/" + m, `{"spec":{}}`},
		{"/api/v1/netgroups/labs", `{"spec":{"members":["10.0.0.0/8"]}}`},
		{"/api/v1/shares/" + f.share + "/grants/" + m, `{"spec":{"access":"read"}}`},
		{"/api/v1/shares/" + f.share + "/quotas/" + m, quotaBody},
		{"/api/v1/shares/" + f.share + "/quota", quotaBody},
	} {
		if r := w.send(t, http.MethodPut, c.path, setup, json.RawMessage(c.body), "If-None-Match", "*"); r.status/100 != 2 {
			t.Fatalf("PUT %s: answered %d %s, want it written", c.path, r.status, r.body)
		}
	}
	return f
}

// quotaBody is a quota's PUT body the API accepts.
const quotaBody = `{"spec":{"hard":{"bytes":1,"files":0},"soft":{"bytes":0,"files":0},"grace_seconds":0,"advisory":{"bytes":0,"files":0}}}`

// sweepCall is one call of the role sweep and what it answered.
type sweepCall struct {
	who                 account
	role, need          entity.APIRole
	route, method, path string
	reply               authReply
}

// §5.2 roles, its sweep, and §6 audit, its refused half: every documented
// route but the public ones, called by a viewer, an operator and an admin
// with no body and no precondition on records that exist, answers as §5.2
// says: a role under the route's least is refused, 404 where it may not
// know of what the route reaches and 403 elsewhere; a role holding it is
// never refused for its role, and reads the record 200. A role refused is
// refused alike on made-up IDs, before any record is looked up. Each call writes
// exactly one audit record under its caller, but a read that answered.
// Catches a route missing its check, and a refusal with no record.
func TestWiredRoleSweep(t *testing.T) {
	onBackends(t, func(t *testing.T, memory bool) {
		w := newWired(t, memory, nil)
		_, setup := w.h.SignedIn(t, w.addr, "setup", entity.RoleAdmin)
		f := w.seedSweep(t, setup.Access)
		node := uuid.UUID(w.h.NodeID()).String()
		var calls []sweepCall
		for _, who := range []struct {
			a    account
			role entity.APIRole
		}{{w.viewer, entity.RoleViewer}, {w.operator, entity.RoleOperator}, {w.admin, entity.RoleAdmin}} {
			for _, op := range documented(t) {
				need := leastRole[op.key()]
				if need == entity.RoleNone {
					continue
				}
				// A route whose role is its operation's kind's needs the
				// fixture operation's, a user's deletion, an operator's; it
				// checks that role in its handler, after the key every POST
				// carries.
				var hdr []string
				if op.byKind {
					need, hdr = entity.RoleOperator, idemKey()
				}
				path := f.fill(op.path, who.a.p, node)
				calls = append(calls, sweepCall{who.a, who.role, need, op.key(), op.method, path, w.send(t, op.method, path, who.a.token, nil, hdr...)})
				// A role the route refuses is refused before the record is
				// looked up, so made-up IDs answer as the real ones do, and
				// the refusal tells no record's existence. A route whose role
				// is its operation's kind's must read the operation first.
				if who.role < need && !op.byKind && strings.Contains(op.path, "{") {
					path := concrete(op.path)
					calls = append(calls, sweepCall{who.a, who.role, need, op.key(), op.method, path, w.send(t, op.method, path, who.a.token, nil, hdr...)})
				}
			}
		}
		for _, c := range calls {
			what := c.role.String() + " " + c.method + " " + c.path
			switch {
			case c.role < c.need && c.role < unreadable[c.route]:
				wantStatus(t, what, c.reply, http.StatusNotFound, codeNotFound)
			case c.role < c.need:
				wantStatus(t, what, c.reply, http.StatusForbidden, apiv1.CodeForbidden)
			case c.reply.status == http.StatusForbidden || c.reply.status == http.StatusNotFound && c.method != http.MethodGet:
				t.Errorf("%s: answered %d %s, want the role's right held", what, c.reply.status, c.reply.body)
			case c.method == http.MethodGet && c.reply.status != http.StatusOK:
				t.Errorf("%s: answered %d %s, want 200", what, c.reply.status, c.reply.body)
			}
		}

		reader := w.tokens(t, "admin", adminPassword).Access
		for _, who := range []account{w.viewer, w.operator, w.admin} {
			got := map[string]int{}
			for _, rec := range w.auditsBy(t, reader, who.p) {
				rq := requestOf(t, rec)
				got[rq.Method+" "+rq.Path]++
			}
			for _, c := range calls {
				if c.who.p != who.p {
					continue
				}
				want := 1
				if c.method == http.MethodGet && c.reply.status < 400 {
					want = 0
				}
				if n := got[c.method+" "+c.path]; n != want {
					t.Errorf("%s %s %s, answered %d: %d audit records, want %d", c.role, c.method, c.path, c.reply.status, n, want)
				}
			}
		}
		if n := series(t, w.h, "dittofs_api_unmapped_errors_total", ""); n != 0 {
			t.Errorf("dittofs_api_unmapped_errors_total after the sweep: %v, want 0", n)
		}
	})
}

// wiredWrite is one write the applied sweep makes: the documented route it
// calls, its path, body and headers, the account it is sent as, and the
// secret values its body or answer carries, which no audit record may hold.
// kept marks a DELETE that answers 202 and leaves its record for the
// operation it starts to remove.
type wiredWrite struct {
	route, path string
	body        any
	hdr         []string
	by          account
	secrets     []string
	kept        bool
	reply       authReply // what it answered, set once sent
}

// waitingWrite is a mutating route that cannot yet succeed on this node: the
// write that would apply it, the refusal it answers today, and what it waits
// on.
type waitingWrite struct {
	wiredWrite
	status int
	code   apiv1.Code
	why    string
	// beside is set for a refusal of a route the sweep also applies: it is
	// checked as every waiting write is, and its route does not wait.
	beside bool
}

// endOperation writes the operation id names ended in state through the
// store, rereading it on a write the runner raced.
func (w *wired) endOperation(t *testing.T, id string, state entity.OpState) {
	t.Helper()
	oid, err := uuid.Parse(id)
	if err != nil {
		t.Fatalf("operation ID %q: %v", id, err)
	}
	cp := w.h.Store().ControlPlane()
	for range 10 {
		op, found, err := cp.Operation(t.Context(), entity.OperationID(oid))
		if err != nil || !found {
			t.Fatalf("read operation %s: found %v, %v", id, found, err)
		}
		gen := op.Generation
		op.State = state
		if _, err := cp.PutOperation(t.Context(), op, gen); err == nil {
			return
		}
	}
	t.Fatalf("operation %s: not ended in ten writes", id)
}

// applier sends writes, wanting each applied, and keeps what each answered.
type applier struct {
	t    *testing.T
	w    *wired
	done []wiredWrite
}

// do sends d as d.by, wanting 2xx, and returns its answer.
func (a *applier) do(d wiredWrite) authReply {
	a.t.Helper()
	method, _, _ := strings.Cut(d.route, " ")
	r := a.w.send(a.t, method, d.path, d.by.token, d.body, d.hdr...)
	if r.status/100 != 2 {
		a.t.Fatalf("%s %s: answered %d %s, want it applied", method, d.path, r.status, r.body)
	}
	d.reply = r
	// The caller's own bearer token is a secret no record may hold.
	d.secrets = append(d.secrets, d.by.token)
	a.done = append(a.done, d)
	return r
}

// tagIn is the generation the ETag v names, quoted, and false for none.
func tagIn(v string) (uint64, bool) {
	n, err := strconv.ParseUint(strings.Trim(v, `"`), 10, 64)
	return n, err == nil && v != ""
}

// generationsHeld fails unless rec's generations are those d's call saw:
// before, the one its If-Match named, or 0 under If-None-Match: *; after,
// the one its answer's ETag names, 0 for a record its DELETE removed, and
// for a DELETE whose record stays for the operation it started, the one
// before.
func generationsHeld(t *testing.T, d wiredWrite, rec apiv1.AuditRecord) {
	t.Helper()
	method, _, _ := strings.Cut(d.route, " ")
	what := method + " " + d.path
	for i := 0; i+1 < len(d.hdr); i += 2 {
		switch d.hdr[i] {
		case "If-Match":
			if n, ok := tagIn(d.hdr[i+1]); ok && rec.Before != n {
				t.Errorf("%s: audited generation before %d, want %d, the one its If-Match named", what, rec.Before, n)
			}
		case "If-None-Match":
			if rec.Before != 0 {
				t.Errorf("%s: audited generation before %d, want 0 for a record it created", what, rec.Before)
			}
		}
	}
	if method == http.MethodPost && !strings.Contains(d.path, ":") && !strings.HasPrefix(d.path, "/api/v1/auth/") && rec.Before != 0 {
		t.Errorf("%s: audited generation before %d, want 0 for a record it created", what, rec.Before)
	}
	switch n, ok := tagIn(d.reply.header.Get("ETag")); {
	case ok && rec.After != n:
		t.Errorf("%s: audited generation after %d, want %d, its answer's ETag", what, rec.After, n)
	case !ok && method == http.MethodDelete && d.kept && rec.After != rec.Before:
		t.Errorf("%s: audited generations %d before and %d after, want the record kept for the removal it started", what, rec.Before, rec.After)
	case !ok && method == http.MethodDelete && !d.kept && rec.After != 0:
		t.Errorf("%s: audited generation after %d, want 0 for the record it removed", what, rec.After)
	}
	// Sign-out, a password change, and an action on the installation or a
	// node's reload, which start an operation and write no record of their
	// own, carry no generation.
	if rec.Before == 0 && rec.After == 0 && d.route != signOut && d.route != changePassword && !strings.HasPrefix(d.route, "POST /api/v1/installation:") &&
		d.route != "POST /api/v1/nodes/{id}:reload-provisioning" {
		t.Errorf("%s: audited generations 0 before and 0 after, want the record's", what)
	}
}

// sweepApplied is §6 audit's applied half over every mutating route: each
// route but the public ones is either among done, applied, or among waits,
// never both and never neither. Each applied write wrote exactly one audit
// record, applied or naming the operation it started, with the generations
// its call saw and no secret value it carried. Each waiting write is sent as
// the admin, which holds every right, and must still answer the refusal it
// waits on, audited once and holding no secret value it carried: once the
// route can succeed here, this fails, and the route moves into the applied
// writes.
func sweepApplied(t *testing.T, w *wired, done []wiredWrite, waits []waitingWrite) {
	t.Helper()
	routes := map[string]int{}
	for _, d := range done {
		routes[d.route] |= 1
	}
	for _, c := range waits {
		if !c.beside {
			routes[c.route] |= 2
		}
	}
	for _, op := range documented(t) {
		if op.method == http.MethodGet || leastRole[op.key()] == entity.RoleNone {
			continue
		}
		switch routes[op.key()] {
		case 0:
			t.Errorf("%s: neither applied nor waiting; apply it, or say what it waits on", op.key())
		case 3:
			t.Errorf("%s: both applied and waiting", op.key())
		}
	}

	for i := range waits {
		c := &waits[i]
		c.by = w.admin
		method, _, _ := strings.Cut(c.route, " ")
		c.reply = w.send(t, method, c.path, c.by.token, c.body, c.hdr...)
		if c.reply.status != c.status || c.reply.problem(t).Code != c.code {
			t.Errorf("%s %s, waiting on %s: answered %d %s, want its refusal %d %s; once it succeeds, apply it in the sweep",
				method, c.path, c.why, c.reply.status, c.reply.body, c.status, c.code)
		}
	}

	reader := w.tokens(t, "admin", adminPassword).Access
	seen := map[entity.Principal]bool{}
	var records []apiv1.AuditRecord
	for _, d := range append(done, waitsOf(waits)...) {
		if !seen[d.by.p] {
			seen[d.by.p] = true
			records = append(records, w.auditsBy(t, reader, d.by.p)...)
		}
	}
	mine := func(method, path string) []apiv1.AuditRecord {
		var out []apiv1.AuditRecord
		for _, rec := range records {
			if rq := requestOf(t, rec); rq.Method == method && rq.Path == path {
				out = append(out, rec)
			}
		}
		return out
	}
	for _, c := range waits {
		method, _, _ := strings.Cut(c.route, " ")
		got := mine(method, c.path)
		if len(got) != 1 || got[0].Outcome != "refused: "+string(c.code) {
			t.Errorf("%s %s, refused: %d audit records %+v, want one refused %s", method, c.path, len(got), got, c.code)
		}
		noSecret(t, method+" "+c.path, got, c.secrets)
	}
	for _, d := range done {
		method, _, _ := strings.Cut(d.route, " ")
		got := mine(method, d.path)
		// Two writes of one route and path each write their own record.
		want := 0
		for _, o := range done {
			if o.route == d.route && o.path == d.path {
				want++
			}
		}
		if len(got) != want {
			t.Errorf("%s %s: %d audit records, want %d", method, d.path, len(got), want)
		}
		for _, rec := range got {
			if _, err := uuid.Parse(rec.Outcome); rec.Outcome != "applied" && err != nil {
				t.Errorf("%s %s: outcome %q, want applied or the operation it started", method, d.path, rec.Outcome)
			}
			generationsHeld(t, d, rec)
		}
		noSecret(t, method+" "+d.path, got, d.secrets)
	}
}

// noSecret fails if any of recs holds one of secrets.
func noSecret(t *testing.T, what string, recs []apiv1.AuditRecord, secrets []string) {
	t.Helper()
	for _, rec := range recs {
		raw, _ := json.Marshal(rec)
		for _, s := range secrets {
			if strings.Contains(string(raw), s) {
				t.Errorf("%s: its audit record holds a secret value the call carried: %s", what, raw)
			}
		}
	}
}

// secretForms is a credential's value v raw and as base64, the form its
// call's JSON body carries it in.
func secretForms(v string) []string {
	return []string{v, base64.StdEncoding.EncodeToString([]byte(v))}
}

func waitsOf(waits []waitingWrite) []wiredWrite {
	out := make([]wiredWrite, len(waits))
	for i, c := range waits {
		out[i] = c.wiredWrite
	}
	return out
}

// keytabForms is the forms a keytab takes: as base64, as a JSON document
// escapes it, which an audit record and an answer are, and as a text log line
// quotes it, which the node's log is. Its raw bytes are in none of them, as
// both escape a keytab's control bytes.
func keytabForms(kt []byte) []string {
	j, _ := json.Marshal(string(kt))
	return []string{base64.StdEncoding.EncodeToString(kt), strings.Trim(string(j), `"`), strings.Trim(strconv.Quote(string(kt)), `"`)}
}

// keytabOf is a keytab of one AES256 key for name in AD.EXAMPLE.
func keytabOf(t *testing.T, name string) []byte {
	t.Helper()
	kt := keytab.New()
	if err := kt.AddEntry(name, "AD.EXAMPLE", "pw", time.Unix(1, 0), 1, etypeID.AES256_CTS_HMAC_SHA1_96); err != nil {
		t.Fatal(err)
	}
	b, err := kt.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// §6 audit, its applied half: every mutating route that can succeed on this
// node is applied once through the API, and every other one answers the
// refusal it waits on (sweepApplied). Catches a change with no record.
//
// decision: three groups of routes wait rather than apply. A store
// credential's delete is refused by the node's settings table, whose remote
// store section requires its credential, so the route applies only once a
// store may go without one. A store's first credential is refused by the
// store's capability check, not built. :cancel has no success answer while
// no operation kind is cancellable. Each waits as a refused write, so the
// row fails the day its route succeeds, and the route then moves into the
// applied writes.
func TestWiredEveryWriteAudited(t *testing.T) {
	onBackends(t, func(t *testing.T, memory bool) {
		var log syncBuffer
		w := newWired(t, memory, func(cfg node.Config) (*node.Node, error) {
			cfg.Logger = slog.New(slog.NewMultiHandler(cfg.Logger.Handler(), slog.NewTextHandler(&log, nil)))
			return node.New(cfg)
		})
		_, setup := w.h.SignedIn(t, w.addr, "setup", entity.RoleAdmin)
		f := w.seedSweep(t, setup.Access)
		const frankPassword, frankNext, erinPassword = "frank's first password", "frank's second password", "erin's password"
		w.h.Account(t, "frank", frankPassword, entity.RoleViewer)
		frank := account{token: w.tokens(t, "frank", frankPassword).Access}
		frank.p = w.principalNamed(t, "frank")

		ap := &applier{t: t, w: w}
		a := w.admin
		idOf := func(r authReply) string {
			var v struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(r.body, &v); err != nil || v.ID == "" {
				t.Fatalf("answer %s: no ID (%v)", r.body, err)
			}
			return v.ID
		}
		etag := func(path string) string {
			t.Helper()
			r := w.send(t, http.MethodGet, path, a.token, nil)
			if r.status != http.StatusOK {
				t.Fatalf("GET %s: answered %d %s, want 200", path, r.status, r.body)
			}
			return r.header.Get("ETag")
		}
		match := func(path string, more ...string) []string { return append([]string{"If-Match", etag(path)}, more...) }
		create := []string{"If-None-Match", "*"}

		r := ap.do(wiredWrite{by: a, route: "POST /api/v1/shares", path: "/api/v1/shares", hdr: idemKey(), body: apiv1.NewShare{
			Spec: apiv1.ShareSpec{Name: "audited", Path: "/audited", Namespace: f.namespace}, ExportPolicy: exportPolicy}})
		share := "/api/v1/shares/" + idOf(r)
		ap.do(wiredWrite{by: a, route: "PATCH /api/v1/shares/{id}", path: share, hdr: match(share), body: json.RawMessage(`{"spec":{"case_sensitivity":"sensitive"}}`)})
		ap.do(wiredWrite{by: a, route: "POST /api/v1/shares/{id}:quiesce", path: share + ":quiesce", hdr: idemKey()})
		ap.do(wiredWrite{by: a, route: "POST /api/v1/shares/{id}:resume", path: share + ":resume", hdr: idemKey()})
		policy := share + "/export-policy"
		ap.do(wiredWrite{by: a, route: "PUT /api/v1/shares/{id}/export-policy", path: policy, hdr: match(policy), body: map[string]any{"spec": exportPolicy}})
		ap.do(wiredWrite{by: a, route: "PATCH /api/v1/shares/{id}/export-policy", path: policy, hdr: match(policy), body: json.RawMessage(`{"spec":{"read_only":true}}`)})

		r = ap.do(wiredWrite{by: a, route: "POST /api/v1/users", path: "/api/v1/users", hdr: idemKey(), body: map[string]any{"spec": apiv1.UserSpec{Name: "erin"}}})
		erinID := idOf(r)
		erin := "/api/v1/users/" + erinID
		var u apiv1.User
		if err := json.Unmarshal(w.send(t, http.MethodGet, erin, a.token, nil).body, &u); err != nil {
			t.Fatalf("GET erin: %v", err)
		}
		ap.do(wiredWrite{by: a, route: "PUT /api/v1/users/{id}", path: erin, hdr: match(erin), body: map[string]any{"spec": u.Spec}})
		ap.do(wiredWrite{by: a, route: "PATCH /api/v1/users/{id}", path: erin, hdr: match(erin), body: json.RawMessage(`{"spec":{"email":"erin@example.com"}}`)})
		ap.do(wiredWrite{by: a, route: "POST /api/v1/users/{id}:set-password", path: erin + ":set-password", body: apiv1.SetPassword{Password: erinPassword}, secrets: []string{erinPassword}})

		r = ap.do(wiredWrite{by: a, route: "POST /api/v1/groups", path: "/api/v1/groups", hdr: idemKey(), body: map[string]any{"spec": apiv1.GroupSpec{Name: "ops"}}})
		group := "/api/v1/groups/" + idOf(r)
		var g apiv1.Group
		if err := json.Unmarshal(w.send(t, http.MethodGet, group, a.token, nil).body, &g); err != nil {
			t.Fatalf("GET the group: %v", err)
		}
		g.Spec.Name = "ops2"
		ap.do(wiredWrite{by: a, route: "PUT /api/v1/groups/{id}", path: group, hdr: match(group), body: map[string]any{"spec": g.Spec}})
		ap.do(wiredWrite{by: a, route: "PATCH /api/v1/groups/{id}", path: group, hdr: match(group), body: json.RawMessage(`{"spec":{"name":"ops3"}}`)})
		member := group + "/members/" + erinID
		r = ap.do(wiredWrite{by: a, route: "PUT /api/v1/groups/{id}/members/{sub}", path: member, hdr: create, body: json.RawMessage(`{"spec":{}}`)})
		ap.do(wiredWrite{by: a, route: "DELETE /api/v1/groups/{id}/members/{sub}", path: member, hdr: append([]string{"If-Match", r.header.Get("ETag")}, idemKey()...)})

		grant := share + "/grants/" + erinID
		r = ap.do(wiredWrite{by: a, route: "PUT /api/v1/shares/{id}/grants/{sub}", path: grant, hdr: create, body: json.RawMessage(`{"spec":{"access":"read"}}`)})
		ap.do(wiredWrite{by: a, route: "DELETE /api/v1/shares/{id}/grants/{sub}", path: grant, hdr: append([]string{"If-Match", r.header.Get("ETag")}, idemKey()...)})
		ap.do(wiredWrite{by: a, route: "PUT /api/v1/shares/{id}/quotas/{sub}", path: share + "/quotas/" + erinID, hdr: create, body: json.RawMessage(quotaBody)})
		ap.do(wiredWrite{by: a, route: "PUT /api/v1/shares/{id}/quota", path: share + "/quota", hdr: create, body: json.RawMessage(quotaBody)})
		r = ap.do(wiredWrite{by: a, route: "PUT /api/v1/netgroups/{sub}", path: "/api/v1/netgroups/web", hdr: create, body: json.RawMessage(`{"spec":{"members":["10.0.0.1"]}}`)})
		ap.do(wiredWrite{by: a, route: "DELETE /api/v1/netgroups/{sub}", path: "/api/v1/netgroups/web", hdr: append([]string{"If-Match", r.header.Get("ETag")}, idemKey()...)})

		tokens := "/api/v1/users/" + uuid.UUID(a.p.ID).String() + "/api-tokens"
		r = ap.do(wiredWrite{by: a, route: "POST /api/v1/users/{id}/api-tokens", path: tokens, body: apiv1.APITokenSpec{Expires: w.h.Clock().Now().Add(time.Hour)}})
		var tok apiv1.APIToken
		if err := json.Unmarshal(r.body, &tok); err != nil || tok.Status.Token == "" {
			t.Fatalf("the API token's answer %s: %v, want its value", r.body, err)
		}
		ap.done[len(ap.done)-1].secrets = append(ap.done[len(ap.done)-1].secrets, tok.Status.Token)
		ap.do(wiredWrite{by: a, route: "DELETE /api/v1/users/{id}/api-tokens/{sub}", path: tokens + "/" + tok.ID, hdr: append([]string{"If-Match", `"1"`}, idemKey()...)})

		ap.do(wiredWrite{by: a, route: "DELETE /api/v1/groups/{id}", path: group, hdr: match(group, idemKey()...)})
		ap.do(wiredWrite{by: a, route: "DELETE /api/v1/users/{id}", path: erin, hdr: match(erin, idemKey()...)})
		ap.do(wiredWrite{by: a, route: "DELETE /api/v1/shares/{id}", path: share, hdr: match(share, idemKey()...), kept: true})
		// The directory's actions start their operations here, whatever the
		// operations later meet; the join carries the administrator's
		// password, which no record may hold.
		const joinPassword = "adm1n-pw"
		r = ap.do(wiredWrite{by: a, route: "POST /api/v1/installation:rotate-machine-password", path: "/api/v1/installation:rotate-machine-password", hdr: idemKey()})
		// A join is refused while a rotation runs; the rotation is ended
		// failed, as a node with no domain controller leaves it.
		w.endOperation(t, idOf(r), entity.OpFailed)
		ap.do(wiredWrite{by: a, route: "POST /api/v1/installation:rotate-signing-key", path: "/api/v1/installation:rotate-signing-key", hdr: idemKey()})
		// The reload starts its operation whatever the node's file; the
		// sweep's node names none, so the runner fails it later.
		reload := "/api/v1/nodes/" + uuid.UUID(w.h.NodeID()).String() + ":reload-provisioning"
		ap.do(wiredWrite{by: a, route: "POST /api/v1/nodes/{id}:reload-provisioning", path: reload, hdr: idemKey()})
		ap.do(wiredWrite{by: a, route: "POST /api/v1/installation:test-directory", path: "/api/v1/installation:test-directory", hdr: idemKey()})
		// A remap's dry run starts its operation; the run itself needs the
		// If-Match the dry run reports.
		ap.do(wiredWrite{by: a, route: "POST /api/v1/installation:remap-ids", path: "/api/v1/installation:remap-ids?check=true", hdr: idemKey()})
		ap.do(wiredWrite{by: a, route: "POST /api/v1/installation:resolve-principal", path: "/api/v1/installation:resolve-principal", body: apiv1.ResolvePrincipalParams{Name: "bob@AD.EXAMPLE"}, hdr: idemKey()})
		r = ap.do(wiredWrite{by: a, route: "POST /api/v1/installation:join-domain", path: "/api/v1/installation:join-domain", secrets: secretForms(joinPassword),
			body: apiv1.JoinDomain{Spec: apiv1.JoinDomainSpec{Mode: apiv1.JoinOnline}, Credential: apiv1.JoinCredential{User: "Administrator@AD.EXAMPLE", Password: []byte(joinPassword)}}})
		// A leave is refused while the join runs; the join is ended failed,
		// so the leave below meets an installation that is not joined.
		w.endOperation(t, idOf(r), entity.OpFailed)
		// The keytab is a secret: its bytes, raw or as the body carries them,
		// reach no audit record, no answer and no log line.
		kt := keytabOf(t, "cifs/nas.ad.example")
		ktB64 := base64.StdEncoding.EncodeToString(kt)
		forms := keytabForms(kt)
		holdsKeytab := func(s string) bool {
			return slices.ContainsFunc(forms, func(f string) bool { return strings.Contains(s, f) })
		}
		ktPath := "/api/v1/installation/keytab"
		put := ap.do(wiredWrite{by: a, route: "PUT /api/v1/installation/keytab", path: ktPath, hdr: []string{"If-None-Match", "*"},
			body: map[string]any{"spec": map[string]any{"value": ktB64}}, secrets: forms})
		del := ap.do(wiredWrite{by: a, route: "DELETE /api/v1/installation/keytab", path: ktPath, hdr: append([]string{"If-Match", put.header.Get("ETag")}, idemKey()...)})
		for _, r := range []authReply{put, del} {
			if holdsKeytab(string(r.body)) {
				t.Errorf("a keytab route's answer holds the keytab: %s", r.body)
			}
		}
		// A store and a namespace holding nothing, each removed.
		empty := "/api/v1/stores/" + uuid.UUID(w.apiStore(t, setup.Access)).String()
		ap.do(wiredWrite{by: a, route: "DELETE /api/v1/stores/{id}", path: empty, hdr: match(empty, idemKey()...)})
		ns := "/api/v1/namespaces/" + f.emptyNamespace
		ap.do(wiredWrite{by: a, route: "DELETE /api/v1/namespaces/{id}", path: ns, hdr: match(ns, idemKey()...)})
		ap.do(wiredWrite{by: frank, route: changePassword, path: "/api/v1/auth/password",
			body: apiv1.PasswordChange{Current: frankPassword, New: frankNext}, secrets: []string{frankPassword, frankNext}})
		frank.token = w.tokens(t, "frank", frankNext).Access
		ap.do(wiredWrite{by: frank, route: signOut, path: "/api/v1/auth/sign-out"})

		node := "/api/v1/nodes/" + uuid.UUID(w.h.NodeID()).String()
		// The installation's audit.retention, a key the node's table
		// declares, written and deleted at the installation's scope.
		retention := "/api/v1/settings/audit.retention"
		ap.do(wiredWrite{by: a, route: "PUT /api/v1/settings/{sub}", path: retention, body: json.RawMessage(`{"spec":{"value":"2880h"}}`), hdr: create})
		ap.do(wiredWrite{by: a, route: "DELETE /api/v1/settings/{sub}", path: retention, hdr: match(retention, idemKey()...)})
		// An adapter's write, left disabled so the node binds no port for it.
		adapter := "/api/v1/adapters/nfs"
		ap.do(wiredWrite{by: a, route: "PUT /api/v1/adapters/{sub}", path: adapter, body: json.RawMessage(`{"spec":{"enabled":false,"settings":{"port":12049}}}`), hdr: match(adapter)})
		// The node's own override of that adapter's port, written and
		// deleted at the node's scope.
		nodePort := node + "/settings/adapters.nfs.port"
		ap.do(wiredWrite{by: a, route: "PUT /api/v1/nodes/{id}/settings/{sub}", path: nodePort, body: json.RawMessage(`{"spec":{"value":2049}}`), hdr: create})
		ap.do(wiredWrite{by: a, route: "DELETE /api/v1/nodes/{id}/settings/{sub}", path: nodePort, hdr: match(nodePort, idemKey()...)})
		// Credential values in the form the node's check reads, so each row
		// reaches the answer it names. A copied JSON value has its quotes
		// escaped inside a marshalled record, so each row also looks for the
		// secret part alone.
		const (
			storeKey    = "a store's secret key"
			newKey      = "a new credential"
			storeAKID   = "AKIDSTOREFAKE"
			newAKID     = "AKIDNEWFAKE"
			storeSecret = `{"access_key_id":"` + storeAKID + `","secret_access_key":"` + storeKey + `"}`
			newSecret   = `{"access_key_id":"` + newAKID + `","secret_access_key":"` + newKey + `"}`
			badSecret   = "AKIDBADFAKE:a malformed secret"
			escrowCopy  = "a key file's off-host copy"
		)
		// A store's create carries its credential, so it takes no key and
		// keeps no idempotency record (RFC 23 §4.5). The store it makes
		// holds every key its section requires, so the writes at its scope
		// and its namespace's are judged whole.
		r = ap.do(wiredWrite{by: a, route: "POST /api/v1/stores", path: "/api/v1/stores", body: map[string]any{"spec": apiv1.StoreSpec{
			Settings:   map[string]json.RawMessage{"remote.endpoint": json.RawMessage(`"https://s3.example"`), "remote.bucket": json.RawMessage(`"bucket"`), "remote.materials": json.RawMessage(`{"key_file":"/etc/dittofs/master.key"}`)},
			Credential: &apiv1.StoreCredential{Value: []byte(storeSecret)}}}, secrets: append(secretForms(storeSecret), storeKey, storeAKID)})
		madeID := idOf(r)
		var madeStore apiv1.Store
		if err := json.Unmarshal(r.body, &madeStore); err != nil || madeStore.Spec.Credential == nil {
			t.Fatalf("the store's answer %s: %v, want its credential's reference", r.body, err)
		}
		made := "/api/v1/stores/" + madeID
		region := made + "/settings/remote.region"
		ap.do(wiredWrite{by: a, route: "PUT /api/v1/stores/{id}/settings/{sub}", path: region, body: json.RawMessage(`{"spec":{"value":"eu"}}`), hdr: create})
		ap.do(wiredWrite{by: a, route: "DELETE /api/v1/stores/{id}/settings/{sub}", path: region, hdr: match(region, idemKey()...)})
		ap.do(wiredWrite{by: a, route: "PATCH /api/v1/stores/{id}", path: made, body: json.RawMessage(`{"spec":{"settings":{"remote.region":"eu"}}}`), hdr: match(made)})
		r = ap.do(wiredWrite{by: a, route: "POST /api/v1/namespaces", path: "/api/v1/namespaces", body: json.RawMessage(`{"spec":{"store":"` + madeID + `","settings":{"remote.prefix":"p/","encrypts":false}}}`), hdr: idemKey()})
		nsID := idOf(r)
		version := "/api/v1/namespaces/" + nsID + "/settings/remote.block_format_version"
		ap.do(wiredWrite{by: a, route: "PUT /api/v1/namespaces/{id}/settings/{sub}", path: version, body: json.RawMessage(`{"spec":{"value":1}}`), hdr: create})
		ap.do(wiredWrite{by: a, route: "DELETE /api/v1/namespaces/{id}/settings/{sub}", path: version, hdr: match(version, idemKey()...)})

		// A share's journal_limit, the key the node's table declares at a
		// share's scope, written and deleted there.
		shareLimit := "/api/v1/shares/" + f.share + "/settings/journal_limit"
		ap.do(wiredWrite{by: a, route: "PUT /api/v1/shares/{id}/settings/{sub}", path: shareLimit, body: json.RawMessage(`{"spec":{"value":"1GiB"}}`), hdr: create})
		ap.do(wiredWrite{by: a, route: "DELETE /api/v1/shares/{id}/settings/{sub}", path: shareLimit, hdr: match(shareLimit, idemKey()...)})

		// A store holding no credential, for a first credential's write.
		bare := "/api/v1/stores/" + uuid.UUID(storeD).String()
		configureJSON(t, w.h, storeD)
		waits := []waitingWrite{
			// A credential that is not the JSON object is refused by the
			// check the node wires, before anything is sealed.
			{wiredWrite: wiredWrite{route: "PATCH /api/v1/stores/{id}", path: bare, body: map[string]any{"spec": apiv1.StoreSpec{
				Credential: &apiv1.StoreCredential{Value: []byte(badSecret)}}}, hdr: match(bare), secrets: append(secretForms(badSecret), "AKIDBADFAKE")},
				status: http.StatusBadRequest, code: "invalid", why: "the node's credential check", beside: true},
			{wiredWrite: wiredWrite{route: "PUT /api/v1/stores/{id}/credential", path: bare + "/credential", body: map[string]any{"spec": apiv1.CredentialSpec{Value: []byte(newSecret)}}, hdr: []string{"If-None-Match", "*"}, secrets: append(secretForms(newSecret), newKey, newAKID)},
				status: http.StatusConflict, code: "unproven", why: "the store's capability check"},
			{wiredWrite: wiredWrite{route: "DELETE /api/v1/stores/{id}/credential", path: made + "/credential", hdr: append([]string{"If-Match", `"1"`}, idemKey()...)},
				status: http.StatusBadRequest, code: "required", why: "a remote store section that does not require its credential"},
			// The sweep's store names a key file that is not on this host,
			// so the check cannot open it.
			{wiredWrite: wiredWrite{route: "POST /api/v1/stores/{id}:verify-escrow", path: made + ":verify-escrow", body: apiv1.VerifyEscrow{Copy: []byte(escrowCopy)}, secrets: secretForms(escrowCopy)},
				status: http.StatusServiceUnavailable, code: "material_unavailable", why: "the store's key file on this host"},
			{wiredWrite: wiredWrite{route: "POST /api/v1/installation:leave-domain", path: "/api/v1/installation:leave-domain", secrets: secretForms(joinPassword),
				body: apiv1.LeaveDomain{Spec: apiv1.LeaveDomainParams{Mode: apiv1.JoinOnline}, Credential: apiv1.JoinCredential{User: "Administrator@AD.EXAMPLE", Password: []byte(joinPassword)}}},
				status: http.StatusConflict, code: apiv1.CodeNotJoined, why: "a joined installation"},
			{wiredWrite: wiredWrite{route: "POST /api/v1/operations/{id}:cancel", path: "/api/v1/operations/" + f.op + ":cancel", hdr: idemKey()},
				status: http.StatusConflict, code: apiv1.CodeNotCancellable, why: "a cancellable operation kind"},
		}
		sweepApplied(t, w, ap.done, waits)
		// The store and the namespace the sweep made are whole and read
		// back, so the node refuses no row of either, and a row of each
		// reads applied on the one node.
		caughtUp(t, w.h)
		prefix := "/api/v1/namespaces/" + nsID + "/settings/remote.prefix"
		for _, path := range []string{made, "/api/v1/namespaces/" + nsID, prefix} {
			if r := w.send(t, http.MethodGet, path, a.token, nil); r.status != http.StatusOK {
				t.Fatalf("GET %s: answered %d %s, want 200, the record the sweep made", path, r.status, r.body)
			}
		}
		for _, id := range []string{madeID, nsID} {
			raw := uuid.MustParse(id)
			for _, rec := range w.h.Node().Refused() {
				// A refused setting's record is its scope kind, the scope's
				// ID and the key.
				if at := rec.Record.ID; len(at) > 17 && bytes.Equal(at[1:17], raw[:]) {
					t.Errorf("the node refuses %s of %s, which the API wrote whole: %s", at[17:], id, rec.Error)
				}
			}
		}
		w.appliedReaches(t, made+"/settings/remote.region", apiv1.Applied{Nodes: 1, Of: 1})
		w.appliedReaches(t, prefix, apiv1.Applied{Nodes: 1, Of: 1})
		// The store's credential is read by the secrets pass and held by no
		// client, so the node reports no version of it held and none is
		// pruned on its word.
		cred, err := entity.ParseShareID(madeStore.Spec.Credential.Ref)
		if err != nil {
			t.Fatalf("the store's credential reference %q: %v", madeStore.Spec.Credential.Ref, err)
		}
		if !slices.ContainsFunc(w.h.Node().Settings().Secrets(), func(u settings.SecretUse) bool { return u.Ref == entity.SecretRef(cred) }) {
			t.Fatalf("the node's snapshot names no reference %s, the store's credential", madeStore.Spec.Credential.Ref)
		}
		if v, held := w.h.Node().ReportedSecrets()[entity.SecretRef(cred)]; held {
			t.Errorf("the node reports the store's credential held at version %d, want it unreported while no client holds it", v)
		}
		for _, secret := range []string{storeKey, storeAKID, newKey, newAKID, badSecret} {
			if strings.Contains(log.String(), secret) {
				t.Errorf("the node's log holds a store credential's %q", secret)
			}
		}
		if holdsKeytab(log.String()) {
			t.Error("the node's log holds the keytab")
		}
	})
}
