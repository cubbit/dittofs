package metadatatest

import (
	"bytes"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// UserRecords and GroupRecords walk the records in ID order, a machine and an
// unnamed record included and a record marked deleted left out, and resume
// after the ID they are given, which they leave out.
func testUserGroupRecords(t *testing.T, kvo Opener) {
	s, _ := newStore(t, kvo)
	cp := s.ControlPlane()
	alice, unnamed, gone := user("alice", uid("1500")), user("", uid("1501")), user("gone", uid("1502"))
	m := machine(krb("host/build01@AD.EXAMPLE"))
	for _, u := range []entity.User{alice, unnamed, gone, m} {
		must(t, errOf(cp.PutUser(ctx, u, 0, entity.Alloc{})))
	}
	g, _, err := cp.User(ctx, gone.Principal)
	must(t, err)
	must(t, cp.DeleteUser(ctx, gone.Principal, g.Generation))
	staff, anon, dropped := group("staff"), group(""), group("dropped")
	for _, g := range []entity.Group{staff, anon, dropped} {
		must(t, errOf(cp.PutGroup(ctx, g, 0, entity.Alloc{})))
	}
	dg, _, err := cp.Group(ctx, dropped.Principal)
	must(t, err)
	must(t, cp.DeleteGroup(ctx, dropped.Principal, dg.Generation))

	byID := func(ps ...entity.Principal) []entity.PrincipalID {
		var ids []entity.PrincipalID
		for _, p := range ps {
			ids = append(ids, p.ID)
		}
		slices.SortFunc(ids, func(a, b entity.PrincipalID) int { return bytes.Compare(a[:], b[:]) })
		return ids
	}
	users := func(after entity.PrincipalID) []entity.PrincipalID {
		var ids []entity.PrincipalID
		for u, err := range cp.UserRecords(ctx, after) {
			must(t, err)
			ids = append(ids, u.Principal.ID)
		}
		return ids
	}
	groups := func(after entity.PrincipalID) []entity.PrincipalID {
		var ids []entity.PrincipalID
		for g, err := range cp.GroupRecords(ctx, after) {
			must(t, err)
			ids = append(ids, g.Principal.ID)
		}
		return ids
	}
	wantUsers := byID(alice.Principal, unnamed.Principal, m.Principal)
	if got := users(entity.PrincipalID{}); !slices.Equal(got, wantUsers) {
		t.Errorf("UserRecords from the first = %x, want %x: alice, the unnamed user and the machine in ID order, not the marked gone", got, wantUsers)
	}
	if got := users(wantUsers[0]); !slices.Equal(got, wantUsers[1:]) {
		t.Errorf("UserRecords after %x = %x, want %x", wantUsers[0], got, wantUsers[1:])
	}
	wantGroups := byID(staff.Principal, anon.Principal)
	if got := groups(entity.PrincipalID{}); !slices.Equal(got, wantGroups) {
		t.Errorf("GroupRecords from the first = %x, want %x: staff and the unnamed group in ID order, not the marked dropped", got, wantGroups)
	}
	if got := groups(wantGroups[0]); !slices.Equal(got, wantGroups[1:]) {
		t.Errorf("GroupRecords after %x = %x, want %x", wantGroups[0], got, wantGroups[1:])
	}
}

// Holding names the principal holding a uid or a gid, a user's or a
// group's, and none for a spelling no one holds or one a principal marked
// deleted held; it is read tracked, so a put of the spelling committing first
// makes the reading write run again and see its holder.
func testHolding(t *testing.T, kvo Opener) {
	for _, b := range kvo.backends() {
		t.Run(b.name, func(t *testing.T) {
			s, h := heldStore(t, b)
			cp := s.ControlPlane()
			alice, gone := user("alice", uid("1500")), user("gone", uid("1600"))
			for _, u := range []entity.User{alice, gone} {
				must(t, errOf(cp.PutUser(ctx, u, 0, entity.Alloc{})))
			}
			staff := entity.Group{Principal: entity.NewGroup(), Name: "staff", IDs: entity.ProtocolIDs{gid("1700"), freshSID()}}
			must(t, errOf(cp.PutGroup(ctx, staff, 0, entity.Alloc{})))
			g, _, err := cp.User(ctx, gone.Principal)
			must(t, err)
			must(t, cp.DeleteUser(ctx, gone.Principal, g.Generation))

			must(t, cp.Write(ctx, entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
				for _, c := range []struct {
					id   entity.ProtocolID
					want entity.Principal
					ok   bool
				}{
					{uid("1500"), alice.Principal, true},
					{gid("1700"), staff.Principal, true},
					{uid("1600"), entity.Principal{}, false},
					{uid("1700"), entity.Principal{}, false},
				} {
					if got, ok, err := tx.Holding(c.id); err != nil || ok != c.ok || got != c.want {
						t.Errorf("Holding(%s %s) = %v, %v, %v; want %v, %v", c.id.Scheme, c.id.Value, got, ok, err, c.want, c.ok)
					}
				}
				return nil
			}))

			late := user("late", uid("1800"))
			var seen entity.Principal
			attempts := 0
			outer, inner := race(h,
				func() error {
					return cp.Write(ctx, entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
						attempts++
						p, _, err := tx.Holding(uid("1800"))
						if err != nil {
							return err
						}
						seen = p
						return errOf(tx.PutNetgroup(entity.Netgroup{Name: "lab"}, 0))
					})
				},
				func() error { return errOf(cp.PutUser(ctx, late, 0, entity.Alloc{})) })
			must(t, inner)
			must(t, outer)
			if attempts != 2 || seen != late.Principal {
				t.Errorf("Holding(uid 1800) raced by its put: %d attempts, saw %v; want 2 attempts seeing late %v", attempts, seen, late.Principal)
			}
		})
	}
}
