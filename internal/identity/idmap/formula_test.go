package idmap

import (
	"strings"
	"testing"
)

// SSSD's default span: ldap_idmap_range_min, ldap_idmap_range_max and
// ldap_idmap_range_size.
const (
	sssdRangeMin  = 200_000
	sssdRangeMax  = 2_000_200_000
	sssdRangeSize = 200_000
)

var defaultRange = Range{Min: sssdRangeMin, Max: sssdRangeMax, Size: sssdRangeSize}

// formulaVectors is every row of RFC 18 §4.7's vector table. key is the slice
// key the formula hashes; keyOK is false for a RID past k = 10, which KeyOf
// refuses under the default helpers but SSSD still maps under key, as the
// table shows. pinned rows take slice from the pin and hash nothing. id is the
// Formula column.
var formulaVectors = []struct {
	name   string
	sid    string
	r      Range
	key    Key
	keyOK  bool
	pinned bool
	hash   uint32
	slice  uint64
	id     uint32
}{
	{"rid 0", "S-1-5-21-123-456-789-0", defaultRange, Key{"S-1-5-21-123-456-789", 0}, true, false, 0x56d96abc, 9212, 1842600000},
	{"rid 513", "S-1-5-21-123-456-789-513", defaultRange, Key{"S-1-5-21-123-456-789", 0}, true, false, 0x56d96abc, 9212, 1842600513},
	{"rid 1107", "S-1-5-21-123-456-789-1107", defaultRange, Key{"S-1-5-21-123-456-789", 0}, true, false, 0x56d96abc, 9212, 1842601107},
	{"k = 10", "S-1-5-21-123-456-789-2000005", defaultRange, Key{"S-1-5-21-123-456-789", 2000000}, true, false, 0x76b7f57b, 7419, 1484000005},
	{"k = 11", "S-1-5-21-123-456-789-2200000", defaultRange, Key{"S-1-5-21-123-456-789", 2200000}, false, false, 0xd8df2f97, 5367, 1073600000},
	{"long domain primary", "S-1-5-21-2153326666-2176343378-3404031434-1107", defaultRange, Key{"S-1-5-21-2153326666-2176343378-3404031434", 0}, true, false, 0x058ca6ed, 3853, 770801107},
	{"last rid of primary", "S-1-5-21-2153326666-2176343378-3404031434-199999", defaultRange, Key{"S-1-5-21-2153326666-2176343378-3404031434", 0}, true, false, 0x058ca6ed, 3853, 770999999},
	{"first secondary", "S-1-5-21-2153326666-2176343378-3404031434-200000", defaultRange, Key{"S-1-5-21-2153326666-2176343378-3404031434", 200000}, true, false, 0x60b80489, 2521, 504400000},
	{"k = 2", "S-1-5-21-2153326666-2176343378-3404031434-450123", defaultRange, Key{"S-1-5-21-2153326666-2176343378-3404031434", 400000}, true, false, 0x4f724fe4, 1620, 324250123},
	{"sssd test k = 1", "S-1-5-21-1-2-3-210000", defaultRange, Key{"S-1-5-21-1-2-3", 200000}, true, false, 0x1dbbe912, 4162, 832610000},
	{"sssd test k = 20", "S-1-5-21-1-2-3-4000000", defaultRange, Key{"S-1-5-21-1-2-3", 4000000}, false, false, 0x9c948f7e, 1758, 351800000},
	{"named range primary", "S-1-5-21-123-456-789-1107", Range{100000, 1000100000, 500000}, Key{"S-1-5-21-123-456-789", 0}, true, false, 0x56d96abc, 1212, 606101107},
	{"named range secondary", "S-1-5-21-2153326666-2176343378-3404031434-700000", Range{100000, 1000100000, 500000}, Key{"S-1-5-21-2153326666-2176343378-3404031434", 500000}, true, false, 0x1bbb33b8, 1304, 652300000},
	{"three slices", "S-1-5-21-123-456-789-1107", Range{0, 1000000, 300000}, Key{"S-1-5-21-123-456-789", 0}, true, false, 0x56d96abc, 0, 1107},
	{"last slice, range_max at 2^31 - 1", "S-1-5-21-1000-2000-19434-1107", Range{sssdRangeMin, maxRangeMax, sssdRangeSize}, Key{"S-1-5-21-1000-2000-19434", 0}, true, false, 0x50748dff, 10735, 2147201107},
	{"pinned to 0", "S-1-5-21-123-456-789-1107", defaultRange, Key{"S-1-5-21-123-456-789", 0}, true, true, 0, 0, 201107},
	{"domain 74", "S-1-5-21-1000-2000-74-1107", defaultRange, Key{"S-1-5-21-1000-2000-74", 0}, true, false, 0xc1512b85, 2245, 449201107},
	{"domain 81 hashed", "S-1-5-21-1000-2000-81-1107", defaultRange, Key{"S-1-5-21-1000-2000-81", 0}, true, false, 0x05cb0935, 2245, 449201107},
	{"domain 81 pinned to 2246", "S-1-5-21-1000-2000-81-1107", defaultRange, Key{"S-1-5-21-1000-2000-81", 0}, true, true, 0, 2246, 449401107},
	{"secondary on own primary", "S-1-5-21-1000-2000-540-801000", defaultRange, Key{"S-1-5-21-1000-2000-540", 800000}, true, false, 0x0ecf7fff, 9743, 1948801000},
	{"domain 3912", "S-1-5-21-3000-4000-3912-1107", defaultRange, Key{"S-1-5-21-3000-4000-3912", 0}, true, false, 0x7110e396, 2246, 449401107},
	{"domain 7784", "S-1-5-21-5000-6000-7784-1107", defaultRange, Key{"S-1-5-21-5000-6000-7784", 0}, true, false, 0xbb00a767, 2247, 449601107},
	{"domain 11710", "S-1-5-21-5000-6000-11710-1107", defaultRange, Key{"S-1-5-21-5000-6000-11710", 0}, true, false, 0x29bf9868, 2248, 449801107},
}

func TestFormulaVectors(t *testing.T) {
	for _, v := range formulaVectors {
		t.Run(v.name, func(t *testing.T) {
			domain, rid, ok := DomainRID(v.sid)
			if !ok || domain != v.key.Domain {
				t.Fatalf("DomainRID(%q) = %q, %d, %v, want %q, true", v.sid, domain, rid, ok, v.key.Domain)
			}
			key, ok := KeyOf(domain, rid, v.r.Size, DefaultHelpers)
			if ok != v.keyOK {
				t.Fatalf("KeyOf(%q, %d, %d) ok = %v, want %v", domain, rid, v.r.Size, ok, v.keyOK)
			}
			if ok && key != v.key {
				t.Errorf("KeyOf(%q, %d, %d) = %+v, want %+v", domain, rid, v.r.Size, key, v.key)
			}
			slice := v.slice
			if !v.pinned {
				if got := Murmur3([]byte(v.key.String()), sssdSeed); got != v.hash {
					t.Errorf("Murmur3(%q) = %#x, want %#x", v.key.String(), got, v.hash)
				}
				slice = HashSlice(v.key.String(), v.r.Slices())
				if slice != v.slice {
					t.Errorf("HashSlice(%q, %d) = %d, want %d", v.key.String(), v.r.Slices(), slice, v.slice)
				}
			}
			if got := FormulaID(v.r, slice, v.key, rid); got != v.id {
				t.Errorf("FormulaID(%+v, %d, %+v, %d) = %d, want %d", v.r, slice, v.key, rid, got, v.id)
			}
		})
	}
}

func TestKeyString(t *testing.T) {
	for _, tc := range []struct {
		key  Key
		want string
	}{
		{Key{"S-1-5-21-1-2-3", 0}, "S-1-5-21-1-2-3"},
		{Key{"S-1-5-21-1-2-3", 200000}, "S-1-5-21-1-2-3-200000"},
	} {
		if got := tc.key.String(); got != tc.want {
			t.Errorf("%+v.String() = %q, want %q", tc.key, got, tc.want)
		}
	}
}

func TestSlicesDropPartialTop(t *testing.T) {
	for _, tc := range []struct {
		r    Range
		want uint64
	}{
		{Range{0, 1_000_000, 300_000}, 3},
		{Range{sssdRangeMin, maxRangeMax, sssdRangeSize}, 10736},
		{defaultRange, 10000},
	} {
		if got := tc.r.Slices(); got != tc.want {
			t.Errorf("%+v.Slices() = %d, want %d", tc.r, got, tc.want)
		}
	}
}

func TestContains(t *testing.T) {
	for _, tc := range []struct {
		n    uint32
		want bool
	}{
		{sssdRangeMin - 1, false},
		{sssdRangeMin, true},
		{sssdRangeMax - 1, true},
		{sssdRangeMax, false},
	} {
		if got := defaultRange.Contains(tc.n); got != tc.want {
			t.Errorf("defaultRange.Contains(%d) = %v, want %v", tc.n, got, tc.want)
		}
	}
}

func TestCanonicalSID(t *testing.T) {
	for _, tc := range []struct {
		s    string
		want bool
	}{
		{"S-1-5-21-123-456-789", true},
		{"S-1-5-21-0123-456-789", false},
		{"s-1-5-21-123-456-789", false},
		{"S-1-5-21-123-456-789-", false},
		{"S-1--5", false},
		{"", false},
		{"S-1-5-21-+123-456-789", false},
		{"S-1-5-21-1-2-3", true},
		{"S-1-5-21-1-2-4294967295", true},
		{"S-1-5-21-1-2-4294967296", false},
		{"S-1-4294967301-21-1-2-3", false},
		{"S-1-5-32", false},
		{"S-1-5-21-1-2", false},
		{"S-1-5-21-1-2-3-4", false},
		{"S-1-5-22-1-2-3", false},
	} {
		if got := CanonicalSID(tc.s); got != tc.want {
			t.Errorf("CanonicalSID(%q) = %v, want %v", tc.s, got, tc.want)
		}
	}
}

func TestDomainRIDRefuses(t *testing.T) {
	for _, s := range []string{
		"", "S-1-5", "S-1-5-21-0123-456-789-1107", "S-1-5-21-1-2-3-01107",
		"S-1-4294967301-21-1-2-3-1107", // authority 2^32 + 5
		"S-1-5-32-544",                 // builtin Administrators
		"S-1-5-18",                     // LocalSystem
		"S-1-5-21-1-2-1107",            // two domain sub-authorities
		"S-1-5-21-1-2-3-4-1107",        // four domain sub-authorities
		"S-1-5-21-1-2-3-4294967296",    // RID past 32 bits
	} {
		if d, rid, ok := DomainRID(s); ok {
			t.Errorf("DomainRID(%q) = %q, %d, true, want ok false", s, d, rid)
		}
	}
}

func TestDomainRIDTopSubAuthority(t *testing.T) {
	const s = "S-1-5-21-4294967295-1-2-4294967295"
	domain, rid, ok := DomainRID(s)
	if !ok || domain != "S-1-5-21-4294967295-1-2" || rid != 4294967295 {
		t.Errorf("DomainRID(%q) = %q, %d, %v, want %q, 4294967295, true", s, domain, rid, ok, "S-1-5-21-4294967295-1-2")
	}
}

// TestHashSliceCollisions checks the slices RFC 18 §4.7's collision and pin
// keys hash to over N = 50.
func TestHashSliceCollisions(t *testing.T) {
	const n = 50
	for _, tc := range []struct {
		key  string
		want uint64
	}{
		{"S-1-5-21-7-8-72", 0},
		{"S-1-5-21-7-8-72-600000", 0},
		{"S-1-5-21-9-9-25", 49},
		{"S-1-5-21-9-9-129", 49},
	} {
		if got := HashSlice(tc.key, n); got != tc.want {
			t.Errorf("HashSlice(%q, %d) = %d, want %d", tc.key, n, got, tc.want)
		}
	}
}

func TestRangeValid(t *testing.T) {
	for _, tc := range []struct {
		name  string
		r     Range
		field string // the field the refusal names; empty when valid
	}{
		{"defaults", defaultRange, ""},
		{"span of one slice", Range{0, sssdRangeSize, sssdRangeSize}, ""},
		{"range_max at 2^31 - 1", Range{sssdRangeMin, maxRangeMax, sssdRangeSize}, ""},
		{"size 0", Range{sssdRangeMin, sssdRangeMax, 0}, "range_size"},
		{"max equal to min", Range{sssdRangeMin, sssdRangeMin, sssdRangeSize}, "range_max"},
		{"max below min", Range{sssdRangeMax, sssdRangeMin, sssdRangeSize}, "range_max"},
		{"span one below size", Range{0, sssdRangeSize - 1, sssdRangeSize}, "range_size"},
		{"range_max at 2^31", Range{sssdRangeMin, maxRangeMax + 1, sssdRangeSize}, "range_max"},
		{"range_max at 2^32 - 1", Range{sssdRangeMin, 4294967295, sssdRangeSize}, "range_max"},
	} {
		err := tc.r.Valid()
		switch {
		case tc.field == "" && err != nil:
			t.Errorf("%s: %+v.Valid() = %v, want nil", tc.name, tc.r, err)
		case tc.field != "" && (err == nil || !strings.Contains(err.Error(), tc.field)):
			t.Errorf("%s: %+v.Valid() = %v, want an error naming %s", tc.name, tc.r, err, tc.field)
		}
	}
}
