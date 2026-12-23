package metadatatest

import (
	"maps"
	"strconv"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
)

// The domain SIDs and RIDs below are RFC 18 §4.7's: k = 11 is the first slice
// past SSSD's default ten helper slices.
const (
	idmapDomain      = "S-1-5-21-123-456-789"
	idmapOtherDomain = "S-1-5-21-1000-2000-515"
	pastK            = 11
	pastRID          = 2_200_000
)

// The installation's IDMap: the first domain SID is stored; an equal one
// writes nothing; a different one replaces it and clears the past table. A
// mint batch's past table raises each k as a maximum, never lowers it; a
// principal's delete leaves it; and the record reads back from a store
// opened again over the same data. Catches a codec dropping the record, a
// past table overwritten rather than raised, and a SID change keeping a
// past table of another domain. A batch judged against a record whose domain
// SID or past-table keys the stored one no longer holds is refused a
// conflict, writing nothing; one judged against the same keys, whatever
// RIDs they hold, commits. Catches a mint committing a formula ID judged
// under a plan the record no longer gives.
func testIDMapRecord(t *testing.T, kvo Opener) {
	s, c := newStore(t, kvo)
	setSID := func(sid string) {
		t.Helper()
		must(t, s.Minter().SetIDMapDomainSID(ctx, sid))
	}
	idmap := func(s *metadata.Store) entity.IDMap {
		t.Helper()
		in, err := s.Installation(ctx)
		must(t, err)
		return in.IDMap
	}
	check := func(step string, got entity.IDMap, sid string, past map[uint32]uint32) {
		t.Helper()
		if got.DomainSID != sid || !maps.Equal(got.PastTable, past) {
			t.Errorf("%s: IDMap = %+v, want DomainSID %q, PastTable %v", step, got, sid, past)
		}
	}

	setSID(idmapDomain)
	check("the first SID", idmap(s), idmapDomain, nil)
	c.Take()
	setSID(idmapDomain)
	if n := c.Take(); n.Sets != 0 {
		t.Errorf("an equal SID wrote %d keys, want 0", n.Sets)
	}

	for i, rid := range []uint32{pastRID, pastRID + 1, pastRID} {
		b := entity.MintBatch{Users: []entity.MintUser{mintUser("u" + strconv.Itoa(i))}, PastTable: map[uint32]uint32{pastK: rid}}
		must(t, s.Minter().Create(ctx, b))
	}
	check("three mints of RIDs 2200000, 2200001, 2200000", idmap(s), idmapDomain, map[uint32]uint32{pastK: pastRID + 1})

	u, err := s.Principals().ByName(ctx, entity.PrincipalUser, "u1")
	must(t, err)
	must(t, s.ControlPlane().DeleteUser(ctx, u, userGeneration(t, s, u)))
	check("a principal's delete", idmap(s), idmapDomain, map[uint32]uint32{pastK: pastRID + 1})

	again, err := metadata.Open(ctx, c)
	must(t, err)
	check("a store opened again", idmap(again), idmapDomain, map[uint32]uint32{pastK: pastRID + 1})

	held := map[uint32]uint32{pastK: pastRID + 1}
	for i, c := range []struct {
		name   string
		judged entity.IDMap
		ok     bool
	}{
		{"another domain SID", entity.IDMap{DomainSID: idmapOtherDomain, PastTable: held}, false},
		{"no past-table key", entity.IDMap{DomainSID: idmapDomain}, false},
		{"another past-table key", entity.IDMap{DomainSID: idmapDomain, PastTable: map[uint32]uint32{pastK + 1: pastRID}}, false},
		{"the same keys at a lower RID", entity.IDMap{DomainSID: idmapDomain, PastTable: map[uint32]uint32{pastK: pastRID}}, true},
	} {
		name := "j" + strconv.Itoa(i)
		b := entity.MintBatch{Users: []entity.MintUser{mintUser(name)}, PastTable: map[uint32]uint32{pastK: pastRID + 2}, Judged: &c.judged}
		err := s.Minter().Create(ctx, b)
		_, found := s.Principals().ByName(ctx, entity.PrincipalUser, name)
		switch {
		case c.ok && err != nil:
			t.Errorf("a batch judged against %s: %v, want committed", c.name, err)
		case !c.ok && !merrs.IsConflictError(err):
			t.Errorf("a batch judged against %s: %v, want a conflict", c.name, err)
		case !c.ok && found == nil:
			t.Errorf("a batch judged against %s and refused wrote its user", c.name)
		case !c.ok && !maps.Equal(idmap(s).PastTable, held):
			t.Errorf("a batch judged against %s and refused: PastTable = %v, want %v", c.name, idmap(s).PastTable, held)
		}
	}

	setSID(idmapOtherDomain)
	check("another SID", idmap(s), idmapOtherDomain, nil)
}
