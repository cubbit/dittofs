package api_test

import (
	"bytes"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/internal/node/api"
	"github.com/cubbit/dittofs/pkg/auth/sid"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/settings"
)

// Numbers the rows name: one inside SSSD's default span [200000, 2000200000),
// in the slice S-1-5-21-123-456-789's primary hashes to, and one above it,
// inside the default identity.id_range.
const (
	inSpan    = 1_842_609_999
	pastSpan  = 2_000_300_000
	spanEnd   = 2_000_200_000 // range_max, the first ID past the span
	spanStart = 200_000       // range_min, the span's first ID
	newLo     = 2_000_200_000 // the default identity.id_range's low end
	sssdValue = `{"source":"sssd"}`
)

// sssd stores identity.id_source sssd at its defaults through the store, as a
// write the settings table admitted would leave it.
func (s *served) sssd(t *testing.T) {
	t.Helper()
	s.putSetting(t, entity.SettingScope{Kind: entity.ScopeInstallation}, "identity.id_source", sssdValue)
}

// numberIn is *n, 0 for none.
func numberIn(n *uint32) uint32 {
	if n == nil {
		return 0
	}
	return *n
}

// etag is the tag a record of generation gen answers with.
func etag(gen uint64) string { return fmt.Sprintf(`"%d"`, gen) }

// refusedField asserts r is 400 naming field and the number.
func refusedField(t *testing.T, what string, r reply, field string) {
	t.Helper()
	p := r.problem(t)
	if r.status != http.StatusBadRequest || p.Field != field || !strings.Contains(p.Detail, fmt.Sprint(inSpan)) {
		t.Errorf("%s: answered %d field %q detail %q, want 400 under %s naming %d", what, r.status, p.Field, p.Detail, field, inSpan)
	}
}

// Under sssd, a create or an edit moving a local user's uid or a local
// group's gid into the span is refused 400 naming the field, and changes
// nothing; a number past the span is accepted, range_max itself among them.
func TestLocalPrincipalInsideSpanRefused(t *testing.T) {
	s := serve(t, as(entity.RoleOperator, false))
	s.sssd(t)

	refusedField(t, "POST /users inside the span",
		s.do(t, http.MethodPost, "/api/v1/users", jsonOf(t, map[string]any{"spec": apiv1.UserSpec{Name: "in", UID: ptr(uint32(inSpan))}}), "Idempotency-Key", "c-in"),
		"spec.uid")
	past, pastTag := s.createUser(t, apiv1.UserSpec{Name: "past", UID: ptr(uint32(pastSpan))}, "c-past")
	s.createUser(t, apiv1.UserSpec{Name: "edge", UID: ptr(uint32(spanEnd))}, "c-edge")
	refusedField(t, "PATCH a user into the span",
		s.do(t, http.MethodPatch, "/api/v1/users/"+past.ID, fmt.Sprintf(`{"spec":{"uid":%d}}`, inSpan), "If-Match", pastTag),
		"spec.uid")
	if rec, _ := s.userRecord(t, past.ID); uidOf(rec) != fmt.Sprint(pastSpan) {
		t.Errorf("past's uid after its refused edit %q, want %d unchanged", uidOf(rec), pastSpan)
	}

	refusedField(t, "POST /groups inside the span",
		s.do(t, http.MethodPost, "/api/v1/groups", jsonOf(t, map[string]any{"spec": apiv1.GroupSpec{Name: "ingroup", GID: ptr(uint32(inSpan))}}), "Idempotency-Key", "c-ingroup"),
		"spec.gid")
	pastGroup := s.createGroup(t, apiv1.GroupSpec{Name: "pastgroup", GID: ptr(uint32(pastSpan))}, "c-pastgroup")
	refusedField(t, "PATCH a group into the span",
		s.do(t, http.MethodPatch, "/api/v1/groups/"+pastGroup.ID, fmt.Sprintf(`{"spec":{"gid":%d}}`, inSpan), "If-Match", etag(pastGroup.Generation)),
		"spec.gid")
}

// With sssd and a directory record stored, a file turning the source to
// attributes is judged against attributes, its own source, whatever order
// its items are planned in: a schema of rfc2307, an id_range overlapping the
// old span and a local user inside it each apply, alone and together.
func TestProvisionSSSDOffInOneFile(t *testing.T) {
	const head = "source: test\nrevision: 1\nsettings:\n  identity.id_source: {source: attributes}\n"
	schema := "  identity.directory.schema: rfc2307\n"
	idRange := "  identity.id_range: {lo: 1000000, hi: 1999999999}\n"
	bob := fmt.Sprintf("users:\n  bob: {uid: %d}\n", inSpan)
	for _, tc := range []struct {
		name, file string
		user       bool // the file declares bob
	}{
		{"a schema of rfc2307", schema, false},
		{"an id_range overlapping the old span", idRange, false},
		{"a local user inside the old span", bob, true},
		{"all three", schema + idRange + bob, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := planServeWith(t, nil, func(d *api.Deps) {
				d.Settings = append(writeTable(), settings.Of("nd", settings.At(entity.ScopeNode), nodeFields{}),
					identity.Section(), identity.DirectorySection())
			})
			install := entity.SettingScope{Kind: entity.ScopeInstallation}
			p.putSetting(t, install, "identity.directory.address", `"ldaps://dc.example.com"`)
			p.sssd(t)
			if _, err := p.provision(t, head+tc.file); err != nil {
				t.Fatalf("%s: apply turning sssd off: %v, want committed", tc.name, err)
			}
			want := fmt.Sprintf("user bob %d", inSpan)
			if got := p.principals(t); tc.user && !slices.Contains(got, want) {
				t.Errorf("%s: users and groups after the apply %v, want %q among them", tc.name, got, want)
			}
		})
	}
}

// With sssd and a directory record stored, a file keeping sssd and moving its
// span to [spanStart, movedEnd) judges its principals and its id_range against
// the span it sets: a user inside the old span and past the new one, and an
// id_range overlapping the old span only, each apply; a user and an id_range
// inside the new span are each refused naming the item.
func TestProvisionSSSDSpanMoveInOneFile(t *testing.T) {
	const movedEnd = 1_000_200_000 // the moved span's range_max
	const inMoved = movedEnd - 1   // the last ID of the moved span
	head := fmt.Sprintf("source: test\nrevision: 1\nsettings:\n  identity.id_source: {source: sssd, range_min: %d, range_max: %d}\n", spanStart, movedEnd)
	for _, tc := range []struct {
		name, file string
		refused    string // the item refused, "" for an apply that commits
		want       string // a principal the apply leaves, "" for none
	}{
		{"a user inside the old span", fmt.Sprintf("users:\n  bob: {uid: %d}\n", inSpan), "", fmt.Sprintf("user bob %d", inSpan)},
		{"an id_range overlapping the old span", "  identity.id_range: {lo: 1500000000, hi: 1999999999}\n", "", ""},
		{"a user inside the new span", fmt.Sprintf("users:\n  bob: {uid: %d}\n", inMoved), "users.bob", ""},
		{"an id_range overlapping the new span", fmt.Sprintf("  identity.id_range: {lo: %d, hi: 1999999999}\n", inMoved), "settings.identity.id_range", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := planServeWith(t, nil, func(d *api.Deps) {
				d.Settings = append(writeTable(), settings.Of("nd", settings.At(entity.ScopeNode), nodeFields{}),
					identity.Section(), identity.DirectorySection())
			})
			p.putSetting(t, entity.SettingScope{Kind: entity.ScopeInstallation}, "identity.directory.address", `"ldaps://dc.example.com"`)
			p.sssd(t)
			_, err := p.provision(t, head+tc.file)
			if tc.refused == "" {
				if err != nil {
					t.Fatalf("%s: apply moving the sssd span: %v, want committed", tc.name, err)
				}
			} else if reason, item, ok := api.ProvisionRefusal(err); !ok || reason != "invalid" || item != tc.refused {
				t.Fatalf("%s: apply moving the sssd span: %v (reason %q, item %q), want refused invalid naming %s", tc.name, err, reason, item, tc.refused)
			}
			if got := p.principals(t); tc.want != "" && !slices.Contains(got, tc.want) {
				t.Errorf("%s: users and groups after the apply %v, want %q among them", tc.name, got, tc.want)
			}
		})
	}
}

// principals is every user and group the store holds, each by kind, name
// and number, sorted, so a refused apply's snapshot equals the one before it.
func (s *served) principals(t *testing.T) []string {
	t.Helper()
	var out []string
	for u, err := range s.store.Users(t.Context(), "") {
		if err != nil {
			t.Fatalf("list users: %v", err)
		}
		out = append(out, "user "+u.Name+" "+uidOf(u))
	}
	for g, err := range s.store.Groups(t.Context(), "") {
		if err != nil {
			t.Fatalf("list groups: %v", err)
		}
		gid := ""
		for _, id := range g.IDs {
			if id.Scheme == entity.SchemeGID {
				gid = id.Value
			}
		}
		out = append(out, "group "+g.Name+" "+gid)
	}
	slices.Sort(out)
	return out
}

// refusedUID asserts a POST of a user holding uid is answered 400 under
// spec.uid naming uid.
func refusedUID(t *testing.T, s *served, uid uint32, key string) {
	t.Helper()
	r := s.do(t, http.MethodPost, "/api/v1/users", jsonOf(t, map[string]any{"spec": apiv1.UserSpec{Name: key, UID: ptr(uid)}}), "Idempotency-Key", key)
	if p := r.problem(t); r.status != http.StatusBadRequest || p.Field != "spec.uid" || !strings.Contains(p.Detail, fmt.Sprint(uid)) {
		t.Errorf("POST /users uid %d: answered %d field %q detail %q, want 400 under spec.uid naming %d", uid, r.status, p.Field, p.Detail, uid)
	}
}

// Under the default sssd span, range_min is refused and the ID below it
// accepted.
func TestLocalPrincipalSpanStart(t *testing.T) {
	s := serve(t, as(entity.RoleOperator, false))
	s.sssd(t)
	refusedUID(t, s, spanStart, "c-start")
	s.createUser(t, apiv1.UserSpec{Name: "below", UID: ptr(uint32(spanStart - 1))}, "c-below")
}

// A stored span moves both ends: its range_min and the ID below its
// range_max are refused, the ID below range_min, range_max itself and a
// number inside the default span are accepted.
func TestLocalPrincipalStoredSpan(t *testing.T) {
	const customMin, customMax = 300_000, 500_000
	c := serve(t, as(entity.RoleOperator, false))
	c.putSetting(t, entity.SettingScope{Kind: entity.ScopeInstallation}, "identity.id_source",
		fmt.Sprintf(`{"source":"sssd","range_min":%d,"range_max":%d}`, customMin, customMax))
	refusedUID(t, c, customMin, "c-cmin")
	refusedUID(t, c, customMax-1, "c-ctop")
	c.createUser(t, apiv1.UserSpec{Name: "cbelow", UID: ptr(uint32(customMin - 1))}, "c-cbelow")
	c.createUser(t, apiv1.UserSpec{Name: "cpast", UID: ptr(uint32(customMax))}, "c-cpast")
	c.createUser(t, apiv1.UserSpec{Name: "cdefault", UID: ptr(uint32(inSpan))}, "c-cdefault")
}

// Under sssd, an edit of a local user's or group's name that keeps the
// number inside the span it took under attributes is accepted.
func TestLocalPrincipalKeepsItsNumberInsideSpan(t *testing.T) {
	k := serve(t, as(entity.RoleOperator, false))
	kept, keptTag := k.createUser(t, apiv1.UserSpec{Name: "kept", UID: ptr(uint32(inSpan))}, "c-kept")
	keptGroup := k.createGroup(t, apiv1.GroupSpec{Name: "keptgroup", GID: ptr(uint32(inSpan))}, "c-keptgroup")
	k.sssd(t)
	if r := k.do(t, http.MethodPatch, "/api/v1/users/"+kept.ID, `{"spec":{"name":"kept2"}}`, "If-Match", keptTag); r.status != http.StatusOK {
		t.Errorf("PATCH the name of a user holding %d: answered %d %s, want 200", inSpan, r.status, r.body)
	}
	if r := k.do(t, http.MethodPatch, "/api/v1/groups/"+keptGroup.ID, `{"spec":{"name":"keptgroup2"}}`, "If-Match", etag(keptGroup.Generation)); r.status != http.StatusOK {
		t.Errorf("PATCH the name of a group holding %d: answered %d %s, want 200", inSpan, r.status, r.body)
	}
}

// Under sssd, a provisioning apply naming a uid inside the span is refused
// naming the user and the field, and writes nothing.
func TestProvisionLocalInsideSpanRefused(t *testing.T) {
	p := planServe(t)
	p.sssd(t)
	before := p.userCount(t)
	file := fmt.Sprintf("source: test\nrevision: 1\nusers:\n  bob: {uid: %d}\n", inSpan)
	_, err := p.provision(t, file)
	if reason, item, ok := api.ProvisionRefusal(err); !ok || reason != "invalid" || item != "users.bob" || !strings.Contains(err.Error(), "spec.uid") {
		t.Errorf("an apply naming uid %d under sssd: %v (reason %q, item %q), want refused invalid naming users.bob and spec.uid", inSpan, err, reason, item)
	}
	if n := p.userCount(t); n != before {
		t.Errorf("users after the refused apply: %d, want %d", n, before)
	}
}

// A file that stores the directory record and turns identity.id_source to
// sssd judges its own principals against that source: a local user or group
// it creates inside the span, a user it moves into the span, and a directory
// user it moves off its formula ID to another RID's, are refused naming the
// item and the field, and nothing is written; a user it edits that keeps a
// number inside the span it already held is accepted.
func TestProvisionSSSDAndLocalInsideSpanInOneFile(t *testing.T) {
	const head = "source: test\nrevision: 1\nsettings:\n  identity.directory.address: ldaps://dc.example.com\n" +
		"  identity.id_source: {source: sssd}\n"
	for _, tc := range []struct {
		name   string
		before func(*planned, *testing.T) // stored before the apply, under attributes
		file   string
		item   string // the refused item; "" for an apply that commits
		field  string // the refused field; for an apply that commits, what the store then holds
	}{
		{"a created user", nil, fmt.Sprintf("users:\n  bob: {uid: %d}\n", inSpan), "users.bob", "spec.uid"},
		{"a created group", nil, fmt.Sprintf("groups:\n  g: {gid: %d}\n", inSpan), "groups.g", "spec.gid"},
		{"a user moved into the span", func(p *planned, t *testing.T) {
			p.createUser(t, apiv1.UserSpec{Name: "carol", UID: ptr(uint32(pastSpan))}, "c-carol")
		}, fmt.Sprintf("users:\n  carol: {uid: %d}\n", inSpan), "users.carol", "spec.uid"},
		{"a user keeping its number", func(p *planned, t *testing.T) {
			p.createUser(t, apiv1.UserSpec{Name: "dave", UID: ptr(uint32(inSpan))}, "c-dave")
		}, fmt.Sprintf("users:\n  dave: {uid: %d, email: dave@example.com}\n", inSpan), "", fmt.Sprintf("user dave %d", inSpan)},
		{"a schema of rfc2307", nil, "  identity.directory.schema: rfc2307\n", "settings.identity.id_source", "rfc2307"},
		{"an id_range overlapping the span", nil, "  identity.id_range: {lo: 1000000, hi: 1999999999}\n", "settings.identity.id_source", "overlaps"},
		{"a directory user moved off its formula ID", func(p *planned, t *testing.T) {
			if err := p.db.Minter().SetIDMapDomainSID(t.Context(), guardDomain); err != nil {
				t.Fatal(err)
			}
			p.dirRecord(t, "alice", guardRID, false, false, guardFormula)
		}, fmt.Sprintf("users:\n  alice: {uid: %d}\n", guardOther), "users.alice", "spec.uid"},
		{"the control: a created user past the span", nil, fmt.Sprintf("users:\n  bob: {uid: %d}\n", pastSpan), "", fmt.Sprintf("user bob %d", pastSpan)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := planServeWith(t, nil, func(d *api.Deps) {
				d.Settings = append(writeTable(), settings.Of("nd", settings.At(entity.ScopeNode), nodeFields{}),
					identity.Section(), identity.DirectorySection())
			})
			if tc.before != nil {
				tc.before(p, t)
			}
			before := p.written(t, entity.SettingScope{Kind: entity.ScopeInstallation})
			held := p.principals(t)
			_, err := p.provision(t, head+tc.file)
			if tc.item == "" {
				if err != nil {
					t.Errorf("%s: apply: %v, want committed", tc.name, err)
				}
				if got := p.principals(t); !slices.Contains(got, tc.field) {
					t.Errorf("%s: users and groups after the apply %v, want %q among them", tc.name, got, tc.field)
				}
				return
			}
			if reason, item, ok := api.ProvisionRefusal(err); !ok || reason != "invalid" || item != tc.item || !strings.Contains(err.Error(), tc.field) {
				t.Errorf("%s: apply: %v (reason %q, item %q), want refused invalid naming %s and %s", tc.name, err, reason, item, tc.item, tc.field)
			}
			if after := p.written(t, entity.SettingScope{Kind: entity.ScopeInstallation}); after != before {
				t.Errorf("%s: the refused apply changed the store:\nbefore %s\nafter  %s", tc.name, before, after)
			}
			// No user or group is written, and none is renumbered: carol
			// keeps her number past the span.
			if got := p.principals(t); !slices.Equal(got, held) {
				t.Errorf("%s: users and groups after the refused apply %v, want %v", tc.name, got, held)
			}
		})
	}
}

// On an empty installation a user created with no uid gets the default
// range's first, 2000200000; with the uid counter raised to 1000050 under the
// earlier default, the next still gets 2000200000, and the holder of 1000050
// keeps it.
func TestDefaultIDRangeLocal(t *testing.T) {
	const old = 1_000_050
	for _, raised := range []bool{false, true} {
		t.Run(fmt.Sprintf("raised=%t", raised), func(t *testing.T) {
			s := serve(t, as(entity.RoleOperator, false))
			var holder entity.User
			if raised {
				holder = entity.User{Principal: entity.NewUser(), Name: "holder"}
				if _, err := s.store.PutUser(t.Context(), holder, 0, entity.Alloc{UID: true, RID: true, Range: entity.IDRange{Lo: old, Hi: 1_999_999_999}}); err != nil {
					t.Fatal(err)
				}
			}
			u, _ := s.createUser(t, apiv1.UserSpec{Name: "fresh"}, "c-fresh")
			if got := numberIn(u.Spec.UID); got != newLo {
				t.Errorf("a user created with no uid: uid %d, want %d", got, newLo)
			}
			if raised {
				if rec, _ := s.userRecord(t, holder.Principal.ID.String()); uidOf(rec) != fmt.Sprint(old) {
					t.Errorf("the holder of %d after the new default: uid %q, want it kept", old, uidOf(rec))
				}
			}
		})
	}
}

// The directory principals RFC 18 §4.7's guard rows edit: RIDs of
// S-1-5-21-123-456-789, whose formula IDs under SSSD's defaults are
// 1842600000 plus the RID.
const (
	guardDomain  = "S-1-5-21-123-456-789"
	guardRID     = 1107
	guardFormula = 1_842_601_107
	guardOther   = 1_842_601_108 // RID 1108's formula ID
	guardAttr    = 10030         // a uidNumber kept from attributes
	groupRID     = 513           // Domain Users
	groupFormula = 1_842_600_513
)

// guardRange is an identity.id_range below the span, so its edges and the
// span's are four distinct numbers.
var guardRange = entity.IDRange{Lo: 100_000, Hi: 199_999}

// dirRecord stores a directory principal named name, a user or a group,
// holding RID rid of guardDomain and the uid or gid n, as a mint leaves it;
// a local one, holding no dir spelling, when local is set.
func (s *served) dirRecord(t *testing.T, name string, rid uint32, group, local bool, n uint32) entity.Principal {
	t.Helper()
	d, err := sid.ParseSIDString(fmt.Sprintf("%s-%d", guardDomain, rid))
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	sid.EncodeSID(&b, d)
	ids := entity.ProtocolIDs{{Scheme: entity.SchemeDir, Value: name}, {Scheme: entity.SchemeSID, Value: b.String()}}
	if local {
		ids = ids[1:] // its SID alone: a user holds a uid and a SID, or neither
	}
	if group {
		g := entity.Group{Principal: entity.NewGroup(), Name: name, IDs: append(ids, entity.ProtocolID{Scheme: entity.SchemeGID, Value: fmt.Sprint(n)})}
		if _, err := s.store.PutGroup(t.Context(), g, 0, entity.Alloc{}); err != nil {
			t.Fatalf("store group %s: %v", name, err)
		}
		return g.Principal
	}
	u := entity.User{Principal: entity.NewUser(), Name: name, IDs: append(ids, entity.ProtocolID{Scheme: entity.SchemeUID, Value: fmt.Sprint(n)})}
	if _, err := s.store.PutUser(t.Context(), u, 0, entity.Alloc{}); err != nil {
		t.Fatalf("store user %s: %v", name, err)
	}
	return u.Principal
}

// guardEdit is one edit of a principal's number and whether it is accepted.
type guardEdit struct {
	n  uint32
	ok bool
}

// RFC 18 §10's "ID source settings", its directory bullet: under sssd, with
// the directory's domain SID stored, an edit moving a directory principal's
// uid, or a directory group's gid, to another RID's formula ID or to a
// number outside identity.id_range is refused 400 under spec.uid or
// spec.gid; to its own formula ID or into identity.id_range, at either edge,
// it is accepted, and so is an edit keeping a number it already holds. With
// no domain SID stored, no formula ID can be computed, so only id_range
// numbers are accepted; under attributes, and for a local principal, the
// guard does not apply. Catches the guard skipped for a directory principal
// or a group, an id_range edge off by one, a kept number refused, and the
// guard applied under attributes or to a local principal.
func TestDirectoryPrincipalNumberGuard(t *testing.T) {
	for _, c := range []struct {
		name         string
		source, sid  bool
		rng          entity.IDRange
		group, local bool
		held         uint32
		edits        []guardEdit
	}{
		{name: "user", source: true, sid: true, held: guardAttr, edits: []guardEdit{
			{guardAttr, true}, {guardOther, false}, {guardAttr + 1, false}, {guardFormula, true}, {pastSpan, true}}},
		{name: "user, id_range edges", source: true, sid: true, rng: guardRange, held: guardFormula, edits: []guardEdit{
			{guardRange.Lo - 1, false}, {guardRange.Lo, true}, {guardRange.Hi, true}, {guardRange.Hi + 1, false},
			{spanStart, false}, {spanEnd, false}, {guardFormula, true}}},
		{name: "group", source: true, sid: true, group: true, held: guardAttr, edits: []guardEdit{
			{groupFormula + 1, false}, {guardAttr + 1, false}, {groupFormula, true}, {pastSpan, true}}},
		{name: "no domain SID stored", source: true, held: guardAttr, edits: []guardEdit{
			{guardFormula, false}, {guardOther, false}, {pastSpan, true}}},
		{name: "attributes", sid: true, held: guardAttr, edits: []guardEdit{
			{guardOther, true}, {guardAttr + 1, true}}},
		{name: "local principal", source: true, sid: true, local: true, held: guardAttr, edits: []guardEdit{
			{guardAttr + 1, true}, {pastSpan, true}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := serve(t, as(entity.RoleOperator, false))
			if c.source {
				s.sssd(t)
			}
			if c.sid {
				if err := s.db.Minter().SetIDMapDomainSID(t.Context(), guardDomain); err != nil {
					t.Fatal(err)
				}
			}
			if c.rng != (entity.IDRange{}) {
				s.setIDRange(t, c.rng)
			}
			rid, kind, field, path := uint32(guardRID), "uid", "spec.uid", "/api/v1/users/"
			if c.group {
				rid, kind, field, path = groupRID, "gid", "spec.gid", "/api/v1/groups/"
			}
			p := s.dirRecord(t, "dir", rid, c.group, c.local, c.held)
			for _, e := range c.edits {
				var gen uint64
				if c.group {
					g, _, err := s.store.Group(t.Context(), p)
					if err != nil {
						t.Fatal(err)
					}
					gen = g.Generation
				} else {
					u, _, err := s.store.User(t.Context(), p)
					if err != nil {
						t.Fatal(err)
					}
					gen = u.Generation
				}
				r := s.do(t, http.MethodPatch, path+p.ID.String(), fmt.Sprintf(`{"spec":{%q:%d}}`, kind, e.n), "If-Match", etag(gen))
				if e.ok {
					if r.status != http.StatusOK {
						t.Errorf("an edit to %s %d: %d %s, want 200", kind, e.n, r.status, r.body)
					}
					continue
				}
				if pr := r.problem(t); r.status != http.StatusBadRequest || pr.Field != field || !strings.Contains(pr.Detail, fmt.Sprint(e.n)) {
					t.Errorf("an edit to %s %d: answered %d field %q detail %q, want 400 under %s naming %d", kind, e.n, r.status, pr.Field, pr.Detail, field, e.n)
				}
			}
		})
	}
}
