package identity_test

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/pkg/auth/sid"
	pid "github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/sim"
)

// The domain SIDs of RFC 18 §4.7's vectors, named by their last
// sub-authority.
const (
	dom789   = "S-1-5-21-123-456-789"
	dom2153  = "S-1-5-21-2153326666-2176343378-3404031434"
	dom123   = "S-1-5-21-1-2-3"
	dom19434 = "S-1-5-21-1000-2000-19434"
	dom9501  = "S-1-5-21-1000-2000-9501"
	dom23651 = "S-1-5-21-1000-2000-23651"
	dom74    = "S-1-5-21-1000-2000-74"
	dom81    = "S-1-5-21-1000-2000-81"
	dom540   = "S-1-5-21-1000-2000-540"
	dom3912  = "S-1-5-21-3000-4000-3912"
	dom7784  = "S-1-5-21-5000-6000-7784"
	dom6325  = "S-1-5-21-5000-6000-6325"
	dom11710 = "S-1-5-21-5000-6000-11710"
	dom7251  = "S-1-5-21-5000-6000-7251"
	dom13659 = "S-1-5-21-5000-6000-13659"
	dom515   = "S-1-5-21-1000-2000-515"
	dom7872  = "S-1-5-21-7-8-72"
	dom9925  = "S-1-5-21-9-9-25"
	dom99129 = "S-1-5-21-9-9-129"
)

// domainUsersRID is Domain Users' RID, a directory's from its creation.
const domainUsersRID = 513

// sidWaitBound is the backstop a test waits for the domain SID read under.
const sidWaitBound = 30 * time.Second

// binSID is the binary SID of the canonical string s.
func binSID(t testing.TB, s string) []byte {
	t.Helper()
	d, err := sid.ParseSIDString(s)
	if err != nil {
		t.Fatalf("parse %s: %v", s, err)
	}
	var b bytes.Buffer
	sid.EncodeSID(&b, d)
	return b.Bytes()
}

// sssdSource is SSSD's defaults under the sssd source, set changing them.
func sssdSource(set func(*pid.IDSource)) pid.IDSource {
	src := pid.DefaultIDSource()
	src.Source = pid.SourceSSSD
	if set != nil {
		set(&src)
	}
	return src
}

// sssdEnv is a server over a directory of one domain, applied with an
// ID source; reads receives the end of each domain SID read, and each end
// reported after a test sets hold then waits for hold to close.
type sssdEnv struct {
	*dirPrincipals
	domain string
	reads  chan struct{}
	hold   atomic.Pointer[chan struct{}]
}

// newSSSD is a server over a new store and a directory of domain, applied
// under src and the id_range rng, the default for a zero one, its domain SID
// read once.
func newSSSD(t *testing.T, domain string, src pid.IDSource, rng entity.IDRange) *sssdEnv {
	t.Helper()
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, domain)
	e.apply(t, src, rng)
	e.awaitRead(t)
	return e
}

// newSSSDOver is a server over st and a directory of domain under the
// default settings, nothing applied under sssd yet.
func newSSSDOver(t *testing.T, st *metadata.Store, inst uuid.UUID, domain string) *sssdEnv {
	t.Helper()
	return newSSSDWith(t, st, inst, domain, newSSSDDirectory(t, domain))
}

// newSSSDWith is newSSSDOver over the directory d of domain, as a restarted
// server meets the directory its store's principals came from.
func newSSSDWith(t *testing.T, st *metadata.Store, inst uuid.UUID, domain string, d *identitytest.Directory) *sssdEnv {
	t.Helper()
	clock := sim.NewTestClock(time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC))
	e := &sssdEnv{dirPrincipals: newDirPrincipalsOver(t, st, inst, directory.SchemaAD, clock, d), domain: domain,
		reads: make(chan struct{}, 64)}
	e.clock = clock
	e.s.OnDomainSIDRead(func() {
		// hold is read before the end is reported, so a hold a test sets on
		// seeing this end holds only a later one.
		h := e.hold.Load()
		select {
		case e.reads <- struct{}{}:
		default:
		}
		if h != nil {
			<-*h
		}
	})
	return e
}

func newSSSDDirectory(t *testing.T, domain string) *identitytest.Directory {
	t.Helper()
	return identitytest.NewDirectoryIn("DC=corp,DC=example", binSID(t, domain))
}

// apply applies the directory record under src and rng, the default id_range
// for a zero one.
func (e *sssdEnv) apply(t *testing.T, src pid.IDSource, rng entity.IDRange) {
	t.Helper()
	s := identity.DefaultSettings()
	s.IDSource = src
	if rng != (entity.IDRange{}) {
		s.IDRange = rng
	}
	rec := e.rec
	if err := e.s.Apply(identity.State{Settings: s, Directory: &rec}); err != nil {
		t.Fatalf("Apply under %+v: %v", src, err)
	}
}

// awaitRead waits for the next domain SID read to end.
func (e *sssdEnv) awaitRead(t *testing.T) {
	t.Helper()
	select {
	case <-e.reads:
	case <-time.After(sidWaitBound):
		t.Fatal("no domain SID read ended")
	}
}

// sidOfRID is the SID spelling of e's domain's RID rid.
func (e *sssdEnv) sidOfRID(t *testing.T, rid uint32) pid.Spelling {
	t.Helper()
	d, err := sid.ParseSIDString(e.domain + "-" + strconv.FormatUint(uint64(rid), 10))
	if err != nil {
		t.Fatal(err)
	}
	return pid.Spelling{Scheme: pid.SchemeSID, SID: *d}
}

// entry adds a user, or a group, named name holding e's domain's RID rid,
// and returns its DN; RID 513, Domain Users, is there already.
func (e *sssdEnv) entry(t *testing.T, name string, rid uint32, group bool, attrs map[string][][]byte) string {
	t.Helper()
	all := map[string][][]byte{"objectSid": {binSID(t, e.domain+"-"+strconv.FormatUint(uint64(rid), 10))}}
	for k, v := range attrs {
		all[k] = v
	}
	if group {
		return e.d.AddGroup(t, name, all)
	}
	return e.d.AddUser(t, name, all)
}

// mintRID mints the holder of e's domain's RID rid by its SID.
func (e *sssdEnv) mintRID(t *testing.T, rid uint32) entity.Principal {
	t.Helper()
	return e.mustFind(t, e.sidOfRID(t, rid), true)
}

// stored is the number p's record holds in scheme, a uid or a gid.
func (e *dirPrincipals) stored(t *testing.T, p entity.Principal, scheme entity.ProtocolScheme) uint32 {
	t.Helper()
	var ids entity.ProtocolIDs
	if p.Kind == entity.PrincipalGroup {
		g, err := e.st.Records().Group(context.Background(), p)
		if err != nil {
			t.Fatalf("group %v: %v", p, err)
		}
		ids = g.IDs
	} else {
		u, err := e.st.Principals().User(context.Background(), p)
		if err != nil {
			t.Fatalf("user %v: %v", p, err)
		}
		ids = u.IDs
	}
	for _, id := range ids {
		if id.Scheme == scheme {
			n, err := strconv.ParseUint(id.Value, 10, 32)
			if err != nil {
				t.Fatal(err)
			}
			return uint32(n)
		}
	}
	t.Fatalf("%v holds no %v", p, scheme)
	return 0
}

// remapLogs keeps the reason of each remapped mint's warn line logged to
// it, the reason identity_mints_remapped_total's single kind label cannot
// carry.
type remapLogs struct {
	mu      sync.Mutex
	reasons []string
}

func (l *remapLogs) Enabled(context.Context, slog.Level) bool { return true }
func (l *remapLogs) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *remapLogs) WithGroup(string) slog.Handler            { return l }
func (l *remapLogs) Handle(_ context.Context, r slog.Record) error {
	if !strings.Contains(r.Message, "minted with an allocated ID") {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "reason" {
			l.reasons = append(l.reasons, a.Value.String())
		}
		return true
	})
	return nil
}

// take is the reasons logged since the last take.
func (l *remapLogs) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.reasons
	l.reasons = nil
	return r
}

// reasons asserts the remapped mints since the last call logged want, in order.
func (e *dirPrincipals) reasons(t *testing.T, what string, want ...string) {
	t.Helper()
	if got := e.logs.take(); !slices.Equal(got, want) {
		t.Errorf("%s: remapped mints logged reasons %q, want %q", what, got, want)
	}
}

// remapped is identity_mints_remapped_total{kind}.
func (e *dirPrincipals) remapped(t *testing.T, kind string) float64 {
	t.Helper()
	return e.counter(t, "identity_mints_remapped_total", "kind", kind)
}

// sssdVector is one mint under sssd: the domain's RID rid, a user or a
// group, minted under the settings set gives and the id_range rng, want its
// number, 0 for one allocated from the id_range.
type sssdVector struct {
	name   string
	domain string
	set    func(*pid.IDSource)
	rng    entity.IDRange
	rid    uint32
	group  bool
	want   uint32
}

func domainsOf(ds ...string) func(*pid.IDSource) {
	return func(s *pid.IDSource) { s.Domains = ds }
}

// formulaVectors is every row of RFC 18 §4.7's vectors, its Installation
// column as want.
var formulaVectors = []sssdVector{
	{name: "789 RID 0", domain: dom789, rid: 0, want: 1842600000},
	{name: "789 Domain Users", domain: dom789, rid: domainUsersRID, group: true, want: 1842600513},
	{name: "789 RID 1107", domain: dom789, rid: 1107, want: 1842601107},
	{name: "789 RID 2000005", domain: dom789, rid: 2000005, want: 1484000005},
	{name: "789 RID 2200000", domain: dom789, rid: 2200000},
	{name: "2153 RID 1107", domain: dom2153, rid: 1107, want: 770801107},
	{name: "2153 RID 199999", domain: dom2153, rid: 199999, want: 770999999},
	{name: "2153 RID 200000", domain: dom2153, rid: 200000, want: 504400000},
	{name: "2153 RID 450123", domain: dom2153, rid: 450123, want: 324250123},
	{name: "1-2-3 RID 210000", domain: dom123, rid: 210000, want: 832610000},
	{name: "1-2-3 RID 4000000", domain: dom123, rid: 4000000},
	{name: "789 range 500000", domain: dom789, rid: 1107, want: 606101107, set: func(s *pid.IDSource) {
		s.RangeMin, s.RangeMax, s.RangeSize = 100000, 1000100000, 500000
	}},
	{name: "2153 range 500000", domain: dom2153, rid: 700000, want: 652300000, set: func(s *pid.IDSource) {
		s.RangeMin, s.RangeMax, s.RangeSize = 100000, 1000100000, 500000
	}},
	{name: "789 three slices", domain: dom789, rid: 1107, set: func(s *pid.IDSource) {
		s.RangeMin, s.RangeMax, s.RangeSize = 0, 1000000, 300000
	}},
	{name: "19434 last slice", domain: dom19434, rid: 1107, want: 2147201107, rng: entity.IDRange{Lo: 100000, Hi: 199999},
		set: func(s *pid.IDSource) { s.RangeMax = 2147483647 }},
	{name: "789 default_domain", domain: dom789, rid: 1107, want: 201107, set: func(s *pid.IDSource) { s.DefaultDomain = dom789 }},
	{name: "23651 default_domain 9501", domain: dom23651, rid: 1107, want: 2000001107, set: func(s *pid.IDSource) {
		s.Domains, s.DefaultDomain = []string{dom9501, dom23651}, dom9501
	}},
	{name: "23651 pin 9501 to 0", domain: dom23651, rid: 1107, set: func(s *pid.IDSource) {
		s.Domains, s.Slices = []string{dom9501, dom23651}, map[string]uint64{dom9501: 0}
	}},
	{name: "74", domain: dom74, rid: 1107, want: 449201107},
	{name: "81 beside 74", domain: dom81, rid: 1107, set: domainsOf(dom74, dom81)},
	{name: "81 pinned to 2246", domain: dom81, rid: 1107, want: 449401107, set: func(s *pid.IDSource) {
		s.Domains, s.Slices = []string{dom74, dom81}, map[string]uint64{dom81: 2246}
	}},
	{name: "540 RID 801000", domain: dom540, rid: 801000},
	{name: "3912 beside 74", domain: dom3912, rid: 1107, want: 449401107, set: domainsOf(dom74, dom3912)},
	{name: "3912 beside 74 and 81", domain: dom3912, rid: 1107, set: domainsOf(dom74, dom81, dom3912)},
	{name: "7784 beside 74 and 81", domain: dom7784, rid: 1107, want: 449601107, set: domainsOf(dom74, dom81, dom7784)},
	{name: "7784 and 6325", domain: dom7784, rid: 1107, set: domainsOf(dom74, dom81, dom7784, dom6325)},
	{name: "11710 beside 74 and 81", domain: dom11710, rid: 1107, want: 449801107, set: domainsOf(dom74, dom81, dom11710)},
	{name: "11710, 7251 and 13659", domain: dom11710, rid: 1107, set: domainsOf(dom74, dom81, dom11710, dom7251, dom13659)},
}

// runMint mints v's entry in a server of its own and checks its number: v's
// want, or one from the id_range, counted remapped.
func runMint(t *testing.T, v sssdVector) {
	t.Helper()
	e := newSSSD(t, v.domain, sssdSource(v.set), v.rng)
	if v.rid != domainUsersRID { // Domain Users is there already
		e.entry(t, "e"+strconv.FormatUint(uint64(v.rid), 10), v.rid, v.group, nil)
	}
	e.logs.take()
	p := e.mintRID(t, v.rid)
	scheme, kind := entity.SchemeUID, "user"
	if v.group {
		scheme, kind = entity.SchemeGID, "group"
	}
	got := e.stored(t, p, scheme)
	rng := identity.DefaultSettings().IDRange
	if v.rng != (entity.IDRange{}) {
		rng = v.rng
	}
	switch {
	case v.want != 0 && got != v.want:
		t.Errorf("%s: RID %d minted with %v %d, want %d", v.name, v.rid, scheme, got, v.want)
	case v.want == 0 && (got < rng.Lo || got > rng.Hi):
		t.Errorf("%s: RID %d minted with %v %d, want one allocated from [%d, %d]", v.name, v.rid, scheme, got, rng.Lo, rng.Hi)
	case v.want == 0 && e.remapped(t, kind) != 1:
		t.Errorf("%s: identity_mints_remapped_total{kind=%s} = %v after an allocated mint, want 1", v.name, kind, e.remapped(t, kind))
	}
	if v.want == 0 {
		// A key past the helper slices is a past-table key; any other the
		// rows allocate is in collision.
		// The entry is the batch's first; a user's Domain Users, on the
		// same collided key, may follow it.
		src, why := sssdSource(v.set), "collision"
		if uint64(v.rid)/src.RangeSize > src.Helpers {
			why = "past_table"
		}
		if got := e.logs.take(); len(got) == 0 || got[0] != why {
			t.Errorf("%s: remapped mints logged reasons %q, want %q first", v.name, got, why)
		}
	}
}

// RFC 18 §10's "sssd formula", its mint half: each row of §4.7's vectors,
// minted under its settings, holds the Installation column's number, or one
// allocated from the id_range and counted remapped. Catches the formula
// wrong, a collision or a key past the helper slices given a formula ID, and
// default_domain or a pin ignored.
func TestSSSDFormulaMint(t *testing.T) {
	for _, v := range formulaVectors {
		t.Run(v.name, func(t *testing.T) { runMint(t, v) })
	}
}

// localUser stores a local user named name holding uid n.
func (e *dirPrincipals) localUser(t *testing.T, name string, n uint32) entity.User {
	t.Helper()
	u := entity.User{Principal: entity.NewUser(), Name: name, IDs: fileIDs(strconv.FormatUint(uint64(n), 10))}
	if _, err := e.st.ControlPlane().PutUser(context.Background(), u, 0, entity.Alloc{}); err != nil {
		t.Fatalf("store local user %s with uid %d: %v", name, n, err)
	}
	return u
}

// idMap is the installation's IDMap record as the store holds it.
func (e *dirPrincipals) idMap(t *testing.T) entity.IDMap {
	t.Helper()
	in, err := e.st.Installation(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return in.IDMap
}

// allocated reports whether n lies in the default id_range.
func allocated(n uint32) bool {
	r := identity.DefaultSettings().IDRange
	return r.Lo <= n && n <= r.Hi
}

// RFC 18 §10's "secondary slices": RIDs 199999, 200000 and 450123 of one
// domain take its primary and two secondary slices, RID 2000005 of another
// its tenth, and RID 2200000, past the ten, is allocated and counted
// remapped. Catches a secondary slice hashed under the domain key, and a key
// past the helper slices computed on demand.
func TestSSSDSecondarySlices(t *testing.T) {
	e := newSSSD(t, dom2153, sssdSource(nil), entity.IDRange{})
	for _, row := range []struct{ rid, want uint32 }{{199999, 770999999}, {200000, 504400000}, {450123, 324250123}} {
		e.entry(t, "u"+strconv.FormatUint(uint64(row.rid), 10), row.rid, false, nil)
		if got := e.stored(t, e.mintRID(t, row.rid), entity.SchemeUID); got != row.want {
			t.Errorf("%s RID %d minted with uid %d, want %d", dom2153, row.rid, got, row.want)
		}
	}
	e = newSSSD(t, dom789, sssdSource(nil), entity.IDRange{})
	e.entry(t, "tenth", 2000005, false, nil)
	if got := e.stored(t, e.mintRID(t, 2000005), entity.SchemeUID); got != 1484000005 {
		t.Errorf("%s RID 2000005 minted with uid %d, want 1484000005", dom789, got)
	}
	e.entry(t, "past", 2200000, false, nil)
	before := e.remapped(t, "user")
	e.logs.take()
	if got := e.stored(t, e.mintRID(t, 2200000), entity.SchemeUID); !allocated(got) {
		t.Errorf("%s RID 2200000 minted with uid %d, want one from the id_range", dom789, got)
	}
	e.reasons(t, "RID 2200000", "past_table")
	if got := e.remapped(t, "user") - before; got != 1 {
		t.Errorf("identity_mints_remapped_total{kind=user} rose by %v at RID 2200000, want 1", got)
	}
}

// RFC 18 §10's "exclusive ID sources": under attributes an entry's
// uidNumber or gidNumber is its number and one with none is allocated; under
// sssd the formula is, the uidNumber ignored, Domain Users as a user's
// primary group takes its own formula gid, and a formula ID a local user
// holds is allocated and counted. Catches the two sources mixed, a held
// formula ID given twice, and a group's gid from another formula.
func TestExclusiveIDSources(t *testing.T) {
	const domainUsers = "CN=Domain Users,CN=Users,DC=corp,DC=example"
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.entry(t, "u1107", 1107, false, map[string][][]byte{"uidNumber": attr("10001")})
	e.entry(t, "u1108", 1108, false, nil)
	e.d.Modify(domainUsers, map[string][][]byte{"gidNumber": attr("10000")})
	if got := e.stored(t, e.mintRID(t, 1107), entity.SchemeUID); got != 10001 {
		t.Errorf("attributes: RID 1107 holding uidNumber 10001 minted with uid %d, want 10001", got)
	}
	if got := e.stored(t, e.mintRID(t, 1108), entity.SchemeUID); !allocated(got) {
		t.Errorf("attributes: RID 1108 holding no uidNumber minted with uid %d, want one from the id_range", got)
	}
	if got := e.stored(t, e.mintRID(t, domainUsersRID), entity.SchemeGID); got != 10000 {
		t.Errorf("attributes: Domain Users holding gidNumber 10000 minted with gid %d, want 10000", got)
	}

	st, inst = dirStore(t)
	e = newSSSDOver(t, st, inst, dom789)
	e.localUser(t, "local", 1842601109)
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	e.entry(t, "u1111", 1111, false, map[string][][]byte{"uidNumber": attr("10011")})
	e.entry(t, "u1108", 1108, false, nil)
	e.entry(t, "u1109", 1109, false, nil)
	if got := e.stored(t, e.mintRID(t, 1111), entity.SchemeUID); got != 1842601111 {
		t.Errorf("sssd: RID 1111 holding uidNumber 10011 minted with uid %d, want 1842601111", got)
	}
	if got := e.stored(t, e.mintRID(t, 1108), entity.SchemeUID); got != 1842601108 {
		t.Errorf("sssd: RID 1108 minted with uid %d, want 1842601108", got)
	}
	du, err := e.find(t, e.sidOfRID(t, domainUsersRID), false)
	if err != nil {
		t.Fatalf("Domain Users after its member's mint: %v, want minted with the closure", err)
	}
	if got := e.stored(t, du, entity.SchemeGID); got != 1842600513 {
		t.Errorf("sssd: Domain Users minted with gid %d, want 1842600513", got)
	}
	before := e.remapped(t, "user")
	e.logs.take()
	if got := e.stored(t, e.mintRID(t, 1109), entity.SchemeUID); !allocated(got) {
		t.Errorf("sssd: RID 1109, whose formula ID a local user holds, minted with uid %d, want one from the id_range", got)
	}
	e.reasons(t, "RID 1109", "held")
	if got := e.remapped(t, "user") - before; got != 1 {
		t.Errorf("identity_mints_remapped_total{kind=user} rose by %v at a held formula ID, want 1", got)
	}
}

// RFC 18 §10's "slice collisions and pins", its mint half beyond §4.7's
// vectors: the two domains listed either way round, a pin clearing its own
// key alone, a secondary key in collision on its domain's primary slice, and
// a cluster wrapping from the last slice onto slice 0. Catches a listed
// domain's slice handed to the directory's, a pin clearing another key, and
// a primary exempted on slice 0 though a cluster wrapped onto it.
func TestSSSDCollisionMint(t *testing.T) {
	pin2246 := func(ds ...string) func(*pid.IDSource) {
		return func(s *pid.IDSource) { s.Domains, s.Slices = ds, map[string]uint64{dom81: 2246} }
	}
	for _, v := range []sssdVector{
		{name: "81 beside 74, listed first", domain: dom81, rid: 1107, set: domainsOf(dom81, dom74)},
		{name: "81 pinned to 2246, RID 1108", domain: dom81, rid: 1108, want: 449401108, set: pin2246(dom74, dom81)},
		{name: "74 with 81 pinned to 2246", domain: dom74, rid: 1107, set: pin2246(dom74, dom81)},
		{name: "540 RID 1107", domain: dom540, rid: 1107, want: 1948801107},
		{name: "fifty slices wrapping onto 0", domain: dom7872, rid: 1107, set: func(s *pid.IDSource) {
			s.RangeMin, s.RangeMax, s.RangeSize = 0, 10000000, 200000
			s.Domains = []string{dom7872, dom9925, dom99129}
		}},
	} {
		t.Run(v.name, func(t *testing.T) { runMint(t, v) })
	}
}

// RFC 18 §10's "slice collisions and pins", its past-table half: a mint of a
// RID past the helper slices is allocated and records its k and RID in the
// IDMap record; a later RID whose key shares that past-table key's slice is
// allocated too; and after the first principal's delete, a new server on
// the same store still allocates such a RID and the record keeps the RID.
// Catches a past-table key given formula IDs, a past-table mark lowered by a
// delete, and one not read back at a restart.
func TestPastTableKeys(t *testing.T) {
	e := newSSSD(t, dom789, sssdSource(nil), entity.IDRange{})
	e.entry(t, "past", 2200000, false, nil)
	if got := e.stored(t, e.mintRID(t, 2200000), entity.SchemeUID); !allocated(got) {
		t.Errorf("%s RID 2200000 minted with uid %d, want one from the id_range", dom789, got)
	}
	if got := e.idMap(t).PastTable; len(got) != 1 || got[11] != 2200000 {
		t.Errorf("IDMap.PastTable after RID 2200000's mint = %v, want {11: 2200000}", got)
	}

	st, inst := dirStore(t)
	e = newSSSDOver(t, st, inst, dom515)
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	e.entry(t, "past", 2200042, false, nil)
	e.entry(t, "near", 1000042, false, nil)
	first := e.mintRID(t, 2200042)
	if got := e.stored(t, first, entity.SchemeUID); !allocated(got) {
		t.Errorf("%s RID 2200042 minted with uid %d, want one from the id_range", dom515, got)
	}
	if got := e.stored(t, e.mintRID(t, 1000042), entity.SchemeUID); !allocated(got) {
		t.Errorf("%s RID 1000042, its key on the past-table key's slice, minted with uid %d, want one from the id_range", dom515, got)
	}
	u, err := st.Principals().User(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ControlPlane().DeleteUser(context.Background(), first, u.Generation); err != nil {
		t.Fatal(err)
	}
	again := newSSSDWith(t, st, inst, dom515, e.d)
	again.apply(t, sssdSource(nil), entity.IDRange{})
	again.awaitRead(t)
	again.entry(t, "next", 1000043, false, nil)
	if got := again.stored(t, again.mintRID(t, 1000043), entity.SchemeUID); !allocated(got) {
		t.Errorf("a new server: %s RID 1000043 minted with uid %d, want one from the id_range", dom515, got)
	}
	if got := again.idMap(t).PastTable; len(got) != 1 || got[11] != 2200042 {
		t.Errorf("IDMap.PastTable after a delete and a new server = %v, want {11: 2200042}", got)
	}
}
