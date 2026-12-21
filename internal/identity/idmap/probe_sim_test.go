package idmap

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
)

// simKey is one slice key a simulated client registers.
type simKey struct {
	key     string
	domain  string
	primary bool
	slice   uint64 // its pin, or its hashed slice
	pinned  bool
	moved   bool // its pin is set aside: the client probes it from its hashed slice
	dflt    bool // the default domain's primary: on slice 0, registered before any other key
}

// unplaced is a key the client failed to register.
const unplaced = ^uint64(0)

// simulate is SSSD's sss_idmap_calculate_range over one registration order: a
// pinned key takes its pin or fails; a hashed key takes its slice when free,
// else moves to the next free slice, wrapping from n - 1 to 0. With
// secondariesProbe false, a secondary key fails on a taken slice instead of
// moving. It returns each key's final slice, unplaced on a failure. It touches
// only taken slices, so n can be large.
func simulate(n uint64, order []simKey, secondariesProbe bool) map[string]uint64 {
	taken := make(map[uint64]bool, len(order))
	got := make(map[string]uint64, len(order))
	for _, k := range order {
		got[k.key] = unplaced
		if k.pinned || (!k.primary && !secondariesProbe) {
			if !taken[k.slice] {
				taken[k.slice], got[k.key] = true, k.slice
			}
			continue
		}
		for s, i := k.slice, uint64(0); i < n; s, i = (s+1)%n, i+1 {
			if !taken[s] {
				taken[s], got[k.key] = true, s
				break
			}
		}
	}
	return got
}

// simCase is one generated installation: a range, the client's domains, the
// directory's domain among them, and the pins.
type simCase struct {
	r       Range
	domains []string // every domain a client registers; domains[0] is the directory's
	listed  []string // Params.Domains: domains, or empty when only the directory's
	pins    map[string]uint64
	dflt    string // Params.DefaultDomain: one of domains, or empty
	helpers uint64
}

// simHelpers is the helpers a case draws from: none, SSSD's default, and more.
var simHelpers = []uint64{0, DefaultHelpers, 2 * DefaultHelpers}

// The generator's shape: slice counts from tight to SSSD's default, domains per
// case scaled so collisions are common, and a pin on about one key in pinOdds.
var simSliceCounts = []uint64{12, 30, 50, 120, 400, 10_000}

const (
	simSliceSize    = 1000
	simCases        = 300
	simOrders       = 20
	simSidPart      = 1 << 20 // sub-authorities drawn below this
	pinOdds         = 25
	zeroPinOdds     = 3   // a pin goes to slice 0, SSSD's default domain slice, about once in this many
	defaultOdds     = 3   // a case names a default domain about once in this many
	maxEdgeCrowding = 3   // listed domains crowded onto slices n - 1 and 0, below this many
	edgeSlices      = 2   // the slices they crowd: n - 1 and 0
	unlistedPinOdds = 5   // a case pins a key of a domain no one lists about once in this many
	keysPerSliceIn  = 2   // at most one random domain per this many keys' worth of slices
	maxSimDomains   = 60  // random domains in one case, at most
	maxCrowding     = 3   // crowding domains in one case, at most
	maxCrowdReach   = 3   // a crowding primary lands fewer than this many slices before a directory key
	maxTargetedN    = 400 // the largest ring searched for SIDs hashing to a chosen slice
)

func randomSID(rng *rand.Rand) string {
	return fmt.Sprintf("S-1-5-21-%d-%d-%d", rng.IntN(simSidPart), rng.IntN(simSidPart), rng.IntN(simSidPart))
}

// sidAt is a random domain SID whose primary hashes to slice s of n: about n draws.
func sidAt(rng *rand.Rand, n, s uint64) string {
	for {
		if d := randomSID(rng); HashSlice(d, n) == s {
			return d
		}
	}
}

// sharingSID is a random domain SID whose primary shares its slice of n with
// one of its own secondaries; helpers is above 0.
func sharingSID(rng *rand.Rand, n, helpers uint64) string {
	for {
		d := randomSID(rng)
		ks := domainKeys(d, simSliceSize, helpers)
		p := HashSlice(ks[0].String(), n)
		for _, k := range ks[1:] {
			if HashSlice(k.String(), n) == p {
				return d
			}
		}
	}
}

// genCase draws an installation. On a small ring it often crowds the
// directory's keys on purpose: a directory domain whose primary shares a slice
// with its own secondary, and domains whose primaries hash onto or just before
// the directory's slices, the shapes random SIDs rarely reach.
func genCase(rng *rand.Rand) simCase {
	n := simSliceCounts[rng.IntN(len(simSliceCounts))]
	maxDomains := max(1, int(n)/(keysPerDomain*keysPerSliceIn)) //nolint:gosec // n is at most 10000
	c := simCase{r: Range{Min: 0, Max: n * simSliceSize, Size: simSliceSize}, pins: map[string]uint64{}}
	c.helpers = simHelpers[rng.IntN(len(simHelpers))]
	keys := int(c.helpers) + 1 //nolint:gosec // at most 21
	targeted := n <= maxTargetedN && c.helpers > 0 && rng.IntN(2) == 0
	if targeted {
		c.domains = append(c.domains, sharingSID(rng, n, c.helpers))
	}
	for range 1 + rng.IntN(min(maxDomains, maxSimDomains)) {
		c.domains = append(c.domains, randomSID(rng))
	}
	if targeted {
		dir := domainKeys(c.domains[0], simSliceSize, c.helpers)
		for range 1 + rng.IntN(maxCrowding) {
			s := HashSlice(dir[rng.IntN(keys)].String(), n)
			c.domains = append(c.domains, sidAt(rng, n, (s+n-rng.Uint64N(maxCrowdReach))%n))
		}
	}
	if len(c.domains) > 1 || rng.IntN(2) == 0 {
		c.listed = append([]string(nil), c.domains...)
		rng.Shuffle(len(c.listed), func(i, j int) { c.listed[i], c.listed[j] = c.listed[j], c.listed[i] })
	}
	// Pins of the client's keys, and now and then of a domain nobody lists.
	for _, d := range c.domains {
		for _, k := range domainKeys(d, simSliceSize, c.helpers) {
			if rng.IntN(pinOdds) == 0 {
				c.pins[k.String()] = pinSlice(rng, n)
			}
		}
	}
	if rng.IntN(unlistedPinOdds) == 0 {
		k := domainKeys(randomSID(rng), simSliceSize, c.helpers)[rng.IntN(keys)]
		c.pins[k.String()] = pinSlice(rng, n)
	}
	// On a small ring, listed domains crowd the slices either side of the wrap.
	if n <= maxTargetedN && len(c.listed) > 0 {
		for range rng.IntN(maxEdgeCrowding) {
			d := sidAt(rng, n, (n-rng.Uint64N(edgeSlices))%n)
			c.domains = append(c.domains, d)
			c.listed = append(c.listed, d)
		}
	}
	// A default domain, the directory's or another, or with domains empty one
	// no list names; the pins a write then refuses, of its primary or to slice
	// 0, are dropped.
	switch {
	case len(c.listed) == 0 && rng.IntN(2) == 0:
		c.dflt = randomSID(rng)
		c.domains = append(c.domains, c.dflt)
		maps.DeleteFunc(c.pins, func(key string, s uint64) bool { return key == c.dflt || s == 0 })
	case rng.IntN(defaultOdds) == 0:
		c.dflt = c.domains[rng.IntN(len(c.domains))]
		maps.DeleteFunc(c.pins, func(key string, s uint64) bool { return key == c.dflt || s == 0 })
	}
	return c
}

// pinSlice is a pin's slice: slice 0 about once in zeroPinOdds, else any.
func pinSlice(rng *rand.Rand, n uint64) uint64 {
	if rng.IntN(zeroPinOdds) == 0 {
		return 0
	}
	return rng.Uint64N(n)
}

// keys is every key the case's client registers: its domains' 11 each and
// every pinned domain's 11, a client mapping a pin mapping its whole domain.
// With applyMoved false the client applies no pin, only the default domain,
// and probes every other key from its hashed slice: moved marks such a key,
// whose pin records only where some other client put it.
func (c simCase) keys(applyMoved bool) []simKey {
	n := c.r.Slices()
	pins := c.pins
	if !applyMoved {
		pins = nil
	}
	var ks []simKey
	domains := slices.Clone(c.domains)
	for s := range c.pins {
		if k, ok := ParseKey(s, c.r.Size, c.helpers); ok && !slices.Contains(domains, k.Domain) {
			domains = append(domains, k.Domain)
		}
	}
	seen := map[string]bool{}
	for _, d := range domains {
		for _, k := range domainKeys(d, c.r.Size, c.helpers) {
			s := k.String()
			seen[s] = true
			_, wasPinned := c.pins[s]
			pin, pinned := pins[s]
			if !pinned {
				pin = HashSlice(s, n)
			}
			dflt := s == c.dflt
			if dflt {
				pin, pinned = 0, true
			}
			ks = append(ks, simKey{key: s, domain: d, primary: k.First == 0, slice: pin, pinned: pinned, moved: wasPinned && !pinned, dflt: dflt})
		}
	}
	for s, pin := range pins {
		if !seen[s] {
			ks = append(ks, simKey{key: s, domain: s, primary: true, slice: pin, pinned: true})
		}
	}
	return ks
}

// order is a random registration order in which each domain's primary comes
// before its secondaries: either every primary at domain load and then the
// secondaries lazily, or domains loading among other domains' secondaries. The
// default domain's primary, when there is one, comes first of all.
func order(rng *rand.Rand, ks []simKey) []simKey {
	o := append([]simKey(nil), ks...)
	rng.Shuffle(len(o), func(i, j int) { o[i], o[j] = o[j], o[i] })
	i := slices.IndexFunc(o, func(k simKey) bool { return k.dflt })
	if i < 0 {
		return orderDomains(rng, o)
	}
	o[0], o[i] = o[i], o[0]
	return append([]simKey{o[0]}, orderDomains(rng, o[1:])...)
}

// orderDomains reorders the shuffled o so each domain's primary comes before
// its secondaries.
func orderDomains(rng *rand.Rand, o []simKey) []simKey {
	if rng.IntN(2) == 0 {
		var prim, sec []simKey
		for _, k := range o {
			if k.primary {
				prim = append(prim, k)
			} else {
				sec = append(sec, k)
			}
		}
		return append(prim, sec...)
	}
	first := map[string]int{}
	for i, k := range o {
		if _, ok := first[k.domain]; !ok {
			first[k.domain] = i
		}
	}
	for i, k := range o {
		if j := first[k.domain]; k.primary && j < i {
			o[i], o[j] = o[j], o[i]
		}
	}
	return o
}

// TestPlanSoundAgainstProbe checks NewPlan against an independent model of
// SSSD's client over seeded random installations and registration orders:
// every directory key a client leaves off its formula slice, or fails to
// register, is in collision, so a key NewPlan leaves free lands on its formula
// slice in every order, and no other key can hold that slice. It runs clients
// that apply every pin, as those that met the keys in the pinned order, and
// clients that apply no pin but the default domain; a key whose own pin the
// second set aside is not judged there, its pin holding only for the first.
// The default domain's primary must be free in every case.
func TestPlanSoundAgainstProbe(t *testing.T) {
	const seed = 2985
	rng := rand.New(rand.NewPCG(seed, seed))
	var moved, free, defaults int
	for ci := range simCases {
		c := genCase(rng)
		dir := c.domains[0]
		pl := NewPlan(Params{Helpers: c.helpers, Range: c.r, Domains: c.listed, DefaultDomain: c.dflt, Pins: c.pins}, dir)
		keySets := [2][]simKey{c.keys(true), c.keys(false)}
		for oi := range simOrders {
			set := oi % len(keySets)
			applyMoved := set == 0
			ks := keySets[set]
			o := order(rng, ks)
			for _, probe := range []bool{true, false} {
				got := simulate(c.r.Slices(), o, probe)
				for _, k := range ks[:c.helpers+1] {
					if k.moved {
						continue
					}
					_, miss := pl.ID(dir, ridOf(k, dir, c.r.Size, c.helpers))
					if k.dflt {
						defaults++
						if miss != MissNone {
							t.Errorf("case %d (N %d): the default domain's primary %s miss = %v, want MissNone", ci, c.r.Slices(), k.key, miss)
						}
					}
					if got[k.key] == k.slice {
						if miss == MissNone {
							free++
						}
						continue
					}
					moved++
					if miss != MissCollision {
						t.Errorf("case %d (N %d, listed %d, pins %v), order %d, pins applied %v, secondaries probe %v: key %s left slice %d for %d, but ID miss = %v, want MissCollision",
							ci, c.r.Slices(), len(c.listed), c.pins, oi, applyMoved, probe, k.key, k.slice, got[k.key], miss)
					}
				}
			}
		}
	}
	t.Logf("moved %d free %d, default-domain directory primaries judged %d", moved, free, defaults)
	if moved == 0 || free == 0 || defaults == 0 {
		t.Fatalf("vacuous run: %d directory keys moved, %d free on their slice, %d default-domain primaries judged; want all above 0", moved, free, defaults)
	}
}

// ridOf is the first RID of the directory's key k.
func ridOf(k simKey, dir string, size, helpers uint64) uint32 {
	for _, dk := range domainKeys(dir, size, helpers) {
		if dk.String() == k.key {
			return uint32(dk.First) //nolint:gosec // at most 10 * simSliceSize
		}
	}
	panic("not a key of " + dir)
}
