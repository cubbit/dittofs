package entity

import (
	"encoding/json"
	"net/netip"
	"strings"
	"testing"
)

func TestIDTextRoundTrip(t *testing.T) {
	id := NewFileID()
	got, err := ParseFileID(id.String())
	if err != nil || got != id {
		t.Fatalf("ParseFileID(%s) = %v, %v", id, got, err)
	}
	for _, bad := range []string{"", "nope", "{" + id.String() + "}", "urn:uuid:" + id.String()} {
		if _, err := ParseShareID(bad); err == nil {
			t.Errorf("ParseShareID(%q) accepted", bad)
		}
	}
	if !(FileID{}).IsZero() || id.IsZero() {
		t.Error("IsZero")
	}
}

func TestPrincipalText(t *testing.T) {
	p := NewGroup()
	if s := p.String(); !strings.HasPrefix(s, "group:") {
		t.Fatalf("String() = %q", s)
	}
	b, err := json.Marshal(map[string]Principal{"p": p})
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]Principal
	if err := json.Unmarshal(b, &back); err != nil || back["p"] != p {
		t.Fatalf("JSON round trip: %s -> %v, %v", b, back, err)
	}
	for _, bad := range []string{"", "user", "admin:" + p.ID.String(), "user:x"} {
		if _, err := ParsePrincipal(bad); err == nil {
			t.Errorf("ParsePrincipal(%q) accepted", bad)
		}
	}
	if _, err := (Principal{}).MarshalText(); err == nil {
		t.Error("the zero principal marshalled")
	}
}

// A machine principal survives its text form, as the management API and an
// open's owner write it.
func TestMachinePrincipalText(t *testing.T) {
	p := Principal{Kind: PrincipalMachine, ID: NewPrincipalID()}
	b, err := p.MarshalText()
	if err != nil {
		t.Fatalf("MarshalText(%v): %v", p, err)
	}
	if back, err := ParsePrincipal(string(b)); err != nil || back != p {
		t.Fatalf("ParsePrincipal(%q) = %v, %v; want %v", b, back, err, p)
	}
}

// The principals of uid and gid 0 and 65534 are stored in file records and ACLs, so
// each one's number is fixed; the group of 65534 is the last well-known one.
func TestReservedPrincipals(t *testing.T) {
	for _, c := range []struct {
		name string
		p    Principal
		id   byte
	}{{"anonymous", AnonymousPrincipal, 0x0C}, {"root", RootPrincipal, 0x0D}, {"root's group", RootGroupPrincipal, 0x0E}, {"anonymous's group", AnonymousGroupPrincipal, 0x0F}} {
		if want := (Principal{PrincipalSpecial, PrincipalID{15: c.id}}); c.p != want {
			t.Errorf("%s = %v, want %v", c.name, c.p, want)
		}
		if !c.p.WellKnown() {
			t.Errorf("%s is not well-known", c.name)
		}
	}
	if (Principal{PrincipalSpecial, PrincipalID{15: 0x10}}).WellKnown() {
		t.Error("0x10 is well-known; anonymous's group is the last")
	}
}

// A bare number's ID is fixed, holds its number back, and is shared with no
// other principal: not the other kind's of the same number, not a
// well-known's, not a minted one's. Zero is no bare number.
func TestNumericIDs(t *testing.T) {
	wellKnown := []Principal{Owner, OwnerGroup, Everyone, OwnerRights, CreatorOwner, CreatorGroup, AuthenticatedUsers,
		Administrators, System, Network, BuiltinUsers, AnonymousPrincipal, RootPrincipal, RootGroupPrincipal, AnonymousGroupPrincipal}
	for _, n := range []uint32{1, 12, 13, 14, 15, 1000, 65533, 65534, NoID - 1} {
		u, g := NumericUser(n), NumericGroup(n)
		if u.ID == g.ID {
			t.Errorf("NumericUser(%d) and NumericGroup(%d) share the ID %x", n, n, u.ID)
		}
		for _, p := range []Principal{u, g} {
			if got, ok := p.Numeric(); !ok || got != n {
				t.Errorf("%v.Numeric() = %d, %v; want %d", p, got, ok, n)
			}
			if !FixedID(p.ID) || p.WellKnown() {
				t.Errorf("%v: fixed %v, well-known %v; want fixed and not well-known", p, FixedID(p.ID), p.WellKnown())
			}
			for _, w := range wellKnown {
				if p.ID == w.ID {
					t.Errorf("%v shares its ID with the well-known %v", p, w)
				}
			}
		}
	}
	// The form is stored in file records, so its bytes are fixed.
	if want := (PrincipalID{11: 0x01, 15: 0x07}); NumericUser(7).ID != want {
		t.Errorf("NumericUser(7).ID = %x, want %x", NumericUser(7).ID, want)
	}
	if want := (PrincipalID{11: 0x02, 14: 0x01, 15: 0x00}); NumericGroup(256).ID != want {
		t.Errorf("NumericGroup(256).ID = %x, want %x", NumericGroup(256).ID, want)
	}
	for _, w := range wellKnown {
		if !FixedID(w.ID) {
			t.Errorf("the well-known %v's ID is not fixed", w)
		}
	}
	for range 1000 {
		if id := NewPrincipalID(); FixedID(id) {
			t.Fatalf("a minted ID %x is fixed", id)
		}
	}
	for _, p := range []Principal{{Kind: PrincipalUser}, {Kind: PrincipalGroup}, NumericUser(0), NumericGroup(0), NumericUser(NoID), NumericGroup(NoID),
		{Kind: PrincipalGroup, ID: NumericUser(7).ID}, {Kind: PrincipalSpecial, ID: NumericUser(7).ID}} {
		if n, ok := p.Numeric(); ok {
			t.Errorf("%v.Numeric() = %d, true; want no bare number", p, n)
		}
	}
}

func TestEnumText(t *testing.T) {
	for v := ShareEnabled; v <= ShareRetired; v++ {
		b, err := v.MarshalText()
		var back ShareState
		if err != nil || back.UnmarshalText(b) != nil || back != v {
			t.Errorf("%d: %q, %v -> %v", v, b, err, back)
		}
	}
	if s := ShareState(0).String(); s != "" {
		t.Errorf("unknown state printed as %q", s)
	}
	if _, err := ShareState(99).MarshalText(); err == nil {
		t.Error("unknown state marshalled")
	}
	var a ShareAccess
	if err := a.UnmarshalText([]byte("read-write")); err != nil || a != AccessReadWrite {
		t.Errorf("read-write -> %v, %v", a, err)
	}
}

func TestShareNames(t *testing.T) {
	for name, want := range map[string]bool{
		"photos":                true,
		"Back Up$":              true,
		"ünïcode":               true,
		strings.Repeat("é", 80): true,
		strings.Repeat("é", 81): false,
		"":                      false,
		"ipc$":                  false,
		"a/b":                   false,
		"a\\b":                  false,
		"a:b":                   false,
		"a*":                    false,
		"a?":                    false,
		`a"`:                    false,
		"a<":                    false,
		"a>":                    false,
		"a|":                    false,
		"a\tb":                  false,
		"a\x00":                 false,
		"\xff":                  false,
	} {
		if got := ValidShareName(name); got != want {
			t.Errorf("ValidShareName(%q) = %v", name, got)
		}
	}
	if FoldShareName("Photos") != FoldShareName("PHOTOS") || FoldShareName("a") == FoldShareName("b") {
		t.Error("fold")
	}
	if !HiddenShareName("admin$") || HiddenShareName("admin") {
		t.Error("hidden")
	}
}

func TestSharePaths(t *testing.T) {
	for path, want := range map[string]bool{
		"/photos":                      true,
		"/home/alice":                  true,
		"/":                            false,
		"":                             false,
		"photos":                       false,
		"/a/":                          false,
		"//a":                          false,
		"/a/./b":                       false,
		"/a/..":                        false,
		"/a\x00":                       false,
		"/" + strings.Repeat("x", 256): false,
	} {
		if got := ValidSharePath(path); got != want {
			t.Errorf("ValidSharePath(%q) = %v", path, got)
		}
	}
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"/home", "/home/alice", true},
		{"/home", "/homes", false},
		{"/home", "/home", false},
		{"/home/alice", "/home", false},
	} {
		if got := PathAncestor(c.a, c.b); got != c.want {
			t.Errorf("PathAncestor(%q, %q) = %v", c.a, c.b, got)
		}
	}
	if got := strings.Join(PathAncestors("/a/b/c"), ","); got != "/a,/a/b" {
		t.Errorf("PathAncestors = %s", got)
	}
}

func TestShareStateGate(t *testing.T) {
	for s, want := range map[ShareState]error{
		ShareEnabled: nil, ShareQuiesced: ErrDelay,
		ShareRemoving: ErrStale, ShareRetired: ErrStale, 0: ErrStale,
	} {
		if got := s.Gate(); got != want {
			t.Errorf("%v.Gate() = %v, want %v", s, got, want)
		}
	}
}

// A format a node holds a range for and the installation records no version
// of reads as its first one; the store format is never filled in, and the
// entries the installation holds stay as they are, the map it got unchanged.
func TestActiveVersions(t *testing.T) {
	active := map[Format]uint32{FormatJournal: 2}
	formats := map[Format]VersionRange{
		FormatStore:   {1, 1},
		FormatJournal: {1, 2},
		FormatBlock:   {1, 1},
	}

	got := ActiveVersions(active, formats)
	want := map[Format]uint32{FormatJournal: 2, FormatBlock: FormatBlock.FirstVersion()}

	if len(got) != len(want) {
		t.Fatalf("ActiveVersions = %v, want %v", got, want)
	}

	for f, v := range want {
		if got[f] != v {
			t.Errorf("ActiveVersions[%s] = %d, want %d", f, got[f], v)
		}
	}

	if len(active) != 1 {
		t.Errorf("ActiveVersions changed its input: %v", active)
	}

	if got := ActiveVersions(nil, nil); len(got) != 0 {
		t.Errorf("ActiveVersions(nil, nil) = %v, want none", got)
	}
}

func TestClientRuleValid(t *testing.T) {
	cidr := ClientMatch{CIDR: netip.MustParsePrefix("10.0.0.0/8")}
	for _, c := range []struct {
		r    ClientRule
		want bool
	}{
		{ClientRule{cidr, AccessRead}, true},
		{ClientRule{ClientMatch{Netgroup: "lab"}, AccessReadWrite}, true},
		{ClientRule{cidr, AccessAdmin}, false},
		{ClientRule{ClientMatch{}, AccessRead}, false},
		{ClientRule{ClientMatch{CIDR: cidr.CIDR, Netgroup: "lab"}, AccessRead}, false},
	} {
		if got := c.r.Valid(); got != c.want {
			t.Errorf("%+v.Valid() = %v", c.r, got)
		}
	}
}

// The fold is a 16-bit table: a character outside the BMP is not folded.
func TestFoldShareNameBMPOnly(t *testing.T) {
	if got := FoldShareName("ß𐐨é"); got != "ß𐐨É" {
		t.Errorf("FoldShareName = %q", got)
	}
}

func TestHandleOneSpelling(t *testing.T) {
	s, f := NewShareID(), NewFileID()
	h := NewHandle(s, f)
	gs, gf, err := h.Parse()
	if err != nil || gs != s || gf != f || h.Share() != s {
		t.Fatalf("Parse = %v %v %v", gs, gf, err)
	}
	for _, alias := range []Handle{h[:len(h)-1], append(append(Handle{}, h...), 0), append(Handle{2}, h[1:]...), nil} {
		if _, _, err := alias.Parse(); err != ErrStale {
			t.Errorf("alias %x parsed: %v", []byte(alias), err)
		}
	}
}

// An NLM host's new NSM state number is a new Boot for the same name.
func TestNSMBoot(t *testing.T) {
	a, b := NSMBoot(3), NSMBoot(5)
	if a == b || a != NSMBoot(3) || a[7] != 3 || a[0] != 0 {
		t.Errorf("verifiers %x and %x", a, b)
	}
}

// Settings that differ in scope kind, scope ID or key never share a
// reference, even where their bytes would run together.
func TestSettingRefDistinct(t *testing.T) {
	inst, node := SettingScope{Kind: ScopeInstallation}, SettingScope{Kind: ScopeNode, ID: [16]byte{1}}
	refs := map[string]ResourceRef{
		"installation ab": SettingRef(inst, "ab"),
		"installation b":  SettingRef(inst, "b"),
		"node ab":         SettingRef(node, "ab"),
		"share ab":        SettingRef(SettingScope{Kind: ScopeShare, ID: [16]byte{1}}, "ab"),
		"node 2 ab":       SettingRef(SettingScope{Kind: ScopeNode, ID: [16]byte{2}}, "ab"),
	}
	seen := map[string]string{}
	for name, r := range refs {
		if r.Kind != ResourceSetting {
			t.Errorf("%s: kind %v, want setting", name, r.Kind)
		}
		if other, ok := seen[string(r.ID)]; ok {
			t.Errorf("%s and %s share the reference %x", name, other, r.ID)
		}
		seen[string(r.ID)] = name
	}
	if a, b := SettingRef(node, "ab"), SettingRef(node, "ab"); string(a.ID) != string(b.ID) {
		t.Errorf("one setting named twice: %x and %x, want equal", a.ID, b.ID)
	}
}

// Every known format reads as version 1 while the installation records no
// entry for it, and a format this binary does not know has none.
func TestFormatFirstVersion(t *testing.T) {
	for _, c := range []struct {
		f    Format
		want uint32
	}{
		{FormatStore, 1},
		{FormatJournal, 1},
		{FormatBlock, 1},
		{FormatSettings, 1},
		{200, 0},
	} {
		if got := c.f.FirstVersion(); got != c.want {
			t.Errorf("%s first version: %d, want %d", c.f, got, c.want)
		}
	}
}
