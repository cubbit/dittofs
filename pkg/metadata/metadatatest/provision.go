package metadatatest

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
)

// siteSource is the provisioning source the cases below mark records with.
const siteSource = "site"

// managedBy is every record siteSource's index names, read in a write.
func managedBy(t *testing.T, cp metadata.ControlPlane) []entity.ResourceRef {
	t.Helper()
	var refs []entity.ResourceRef
	read(t, cp, func(tx entity.ControlPlaneTx) (err error) {
		refs, err = tx.ManagedBy(siteSource)
		return err
	})
	return refs
}

// timesNamed is how many of refs name want.
func timesNamed(refs []entity.ResourceRef, want entity.ResourceRef) int {
	n := 0
	for _, r := range refs {
		if r.Kind == want.Kind && bytes.Equal(r.ID, want.ID) {
			n++
		}
	}
	return n
}

// markable is one record of a kind a provisioning file may declare, and how
// to rewrite it with a mark: mark reads the record in tx, writes it back
// with m at the generation it read, and returns the mark the record then
// reads with.
type markable struct {
	ref  entity.ResourceRef
	mark func(tx entity.ControlPlaneTx, m entity.Managed) (entity.Managed, error)
}

// markables puts one record of every kind a file may declare and returns
// each with its rewrite.
func markables(t *testing.T, cp metadata.ControlPlane) []markable {
	t.Helper()
	u, g, sh := user("alice"), group("staff"), share("photos", "/photos")
	ns := entity.Namespace{ID: entity.NewNamespaceID(), Store: testStore}
	inst := entity.Setting{Scope: instScope, Key: "k", Value: []byte("v")}
	must(t, errOf(cp.PutUser(ctx, u, 0, entity.Alloc{})))
	must(t, errOf(cp.PutGroup(ctx, g, 0, entity.Alloc{})))
	must(t, errOf(CreateShare(ctx, cp, sh)))
	must(t, errOf(cp.PutNamespace(ctx, ns, 0)))
	must(t, errOf(cp.SetGrant(ctx, entity.ShareGrant{Share: sh.ID, Principal: u.Principal, Access: entity.AccessRead}, 0)))
	must(t, errOf(cp.SetQuota(ctx, sh.ID, entity.Quota{Principal: u.Principal, Hard: entity.Limit{Bytes: 10}}, 0)))
	must(t, errOf(cp.PutSetting(ctx, inst, 0)))
	pair := append(sh.ID[:], u.Principal.ID[:]...)
	return []markable{
		{entity.ResourceRef{Kind: entity.ResourceUser, ID: u.Principal.ID[:]}, func(tx entity.ControlPlaneTx, m entity.Managed) (entity.Managed, error) {
			x, _, err := tx.User(u.Principal)
			if err != nil {
				return m, err
			}
			x.Managed = m
			if _, err := tx.PutUser(x, x.Generation, entity.Alloc{}); err != nil {
				return m, err
			}
			x, _, err = tx.User(u.Principal)
			return x.Managed, err
		}},
		{entity.ResourceRef{Kind: entity.ResourceGroup, ID: g.Principal.ID[:]}, func(tx entity.ControlPlaneTx, m entity.Managed) (entity.Managed, error) {
			x, _, err := tx.Group(g.Principal)
			if err != nil {
				return m, err
			}
			x.Managed = m
			if _, err := tx.PutGroup(x, x.Generation, entity.Alloc{}); err != nil {
				return m, err
			}
			x, _, err = tx.Group(g.Principal)
			return x.Managed, err
		}},
		{entity.ResourceRef{Kind: entity.ResourceShare, ID: sh.ID[:]}, func(tx entity.ControlPlaneTx, m entity.Managed) (entity.Managed, error) {
			x, _, err := tx.Share(sh.ID)
			if err != nil {
				return m, err
			}
			x.Managed = m
			if _, err := tx.PutShare(x, x.Generation); err != nil {
				return m, err
			}
			x, _, err = tx.Share(sh.ID)
			return x.Managed, err
		}},
		{entity.ResourceRef{Kind: entity.ResourceNamespace, ID: ns.ID[:]}, func(tx entity.ControlPlaneTx, m entity.Managed) (entity.Managed, error) {
			x, _, err := tx.Namespace(ns.ID)
			if err != nil {
				return m, err
			}
			x.Managed = m
			if _, err := tx.PutNamespace(x, x.Generation); err != nil {
				return m, err
			}
			x, _, err = tx.Namespace(ns.ID)
			return x.Managed, err
		}},
		{entity.ResourceRef{Kind: entity.ResourceGrant, ID: pair}, func(tx entity.ControlPlaneTx, m entity.Managed) (entity.Managed, error) {
			x, _, err := tx.Grant(sh.ID, u.Principal)
			if err != nil {
				return m, err
			}
			x.Managed = m
			if _, err := tx.SetGrant(x, x.Version); err != nil {
				return m, err
			}
			x, _, err = tx.Grant(sh.ID, u.Principal)
			return x.Managed, err
		}},
		{entity.ResourceRef{Kind: entity.ResourceQuota, ID: pair}, func(tx entity.ControlPlaneTx, m entity.Managed) (entity.Managed, error) {
			x, _, err := tx.Quota(sh.ID, u.Principal)
			if err != nil {
				return m, err
			}
			x.Managed = m
			if _, err := tx.SetQuota(sh.ID, x, x.Version); err != nil {
				return m, err
			}
			x, _, err = tx.Quota(sh.ID, u.Principal)
			return x.Managed, err
		}},
		{entity.SettingRef(instScope, inst.Key), func(tx entity.ControlPlaneTx, m entity.Managed) (entity.Managed, error) {
			x, _, err := tx.Setting(instScope, inst.Key)
			if err != nil {
				return m, err
			}
			x.Managed = m
			if _, err := tx.PutSetting(x, x.Generation); err != nil {
				return m, err
			}
			x, _, err = tx.Setting(instScope, inst.Key)
			return x.Managed, err
		}},
	}
}

// A record of every kind a file may declare, written with a mark, reads back
// with it and is named by its source's index; written again at the next
// revision it is named once; rewritten with the zero mark, it reads back
// unmanaged and the index no longer names it.
func testManagedMarks(t *testing.T, kvo Opener) {
	s, _ := newStore(t, kvo)
	cp := s.ControlPlane()
	for _, r := range markables(t, cp) {
		t.Run(r.ref.Kind.String(), func(t *testing.T) {
			for _, m := range []entity.Managed{
				{Source: siteSource, Name: r.ref.Kind.String(), Revision: 1, Hash: [32]byte{31: 1}},
				{Source: siteSource, Name: r.ref.Kind.String(), Revision: 2, Hash: [32]byte{31: 2}},
			} {
				var got entity.Managed
				read(t, cp, func(tx entity.ControlPlaneTx) (err error) { got, err = r.mark(tx, m); return err })
				if got != m {
					t.Errorf("%s written with mark %+v: reads back %+v", r.ref.Kind, m, got)
				}
				if refs := managedBy(t, cp); timesNamed(refs, r.ref) != 1 {
					t.Errorf("%s marked at revision %d: ManagedBy = %v, want it named once", r.ref.Kind, m.Revision, refs)
				}
			}
			var got entity.Managed
			read(t, cp, func(tx entity.ControlPlaneTx) (err error) { got, err = r.mark(tx, entity.Managed{}); return err })
			if !got.IsZero() {
				t.Errorf("%s written with the zero mark: reads back %+v", r.ref.Kind, got)
			}
			if refs := managedBy(t, cp); timesNamed(refs, r.ref) != 0 {
				t.Errorf("%s unmarked: ManagedBy = %v, still names it", r.ref.Kind, refs)
			}
		})
	}
}

// A mark names a source and a declaring name, or nothing: one without its
// name, or with fields but no source, is refused and nothing is written.
func testManagedMarkShape(t *testing.T, kvo Opener) {
	s, _ := newStore(t, kvo)
	cp := s.ControlPlane()
	for name, m := range map[string]entity.Managed{
		"a source without a name": {Source: siteSource},
		"a name without a source": {Name: "alice"},
		"a revision alone":        {Revision: 1},
	} {
		// a fresh user each time, so one written by mistake does not hold the name
		u := user("alice")
		u.Managed = m
		if _, err := cp.PutUser(ctx, u, 0, entity.Alloc{}); !merrs.IsInvalidArgumentError(err) {
			t.Errorf("user marked with %s: %v, want invalid argument", name, err)
		}
		if _, err := s.Principals().User(ctx, u.Principal); err == nil {
			t.Errorf("user marked with %s: written, want absent", name)
		}
	}
	if refs := managedBy(t, cp); len(refs) != 0 {
		t.Errorf("after refused marks: ManagedBy = %v, want none", refs)
	}
}

// A source's declaring name names one record of a kind: a second record
// marked with it is refused while the first holds it, and taken once the
// first's deletion is marked, before its rows are dropped.
func testManagedNameIsOneRecord(t *testing.T, kvo Opener) {
	s, _ := newStore(t, kvo)
	cp := s.ControlPlane()
	m := entity.Managed{Source: siteSource, Name: "alice", Revision: 1}
	first, second := user("alice"), user("alicia")
	first.Managed, second.Managed = m, m
	must(t, errOf(cp.PutUser(ctx, first, 0, entity.Alloc{})))
	if _, err := cp.PutUser(ctx, second, 0, entity.Alloc{}); !merrs.IsConflictError(err) {
		t.Errorf("a second user marked %q by %s: %v, want a conflict", m.Name, m.Source, err)
	}
	must(t, cp.DeleteUser(ctx, first.Principal, userGeneration(t, s, first.Principal)))
	if _, err := cp.PutUser(ctx, second, 0, entity.Alloc{}); err != nil {
		t.Fatalf("a second user marked %q once the first's deletion is marked: %v, want it written", m.Name, err)
	}
	refs := managedBy(t, cp)
	want := entity.ResourceRef{Kind: entity.ResourceUser, ID: second.Principal.ID[:]}
	if len(refs) != 1 || timesNamed(refs, want) != 1 {
		t.Errorf("after the first user's deletion: ManagedBy = %v, want only %v", refs, want)
	}
}

// A managed grant that a principal's deletion drops in its batches, which
// never read the mark, gives up its declaring name to a new grant, and is not
// named by the index afterwards.
func testManagedByDropsGoneRecords(t *testing.T, kvo Opener) {
	s, _ := newStore(t, kvo)
	cp := s.ControlPlane()
	u, sh := user("alice"), share("photos", "/photos")
	must(t, errOf(cp.PutUser(ctx, u, 0, entity.Alloc{})))
	must(t, errOf(CreateShare(ctx, cp, sh)))
	grant := entity.ShareGrant{Share: sh.ID, Principal: u.Principal, Access: entity.AccessRead,
		Managed: entity.Managed{Source: siteSource, Name: "photos/alice", Revision: 1}}
	must(t, errOf(cp.SetGrant(ctx, grant, 0)))
	ref := entity.ResourceRef{Kind: entity.ResourceGrant, ID: append(sh.ID[:], u.Principal.ID[:]...)}
	if refs := managedBy(t, cp); timesNamed(refs, ref) != 1 {
		t.Fatalf("managed grant: ManagedBy = %v, want %v", refs, ref)
	}
	must(t, deleted(s, cp.DeleteUser(ctx, u.Principal, userGeneration(t, s, u.Principal)), u.Principal))
	bob := user("bob")
	must(t, errOf(cp.PutUser(ctx, bob, 0, entity.Alloc{})))
	grant.Principal = bob.Principal
	if _, err := cp.SetGrant(ctx, grant, 0); err != nil {
		t.Fatalf("a new grant marked %q once the old one was dropped: %v, want it written", grant.Managed.Name, err)
	}
	refs := managedBy(t, cp)
	want := entity.ResourceRef{Kind: entity.ResourceGrant, ID: append(sh.ID[:], bob.Principal.ID[:]...)}
	if len(refs) != 1 || timesNamed(refs, want) != 1 {
		t.Errorf("after its principal's deletion dropped the grant: ManagedBy = %v, want only the new grant %v", refs, want)
	}
}

// A source's record reads back as written, is told from a source whose name
// it prefixes, and is not one of the records the source manages; a record
// with no name is refused.
func testProvisionSource(t *testing.T, kvo Opener) {
	s, _ := newStore(t, kvo)
	cp := s.ControlPlane()
	want := entity.ProvisionSource{Name: siteSource, Revision: 4, Hash: [32]byte{31: 4}}
	read(t, cp, func(tx entity.ControlPlaneTx) error {
		if _, ok, err := tx.ProvisionSource(siteSource); err != nil || ok {
			t.Errorf("source before any apply: found %v, %v; want absent", ok, err)
		}
		if err := tx.PutProvisionSource(entity.ProvisionSource{Revision: 1}); !merrs.IsInvalidArgumentError(err) {
			t.Errorf("source with no name: %v, want invalid argument", err)
		}
		return tx.PutProvisionSource(want)
	})
	read(t, cp, func(tx entity.ControlPlaneTx) error {
		got, ok, err := tx.ProvisionSource(siteSource)
		if err != nil || !ok || got != want {
			t.Errorf("source %s: %+v, %v, %v; want %+v", siteSource, got, ok, err, want)
		}
		if _, ok, err := tx.ProvisionSource(siteSource[:len(siteSource)-1]); err != nil || ok {
			t.Errorf("source named by a prefix of %s: found %v, %v; want absent", siteSource, ok, err)
		}
		return nil
	})
	if refs := managedBy(t, cp); len(refs) != 0 {
		t.Errorf("a source with only its record: ManagedBy = %v, want none", refs)
	}
}

// The further audit records a write's function appends commit with its
// change and its first record, every one of them; one refused refuses the
// whole write, so none of the records, and not the change, is there.
func testWriteMoreAllOrNothing(t *testing.T, kvo Opener) {
	s, _ := newStore(t, kvo)
	cp := s.ControlPlane()
	target := entity.ResourceRef{Kind: entity.ResourceUser}
	const further = 3
	write := func(u entity.User, last entity.ResourceRef) error {
		more := []entity.AuditRecord{}
		return cp.Write(ctx, entity.WriteMeta{Audit: &entity.AuditRecord{Source: "first", Target: target}, More: &more},
			func(tx entity.ControlPlaneTx) error {
				for i := range further {
					r := entity.AuditRecord{Source: "further", Target: target}
					if i == further-1 {
						r.Target = last
					}
					more = append(more, r)
				}
				return errOf(tx.PutUser(u, 0, entity.Alloc{}))
			})
	}
	unknown := entity.ResourceRef{Kind: entity.ResourceSession + 1}
	refused := user("bob")
	if err := write(refused, unknown); !merrs.IsInvalidArgumentError(err) {
		t.Fatalf("write whose last further record targets kind %d: %v, want invalid argument", unknown.Kind, err)
	}
	if _, err := s.Principals().User(ctx, refused.Principal); err == nil {
		t.Errorf("user after a write whose further record was refused: found, want absent")
	}
	if got := audits(t, cp, entity.AuditFilter{}); len(got) != 0 {
		t.Errorf("audit records after a refused write: got %d, want 0", len(got))
	}
	alice := user("alice")
	must(t, write(alice, target))
	if _, err := s.Principals().User(ctx, alice.Principal); err != nil {
		t.Errorf("user after a write with %d further records: %v, want found", further, err)
	}
	got := audits(t, cp, entity.AuditFilter{})
	sources := map[string]int{}
	for _, a := range got {
		sources[a.Source]++
	}
	if sources["first"] != 1 || sources["further"] != further {
		t.Errorf("audit records after a write with %d further records: by source %v, want first 1, further %d", further, sources, further)
	}
}

// A managed grant, quota and setting deleted and written again at the same
// key without a mark are not named by the index: the deletion took the row
// with it, so the new record is not read as the old one's.
func testManagedRecordDeletedThenRewritten(t *testing.T, kvo Opener) {
	s, _ := newStore(t, kvo)
	cp := s.ControlPlane()
	u, sh := user("alice"), share("photos", "/photos")
	must(t, errOf(cp.PutUser(ctx, u, 0, entity.Alloc{})))
	must(t, errOf(CreateShare(ctx, cp, sh)))
	m := func(name string) entity.Managed { return entity.Managed{Source: siteSource, Name: name, Revision: 1} }
	pair := append(sh.ID[:], u.Principal.ID[:]...)

	grant := entity.ShareGrant{Share: sh.ID, Principal: u.Principal, Access: entity.AccessRead, Managed: m("grant")}
	v, err := cp.SetGrant(ctx, grant, 0)
	must(t, err)
	must(t, cp.DeleteGrant(ctx, sh.ID, u.Principal, v))
	grant.Managed = entity.Managed{}
	must(t, errOf(cp.SetGrant(ctx, grant, 0)))

	limited := entity.Quota{Principal: u.Principal, Hard: entity.Limit{Bytes: 10}, Managed: m("quota")}
	v, err = cp.SetQuota(ctx, sh.ID, limited, 0)
	must(t, err)
	must(t, errOf(cp.SetQuota(ctx, sh.ID, entity.Quota{Principal: u.Principal}, v)))
	limited.Managed = entity.Managed{}
	must(t, errOf(cp.SetQuota(ctx, sh.ID, limited, 0)))

	set := entity.Setting{Scope: instScope, Key: "k", Value: []byte("v"), Managed: m("setting")}
	v, err = cp.PutSetting(ctx, set, 0)
	must(t, err)
	must(t, cp.DeleteSetting(ctx, instScope, set.Key, v))
	set.Managed = entity.Managed{}
	must(t, errOf(cp.PutSetting(ctx, set, 0)))

	refs := managedBy(t, cp)
	for _, ref := range []entity.ResourceRef{
		{Kind: entity.ResourceGrant, ID: pair}, {Kind: entity.ResourceQuota, ID: pair}, entity.SettingRef(instScope, set.Key),
	} {
		if timesNamed(refs, ref) != 0 {
			t.Errorf("%s deleted while managed, then written unmanaged: ManagedBy = %v, still names it", ref.Kind, refs)
		}
	}
}

// A record whose mark moves to another declaring name gives up the old
// one: the index names it once, and another record can take the old name.
func testManagedNameMoves(t *testing.T, kvo Opener) {
	s, _ := newStore(t, kvo)
	cp := s.ControlPlane()
	first, second := user("alice"), user("alicia")
	first.Managed = entity.Managed{Source: siteSource, Name: "a", Revision: 1}
	must(t, errOf(cp.PutUser(ctx, first, 0, entity.Alloc{})))
	first.Managed.Name = "b"
	must(t, errOf(cp.PutUser(ctx, first, userGeneration(t, s, first.Principal), entity.Alloc{})))
	second.Managed = entity.Managed{Source: siteSource, Name: "a", Revision: 1}
	if _, err := cp.PutUser(ctx, second, 0, entity.Alloc{}); err != nil {
		t.Fatalf("a second user marked %q once the first moved to %q: %v, want it written", "a", "b", err)
	}
	refs := managedBy(t, cp)
	for _, u := range []entity.User{first, second} {
		if n := timesNamed(refs, entity.ResourceRef{Kind: entity.ResourceUser, ID: u.Principal.ID[:]}); n != 1 {
			t.Errorf("user %s: named %d times by ManagedBy = %v, want once", u.Name, n, refs)
		}
	}
}

// A group's and a share's deletion take their mark at the deletion's mark,
// before their rows are dropped: the index no longer names either, and a
// new share can take the removed share's declaring name.
func testManagedDeletionMarks(t *testing.T, kvo Opener) {
	s, _ := newStore(t, kvo)
	cp := s.ControlPlane()
	m := func(name string) entity.Managed { return entity.Managed{Source: siteSource, Name: name, Revision: 1} }
	g := group("staff")
	g.Managed = m("staff")
	must(t, errOf(cp.PutGroup(ctx, g, 0, entity.Alloc{})))
	old := share("photos", "/photos")
	old.Managed = m("photos")
	gen, err := CreateShare(ctx, cp, old)
	must(t, err)
	var gg entity.Group
	read(t, cp, func(tx entity.ControlPlaneTx) (err error) { gg, _, err = tx.Group(g.Principal); return err })
	must(t, cp.DeleteGroup(ctx, g.Principal, gg.Generation))
	must(t, cp.DeleteShare(ctx, old.ID, entity.SnapshotsRefuse, gen))
	fresh := share("photos", "/photos")
	fresh.Managed = m("photos")
	if _, err := CreateShare(ctx, cp, fresh); err != nil {
		t.Fatalf("a new share marked %q while the old one is removed: %v, want it written", "photos", err)
	}
	refs := managedBy(t, cp)
	want := entity.ResourceRef{Kind: entity.ResourceShare, ID: fresh.ID[:]}
	if len(refs) != 1 || timesNamed(refs, want) != 1 {
		t.Errorf("after the group's and the old share's deletion marks: ManagedBy = %v, want only the new share %v", refs, want)
	}
}

// A share's own quota is named by the share's ID, a principal's by the
// share's then the principal's; a project quota is refused a mark.
func testManagedQuotaRefs(t *testing.T, kvo Opener) {
	s, _ := newStore(t, kvo)
	cp := s.ControlPlane()
	u, sh := user("alice"), share("photos", "/photos")
	must(t, errOf(cp.PutUser(ctx, u, 0, entity.Alloc{})))
	must(t, errOf(CreateShare(ctx, cp, sh)))
	limit := entity.Limit{Bytes: 10}
	m := func(name string) entity.Managed { return entity.Managed{Source: siteSource, Name: name, Revision: 1} }
	must(t, errOf(cp.SetQuota(ctx, sh.ID, entity.Quota{Hard: limit, Managed: m("photos")}, 0)))
	must(t, errOf(cp.SetQuota(ctx, sh.ID, entity.Quota{Principal: u.Principal, Hard: limit, Managed: m("photos/alice")}, 0)))
	if _, err := cp.SetQuota(ctx, sh.ID, entity.Quota{Project: 7, Hard: limit, Managed: m("photos/7")}, 0); !merrs.IsInvalidArgumentError(err) {
		t.Errorf("a marked project quota: %v, want invalid argument", err)
	}
	refs := managedBy(t, cp)
	for _, want := range []entity.ResourceRef{
		{Kind: entity.ResourceQuota, ID: sh.ID[:]},
		{Kind: entity.ResourceQuota, ID: append(sh.ID[:], u.Principal.ID[:]...)},
	} {
		if timesNamed(refs, want) != 1 {
			t.Errorf("quota %x: ManagedBy = %v, want it named once", want.ID, refs)
		}
	}
	if len(refs) != 2 {
		t.Errorf("ManagedBy = %v, want the share's and the principal's quota only", refs)
	}
}
