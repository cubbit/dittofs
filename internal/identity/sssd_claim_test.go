package identity_test

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/cubbit/dittofs/pkg/auth/sid"
	pid "github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// dirUser stores a directory principal named name, bound to the entry ID
// name, holding e's domain's RID rid and uid n, as a mint under another
// source or settings left it.
func (e *sssdEnv) dirUser(t *testing.T, name string, rid, n uint32) entity.User {
	t.Helper()
	u := entity.User{Principal: entity.NewUser(), Name: name, IDs: entity.ProtocolIDs{
		{Scheme: entity.SchemeDir, Value: name},
		sidID(e.domain + "-" + strconv.FormatUint(uint64(rid), 10)),
		{Scheme: entity.SchemeUID, Value: strconv.FormatUint(uint64(n), 10)},
	}}
	if _, err := e.st.ControlPlane().PutUser(context.Background(), u, 0, entity.Alloc{}); err != nil {
		t.Fatalf("store directory principal %s with uid %d: %v", name, n, err)
	}
	return u
}

// sidStringOf is p's SID as Spell reads it, in its string form.
func (e *dirPrincipals) sidStringOf(t *testing.T, p entity.Principal) string {
	t.Helper()
	sp, err := e.spell(t, p, pid.SchemeSID)
	if err != nil {
		t.Fatalf("the SID of %v: %v", p, err)
	}
	return sid.FormatSID(&sp.SID)
}

// RFC 18 §10's "claimed number round trip", its claim half: a formula ID
// with no record is asked of the directory by SID and minted, and claimed
// again asks nothing; a number of a slice no free key holds, of the wrong
// kind, held by a principal whose SID maps elsewhere, or a SID's holder
// holding another number names no one; a number outside the span maps
// through the index, a directory principal's only inside the id_range; and
// nothing is asked by uidNumber under sssd, nor by SID under attributes.
// Catches a number guessed or minted on sight, a uidNumber kept from
// attributes still mapping, and the two sources mixed.
func TestClaimedNumberRoundTrip(t *testing.T) {
	for _, v := range formulaVectors {
		if v.group || v.want == 0 {
			continue
		}
		t.Run(v.name, func(t *testing.T) {
			e := newSSSD(t, v.domain, sssdSource(v.set), v.rng)
			e.entry(t, "e", v.rid, false, nil)
			sent := len(e.f.Queries())
			p := e.claimUID(t, v.want)
			if got, want := e.sidStringOf(t, p), v.domain+"-"+strconv.FormatUint(uint64(v.rid), 10); got != want {
				t.Fatalf("a claim of %d with no record names %v holding %s, want the holder of %s", v.want, p, got, want)
			}
			if got := e.stored(t, p, entity.SchemeUID); got != v.want {
				t.Errorf("a claim of %d minted uid %d, want %d", v.want, got, v.want)
			}
			if len(e.f.Queries()) == sent {
				t.Errorf("a claim of %d with no record sent no query, want the SID asked", v.want)
			}
			sent = len(e.f.Queries())
			if got := e.claimUID(t, v.want); got != p {
				t.Errorf("a second claim of %d = %v, want %v", v.want, got, p)
			}
			if got := len(e.f.Queries()) - sent; got != 0 {
				t.Errorf("a second claim of %d sent %d queries, want 0", v.want, got)
			}
		})
	}

	type claimCase struct {
		n       uint32
		want    func() entity.Principal // nil: anonymous
		queries bool                    // whether the claim may query the directory
	}
	check := func(t *testing.T, e *sssdEnv, cases []claimCase) {
		t.Helper()
		for _, c := range cases {
			sent := len(e.f.Queries())
			want := entity.AnonymousPrincipal
			if c.want != nil {
				want = c.want()
			}
			if got := e.claimUID(t, c.n); got != want {
				t.Errorf("a claim of %d = %v, want %v", c.n, got, want)
			}
			if got := len(e.f.Queries()) - sent; !c.queries && got != 0 {
				t.Errorf("a claim of %d sent %d queries, want 0", c.n, got)
			}
		}
	}

	t.Run("secondary slices", func(t *testing.T) {
		e := newSSSD(t, dom2153, sssdSource(nil), entity.IDRange{})
		for _, rid := range []uint32{0, 199999, 200000} {
			e.entry(t, "u"+strconv.FormatUint(uint64(rid), 10), rid, false, nil)
		}
		for _, row := range []struct{ n, rid uint32 }{{770800000, 0}, {770999999, 199999}, {504400000, 200000}} {
			if got, want := e.sidStringOf(t, e.claimUID(t, row.n)), dom2153+"-"+strconv.FormatUint(uint64(row.rid), 10); got != want {
				t.Errorf("a claim of %d names the holder of %s, want %s", row.n, got, want)
			}
		}
		e = newSSSD(t, dom789, sssdSource(nil), entity.IDRange{})
		e.entry(t, "tenth", 2000005, false, nil)
		if got := e.sidStringOf(t, e.claimUID(t, 1484000005)); got != dom789+"-2000005" {
			t.Errorf("a claim of 1484000005 names the holder of %s, want %s-2000005", got, dom789)
		}
	})

	t.Run("one domain", func(t *testing.T) {
		st, inst := dirStore(t)
		e := newSSSDOver(t, st, inst, dom789)
		e.entry(t, "u1130", 1130, false, map[string][][]byte{"uidNumber": attr("10030")})
		e.entry(t, "u1111", 1111, false, map[string][][]byte{"uidNumber": attr("10011")})
		e.entry(t, "past", 2200000, false, nil)
		e.mintRID(t, 1130) // under attributes: uid 10030
		low := e.localUser(t, "low", 199999)
		e.localUser(t, "inspan", 1842609999)
		e.dirUser(t, "moved", 1120, 2000200005)
		e.apply(t, sssdSource(nil), entity.IDRange{})
		e.awaitRead(t)
		past := e.mintRID(t, 2200000)
		allocatedUID := e.stored(t, past, entity.SchemeUID)
		before := e.pgen(t)
		check(t, e, []claimCase{
			{n: 1842600513, queries: true}, // Domain Users is a group, so no uid's holder
			{n: 1073600000},                // RID 2200000's slice, past the table: no key's
			{n: 199999, want: func() entity.Principal { return low.Principal }},
			// a directory principal's resolution asks for its groups; the uid
			// question count below shows no uidNumber was asked
			{n: allocatedUID, want: func() entity.Principal { return past }, queries: true},
			{n: 10011},
			{n: 1842609999},
			{n: 1842601120},
			{n: 10030},
		})
		if got := e.pgen(t); got != before {
			t.Errorf("principals generation after claims naming no one = %d, want %d: one minted", got, before)
		}
		if got := e.sent(t, "uid"); got != 0 {
			t.Errorf("uid questions sent under sssd = %v, want 0", got)
		}
	})

	t.Run("collided slice", func(t *testing.T) {
		e := newSSSD(t, dom81, sssdSource(domainsOf(dom74, dom81)), entity.IDRange{})
		e.entry(t, "u1107", 1107, false, nil)
		check(t, e, []claimCase{{n: 449201107}})
	})

	t.Run("attributes asks no SID", func(t *testing.T) {
		st, inst := dirStore(t)
		e := newSSSDOver(t, st, inst, dom789)
		e.entry(t, "u1107", 1107, false, nil)
		check(t, e, []claimCase{{n: 1842601107, queries: true}})
		if got := e.sent(t, "sid"); got != 0 {
			t.Errorf("sid questions sent for a claimed number under attributes = %v, want 0", got)
		}
	})
}

// RFC 18 §10's "claimed number round trip", its set and shown halves under
// sssd: a set number that names no one is ErrUnknownPrincipal and mints
// nothing, a formula ID with a record names it, and a principal whose stored
// number names no one is shown as 65534. Catches a set minting, a chown
// naming a stale number's holder, and a number shown that a client maps to
// another user.
func TestSetAndShownUnderSSSD(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.entry(t, "u1130", 1130, false, map[string][][]byte{"uidNumber": attr("10030")})
	e.entry(t, "u1107", 1107, false, nil)
	e.entry(t, "u1109", 1109, false, nil)
	kept := e.mintRID(t, 1130)
	inSpan := e.localUser(t, "inspan", 1842609999)
	moved := e.dirUser(t, "moved", 1120, 2000200005)
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	p1107 := e.mintRID(t, 1107)

	uid := func(n uint32) pid.Spelling { return pid.Spelling{Scheme: pid.SchemeUID, Num: n} }
	before := e.pgen(t)
	for _, row := range []struct {
		name string
		sp   pid.Spelling
	}{
		{"a chown to 1842601120, whose SID's holder holds another number", uid(1842601120)},
		{"an owner string 10030, a uidNumber kept from attributes", pid.Spelling{Scheme: pid.SchemeOwner, Text: "10030"}},
		{"a chown to 1842601109, with no record", uid(1842601109)},
	} {
		if p, err := e.find(t, row.sp, false); !errors.Is(err, vfserr.ErrUnknownPrincipal) {
			t.Errorf("%s: %v, %v; want ErrUnknownPrincipal", row.name, p, err)
		}
	}
	if got := e.pgen(t); got != before {
		t.Errorf("principals generation after sets naming no one = %d, want %d: one minted", got, before)
	}
	if p, err := e.find(t, uid(1842601107), false); err != nil || p != p1107 {
		t.Errorf("a chown to 1842601107 with RID 1107 minted: %v, %v; want %v", p, err, p1107)
	}
	for _, row := range []struct {
		name string
		p    entity.Principal
		want uint32
	}{
		{"RID 1130's principal holding 10030", kept, 65534},
		{"the local user holding 1842609999", inSpan.Principal, 65534},
		{"the principal holding 2000200005", moved.Principal, 2000200005},
		{"RID 1107's principal", p1107, 1842601107},
	} {
		if got := e.num(t, row.p, pid.SchemeUID); got != row.want {
			t.Errorf("%s shown as uid %d, want %d", row.name, got, row.want)
		}
	}
}
