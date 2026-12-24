package idmap

import (
	"fmt"
	"math"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// keysPerDomain is a domain's slice keys under the default helpers.
const keysPerDomain = DefaultHelpers + 1

// The domain SIDs of RFC 18 §4.7's vectors, named by their last sub-authority.
const (
	d74    = "S-1-5-21-1000-2000-74"
	d81    = "S-1-5-21-1000-2000-81"
	d540   = "S-1-5-21-1000-2000-540"
	d789   = "S-1-5-21-123-456-789"
	d3912  = "S-1-5-21-3000-4000-3912"
	d6325  = "S-1-5-21-5000-6000-6325"
	d7251  = "S-1-5-21-5000-6000-7251"
	d7784  = "S-1-5-21-5000-6000-7784"
	d11710 = "S-1-5-21-5000-6000-11710"
	d13659 = "S-1-5-21-5000-6000-13659"
	d19434 = "S-1-5-21-1000-2000-19434"
	d72    = "S-1-5-21-7-8-72"
	d25    = "S-1-5-21-9-9-25"
	d129   = "S-1-5-21-9-9-129"

	// Found by search: domains whose primary hashes to 9742 under the defaults,
	// the slice just before d540's 9743.
	d21549 = "S-1-5-21-1000-2000-21549"
	d37164 = "S-1-5-21-1000-2000-37164"

	// Found by search: a domain whose k = 2 key alone hashes to slice 0 of the
	// fifty slices, where only the cluster wrapping from d25 and d129's 49 reaches.
	d989 = "S-1-5-21-9-8-9"

	// Found by search: a domain whose primary hashes to 2610, where d81's k = 1
	// key hashes under the defaults.
	d15673 = "S-1-5-21-1000-2000-15673"

	// RFC 18's default_domain vectors: both primaries hash to 9999.
	d9501  = "S-1-5-21-1000-2000-9501"
	d23651 = "S-1-5-21-1000-2000-23651"
	// Found by search: a third primary on 9999, so 23651 and it run a cluster onto 0.
	d29307 = "S-1-5-21-1000-2000-29307"
	// Found by search: a domain whose primary hashes to slice 0 under the defaults.
	d353 = "S-1-5-21-1000-2000-353"
)

// Slices the vectors name.
const (
	slice2245 = 2245
	slice2246 = 2246
	slice2247 = 2247
	slice2248 = 2248
	slice9743 = 9743
	slice49   = 49
	slice5000 = 5000 // a slice no vector key holds or reaches
	slice2610 = 2610
	slice9999 = 9999 // the last slice under the defaults
)

// The other ranges the vectors name: three slices of 300000 from 0, and fifty
// slices of 200000 from 0.
var (
	threeSlices = Range{Min: 0, Max: 1_000_000, Size: 300_000}
	// elevenSlices is exactly one slice per key of a domain.
	elevenSlices = Range{Min: 0, Max: keysPerDomain * sssdRangeSize, Size: sssdRangeSize}
	fiftySlices  = Range{Min: 0, Max: 10_000_000, Size: 200_000}
	topRange     = Range{Min: sssdRangeMin, Max: maxRangeMax, Size: sssdRangeSize}
)

const (
	rid1107    = 1107
	rid1108    = 1108
	rid801000  = 801000
	rid400000  = 400000
	rid800000  = 800000
	rid300000  = 300_000   // k = 1 under threeSlices
	rid1400123 = 1_400_123 // k = 7
)

// slice13 is where the pin-of-an-unknown-key rows pin two keys of d989.
const slice13 = 13

// pinnedInOrder pins each of d789's keys to the slice of its own k.
func pinnedInOrder() map[string]uint64 {
	pins := map[string]uint64{}
	for k, key := range domainKeys(d789, sssdRangeSize, DefaultHelpers) {
		pins[key.String()] = uint64(k)
	}
	return pins
}

// collisionVectors is every collision row of RFC 18 §4.7's vectors and of its
// §10 "slice collisions and pins" row. want is the Installation column, 0 when
// it says allocated. coll names the collisions to find; all asks for all 11 of
// the directory's keys in collision, none for no key in collision.
var collisionVectors = []struct {
	name     string
	p        Params
	dir      string
	rid      uint32
	want     uint32
	coll     []Collision
	all      bool
	none     bool
	unlisted bool
}{
	{
		name: "two primaries on 2245", dir: d81, rid: rid1107,
		p:    Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74, d81}},
		coll: []Collision{{Key: d81, Slice: slice2245, Shared: []Shared{{slice2245, []string{d74}}}}},
	},
	{
		name: "two primaries on 2245, listed the other way round", dir: d81, rid: rid1107,
		p:    Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d81, d74}},
		coll: []Collision{{Key: d81, Slice: slice2245, Shared: []Shared{{slice2245, []string{d74}}}}},
	},
	{
		name: "74 judged with 81's pin to 2246 set aside", dir: d74, rid: rid1107,
		p:    Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74, d81}, Pins: map[string]uint64{d81: slice2246}},
		coll: []Collision{{Key: d74, Slice: slice2245, Shared: []Shared{{slice2245, []string{d81}}}}},
	},
	{
		name: "74 judged with 81's pin to slice 0 set aside", dir: d74, rid: rid1107,
		p:    Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74, d81}, Pins: map[string]uint64{d81: 0}},
		coll: []Collision{{Key: d74, Slice: slice2245, Shared: []Shared{{slice2245, []string{d81}}}}},
	},
	{
		name: "74 beside 81 as the default domain", dir: d74, rid: rid1107, want: 449201107,
		p: Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74, d81}, DefaultDomain: d81},
	},
	{
		name: "default_domain", dir: d789, rid: rid1107, want: 201107,
		p: Params{Helpers: DefaultHelpers, Range: defaultRange, DefaultDomain: d789},
	},
	{
		name: "23651 on 9999 beside the default domain 9501", dir: d23651, rid: rid1107, want: 2000001107,
		p: Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d9501, d23651}, DefaultDomain: d9501},
	},
	{
		name: "23651 on 9999 with 9501 pinned to 0 instead, set aside", dir: d23651, rid: rid1107,
		p:    Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d9501, d23651}, Pins: map[string]uint64{d9501: 0}},
		coll: []Collision{{Key: d23651, Slice: slice9999, Shared: []Shared{{slice9999, []string{d9501}}}}},
	},
	{
		name: "the default domain's primary is never in collision, a cluster running onto 0", dir: d9501, rid: rid1107, want: 201107,
		p: Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d9501, d23651, d29307}, DefaultDomain: d9501},
	},
	{
		name: "a directory primary hashing to 0 beside the default domain", dir: d353, rid: rid1107,
		p:    Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d353, d81}, DefaultDomain: d81},
		coll: []Collision{{Key: d353, Slice: 0, Shared: []Shared{{0, []string{d81}}}}},
	},
	{
		name: "the default domain is known with all its keys, domains empty", dir: d15673, rid: rid1107,
		p:    Params{Helpers: DefaultHelpers, Range: defaultRange, DefaultDomain: d81},
		coll: []Collision{{Key: d15673, Slice: slice2610, Shared: []Shared{{slice2610, []string{d81}}}}},
	},
	{
		name: "the default domain's secondary is judged like any key", dir: d9501, rid: rid300000,
		p: Params{Helpers: DefaultHelpers, Range: threeSlices, DefaultDomain: d9501},
	},
	{
		name: "81's secondary pinned to slice 0 is set aside, back on 2610", dir: d15673, rid: rid1107,
		p:    Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d15673, d81}, Pins: map[string]uint64{d81 + "-200000": 0}},
		coll: []Collision{{Key: d15673, Slice: slice2610, Shared: []Shared{{slice2610, []string{d81}}}}},
	},
	{
		name: "pinned to 2246", dir: d81, rid: rid1108, want: 449401108,
		p: Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74, d81}, Pins: map[string]uint64{d81: slice2246}},
	},
	{
		name: "directory's domain unlisted", dir: d81, rid: rid1107, all: true, unlisted: true,
		p: Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74}},
	},
	{
		name: "secondary on its own primary's slice", dir: d540, rid: rid801000,
		p:    Params{Helpers: DefaultHelpers, Range: defaultRange},
		coll: []Collision{{Key: d540 + "-800000", Slice: slice9743, Shared: []Shared{{slice9743, nil}}}},
	},
	{
		name: "primary sharing only with its own secondary", dir: d540, rid: rid1107, want: 1948801107,
		p: Params{Helpers: DefaultHelpers, Range: defaultRange},
	},
	{
		name: "pinned to 0", dir: d789, rid: rid1107, want: 201107,
		p: Params{Helpers: DefaultHelpers, Range: defaultRange, Pins: map[string]uint64{d789: 0}},
	},
	{
		name: "3912 in the cluster 2245 to 2246", dir: d3912, rid: rid1107,
		p:    Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74, d81, d3912}},
		coll: []Collision{{Key: d3912, Slice: slice2246, Shared: []Shared{{slice2245, []string{d74, d81}}}}},
	},
	{
		name: "3912 without 81", dir: d3912, rid: rid1107, want: 449401107,
		p: Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74, d3912}},
	},
	{
		name: "three slices", dir: d789, rid: rid1107, all: true,
		p: Params{Helpers: DefaultHelpers, Range: threeSlices},
	},
	{
		name: "cluster wrapping from 49 onto 0", dir: d72, rid: rid1107,
		p:    Params{Helpers: DefaultHelpers, Range: fiftySlices, Domains: []string{d72, d25, d129}},
		coll: []Collision{{Key: d72, Slice: 0, Shared: []Shared{{slice49, []string{d129, d25}}, {0, nil}}}},
	},
	{
		name: "7784 outside the cluster 2245 to 2246", dir: d7784, rid: rid1107, want: 449601107,
		p: Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74, d81, d7784}},
	},
	{
		name: "7784 at s + 2 behind three keys", dir: d7784, rid: rid1107,
		p:    Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74, d81, d7784, d6325}},
		coll: []Collision{{Key: d7784, Slice: slice2247, Shared: []Shared{{slice2245, []string{d74, d81, d6325}}}}},
	},
	{
		name: "11710 outside the cluster 2245 to 2246", dir: d11710, rid: rid1107, want: 449801107,
		p: Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74, d81, d11710}},
	},
	{
		name: "11710 at s + 3 behind two pairs", dir: d11710, rid: rid1107,
		p:    Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74, d81, d11710, d7251, d13659}},
		coll: []Collision{{Key: d11710, Slice: slice2248, Shared: []Shared{{slice2245, []string{d74, d81}}, {slice2246, []string{d13659, d7251}}}}},
	},
	{
		name: "a ring exactly full", dir: d789, rid: rid1107, all: true,
		p: Params{Helpers: DefaultHelpers, Range: elevenSlices},
	},
	{
		name: "a ring exactly full, each key pinned to its own k", dir: d789, rid: rid1400123, want: rid1400123, none: true,
		p: Params{Helpers: DefaultHelpers, Range: elevenSlices, Pins: pinnedInOrder()},
	},
	{
		name: "a lone key just past a wrapped cluster", dir: d989, rid: rid800000, want: 1_000_000,
		p: Params{Helpers: DefaultHelpers, Range: fiftySlices, Domains: []string{d25, d129, d989}},
	},
	{
		name: "the directory's primary pinned past the last slice", dir: d789, rid: rid1107,
		p:    Params{Helpers: DefaultHelpers, Range: defaultRange, Pins: map[string]uint64{d789: defaultRange.Slices()}},
		coll: []Collision{{Key: d789, Slice: defaultRange.Slices()}},
	},
	{
		// A settings write refuses this k = 11 pin key under the default helpers;
		// the plan still holds its slice.
		name: "a pin of a key no known domain has holds its slice", dir: d989, rid: rid1107,
		p:    Params{Helpers: DefaultHelpers, Range: fiftySlices, Pins: map[string]uint64{d989 + "-2200000": slice13, d989: slice13}},
		coll: []Collision{{Key: d989, Slice: slice13, Shared: []Shared{{slice13, nil}}}},
	},
	{
		name: "a wrapped cluster reaches a lone key on 0", dir: d989, rid: rid400000,
		p:    Params{Helpers: DefaultHelpers, Range: fiftySlices, Domains: []string{d25, d129, d989}},
		coll: []Collision{{Key: d989 + "-400000", Slice: 0, Shared: []Shared{{slice49, []string{d129, d25}}}}},
	},
	{
		name: "a pin of a secondary makes its whole domain known", dir: d81, rid: rid1107,
		p:    Params{Helpers: DefaultHelpers, Range: defaultRange, Pins: map[string]uint64{d74 + "-200000": slice5000}},
		coll: []Collision{{Key: d81, Slice: slice2245, Shared: []Shared{{slice2245, []string{d74}}}}},
	},
	{
		name: "a pinned secondary on its primary's slice voids the exception", dir: d540, rid: rid1107,
		p:    Params{Helpers: DefaultHelpers, Range: defaultRange, Pins: map[string]uint64{d540 + "-800000": slice9743}},
		coll: []Collision{{Key: d540, Slice: slice9743, Shared: []Shared{{slice9743, nil}}}},
	},
	{
		name: "a pin of an unlisted domain reserves its slice", dir: d81, rid: rid1107,
		p:    Params{Helpers: DefaultHelpers, Range: defaultRange, Pins: map[string]uint64{d74: slice2245}},
		coll: []Collision{{Key: d81, Slice: slice2245, Shared: []Shared{{slice2245, []string{d74}}}}},
	},
}

// sameShared compares two shared slices by slice and holders, an empty
// holders list equal to none.
func sameShared(a, b Shared) bool { return a.Slice == b.Slice && slices.Equal(a.Holders, b.Holders) }

func TestCollisionsVectors(t *testing.T) {
	for _, v := range collisionVectors {
		t.Run(v.name, func(t *testing.T) {
			pl := NewPlan(v.p, v.dir)
			if pl.Unlisted() != v.unlisted {
				t.Errorf("Unlisted() = %v, want %v", pl.Unlisted(), v.unlisted)
			}
			id, miss := pl.ID(v.dir, v.rid)
			_, got := pl.Collisions(-1)
			if v.want != 0 {
				if miss != MissNone || id != v.want {
					t.Errorf("ID(%s, %d) = %d, %v; want %d, MissNone", v.dir, v.rid, id, miss, v.want)
				}
				key, _ := KeyOf(v.dir, v.rid, v.p.Range.Size, DefaultHelpers)
				for _, c := range got {
					if c.Key == key.String() || v.none {
						t.Errorf("Collisions() names %s, want it free", c.Key)
					}
				}
				return
			}
			if miss != MissCollision {
				t.Errorf("ID(%s, %d) = %d, %v; want MissCollision", v.dir, v.rid, id, miss)
			}
			if v.all && len(got) != keysPerDomain {
				t.Errorf("Collisions() = %d keys, want all %d", len(got), keysPerDomain)
			}
			for _, w := range v.coll {
				i := slices.IndexFunc(got, func(c Collision) bool { return c.Key == w.Key })
				if i < 0 {
					t.Errorf("Collisions() = %+v, want it to name %s", got, w.Key)
					continue
				}
				c := got[i]
				if c.Slice != w.Slice || !slices.EqualFunc(c.Shared, w.Shared, sameShared) {
					t.Errorf("Collisions() %s = slice %d, shared %+v; want %d, %+v",
						w.Key, c.Slice, c.Shared, w.Slice, w.Shared)
				}
			}
			if !slices.IsSortedFunc(got, func(a, b Collision) int { return strings.Compare(a.Key, b.Key) }) {
				t.Errorf("Collisions() not sorted by key: %+v", got)
			}
		})
	}
}

func TestPrimaryExemption(t *testing.T) {
	cases := []struct {
		name      string
		domains   []string
		primaryOK bool
	}{
		{"alone: the cluster starts at 9743", nil, true},
		{"one key on 9742 ends its own cluster there", []string{d540, d21549}, true},
		{"two keys on 9742 run their cluster onto 9743", []string{d540, d21549, d37164}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pl := NewPlan(Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: c.domains}, d540)
			id, miss := pl.ID(d540, rid1107)
			if c.primaryOK && (miss != MissNone || id != 1948801107) {
				t.Errorf("primary ID(%s, %d) = %d, %v; want 1948801107, MissNone", d540, rid1107, id, miss)
			}
			if !c.primaryOK && miss != MissCollision {
				t.Errorf("primary ID(%s, %d) = %d, %v; want MissCollision", d540, rid1107, id, miss)
			}
			if _, miss := pl.ID(d540, rid801000); miss != MissCollision {
				t.Errorf("secondary ID(%s, %d) miss = %v, want MissCollision", d540, rid801000, miss)
			}
		})
	}
}

// The helpers rows: SSSD's own k = 20 vector, which the default 10 helpers do
// not reach, and the two helpers refusals.
const (
	d123          = "S-1-5-21-1-2-3"
	rid4000000    = 4_000_000 // k = 20
	helpers20     = 20
	helpersTooBig = maxHelpers + 1
	bigRangeSize  = 300_000 // with helpersOver, a first RID past 2^32 - 1
	helpersOver   = 15_000
	helpers5      = 5
	exactSize     = math.MaxUint32 / helpers5 // helpers5 * exactSize is 2^32 - 1 exactly
)

func TestHelpers(t *testing.T) {
	zero := NewPlan(Params{Range: defaultRange}, d789)
	if id, miss := zero.ID(d789, rid1107); miss != MissNone || id != 1842601107 {
		t.Errorf("helpers 0: ID(%s, %d) = %d, %v; want 1842601107, MissNone", d789, rid1107, id, miss)
	}
	if _, miss := zero.ID(d789, sssdRangeSize); miss != MissPastSecondary {
		t.Errorf("helpers 0: ID(%s, %d) miss = %v, want MissPastSecondary", d789, sssdRangeSize, miss)
	}
	if _, ok := ParseKey(d789+"-200000", sssdRangeSize, 0); ok {
		t.Errorf("helpers 0: ParseKey(%s-200000) ok, want refused", d789)
	}
	twenty := NewPlan(Params{Range: defaultRange, Helpers: helpers20}, d123)
	if id, miss := twenty.ID(d123, rid4000000); miss != MissNone || id != 351800000 {
		t.Errorf("helpers 20: ID(%s, %d) = %d, %v; want 351800000, MissNone", d123, rid4000000, id, miss)
	}
	if rid, ok := twenty.Claim(351800000); !ok || rid != rid4000000 {
		t.Errorf("helpers 20: Claim(351800000) = %d, %v; want %d, true", rid, ok, rid4000000)
	}
	if _, miss := NewPlan(Params{Range: defaultRange, Helpers: DefaultHelpers}, d123).ID(d123, rid4000000); miss != MissPastSecondary {
		t.Errorf("helpers 10: ID(%s, %d) miss = %v, want MissPastSecondary", d123, rid4000000, miss)
	}

	refusals := []struct {
		name string
		p    Params
		want string // the text the refusal names; "" when accepted
	}{
		{"helpers above the cap", Params{Range: defaultRange, Helpers: helpersTooBig}, "helpers: 21475 is above 21474"},
		{"helpers at the cap", Params{Range: defaultRange, Helpers: maxHelpers}, ""},
		{"helpers * range_size past 2^32 - 1", Params{Range: Range{Min: 0, Max: maxRangeMax, Size: bigRangeSize}, Helpers: helpersOver}, "helpers * range_size"},
		{"helpers * range_size exactly 2^32 - 1", Params{Range: Range{Min: 0, Max: maxRangeMax, Size: exactSize}, Helpers: helpers5}, ""},
		{"helpers * range_size just past 2^32 - 1", Params{Range: Range{Min: 0, Max: maxRangeMax, Size: exactSize + 1}, Helpers: helpers5}, "helpers * range_size"},
	}
	for _, c := range refusals {
		for _, check := range []struct {
			what string
			err  error
		}{{"Valid", c.p.Valid()}, {"PinConflict", PinConflict(c.p)}} {
			if c.want == "" && check.err != nil || c.want != "" && (check.err == nil || !strings.Contains(check.err.Error(), c.want)) {
				t.Errorf("%s: %s = %v, want %q", c.name, check.what, check.err, c.want)
			}
		}
		if _, miss := NewPlan(c.p, d789).ID(d789, rid1107); (c.want != "") != (miss == MissNoDomain) {
			t.Errorf("%s: ID miss = %v, want MissNoDomain only when refused", c.name, miss)
		}
	}
}

func TestIDMisses(t *testing.T) {
	pl := NewPlan(Params{Helpers: DefaultHelpers, Range: defaultRange}, d789)
	if _, miss := NewPlan(Params{Helpers: DefaultHelpers, Range: defaultRange}, "").ID(d789, rid1107); miss != MissNoDomain {
		t.Errorf("ID with no directory domain: miss = %v, want MissNoDomain", miss)
	}
	if _, miss := pl.ID(d81, rid1107); miss != MissOtherDomain {
		t.Errorf("ID(%s) under %s: miss = %v, want MissOtherDomain", d81, d789, miss)
	}
	if _, miss := pl.ID(d789, 2_200_000); miss != MissPastSecondary {
		t.Errorf("ID(%s, 2200000): miss = %v, want MissPastSecondary", d789, miss)
	}
	if _, miss := NewPlan(Params{Helpers: DefaultHelpers, Range: defaultRange}, "S-1-5-32").ID("S-1-5-32", 544); miss != MissNoDomain {
		t.Errorf("ID under a directory domain SSSD does not map: miss = %v, want MissNoDomain", miss)
	}
}

func TestClaimInvertsID(t *testing.T) {
	checked := 0
	for _, v := range collisionVectors {
		if v.want == 0 {
			continue
		}
		if rid, ok := NewPlan(v.p, v.dir).Claim(v.want); !ok || rid != v.rid {
			t.Errorf("%s: Claim(%d) = %d, %v; want %d, true", v.name, v.want, rid, ok, v.rid)
		}
		checked++
	}
	// The formula rows a mint under the defaults, domains empty, allocates.
	allocated := map[string]bool{"three slices": true, "secondary on own primary": true}
	for _, v := range formulaVectors {
		if !v.keyOK {
			continue
		}
		var pins map[string]uint64
		if v.pinned {
			pins = map[string]uint64{v.key.String(): v.slice}
		}
		_, rid, _ := DomainRID(v.sid)
		pl := NewPlan(Params{Helpers: DefaultHelpers, Range: v.r, Pins: pins}, v.key.Domain)
		id, miss := pl.ID(v.key.Domain, rid)
		if allocated[v.name] {
			if miss != MissCollision {
				t.Errorf("%s: ID(%s) = %d, %v; want MissCollision", v.name, v.sid, id, miss)
			}
			continue
		}
		if miss != MissNone || id != v.id {
			t.Errorf("%s: ID(%s) = %d, %v; want %d, MissNone", v.name, v.sid, id, miss, v.id)
			continue
		}
		if got, ok := pl.Claim(id); !ok || got != rid {
			t.Errorf("%s: Claim(%d) = %d, %v; want %d, true", v.name, id, got, ok, rid)
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("no vector row checked")
	}

	plain := NewPlan(Params{Helpers: DefaultHelpers, Range: defaultRange}, d789)
	collided := NewPlan(Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74, d81}}, d81)
	top := NewPlan(Params{Helpers: DefaultHelpers, Range: topRange}, d19434)
	claims := []struct {
		name string
		pl   Plan
		n    uint32
		rid  uint32
		ok   bool
	}{
		{"Domain Users' gid maps to RID 513", plain, 1842600513, 513, true},
		{"k = 10 maps back", plain, 1484000005, 2000005, true},
		{"k = 11's slice", plain, 1073600000, 0, false},
		{"below range_min", plain, 199999, 0, false},
		{"range_max, excluded", plain, 2000200000, 0, false},
		{"a slice whose key is in collision", collided, 449201107, 0, false},
		{"the directory's domain not known", NewPlan(Params{Helpers: DefaultHelpers, Range: defaultRange}, ""), 1842601107, 0, false},
		{"the last whole slice", top, 2147201107, 1107, true},
		{"past the last whole slice", top, 2147400000, 0, false},
	}
	for _, c := range claims {
		if rid, ok := c.pl.Claim(c.n); ok != c.ok || rid != c.rid {
			t.Errorf("%s: Claim(%d) = %d, %v; want %d, %v", c.name, c.n, rid, ok, c.rid, c.ok)
		}
	}
}

func TestParseKey(t *testing.T) {
	cases := []struct {
		s    string
		want Key
		ok   bool
	}{
		{d789, Key{Domain: d789}, true},
		{d789 + "-200000", Key{Domain: d789, First: 200000}, true},
		{d789 + "-2000000", Key{Domain: d789, First: 2000000}, true},
		{d789 + "-2200000", Key{}, false},         // k = 11
		{"S-1-5-21-1-2-3-150000", Key{}, false},   // not a multiple of range_size
		{d789 + "-250000", Key{}, false},          // k = 1, not a multiple of range_size
		{d789 + "-0", Key{}, false},               // k = 0 is the bare domain
		{d789 + "-0200000", Key{}, false},         // leading zero
		{"s-1-5-21-123-456-789", Key{}, false},    // lower case
		{"S-1-5-32-544", Key{}, false},            // builtin
		{"S-1-5-21-1-2-4294967296", Key{}, false}, // sub-authority past 2^32 - 1
	}
	for _, c := range cases {
		if got, ok := ParseKey(c.s, sssdRangeSize, DefaultHelpers); ok != c.ok || got != c.want {
			t.Errorf("ParseKey(%q) = %+v, %v; want %+v, %v", c.s, got, ok, c.want, c.ok)
		}
	}
}

func TestDefaultDomainRefusals(t *testing.T) {
	cases := []struct {
		name string
		p    Params
		want string // the text the refusal names; "" when accepted
	}{
		{"not a domain SID", Params{Range: defaultRange, DefaultDomain: "S-1-5-21-1-2"}, "default_domain"},
		{"not listed in domains", Params{Range: defaultRange, Domains: []string{d74}, DefaultDomain: d81}, "default_domain"},
		{"listed", Params{Range: defaultRange, Domains: []string{d74, d81}, DefaultDomain: d81}, ""},
		{"domains empty", Params{Range: defaultRange, DefaultDomain: d81}, ""},
	}
	for _, c := range cases {
		for _, check := range []struct {
			what string
			err  error
		}{{"Valid", c.p.Valid()}, {"PinConflict", PinConflict(c.p)}} {
			if c.want == "" && check.err != nil || c.want != "" && (check.err == nil || !strings.Contains(check.err.Error(), c.want)) {
				t.Errorf("%s: %s = %v, want %q", c.name, check.what, check.err, c.want)
			}
		}
	}
}

func TestPinConflict(t *testing.T) {
	cases := []struct {
		name string
		p    Params
		key  string // the pin's key the refusal names; "" when accepted
		why  string // the reason the refusal gives, when the row names one
	}{
		{"81 onto 74's 2245", Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74, d81}, Pins: map[string]uint64{d81: slice2245}}, d81, ""},
		{"789 onto its own secondary's 7717", Params{Helpers: DefaultHelpers, Range: defaultRange, Pins: map[string]uint64{d789: 7717}}, d789, ""},
		{"3912 into the cluster 2245 to 2246", Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74, d81, d3912}, Pins: map[string]uint64{d3912: slice2246}}, d3912, ""},
		{"81 onto 2246", Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74, d81}, Pins: map[string]uint64{d81: slice2246}}, "", ""},
		{"a pin past the last slice", Params{Helpers: DefaultHelpers, Range: defaultRange, Pins: map[string]uint64{d789: defaultRange.Slices()}}, d789, "past the last slice"},
		{"a ring exactly full, each key pinned to its own k", Params{Helpers: DefaultHelpers, Range: elevenSlices, Pins: pinnedInOrder()}, "", ""},
		{"the primary onto a pin of a key no known domain has", Params{Helpers: DefaultHelpers, Range: fiftySlices, Pins: map[string]uint64{d989 + "-2200000": slice13, d989: slice13}}, d989, ""},
		{"onto 0, which the cluster from 49 wraps onto", Params{Helpers: DefaultHelpers, Range: fiftySlices, Domains: []string{d25, d129}, Pins: map[string]uint64{d989 + "-400000": 0}}, d989 + "-400000", ""},
		{"onto 0 with nothing on 49", Params{Helpers: DefaultHelpers, Range: fiftySlices, Pins: map[string]uint64{d989 + "-400000": 0}}, "", ""},
		{"the default domain's primary key", Params{Helpers: DefaultHelpers, Range: defaultRange, DefaultDomain: d789, Pins: map[string]uint64{d789: slice5000}}, d789, "default_domain's primary key"},
		{"a key to slice 0 beside a default domain", Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74, d81}, DefaultDomain: d74, Pins: map[string]uint64{d81 + "-200000": 0}}, d81 + "-200000", "default_domain's slice"},
		{"a key to slice 0 with no default domain", Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d74, d81}, Pins: map[string]uint64{d81 + "-200000": 0}}, "", ""},
		{"the default domain beside a key on 9999", Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d9501, d23651}, DefaultDomain: d9501}, "", ""},
		{"the default domain under a cluster running from 9999 onto 0", Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d9501, d23651, d29307}, DefaultDomain: d9501}, "", ""},
		{"15673 onto 2610, which the default domain's k = 1 key holds, domains empty", Params{Helpers: DefaultHelpers, Range: defaultRange, DefaultDomain: d81, Pins: map[string]uint64{d15673: slice2610}}, d15673, ""},
		{"15673 onto 2245, where the default domain's primary hashes but never sits", Params{Helpers: DefaultHelpers, Range: defaultRange, DefaultDomain: d81, Pins: map[string]uint64{d15673: slice2245}}, "", ""},
		{"81 onto 2245, held by the unlisted pinned domain 74's primary", Params{Helpers: DefaultHelpers, Range: defaultRange, Domains: []string{d81}, Pins: map[string]uint64{d74 + "-200000": slice5000, d81: slice2245}}, d81, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := PinConflict(c.p)
			switch {
			case c.key == "" && err != nil:
				t.Errorf("PinConflict = %v, want nil", err)
			case c.key != "" && (err == nil || !strings.Contains(err.Error(), "pin of "+c.key+" to slice") || !strings.Contains(err.Error(), c.why)):
				t.Errorf("PinConflict = %v, want an error naming the pin of %s, %q", err, c.key, c.why)
			}
		})
	}
}

// PinConflict's work over many pins: as many domains with every key pinned as
// the 64 pins allow, apart, on a ring large enough that no pin conflicts.
// maxBytesPerKey is far below one key's occupancy rebuilt per pin.
const (
	manyPinDomains = maxPins / keysPerDomain
	pinSpacing     = 1000
	maxBytesPerKey = 4 * 1024
)

func TestPinConflictLinearInPins(t *testing.T) {
	p := Params{Helpers: DefaultHelpers, Range: Range{Min: 0, Max: maxRangeMax, Size: 1}, Pins: map[string]uint64{}}
	for d := range manyPinDomains {
		dom := fmt.Sprintf("S-1-5-21-1-1-%d", d)
		p.Domains = append(p.Domains, dom)
		for k := range keysPerDomain {
			p.Pins[Key{Domain: dom, First: uint64(k)}.String()] = uint64(len(p.Pins)) * pinSpacing
		}
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := PinConflict(p)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("PinConflict over %d apart pins = %v, want nil", len(p.Pins), err)
	}
	if got, limit := after.TotalAlloc-before.TotalAlloc, uint64(len(p.Pins))*maxBytesPerKey; got > limit {
		t.Errorf("PinConflict over %d pins allocated %d bytes, want at most %d (%d per pin)", len(p.Pins), got, limit, maxBytesPerKey)
	}
}

// maxPlanBytes bounds what one plan over a few domains allocates: far below a
// byte per slice of a range of 2^31 slices.
const maxPlanBytes = 1 << 20

func TestPlanSparseHugeN(t *testing.T) {
	p := Params{Helpers: DefaultHelpers, Range: Range{Min: 0, Max: maxRangeMax, Size: 1}, Domains: []string{d74, d81, d3912}}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	pl := NewPlan(p, d81)
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > maxPlanBytes {
		t.Errorf("NewPlan over %d slices allocated %d bytes, want at most %d", p.Range.Slices(), got, maxPlanBytes)
	}
	if _, miss := pl.ID(d81, 0); miss == MissNoDomain {
		t.Errorf("ID(%s, 0) miss = MissNoDomain, want a plan of the domain", d81)
	}
}

// d515 is RFC 18 §4.7's past-table domain: its k = 11 key, past the default
// ten helper slices, and its k = 5 key both hash to slice 5079.
const d515 = "S-1-5-21-1000-2000-515"

// A stored past-table k counts its key among the known keys at its hashed
// slice, so the directory's own key sharing that slice is in collision; a k
// at or below helpers, and a k of no shared slice, change nothing. Catches
// the past table ignored, and a k below helpers counted twice.
func TestPastTableKeys(t *testing.T) {
	const (
		rid1000042 = 1_000_042 // k = 5
		k11        = 11
		k12        = 12
		slice5079  = 5079
	)
	key11 := Key{Domain: d515, First: k11 * sssdRangeSize}.String()
	key5 := Key{Domain: d515, First: 5 * sssdRangeSize}.String()
	if a, b := HashSlice(key11, defaultRange.Slices()), HashSlice(key5, defaultRange.Slices()); a != slice5079 || b != slice5079 {
		t.Fatalf("slices of %s and %s = %d, %d; want both %d", key11, key5, a, b, slice5079)
	}
	base := Params{Helpers: DefaultHelpers, Range: defaultRange}
	if _, miss := NewPlan(base, d515).ID(d515, rid1000042); miss != MissNone {
		t.Fatalf("RID %d with no past table: miss %v, want a formula ID", rid1000042, miss)
	}
	for _, tc := range []struct {
		name string
		past []uint64
		want Miss
	}{
		{"k = 11 stored", []uint64{k11}, MissCollision},
		{"k = 11 stored twice", []uint64{k11, k11}, MissCollision},
		{"k = 12 stored", []uint64{k12}, MissNone},
		{"k = 5, at or below helpers", []uint64{5}, MissNone},
	} {
		p := base
		p.PastTable = tc.past
		if _, miss := NewPlan(p, d515).ID(d515, rid1000042); miss != tc.want {
			t.Errorf("%s: ID(%s, %d) miss = %v, want %v", tc.name, d515, rid1000042, miss, tc.want)
		}
	}
}

// The bounds on a plan's cost. From helpersSmall the two domains' keys join
// into long clusters of the default ring, so doubling helpers less than
// doubles a linear build's bytes and grows a build with one shared-slice list
// per key about tenfold, at a size it survives; at maxHelpers, the most Valid
// accepts, the build and a status read stay bounded.
const (
	helpersSmall      = 3000
	planGrowthMax     = 3         // bytes at 2 * helpersSmall over bytes at helpersSmall: 1.6 measured linear, 9.9 with a list per key
	planBuildBytesMax = 128 << 20 // a linear build takes about 46 MiB at maxHelpers; one list per key took 23 GiB
	namedCollisions   = 16
	collisionsAllocs  = 1 // the returned slice alone
)

// planBytes is what NewPlan allocates for p with dir d81, and the plan.
func planBytes(p Params) (uint64, Plan) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	pl := NewPlan(p, d81)
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc, pl
}

// NewPlan builds each cluster's shared slices once, not once per key in it,
// so its bytes grow linearly with helpers, and Collisions hands back the
// count and the first n without copying those lists. The growth is checked
// first, at sizes a quadratic build survives, so it fails on its assertion
// before the maxHelpers build could take tens of GiB. Catches a build
// quadratic in the cluster's keys, held under the identity lock, and a
// status read that copies the lists again.
func TestPlanCostAtMaxHelpers(t *testing.T) {
	p := Params{Range: defaultRange, Helpers: helpersSmall, Domains: []string{d74, d81}}
	small, _ := planBytes(p)
	p.Helpers *= 2
	double, _ := planBytes(p)
	if double > planGrowthMax*small {
		t.Fatalf("NewPlan bytes at helpers %d = %d KiB, %.1f times %d KiB at helpers %d; want at most %d times",
			p.Helpers, double>>10, float64(double)/float64(small), small>>10, helpersSmall, planGrowthMax)
	}
	p.Helpers = maxHelpers
	got, pl := planBytes(p)
	if got > planBuildBytesMax {
		t.Errorf("NewPlan at helpers %d allocated %d MiB, want at most %d MiB", maxHelpers, got>>20, planBuildBytesMax>>20)
	}
	total, first := pl.Collisions(namedCollisions)
	if total != maxHelpers+1 || len(first) != namedCollisions {
		t.Errorf("Collisions(%d) = %d keys, %d named; want %d, %d", namedCollisions, total, len(first), maxHelpers+1, namedCollisions)
	}
	if got := testing.AllocsPerRun(10, func() { pl.Collisions(namedCollisions) }); got > collisionsAllocs {
		t.Errorf("Collisions(%d) at helpers %d = %v allocations, want at most %d", namedCollisions, maxHelpers, got, collisionsAllocs)
	}
}
