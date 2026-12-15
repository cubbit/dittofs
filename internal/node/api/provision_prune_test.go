package api_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/node/api"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// withoutShares is planFile with its share, the grant and the quotas on it
// no longer declared: everything from the shares section on.
func withoutShares(revision int, prune bool) string {
	head := planFile[:strings.Index(planFile, "shares:\n")]
	if prune {
		head = strings.Replace(head, "revision: 1\n", "revision: 1\nprune: true\n", 1)
	}
	return revised(head, revision)
}

// reported is the action the report gives the item of kind and name, empty
// for none.
func reported(rep api.ProvisionReport, kind entity.ResourceKind, name string) (string, error) {
	for _, it := range rep.Items {
		if it.Kind == kind && it.Name == name {
			return it.Action, it.Refusal
		}
	}
	return "", nil
}

// photos is the share planFile declares.
func (p *planned) photos(t *testing.T) entity.ShareID {
	t.Helper()
	sh, ok, err := p.store.ShareNamed(t.Context(), "photos")
	if err != nil || !ok {
		t.Fatalf("share photos: %v, %v; want it", ok, err)
	}
	return sh.ID
}

// A record removed from the file without prune stays, its mark dropped, so
// an API write to it is accepted; the share's grant, quotas and setting go
// with it, each reported released.
func TestProvisionReleasesARecordRemoved(t *testing.T) {
	p := planServe(t)
	p.apply(t, planFile)
	id := p.photos(t)
	rep, err := p.provision(t, withoutShares(2, false))
	if err != nil {
		t.Fatalf("apply without the share: %v, want applied", err)
	}
	for _, it := range []struct {
		kind entity.ResourceKind
		name string
	}{
		{entity.ResourceShare, "photos"}, {entity.ResourceGrant, `photos/group "staff"`},
		{entity.ResourceQuota, "photos"}, {entity.ResourceQuota, `photos/user "alice"`},
		{entity.ResourceSetting, "shares.photos.settings.sh.note"},
	} {
		if got, _ := reported(rep, it.kind, it.name); got != "released" {
			t.Errorf("%s %s: reported %q, want released", it.kind, it.name, got)
		}
	}
	sh, _ := p.share(t, id)
	if !sh.Managed.IsZero() || sh.State != entity.ShareEnabled {
		t.Fatalf("share photos after: managed %+v, %v; want unmanaged and enabled", sh.Managed, sh.State)
	}
	g, _, err := p.store.GroupNamed(t.Context(), "staff")
	if err != nil {
		t.Fatal(err)
	}
	if gr, ok, err := p.store.ShareGrant(t.Context(), id, g.Principal); err != nil || !ok || !gr.Managed.IsZero() {
		t.Errorf("the grant to staff after: %+v, %v, %v; want kept, unmanaged", gr.Managed, ok, err)
	}
	loc := "/api/v1/shares/" + id.String()
	tag := p.do(t, http.MethodGet, loc, "").header.Get("ETag")
	if r := p.do(t, http.MethodPatch, loc, `{"spec":{"path":"/pics"}}`, "If-Match", tag); r.status != http.StatusOK {
		t.Errorf("PATCH of the released share: answered %d %s, want 200", r.status, r.body)
	}
}

// With prune, a share removed from the file has its removal started, with
// the operation its API delete starts; a reload during the removal applies
// nothing to the share, its grant, quotas or setting; and once the removal
// ends the share is gone.
func TestProvisionPrunesAShare(t *testing.T) {
	p := planServe(t)
	p.apply(t, planFile)
	id := p.photos(t)
	sh, _ := p.share(t, id)
	rep, err := p.provision(t, withoutShares(2, true))
	if err != nil {
		t.Fatalf("apply pruning the share: %v, want applied", err)
	}
	if got, _ := reported(rep, entity.ResourceShare, "photos"); got != "pruned" {
		t.Errorf("share photos: reported %q, want pruned", got)
	}
	if now, _ := p.share(t, id); now.State != entity.ShareRemoving {
		t.Fatalf("share photos after the prune: %v, want removing", now.State)
	}
	ops := p.started(t, apiv1.OpShareDelete, entity.ResourceShare, id[:])
	if len(ops) != 1 {
		t.Fatalf("operations removing share photos after the prune: %d, want one share.delete", len(ops))
	}
	audited := false
	for _, a := range p.audits(t) {
		if a.Target.Kind == entity.ResourceShare && string(a.Target.ID) == string(id[:]) && string(a.Outcome) == ops[0] {
			audited = true
		}
	}
	if !audited {
		t.Errorf("no audit record of share photos' prune naming its operation %s", ops[0])
	}
	again, err := p.provision(t, withoutShares(3, true))
	if err != nil {
		t.Fatalf("a reload during the removal: %v, want applied", err)
	}
	for _, it := range again.Items {
		if it.Action == "pruned" || it.Action == "prune-refused" || it.Action == "released" {
			t.Errorf("a reload during the removal reported %s %s %s, want nothing of the share", it.Kind, it.Name, it.Action)
		}
	}
	p.removeToEnd(t, sh)
	if err := p.store.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		if _, ok, err := tx.Share(id); err != nil || ok {
			return fmt.Errorf("share photos after its removal: found %v, %v; want gone", ok, err)
		}
		return nil
	}); err != nil {
		t.Error(err)
	}
}

// started is the IDs of the operations of kind on the record of kind
// target and id.
func (p *planned) started(t *testing.T, kind apiv1.OpKind, target entity.ResourceKind, id []byte) []string {
	t.Helper()
	var out []string
	for op, err := range p.store.Operations(t.Context(), entity.OperationID{}) {
		if err != nil {
			t.Fatal(err)
		}
		if op.Kind == string(kind) && op.Target.Kind == target && string(op.Target.ID) == string(id) {
			out = append(out, entity.ShareID(op.ID).String())
		}
	}
	return out
}

// maxRemovalBatches bounds the batches a test drives one share's removal
// through; a share with a handful of records ends in a few.
const maxRemovalBatches = 64

// removeToEnd drives sh's removal through the store as the node's runner
// does on its one shard: a batch at a time, recording the shard offloaded at
// step 3 and forgotten at step 4, then dropping its files, until it is done.
func (p *planned) removeToEnd(t *testing.T, sh entity.Share) {
	t.Helper()
	const offloaded, forgotten = 3, 4 // the steps a removal waits on its shards at
	for i := 0; ; i++ {
		at, done, err := p.nodes.ContinueRemoval(t.Context(), sh.ID)
		switch {
		case err != nil:
			t.Fatalf("removal batch %d: %v", i, err)
		case done:
			return
		case i == maxRemovalBatches:
			t.Fatalf("the removal is not done after %d batches, at step %d", i, at)
		case at == offloaded:
			err = p.nodes.RecordShardRemoval(t.Context(), sh.ID, sh.Shard, entity.TagOffloaded)
		case at == forgotten:
			if err = p.nodes.RecordShardRemoval(t.Context(), sh.ID, sh.Shard, entity.TagForgotten); err == nil {
				_, err = p.nodes.ContinueShardRemoval(t.Context(), sh.ID, sh.Shard)
			}
		}
		if err != nil {
			t.Fatalf("removal at step %d: %v", at, err)
		}
	}
}

// With prune and nothing declared, every record the source marks is pruned
// as the API deletes it, but one the API refuses: the last enabled admin,
// whose delete writes before it refuses, and the namespace and the store a
// share being removed still names. Each refused record stays managed and is
// reported with its refusal, and the apply is not refused.
func TestProvisionReportsARefusedPrune(t *testing.T) {
	p := planServe(t)
	p.apply(t, strings.Replace(planFile, "  alice: {}\n", "  alice: {}\n  root: {role: admin}\n", 1))
	// The installation's own admin disabled, root is its last enabled one.
	if err := p.store.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		u, ok, err := tx.UserNamed("admin")
		if err != nil || !ok {
			return fmt.Errorf("the installation's admin: %v, %v", ok, err)
		}
		u.Disabled = true
		_, err = tx.PutUser(u, u.Generation, entity.Alloc{})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rep, err := p.provision(t, "source: test\nrevision: 2\nprune: true\n")
	if err != nil {
		t.Fatalf("apply pruning everything: %v, want applied", err)
	}
	for _, it := range []struct {
		kind    entity.ResourceKind
		name    string
		action  string
		refusal string
	}{
		{entity.ResourceShare, "photos", "pruned", ""},
		{entity.ResourceUser, "alice", "pruned", ""},
		{entity.ResourceGroup, "staff", "pruned", ""},
		{entity.ResourceUser, "root", "prune-refused", "last enabled admin"},
		{entity.ResourceNamespace, "ns1", "prune-refused", "a share names it"},
		{entity.ResourceRemoteStore, "main", "prune-refused", "a namespace names it"},
	} {
		got, refusal := reported(rep, it.kind, it.name)
		if got != it.action || it.refusal == "" && refusal != nil || it.refusal != "" && (refusal == nil || !strings.Contains(refusal.Error(), it.refusal)) {
			t.Errorf("%s %s: reported %q, %v; want %s naming %q", it.kind, it.name, got, refusal, it.action, it.refusal)
		}
	}
	root, ok, err := p.store.UserNamed(t.Context(), "root")
	if err != nil || !ok || root.Managed.Source != planSource {
		t.Errorf("user root after its refused prune: %+v, %v, %v; want kept, managed by %s", root.Managed, ok, err, planSource)
	}
	alice, staff := p.principal(t, rep, entity.ResourceUser, "alice"), p.principal(t, rep, entity.ResourceGroup, "staff")
	if _, ok, err := p.store.UserNamed(t.Context(), "alice"); err != nil || ok {
		t.Errorf("user alice after the prune: found %v, %v; want deleted", ok, err)
	}
	// One each, so the attempts the refusals abandoned started none.
	if ops := p.started(t, apiv1.OpUserDelete, entity.ResourceUser, alice); len(ops) != 1 {
		t.Errorf("operations deleting user alice: %d, want one user.delete", len(ops))
	}
	if ops := p.started(t, apiv1.OpGroupDelete, entity.ResourceGroup, staff); len(ops) != 1 {
		t.Errorf("operations deleting group staff: %d, want one group.delete", len(ops))
	}
}

// principal is the reference the report gives the item of kind and name.
func (p *planned) principal(t *testing.T, rep api.ProvisionReport, kind entity.ResourceKind, name string) []byte {
	t.Helper()
	for _, it := range rep.Items {
		if it.Kind == kind && it.Name == name {
			return it.Ref
		}
	}
	t.Fatalf("the report names no %s %s", kind, name)
	return nil
}

// storeOnly declares planFile's store and namespace alone.
const storeOnly = `source: test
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
`

// A store and a namespace removed from the file are released, their
// settings unmarked and kept, or with prune deleted whole, the namespace
// first and the store, no namespace naming it, after, each reported once.
func TestProvisionRemovesAStoreAndANamespace(t *testing.T) {
	for _, prune := range []bool{false, true} {
		t.Run(fmt.Sprintf("prune=%v", prune), func(t *testing.T) {
			p := planServe(t)
			created := p.apply(t, storeOnly)
			store := entity.SettingScope{Kind: entity.ScopeRemote, ID: [16]byte(p.principal(t, api.ProvisionReport{Items: created}, entity.ResourceRemoteStore, "main"))}
			ns := entity.SettingScope{Kind: entity.ScopeNamespace, ID: [16]byte(p.principal(t, api.ProvisionReport{Items: created}, entity.ResourceNamespace, "ns1"))}
			file := "source: test\nrevision: 2\n"
			want := map[string]string{"namespace ns1": "released", "setting namespaces.ns1.settings.ns.prefix": "released",
				"setting stores.main.settings.remote.endpoint": "released", "setting stores.main.settings.remote.bucket": "released",
				"setting stores.main.settings.remote.credential": "released"}
			if prune {
				file += "prune: true\n"
				want = map[string]string{"namespace ns1": "pruned", "remote-store main": "pruned"}
			}
			rep, err := p.provision(t, file)
			if err != nil {
				t.Fatalf("apply without the store: %v, want applied", err)
			}
			wantActions(t, rep.Items, want)
			for _, at := range []struct {
				scope entity.SettingScope
				key   string
			}{{store, "remote.endpoint"}, {ns, "ns.prefix"}} {
				st, ok, err := p.store.Setting(t.Context(), at.scope, at.key)
				if err != nil || ok != !prune || ok && !st.Managed.IsZero() {
					t.Errorf("%s after: found %v, managed %+v, %v; want found %v, unmanaged", at.key, ok, st.Managed, err, !prune)
				}
			}
		})
	}
}

// Removal acts only on the applying node's node-scoped records: a setting
// the source marks at another node's scope is left as it is, while the
// applying node's own is pruned.
func TestProvisionPrunesOnlyItsOwnNode(t *testing.T) {
	p := planServe(t)
	node := entity.ShareID(testNode).String()
	p.apply(t, planFile+"nodes:\n  "+node+":\n    settings:\n      nd.note: here\n")
	other := entity.SettingScope{Kind: entity.ScopeNode, ID: entity.NewShareID()}
	if err := p.store.Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		_, err := tx.PutSetting(entity.Setting{Scope: other, Key: "nd.note", Value: []byte(`"there"`),
			Managed: entity.Managed{Source: planSource, Name: "nodes." + entity.ShareID(other.ID).String() + ".settings.nd.note", Revision: 1}}, 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.provision(t, revised(strings.Replace(planFile, "revision: 1\n", "revision: 1\nprune: true\n", 1), 2)); err != nil {
		t.Fatalf("apply without the node's setting: %v, want applied", err)
	}
	if _, ok, err := p.store.Setting(t.Context(), entity.SettingScope{Kind: entity.ScopeNode, ID: testNode}, "nd.note"); err != nil || ok {
		t.Errorf("the applying node's nd.note: found %v, %v; want pruned", ok, err)
	}
	st, ok, err := p.store.Setting(t.Context(), other, "nd.note")
	if err != nil || !ok || st.Managed.Source != planSource {
		t.Errorf("another node's nd.note: %+v, %v, %v; want kept, managed by %s", st.Managed, ok, err, planSource)
	}
}
