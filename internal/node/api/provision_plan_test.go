package api_test

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/node/api"
	"github.com/cubbit/dittofs/internal/node/content"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/settings"
	keyprov "github.com/cubbit/dittofs/pkg/transform/keys/provider"
)

// planSource is the source every file these tests plan names.
const planSource = "test"

// planned is the API over the write path's table and a real sealer, with
// the server itself, whose plan the tests run, and the sealer, with which a
// test seals what a file names by reference before the plan, as its caller
// does.
type planned struct {
	*served
	srv    *api.Server
	sealer credSealer
}

// nodeFields is a node-scope section these tests declare, so a file may
// state a setting at the applying node's scope.
type nodeFields struct {
	Note string `json:"note" class:"live"`
}

func (nodeFields) Validate() error { return nil }

// planCredential is the remote credential the files' references name.
const planCredential = `{"access_key_id":"AKID","secret_access_key":"s"}`

func planServe(t *testing.T) *planned { return planServeWith(t, nil, nil) }

// planServeWith is planServe, first editing the Deps before the sealer is
// built over their store, and last after.
func planServeWith(t *testing.T, first, last func(*api.Deps)) *planned {
	t.Helper()
	t.Setenv("CRED", planCredential)
	t.Setenv("CRED2", planCredential)
	p := &planned{}
	p.served = serveWith(t, as(entity.RoleAdmin, false), func(srv *api.Server) { p.srv = srv }, func(d *api.Deps) {
		if first != nil {
			first(d)
		}
		d.Settings = append(writeTable(), settings.Of("nd", settings.At(entity.ScopeNode), nodeFields{}))
		p.sealer = storeSealer(t, d)
		d.Sealer, d.Opener = p.sealer, p.sealer
		if last != nil {
			last(d)
		}
	})
	return p
}

// plan plans file in a write of its own, which commits what the plan wrote
// when it refuses nothing, as an apply's would but with no mark.
func (p *planned) plan(t *testing.T, file string, seals map[string]entity.Secret) ([]api.ProvisionedItem, error) {
	t.Helper()
	var items []api.ProvisionedItem
	err := p.store.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) (err error) {
		items, err = p.srv.Plan(t.Context(), tx, file, seals)
		return err
	})
	return items, err
}

// apply applies file through the server's own apply, failing the test on
// a refusal, so the next plan finds its stores and namespaces by the marks
// the apply wrote.
func (p *planned) apply(t *testing.T, file string) []api.ProvisionedItem {
	t.Helper()
	rep, err := p.srv.Provision(t.Context(), []byte(file), entity.AuditRecord{ActorName: "test"})
	if err != nil {
		t.Fatalf("apply: %v, want no refusal", err)
	}
	return rep.Items
}

// sealCredential seals a new store's credential, as the apply does before
// its transaction, under the declaring name the plan looks it up by.
func (p *planned) sealCredential(t *testing.T, store string) map[string]entity.Secret {
	t.Helper()
	owner := entity.SecretOwner{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: entity.NewShareID()}, Key: "remote.credential"}
	sec, err := p.sealer.Seal(t.Context(), entity.SecretRemoteCredential, owner, entity.SecretRef(entity.NewShareID()), []byte(planCredential), false)
	if err != nil {
		t.Fatalf("seal the credential: %v", err)
	}
	return map[string]entity.Secret{"stores." + store + ".settings.remote.credential": sec}
}

// planFile is a file declaring a store, a namespace on it, a user, a group,
// a share in the namespace owned by the user and the group, a grant to the
// group, a quota on the user and the share's own, and a setting at the
// share's scope; each test edits it.
const planFile = `source: test
revision: 1
stores:
  main:
    credential: {env: CRED}
    settings:
      remote.endpoint: "https://s3.example"
      remote.bucket: bucket-1
namespaces:
  ns1:
    store: main
    settings:
      ns.prefix: p1/
users:
  alice: {}
groups:
  staff: {}
shares:
  photos:
    namespace: ns1
    path: /photos
    export_policy: {flavors: [sys], clients: []}
    root: {owner: alice, group: staff}
    quota: {hard: {bytes: 1048576, files: 0}, soft: {bytes: 0, files: 0}, grace_seconds: 0, advisory: {bytes: 0, files: 0}}
    settings:
      sh.note: hello
grants:
  photos:
    - group: staff
      access: read
quotas:
  photos:
    - user: alice
      hard: {bytes: 4096, files: 0}
`

// actions is each item's declaring name and action.
func actions(items []api.ProvisionedItem) map[string]string {
	out := map[string]string{}
	for _, it := range items {
		out[it.Kind.String()+" "+it.Name] = it.Action
	}
	return out
}

// wantActions fails the test unless items hold exactly want's actions.
func wantActions(t *testing.T, items []api.ProvisionedItem, want map[string]string) {
	t.Helper()
	if got := actions(items); !maps.Equal(got, want) {
		t.Errorf("plan actions:\n got %v\nwant %v", got, want)
	}
}

// A file's first plan creates every item it declares, each name resolving
// to the record the plan creates for it: the share's namespace, the
// namespace's store, the share root's owner and group, the grant's and the
// quota's principals, any of which unresolved refuses the plan. The same file planned again, its store and namespace
// marked, changes nothing.
func TestPlanCreatesThenFindsUnchanged(t *testing.T) {
	p := planServe(t)
	// testNode is the node the served API names, and so the applying one.
	node := entity.ShareID(testNode).String()
	file := planFile + "nodes:\n  " + node + ":\n    settings:\n      nd.note: here\n"
	created := p.apply(t, file)
	all := map[string]string{
		"setting stores.main.settings.remote.endpoint": "create", "setting stores.main.settings.remote.bucket": "create",
		"setting stores.main.settings.remote.credential": "create", "setting namespaces.ns1.settings.ns.prefix": "create",
		"setting nodes." + node + ".settings.nd.note": "create",
		"remote-store main":                           "create", "namespace ns1": "create", "user alice": "create", "group staff": "create",
		"share photos": "create", `grant photos/group "staff"`: "create", "quota photos": "create",
		`quota photos/user "alice"`: "create", "setting shares.photos.settings.sh.note": "create",
	}
	wantActions(t, created, all)

	again, err := p.plan(t, file, nil)
	if err != nil {
		t.Fatalf("the same file planned again: %v, want no refusal", err)
	}
	for k := range all {
		all[k] = "unchanged"
	}
	wantActions(t, again, all)
}

// A found record differing from the file is replaced, and one differing
// only in a field set at its creation is reported, not written: a share's
// new path is patched, another share's case sensitivity left as created. A
// store whose file no longer states a setting it held loses the row, since
// the plan sends the store's merging patch an explicit null for it.
func TestPlanReplacesAndReportsCreateOnly(t *testing.T) {
	p := planServe(t)
	first := strings.Replace(planFile, "grants:\n", "  docs:\n    namespace: ns1\n    path: /docs\n    export_policy: {flavors: [sys], clients: []}\ngrants:\n", 1)
	spare := "  spare:\n    credential: {env: CRED2}\n    settings:\n      remote.endpoint: \"https://s3.example\"\n      remote.bucket: bucket-2\n      remote.target: 8388608\n"
	first = strings.Replace(first, "namespaces:\n", spare+"namespaces:\n", 1)
	p.apply(t, first)

	second := strings.Replace(first, "path: /photos", "path: /pictures", 1)
	second = strings.Replace(second, "    path: /docs\n", "    path: /docs\n    case_sensitivity: insensitive\n", 1)
	second = strings.Replace(second, "      remote.target: 8388608\n", "", 1)
	items, err := p.plan(t, second, nil)
	if err != nil {
		t.Fatalf("plan: %v, want no refusal", err)
	}
	got := actions(items)
	for k, want := range map[string]string{
		"share photos": "replace", "share docs": "create-only-differs", "remote-store spare": "replace", "remote-store main": "unchanged",
	} {
		if got[k] != want {
			t.Errorf("item %s: action %q, want %q", k, got[k], want)
		}
	}
	for _, it := range items {
		if it.Name == "docs" && it.Kind == entity.ResourceShare && !slices.Equal(it.CreateOnly, []api.CreateOnlyField{{Field: "spec.case_sensitivity", File: "insensitive", Record: "sensitive"}}) {
			t.Errorf("share docs' create-only fields: %v, want spec.case_sensitivity, the file's insensitive and the record's sensitive", it.CreateOnly)
		}
	}
	sh, _, err := p.store.ShareNamed(t.Context(), "photos")
	if err != nil || sh.Path != "/pictures" {
		t.Errorf("share photos' path after the plan: %q, %v; want /pictures", sh.Path, err)
	}
	docs, _, err := p.store.ShareNamed(t.Context(), "docs")
	if err != nil || docs.Fold != entity.FoldIdentity {
		t.Errorf("share docs' fold after the plan: %v, %v; want it kept sensitive", docs.Fold, err)
	}
	for _, it := range items {
		if it.Kind == entity.ResourceRemoteStore && it.Name == "spare" {
			if v, held := p.settingRow(t, entity.SettingScope{Kind: entity.ScopeRemote, ID: [16]byte(it.Ref)}, "remote.target"); held {
				t.Errorf("store spare's remote.target after a file stopped stating it: %s, want no row", v)
			}
		}
	}
}

// With a user and a group both named staff, a grant to group staff
// resolves to the group and a quota on user staff to the user: a plan that
// resolved a principal by its name alone gives both one principal.
func TestPlanResolvesAPrincipalByItsKind(t *testing.T) {
	p := planServe(t)
	for _, path := range []string{"/api/v1/users", "/api/v1/groups"} {
		if r := p.do(t, http.MethodPost, path, `{"spec":{"name":"staff"}}`, "Idempotency-Key", path); r.status != http.StatusCreated {
			t.Fatalf("POST %s staff: %d %s, want 201", path, r.status, r.body)
		}
	}
	user, _, err := p.store.UserNamed(t.Context(), "staff")
	if err != nil {
		t.Fatal(err)
	}
	group, _, err := p.store.GroupNamed(t.Context(), "staff")
	if err != nil {
		t.Fatal(err)
	}
	// The file declares neither staff, so each resolves to the store's.
	file := strings.Replace(planFile, "groups:\n  staff: {}\n", "", 1)
	file = strings.Replace(file, "    root: {owner: alice, group: staff}\n", "", 1)
	file += "    - user: staff\n      hard: {bytes: 8192, files: 0}\n"
	items := p.apply(t, file)
	sh, _, err := p.store.ShareNamed(t.Context(), "photos")
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string][]byte{}
	for _, it := range items {
		refs[it.Kind.String()+" "+it.Name] = it.Ref
	}
	if want := append(sh.ID[:], group.Principal.ID[:]...); !slices.Equal(refs[`grant photos/group "staff"`], want) {
		t.Errorf("grant to group staff: record %x, want the share's and group staff's %x", refs[`grant photos/group "staff"`], want)
	}
	if want := append(sh.ID[:], user.Principal.ID[:]...); !slices.Equal(refs[`quota photos/user "staff"`], want) {
		t.Errorf("quota on user staff: record %x, want the share's and user staff's %x", refs[`quota photos/user "staff"`], want)
	}
	if _, ok, err := p.store.ShareGrant(t.Context(), sh.ID, group.Principal); err != nil || !ok {
		t.Errorf("group staff's grant on photos after the plan: found %v, %v; want it", ok, err)
	}
	if _, ok, err := p.store.ShareGrant(t.Context(), sh.ID, user.Principal); err != nil || ok {
		t.Errorf("user staff's grant on photos after the plan: found %v, %v; want none", ok, err)
	}
}

// With a user and a group both named staff declared in the same file, the
// grant to group staff resolves to the group the plan creates and the quota
// on user staff to the user: a plan keeping the two kinds' declared names
// in one map gives both one principal.
func TestPlanResolvesADeclaredPrincipalByItsKind(t *testing.T) {
	p := planServe(t)
	file := strings.Replace(planFile, "users:\n", "users:\n  staff: {}\n", 1)
	file += "    - user: staff\n      hard: {bytes: 8192, files: 0}\n"
	items := p.apply(t, file)
	user, _, err := p.store.UserNamed(t.Context(), "staff")
	if err != nil {
		t.Fatal(err)
	}
	group, _, err := p.store.GroupNamed(t.Context(), "staff")
	if err != nil {
		t.Fatal(err)
	}
	sh, _, err := p.store.ShareNamed(t.Context(), "photos")
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string][]byte{}
	for _, it := range items {
		refs[it.Kind.String()+" "+it.Name] = it.Ref
	}
	if want := append(sh.ID[:], group.Principal.ID[:]...); !slices.Equal(refs[`grant photos/group "staff"`], want) {
		t.Errorf("grant to group staff: record %x, want the share's and group staff's %x", refs[`grant photos/group "staff"`], want)
	}
	if want := append(sh.ID[:], user.Principal.ID[:]...); !slices.Equal(refs[`quota photos/user "staff"`], want) {
		t.Errorf("quota on user staff: record %x, want the share's and user staff's %x", refs[`quota photos/user "staff"`], want)
	}
}

// A grant naming a user the file does not declare, applied, then the user
// deleted, or renamed, through the API: the unchanged file's plan is refused
// unresolved, naming the user.
func TestPlanRefusesAReferentDeletedOrRenamedThroughTheAPI(t *testing.T) {
	for _, tc := range []struct {
		name, method, body string
	}{
		{"deleted", http.MethodDelete, ""},
		{"renamed", http.MethodPatch, `{"spec":{"name":"caroline"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := planServe(t)
			if r := p.do(t, http.MethodPost, "/api/v1/users", `{"spec":{"name":"carol"}}`, "Idempotency-Key", "carol"); r.status != http.StatusCreated {
				t.Fatalf("POST /users carol: %d %s, want 201", r.status, r.body)
			}
			file := strings.Replace(planFile, "      access: read\n", "      access: read\n    - user: carol\n      access: read-write\n", 1)
			p.apply(t, file)

			carol, _, err := p.store.UserNamed(t.Context(), "carol")
			if err != nil {
				t.Fatal(err)
			}
			path := "/api/v1/users/" + carol.Principal.ID.String()
			got := p.do(t, http.MethodGet, path, "")
			if r := p.do(t, tc.method, path, tc.body, "If-Match", got.header.Get("ETag"), "Idempotency-Key", "carol-"+tc.name); r.status/100 != 2 {
				t.Fatalf("%s %s: %d %s, want it accepted", tc.method, path, r.status, r.body)
			}

			_, err = p.plan(t, file, nil)
			reason, item, ok := api.ProvisionRefusal(err)
			if !ok || reason != "unresolved" || item != `grants.photos[user "carol"]` || !strings.Contains(err.Error(), `user "carol"`) {
				t.Fatalf("the unchanged file after carol was %s: %v, want refused unresolved, naming the grant and user \"carol\"", tc.name, err)
			}
		})
	}
}

// Each file below is refused whole, naming the item and its reason, and
// none of what its plan wrote before the refusal is in the store after: no
// store, namespace, user or group the file declares, though most rows are
// refused after the plan wrote some of them.
func TestPlanRefusesAndWritesNothing(t *testing.T) {
	for _, tc := range []struct {
		name, from, to, reason, item string
	}{
		{"two users the store's name fold makes one", "users:\n  alice: {}\n", "users:\n  Carol: {}\n  alice: {}\n  carol: {}\n", "invalid", "users.carol"},
		{"a share's case sensitivity that is neither", "    path: /photos\n", "    path: /photos\n    case_sensitivity: maybe\n", "invalid", "shares.photos"},
		{"a principal no record holds, as a directory group the directory has not yet resolved to one is",
			"    - group: staff\n", "    - group: \"Domain Users\"\n", "unresolved", `grants.photos[group "Domain Users"]`},
		{"a share naming a namespace no record holds", "    namespace: ns1\n", "    namespace: nope\n", "unresolved", "shares.photos"},
		{"a share's root owned by a user no record holds", "    root: {owner: alice, group: staff}\n", "    root: {owner: nobody, group: staff}\n", "unresolved", "shares.photos.root.owner"},
		{"a namespace naming a store no record holds", "    store: main\n", "    store: nope\n", "unresolved", "namespaces.ns1"},
		{"a grant of an access that is none", "      access: read\n", "      access: sometimes\n", "invalid", `grants.photos[group "staff"]`},
		{"a setting at another node's scope", "users:\n", "nodes:\n  0b5c1a7e-2f4d-4c8e-9a1b-3c5d7e9f1a2b:\n    settings:\n      sh.note: x\nusers:\n", "invalid", "nodes.0b5c1a7e-2f4d-4c8e-9a1b-3c5d7e9f1a2b"},
		{"a key only a resource's own route writes", "      sh.note: hello\n", "      remote.endpoint: x\n", "invalid", "shares.photos.settings.remote.endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := planServe(t)
			if !strings.Contains(planFile, tc.from) {
				t.Fatalf("the file holds no %q to edit", tc.from)
			}
			file := strings.Replace(planFile, tc.from, tc.to, 1)
			_, err := p.plan(t, file, p.sealCredential(t, "main"))
			reason, item, ok := api.ProvisionRefusal(err)
			if !ok || reason != tc.reason || item != tc.item {
				t.Fatalf("plan: %v; want refused %s naming %s", err, tc.reason, tc.item)
			}
			p.wantNothingWritten(t)
		})
	}
}

// wantNothingWritten fails the test if a record planFile declares is in
// the store.
func (p *planned) wantNothingWritten(t *testing.T) {
	t.Helper()
	if _, ok, err := p.store.UserNamed(t.Context(), "alice"); err != nil || ok {
		t.Errorf("user alice after the refusal: found %v, %v; want nothing written", ok, err)
	}
	if _, ok, err := p.store.GroupNamed(t.Context(), "staff"); err != nil || ok {
		t.Errorf("group staff after the refusal: found %v, %v; want nothing written", ok, err)
	}
	if n := p.namespaceCount(t); n > 0 {
		t.Errorf("namespaces after the refusal: %d, want nothing written", n)
	}
	for st, err := range p.nodes.AllSettings(t.Context(), entity.SettingKey{}) {
		if err != nil {
			t.Fatal(err)
		}
		if st.Scope.Kind == entity.ScopeRemote {
			t.Errorf("a remote store's setting %s after the refusal, want nothing written", st.Key)
		}
	}
}

// namespaceCount is how many namespaces the store holds.
func (p *planned) namespaceCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := p.store.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		ns, err := tx.EveryNamespace()
		n = len(ns)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

// A change the API refuses refuses the file: a bound setting of a
// namespace, which holds content, changed in the file. A namespace the same
// file declares, judged first, is not in the store after.
func TestPlanRefusesABoundSettingWithContent(t *testing.T) {
	p := planServe(t)
	p.apply(t, planFile)
	file := strings.Replace(planFile, "      ns.prefix: p1/\n", "      ns.prefix: p2/\n", 1)
	file = strings.Replace(file, "namespaces:\n", "namespaces:\n  early:\n    store: main\n    settings:\n      ns.prefix: e/\n", 1)
	_, err := p.plan(t, file, nil)
	reason, item, ok := api.ProvisionRefusal(err)
	if !ok || reason != "refused" || item != "namespaces.ns1.settings.ns.prefix" {
		t.Fatalf("plan: %v; want refused naming namespaces.ns1.settings.ns.prefix", err)
	}
	if n := p.namespaceCount(t); n != 1 {
		t.Errorf("namespaces after the refusal: %d, want ns1 alone", n)
	}
	for _, it := range p.apply(t, planFile) {
		if it.Kind == entity.ResourceNamespace {
			if v, _ := p.settingRow(t, entity.SettingScope{Kind: entity.ScopeNamespace, ID: [16]byte(it.Ref)}, "ns.prefix"); v != `"p1/"` {
				t.Errorf("ns1's ns.prefix after the refusal: %s, want \"p1/\"", v)
			}
		}
	}
}

// A namespace whose file stops stating a setting it held loses the row, and
// the namespace is reported replaced: its settings are its spec, so a key
// the file leaves out is removed, not kept.
func TestPlanRemovesANamespacesDroppedSetting(t *testing.T) {
	p := planServe(t)
	held := strings.Replace(planFile, "      ns.prefix: p1/\n", "      ns.prefix: p1/\n      ns.codec: zstd\n", 1)
	var ns [16]byte
	for _, it := range p.apply(t, held) {
		if it.Kind == entity.ResourceNamespace {
			ns = [16]byte(it.Ref)
		}
	}
	scope := entity.SettingScope{Kind: entity.ScopeNamespace, ID: ns}
	if _, ok := p.settingRow(t, scope, "ns.codec"); !ok {
		t.Fatalf("ns1's ns.codec after the first plan: no row, want it written")
	}

	items, err := p.plan(t, planFile, nil)
	if err != nil {
		t.Fatalf("the file without ns.codec: %v, want no refusal", err)
	}
	if got := actions(items)["namespace ns1"]; got != "replace" {
		t.Errorf("namespace ns1 after dropping ns.codec: action %q, want \"replace\"", got)
	}
	if v, ok := p.settingRow(t, scope, "ns.codec"); ok {
		t.Errorf("ns1's ns.codec after the file stopped stating it: %s, want no row", v)
	}
}

// A plan creates a file's namespace on a node that makes no namespace keys,
// with no Keys or with Keys that compose no remote store, and
// commits it. While the node makes keys, a remote store composed, the
// namespace is refused unavailable, for good and so not retryable, naming
// it, with no record committed; a malformed namespace there is refused
// invalid, its own checks first. No plan reaches a bucket. A plan that
// commits a namespace with no keys, refuses on a node with no remote
// store, or masks an invalid item, fails here.
func TestPlanRefusesANamespaceWhileKeysAreMade(t *testing.T) {
	makes := func(t *testing.T) *content.Keys {
		return &content.Keys{KeysObjects: func(context.Context, [16]byte, string) (keyprov.ControlStore, error) {
			t.Fatal("a plan reached a keys object's bucket")
			return nil, nil
		}}
	}
	malformed := strings.Replace(planFile, "      ns.prefix: p1/\n", "      ns.prefix: p1/\n      no.such.key: 1\n", 1)
	if malformed == planFile {
		t.Fatal("control: the malformed file is the plain one")
	}
	for _, tc := range []struct {
		name   string
		keys   func(*testing.T) *content.Keys
		file   string
		reason string // empty: the plan creates and commits ns1
	}{
		{"no Keys", func(*testing.T) *content.Keys { return nil }, planFile, ""},
		{"Keys with no remote store", func(*testing.T) *content.Keys { return &content.Keys{} }, planFile, ""},
		{"keys made", makes, planFile, "unavailable"},
		{"a malformed namespace, keys made", makes, malformed, "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := tc.keys(t)
			p := planServeWith(t, nil, func(d *api.Deps) {
				if k != nil {
					d.Keys = k
				}
			})
			_, err := p.plan(t, tc.file, p.sealCredential(t, "main"))
			var n int
			for _, err := range p.store.Namespaces(t.Context(), entity.NamespaceID{}) {
				if err != nil {
					t.Fatal(err)
				}
				n++
			}
			if tc.reason == "" {
				if err != nil || n != 1 {
					t.Errorf("the plan: %v with %d namespace records committed, want none refused and ns1 committed", err, n)
				}
				return
			}
			reason, item, ok := api.ProvisionRefusal(err)
			if !ok || reason != tc.reason || item != "namespaces.ns1" {
				t.Errorf("the plan: %v, want refused %s naming namespaces.ns1", err, tc.reason)
			}
			if tc.reason == "unavailable" && api.ProblemOf(err).Retryable {
				t.Errorf("the refusal %v is retryable, want final", err)
			}
			if n != 0 {
				t.Errorf("%d namespace records committed by a refused plan, want none", n)
			}
		})
	}
}
