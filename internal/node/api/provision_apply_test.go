package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/node/api"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
)

// provision applies file, returning the apply's refusal or error.
func (p *planned) provision(t *testing.T, file string) (api.ProvisionReport, error) {
	t.Helper()
	return p.srv.Provision(t.Context(), []byte(file), entity.AuditRecord{ActorName: "test"})
}

// wantRefused fails the test unless err is an apply's refusal for reason.
func wantRefused(t *testing.T, what string, err error, reason string) {
	t.Helper()
	if got, _, ok := api.ProvisionRefusal(err); !ok || got != reason {
		t.Fatalf("%s: %v, want refused %s", what, err, reason)
	}
}

// revised is file at revision n.
func revised(file string, n int) string {
	return strings.Replace(file, "revision: 1\n", fmt.Sprintf("revision: %d\n", n), 1)
}

// An apply marks every record its file declares with the file's source,
// declaring name, revision and hash, and records the source's revision and
// hash: the user, the group, the share, the grant, the quotas, the
// namespace, and every setting, the store's among them.
func TestProvisionMarksEveryRecord(t *testing.T) {
	p := planServe(t)
	rep := p.apply(t, planFile)
	if len(rep) == 0 {
		t.Fatal("the apply reported no item, want every item the file declares")
	}
	var hash [32]byte
	if err := p.store.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		src, ok, err := tx.ProvisionSource(planSource)
		if err != nil || !ok || src.Revision != 1 || src.Hash == ([32]byte{}) {
			return fmt.Errorf("the source's record: %+v, %v, %v; want revision 1 and a hash", src, ok, err)
		}
		hash = src.Hash
		refs, err := tx.ManagedBy(planSource)
		if err != nil {
			return err
		}
		// Every item but the store, which has no record of its own.
		if want := len(rep) - 1; len(refs) != want {
			return fmt.Errorf("records the source marks: %d, want %d", len(refs), want)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := func(kind string, got entity.Managed, name string) {
		t.Helper()
		if w := (entity.Managed{Source: planSource, Name: name, Revision: 1, Hash: hash}); got != w {
			t.Errorf("%s's mark: %+v, want %+v", kind, got, w)
		}
	}
	u, _, err := p.store.UserNamed(t.Context(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	want("user alice", u.Managed, "alice")
	g, _, err := p.store.GroupNamed(t.Context(), "staff")
	if err != nil {
		t.Fatal(err)
	}
	want("group staff", g.Managed, "staff")
	sh, _, err := p.store.ShareNamed(t.Context(), "photos")
	if err != nil {
		t.Fatal(err)
	}
	want("share photos", sh.Managed, "photos")
	gr, _, err := p.store.ShareGrant(t.Context(), sh.ID, g.Principal)
	if err != nil {
		t.Fatal(err)
	}
	want("the grant to staff", gr.Managed, `photos/group "staff"`)
	ref := map[string][]byte{}
	for _, it := range rep {
		ref[it.Kind.String()+" "+it.Name] = it.Ref
	}
	store, ns := ref["remote-store main"], ref["namespace ns1"]
	if store == nil || ns == nil {
		t.Fatalf("the report names store main %x and namespace ns1 %x, want both", store, ns)
	}
	cred, ok, err := p.store.Setting(t.Context(), entity.SettingScope{Kind: entity.ScopeRemote, ID: [16]byte(store)}, "remote.credential")
	if err != nil || !ok {
		t.Fatalf("the store's credential row: %v, %v", ok, err)
	}
	want("the store's credential", cred.Managed, "stores.main.settings.remote.credential")
	prefix, ok, err := p.store.Setting(t.Context(), entity.SettingScope{Kind: entity.ScopeNamespace, ID: [16]byte(ns)}, "ns.prefix")
	if err != nil || !ok {
		t.Fatalf("ns1's ns.prefix row: %v, %v", ok, err)
	}
	want("ns1's ns.prefix", prefix.Managed, "namespaces.ns1.settings.ns.prefix")
	if err := p.store.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		n, _, err := tx.Namespace(entity.NamespaceID(ns))
		if err != nil {
			return err
		}
		want("namespace ns1", n.Managed, "ns1")
		q, _, err := tx.Quota(sh.ID, u.Principal)
		if err != nil {
			return err
		}
		want("the quota on alice", q.Managed, `photos/user "alice"`)
		own, _, err := tx.Quota(sh.ID, entity.Principal{})
		want("photos' own quota", own.Managed, "photos")
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// A file applied twice writes nothing the second time: no audit record and
// no generation raised.
func TestProvisionTwiceWritesNothing(t *testing.T) {
	p := planServe(t)
	p.apply(t, planFile)
	audits := len(p.audits(t))
	u, _, err := p.store.UserNamed(t.Context(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	gen := p.settingsGeneration(t)

	again := p.apply(t, planFile)
	for _, it := range again {
		if it.Action != "unchanged" {
			t.Errorf("item %s %s applied again: %s, want unchanged", it.Kind, it.Name, it.Action)
		}
	}
	if n := len(p.audits(t)); n != audits {
		t.Errorf("audit records after the second apply: %d, want %d", n, audits)
	}
	u2, _, err := p.store.UserNamed(t.Context(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if u2.Generation != u.Generation {
		t.Errorf("alice's generation after the second apply: %d, want %d", u2.Generation, u.Generation)
	}
	if g := p.settingsGeneration(t); g != gen {
		t.Errorf("settings rows' generations after the second apply:\n got %s\nwant %s", g, gen)
	}
}

// settingsGeneration is every setting row's generation, by scope and key.
func (p *planned) settingsGeneration(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for st, err := range p.nodes.AllSettings(t.Context(), entity.SettingKey{}) {
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "%v/%s=%d ", st.Scope, st.Key, st.Generation)
	}
	return b.String()
}

// Every record an apply writes has its audit record in the apply's commit,
// naming it and the caller's actor; so does the source's record.
func TestProvisionAuditsEveryRecordWritten(t *testing.T) {
	p := planServe(t)
	rep := p.apply(t, planFile)
	recs := p.audits(t)
	targets := map[string]bool{}
	for _, a := range recs {
		if a.ActorName != "test" || string(a.Outcome) != "applied" {
			t.Errorf("audit record of %s: actor %q, outcome %q; want test, applied", a.Target.Kind, a.ActorName, a.Outcome)
		}
		targets[a.Target.Kind.String()+string(a.Target.ID)] = true
	}
	for _, it := range rep {
		if it.Kind == entity.ResourceRemoteStore {
			if targets[it.Kind.String()+string(it.Ref)] {
				t.Errorf("an audit record of the store %s, want none: its settings' records audit it", it.Name)
			}
			continue
		}
		if !targets[it.Kind.String()+string(it.Ref)] {
			t.Errorf("no audit record of %s %s", it.Kind, it.Name)
		}
	}
	// One per item but the store, which has no record of its own, and one
	// for the source's record.
	if want := len(rep); len(recs) != want {
		t.Errorf("audit records: %d, want %d", len(recs), want)
	}
}

// A record already in the store under a declared name is replaced and
// marked: the file adopts it.
func TestProvisionAdoptsARecordOfADeclaredName(t *testing.T) {
	p := planServe(t)
	if r := p.do(t, http.MethodPost, "/api/v1/users", `{"spec":{"name":"alice","email":"a@old"}}`, "Idempotency-Key", "alice"); r.status != http.StatusCreated {
		t.Fatalf("POST /users alice: %d %s, want 201", r.status, r.body)
	}
	before, _, err := p.store.UserNamed(t.Context(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	p.apply(t, planFile)
	u, _, err := p.store.UserNamed(t.Context(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if u.Principal != before.Principal || u.Email != "" || u.Managed.Source != planSource {
		t.Errorf("alice after the apply: principal %v, email %q, mark %+v; want %v kept, the file's empty email, marked %s",
			u.Principal, u.Email, u.Managed, before.Principal, planSource)
	}
}

// The next revision of the same source replaces what the last one wrote,
// finding its store and namespace by the source's marks, not by the hash:
// an apply that owned by hash would create them again. An earlier revision
// applied after is refused stale and reverts nothing; the same revision
// with other content is refused same_revision.
func TestProvisionFollowsTheSourceNotTheHash(t *testing.T) {
	p := planServe(t)
	p.apply(t, planFile)
	second := revised(strings.Replace(planFile, "path: /photos", "path: /pictures", 1), 2)
	p.apply(t, second)
	sh, _, err := p.store.ShareNamed(t.Context(), "photos")
	if err != nil || sh.Path != "/pictures" || sh.Managed.Revision != 2 {
		t.Fatalf("photos after revision 2: path %q, mark %+v, %v; want /pictures at revision 2", sh.Path, sh.Managed, err)
	}
	if n := p.namespaceCount(t); n != 1 {
		t.Errorf("namespaces after revision 2: %d, want ns1 alone", n)
	}

	_, err = p.provision(t, planFile)
	wantRefused(t, "revision 1 after revision 2", err, "stale")
	_, err = p.provision(t, revised(planFile, 2))
	wantRefused(t, "revision 2 with other content", err, "same_revision")
	sh, _, err = p.store.ShareNamed(t.Context(), "photos")
	if err != nil || sh.Path != "/pictures" {
		t.Errorf("photos after the refusals: path %q, %v; want /pictures kept", sh.Path, err)
	}
}

// A file declaring a record another source manages is refused, and the
// record keeps its source: a user, which its write rebuilds from the stored
// record, and a grant, which its write builds anew, holding no mark.
func TestProvisionRefusesAnotherSourcesRecord(t *testing.T) {
	for _, tc := range []struct{ name, file, item string }{
		{"user", "source: other\nrevision: 1\nusers:\n  alice:\n    email: a@other\n", "users.alice"},
		{"user as it is stored", "source: other\nrevision: 1\nusers:\n  alice: {}\n", "users.alice"},
		{"grant", "source: other\nrevision: 1\ngrants:\n  photos:\n    - group: staff\n      access: read-write\n", `grants.photos[group "staff"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := planServe(t)
			p.apply(t, planFile)
			_, err := p.provision(t, tc.file)
			wantRefused(t, "another source declaring a "+tc.name, err, "other_source")
			if _, item, _ := api.ProvisionRefusal(err); item != tc.item {
				t.Errorf("another source declaring a %s: refusal names %q, want %q", tc.name, item, tc.item)
			}
			u, _, err := p.store.UserNamed(t.Context(), "alice")
			if err != nil || u.Managed.Source != planSource || u.Email != "" {
				t.Errorf("alice after the refusal: mark %+v, email %q, %v; want %s's, unchanged", u.Managed, u.Email, err, planSource)
			}
			g, _, err := p.store.GroupNamed(t.Context(), "staff")
			if err != nil {
				t.Fatal(err)
			}
			sh, _, err := p.store.ShareNamed(t.Context(), "photos")
			if err != nil {
				t.Fatal(err)
			}
			gr, _, err := p.store.ShareGrant(t.Context(), sh.ID, g.Principal)
			if err != nil || gr.Managed.Source != planSource || gr.Access.String() != "read" {
				t.Errorf("the grant to staff after the refusal: mark %+v, access %s, %v; want %s's read", gr.Managed, gr.Access, err, planSource)
			}
		})
	}
}

// A create-only field the file states otherwise is left and reported, and
// the rest of the file is applied.
func TestProvisionReportsACreateOnlyField(t *testing.T) {
	p := planServe(t)
	p.apply(t, planFile)
	second := revised(strings.Replace(planFile, "    path: /photos\n", "    path: /pix\n    case_sensitivity: insensitive\n", 1), 2)
	rep := p.apply(t, second)
	for _, it := range rep {
		if it.Kind == entity.ResourceShare && it.Name == "photos" && (it.Action != "replace" || !slices.Equal(it.CreateOnly, []api.CreateOnlyField{{Field: "spec.case_sensitivity", File: "insensitive", Record: "sensitive"}})) {
			t.Errorf("share photos: action %s, create-only %v; want replace reporting spec.case_sensitivity, the file's insensitive and the record's sensitive", it.Action, it.CreateOnly)
		}
	}
	sh, _, err := p.store.ShareNamed(t.Context(), "photos")
	if err != nil || sh.Path != "/pix" || sh.Fold != entity.FoldIdentity {
		t.Errorf("photos after the apply: path %q, fold %v, %v; want /pix, kept sensitive", sh.Path, sh.Fold, err)
	}
}

// racing is a fault wrapper of the real control plane: it answers nothing
// itself, and commits one API write, during, while the first apply's
// transaction is open, after the apply's function has read and written all
// it does and before it commits. An apply's write is the one with More set;
// during's own write sets none, so it never reaches the hook again.
type racing struct {
	metadata.ControlPlane
	once   sync.Once
	during func()
}

func (r *racing) Write(ctx context.Context, meta entity.WriteMeta, fn func(entity.ControlPlaneTx) error) error {
	if meta.More == nil {
		return r.ControlPlane.Write(ctx, meta, fn)
	}
	return r.ControlPlane.Write(ctx, meta, func(tx entity.ControlPlaneTx) error {
		err := fn(tx)
		r.once.Do(r.during)
		return err
	})
}

// An API write committed between the apply's reads and its commit makes the
// apply retry, and is not lost: a group created through the API meanwhile
// and the file's group both hold their own gid.
func TestProvisionRetriesOverAConcurrentWrite(t *testing.T) {
	var race *racing
	p := planServeWith(t, nil, func(d *api.Deps) {
		race = &racing{ControlPlane: d.Store.(metadata.ControlPlane)}
		d.Store = race
	})
	race.during = func() {
		if r := p.do(t, http.MethodPost, "/api/v1/groups", `{"spec":{"name":"eve"}}`, "Idempotency-Key", "eve"); r.status != http.StatusCreated {
			t.Errorf("POST /groups eve during the apply: %d %s, want 201", r.status, r.body)
		}
	}
	p.apply(t, planFile)
	eve, ok, err := p.store.GroupNamed(t.Context(), "eve")
	if err != nil || !ok {
		t.Fatalf("group eve after the apply: %v, %v; want it kept", ok, err)
	}
	staff, ok, err := p.store.GroupNamed(t.Context(), "staff")
	if err != nil || !ok || staff.Managed.Source != planSource {
		t.Fatalf("group staff after the apply: %v, %+v, %v; want it written and marked", ok, staff.Managed, err)
	}
	if fmt.Sprint(eve.IDs) == fmt.Sprint(staff.IDs) {
		t.Errorf("groups eve and staff hold one gid %v, want each its own", eve.IDs)
	}
}

// A conflict retry takes the version its first attempt sealed and seals
// none again: the credential's reference names another value by the retry,
// yet the store's credential opens to the value the first attempt read. An
// apply that sealed on every attempt commits the second value.
func TestProvisionRetryKeepsTheFirstSeal(t *testing.T) {
	const rotated = `{"access_key_id":"AKID2","secret_access_key":"s2"}`
	var race *racing
	p := planServeWith(t, nil, func(d *api.Deps) {
		race = &racing{ControlPlane: d.Store.(metadata.ControlPlane)}
		d.Store = race
	})
	race.during = func() {
		t.Setenv("CRED", rotated)
		if r := p.do(t, http.MethodPost, "/api/v1/groups", `{"spec":{"name":"eve"}}`, "Idempotency-Key", "eve"); r.status != http.StatusCreated {
			t.Errorf("POST /groups eve during the apply: %d %s, want 201", r.status, r.body)
		}
	}
	rep := p.apply(t, planFile)
	if _, ok, err := p.store.GroupNamed(t.Context(), "eve"); err != nil || !ok {
		t.Fatalf("group eve after the apply: %v, %v; want the concurrent write kept, so the apply retried", ok, err)
	}
	var store []byte
	for _, it := range rep {
		if it.Kind == entity.ResourceRemoteStore && it.Name == "main" {
			store = it.Ref
		}
	}
	scope := entity.SettingScope{Kind: entity.ScopeRemote, ID: [16]byte(store)}
	row, ok, err := p.store.Setting(t.Context(), scope, "remote.credential")
	if err != nil || !ok {
		t.Fatalf("store main's credential row: %v, %v", ok, err)
	}
	var ref entity.SecretRef
	if err := json.Unmarshal(row.Value, &ref); err != nil {
		t.Fatalf("store main's credential row %s: %v", row.Value, err)
	}
	got, err := p.sealer.Open(t.Context(), entity.SecretRemoteCredential, entity.SecretOwner{Scope: scope, Key: "remote.credential"}, ref)
	if err != nil {
		t.Fatalf("open store main's credential: %v", err)
	}
	if string(got) != planCredential {
		t.Errorf("store main's credential after a retried apply opens to %q, want %q, the value its first attempt sealed", got, planCredential)
	}
}

// A store setting the next revision stops stating is removed, and the
// store is audited for it: the removed key has no item of its own.
func TestProvisionAuditsAStoreSettingRemoved(t *testing.T) {
	p := planServe(t)
	with := strings.Replace(planFile, "      remote.bucket: bucket-1\n", "      remote.bucket: bucket-1\n      remote.region: eu-west-1\n", 1)
	var store []byte
	for _, it := range p.apply(t, with) {
		if it.Kind == entity.ResourceRemoteStore {
			store = it.Ref
		}
	}
	scope := entity.SettingScope{Kind: entity.ScopeRemote, ID: [16]byte(store)}
	if _, ok := p.settingRow(t, scope, "remote.region"); !ok {
		t.Fatal("store main's remote.region after revision 1: no row, want it written")
	}
	before := len(p.audits(t))
	p.apply(t, revised(planFile, 2))
	if v, ok := p.settingRow(t, scope, "remote.region"); ok {
		t.Fatalf("store main's remote.region after revision 2 dropped it: %s, want no row", v)
	}
	found := false
	for _, a := range p.audits(t)[before:] {
		found = found || a.Target.Kind == entity.ResourceRemoteStore && bytes.Equal(a.Target.ID, store)
	}
	if !found {
		t.Errorf("revision 2's audit records name no store main, want one for the remote.region it removed")
	}
}

// A store's credential whose referenced value changed is refused whole as
// the API refuses a second credential, naming the credential's item.
func TestProvisionRefusesAChangedStoreCredential(t *testing.T) {
	p := planServe(t)
	p.apply(t, planFile)
	t.Setenv("CRED", `{"access_key_id":"AKID2","secret_access_key":"s2"}`)
	_, err := p.provision(t, revised(planFile, 2))
	reason, item, ok := api.ProvisionRefusal(err)
	if !ok || reason != "refused" || item != "stores.main.settings.remote.credential" {
		t.Fatalf("revision 2 with the credential's value changed: %v; want refused naming stores.main.settings.remote.credential", err)
	}
}

// An apply whose commit fails after its first record's keys leaves nothing
// of the file readable, on Badger on disk.
func TestProvisionFaultedCommitWritesNothing(t *testing.T) {
	disk := newOnDisk(t)
	p := planServeWith(t, disk.use, nil)
	errCommit := errors.New("the commit fails")
	sched, err := sim.NewSchedule(1, nil, sim.Rule{Op: kvtest.OpSet, Key: "AU‖*", Count: 1, Action: sim.FaultAction{Err: errCommit}})
	if err != nil {
		t.Fatal(err)
	}
	disk.fault.SetFault(sched)
	if _, err := p.provision(t, planFile); !errors.Is(err, errCommit) {
		t.Fatalf("the apply with its commit faulted: %v, want %v", err, errCommit)
	}
	disk.fault.SetFault(nil)
	if _, ok, err := disk.cp.UserNamed(t.Context(), "alice"); err != nil || ok {
		t.Errorf("user alice after the faulted apply: %v, %v; want nothing written", ok, err)
	}
	if _, ok, err := disk.cp.ShareNamed(t.Context(), "photos"); err != nil || ok {
		t.Errorf("share photos after the faulted apply: %v, %v; want nothing written", ok, err)
	}
	if err := disk.cp.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		if _, ok, err := tx.ProvisionSource(planSource); err != nil || ok {
			return fmt.Errorf("the source's record after the faulted apply: %v, %v; want none", ok, err)
		}
		return nil
	}); err != nil {
		t.Error(err)
	}
}

// tooLargeMemTable is the memtable of the store a file is too large for:
// the smallest Badger takes with its value threshold, about 13,000 entries
// a transaction. A file declaring that many users passes it, each user
// writing several keys.
const tooLargeMemTable = 8 << 20

// A file whose writes pass what one transaction of the store commits is
// refused too_large, naming the limit, with nothing written.
func TestProvisionRefusesAFileTooLarge(t *testing.T) {
	db, err := badgerkv.Open(badgerkv.Options{Dir: t.TempDir(), NodeID: testNode, MemTableSize: tooLargeMemTable, Clock: sim.NewTestClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)).Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := metadata.Init(t.Context(), db, uuid.New()); err != nil {
		t.Fatal(err)
	}
	st, err := metadata.Open(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	cp := st.ControlPlane()
	p := planServeWith(t, func(d *api.Deps) { d.Store = cp }, nil)
	var b strings.Builder
	b.WriteString("source: test\nrevision: 1\nusers:\n")
	for i := range db.Limits().TxnEntries {
		fmt.Fprintf(&b, "  u%d: {}\n", i)
	}
	_, err = p.provision(t, b.String())
	wantRefused(t, "a file past the store's limits", err, "too_large")
	if !strings.Contains(err.Error(), "limit") {
		t.Errorf("the refusal %q names no limit", err)
	}
	if _, ok, err := cp.UserNamed(t.Context(), "u0"); err != nil || ok {
		t.Errorf("user u0 after the refusal: %v, %v; want nothing written", ok, err)
	}
}
