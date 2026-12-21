package idmap

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
)

// keysPerDomain is a domain's slice keys: its primary and one per secondary slice.
const keysPerDomain = maxSecondarySlices + 1

// Params is the decoded sssd source: range, the listed domains and the pins.
type Params struct {
	Range   Range
	Domains []string          // canonical domain SIDs; empty: the directory's domain alone
	Pins    map[string]uint64 // slice key -> slice
}

// Miss is why ID gives no formula ID.
type Miss int

const (
	MissNone          Miss = iota // a formula ID
	MissNoDomain                  // the directory's domain SID is not known, or is not one SSSD maps
	MissOtherDomain               // the SID is not of the directory's domain
	MissPastSecondary             // the RID lies past the last secondary slice
	MissCollision                 // the RID's key is in collision
)

// Collision is one of the directory domain's keys in collision.
type Collision struct {
	Key      string
	Slice    uint64   // its formula slice: its pin or its hashed slice
	Shared   uint64   // the first slice of its cluster two or more keys share; Slice when none does
	Holders  []string // the other domains with a key on Shared, sorted
	Unlisted bool     // Domains is not empty and does not list the directory's domain
}

// dirKey is one of the directory domain's keys as placed.
type dirKey struct {
	key       Key
	slice     uint64
	collision *Collision
}

// Plan is the placement of every known key: the directory domain's 11 and every listed
// domain's, at its pin or its hashed slice, with the clusters linear probing spreads them over.
type Plan struct {
	r    Range
	dir  string
	keys [keysPerDomain]dirKey
}

// Keys is domain's slice keys under range_size size, by k: the primary, then k = 1 to 10.
func Keys(domain string, size uint64) [keysPerDomain]Key {
	var ks [keysPerDomain]Key
	for k := range ks {
		ks[k] = Key{Domain: domain, First: uint64(k) * size}
	}
	return ks
}

// Locate is the inverse of FormulaID: the slice n lies in and its offset in
// it; false when n is outside [Min, Max) or past the last whole slice. r is Valid.
func (r Range) Locate(n uint32) (slice, off uint64, ok bool) {
	if !r.Contains(n) {
		return 0, 0, false
	}
	d := uint64(n) - r.Min
	if slice = d / r.Size; slice >= r.Slices() {
		return 0, 0, false
	}
	return slice, d % r.Size, true
}

// NewPlan places the known keys for the directory's domain dir ("" when not yet known).
//
// decision: a directory domain SID SSSD does not map, or a range Valid refuses,
// plans no key, so every ID misses MissNoDomain: SSSD maps no principal of such a
// domain, and a refused range is never applied.
func NewPlan(p Params, dir string) Plan {
	pl := Plan{r: p.Range}
	if !CanonicalSID(dir) || p.Range.Valid() != nil {
		return pl
	}
	pl.dir = dir
	n := p.Range.Slices()
	domains := []string{dir}
	for _, d := range p.Domains {
		if d != dir && CanonicalSID(d) {
			domains = append(domains, d)
		}
	}
	ps := place(p.Range, domains, p.Pins)
	cs := clusters(n, occupancy(ps, -1))
	unlisted := len(p.Domains) > 0 && !slices.Contains(p.Domains, dir)
	for i := range pl.keys {
		k := ps[i]
		pl.keys[i] = dirKey{key: Key{Domain: dir, First: uint64(i) * p.Range.Size}, slice: k.slice}
		c, collides := collision(n, ps, i, cs, p.Pins)
		if !collides && !unlisted {
			continue
		}
		col := &Collision{Key: k.key, Slice: k.slice, Shared: k.slice, Unlisted: unlisted}
		if c.hasShared {
			col.Shared = c.shared
		}
		col.Holders = holders(ps, col.Shared, dir)
		pl.keys[i].collision = col
	}
	return pl
}

// collision reports whether the directory's key ps[i] is in collision, with the
// cluster that judged it: for a pinned key the cluster of the other keys its
// pin lies in, otherwise its own cluster.
//
// decision: a pinned key is in collision when its pin conflicts (PinConflict's
// rule), or lies past the last slice, though a write refuses both: the apply
// judges the directory's keys a write could not know, and a client fails to
// register such a pin.
func collision(n uint64, ps []placed, i int, cs []cluster, pins map[string]uint64) (cluster, bool) {
	k := ps[i]
	if !k.ok {
		return cluster{}, true
	}
	if _, pinned := pins[k.key]; pinned {
		return find(clusters(n, occupancy(ps, i)), n, k.slice)
	}
	c, _ := find(cs, n, k.slice)
	if !c.hasShared {
		return c, false
	}
	// Every client registers a domain's primary first, and no key reaches a
	// cluster's first slice from before it.
	exempt := i == 0 && c.size < n && c.first == k.slice && !slices.ContainsFunc(ps, func(o placed) bool {
		return o.ok && o.slice == k.slice && o.domain != k.domain
	})
	return c, !exempt
}

// ID is the formula ID of RID rid of domain, or why there is none.
func (pl Plan) ID(domain string, rid uint32) (uint32, Miss) {
	switch {
	case pl.dir == "":
		return 0, MissNoDomain
	case domain != pl.dir:
		return 0, MissOtherDomain
	}
	k, ok := KeyOf(domain, rid, pl.r.Size)
	if !ok {
		return 0, MissPastSecondary
	}
	dk := pl.keys[k.First/pl.r.Size]
	if dk.collision != nil {
		return 0, MissCollision
	}
	return FormulaID(pl.r, dk.slice, k, rid), MissNone
}

// Claim is the RID whose formula ID n is, inside one of the directory's keys in no
// collision; false otherwise (outside the span, past the last whole slice, a slice no
// directory key holds, a key in collision, or the domain not yet known).
func (pl Plan) Claim(n uint32) (rid uint32, ok bool) {
	if pl.dir == "" {
		return 0, false
	}
	s, off, ok := pl.r.Locate(n)
	if !ok {
		return 0, false
	}
	// Two of the directory's keys on one slice share it, so at most one is free.
	for _, dk := range pl.keys {
		if dk.collision == nil && dk.slice == s {
			if r := dk.key.First + off; r <= math.MaxUint32 {
				return uint32(r), true
			}
		}
	}
	return 0, false
}

// Collisions is the directory domain's keys in collision, sorted by key.
func (pl Plan) Collisions() []Collision {
	var cs []Collision
	for _, dk := range pl.keys {
		if dk.collision != nil {
			cs = append(cs, *dk.collision)
		}
	}
	slices.SortFunc(cs, func(a, b Collision) int { return strings.Compare(a.Key, b.Key) })
	return cs
}

// PinConflict refuses a pin whose slice lies in a cluster of the other known keys, a slice
// one of them holds included, naming the pin's key; the known keys are the listed domains',
// or with Domains empty the pinned domains' own.
func PinConflict(p Params) error {
	if err := p.Range.Valid(); err != nil {
		return err
	}
	n := p.Range.Slices()
	var domains []string
	for _, d := range p.Domains {
		if CanonicalSID(d) {
			domains = append(domains, d)
		}
	}
	if len(p.Domains) == 0 {
		for _, key := range slices.Sorted(maps.Keys(p.Pins)) {
			if d := keyDomain(key); CanonicalSID(d) && !slices.Contains(domains, d) {
				domains = append(domains, d)
			}
		}
	}
	ps := place(p.Range, domains, p.Pins)
	for i, k := range ps {
		if _, pinned := p.Pins[k.key]; !pinned || !k.ok {
			continue
		}
		if _, in := find(clusters(n, occupancy(ps, i)), n, k.slice); in {
			return fmt.Errorf("slices: the pin of %s to slice %d lies in a cluster of other keys", k.key, k.slice)
		}
	}
	return nil
}

// placed is one known key at its pin or its hashed slice; ok is false for a pin
// past the last slice, which places it nowhere.
type placed struct {
	key, domain string
	slice       uint64
	ok          bool
}

// place is every key of domains, by domain and then by k, then each pin of a
// key outside them, sorted: a pin reserves its slice whoever's it is.
func place(r Range, domains []string, pins map[string]uint64) []placed {
	n := r.Slices()
	var ps []placed
	seen := map[string]bool{}
	for _, d := range domains {
		for _, k := range Keys(d, r.Size) {
			key := k.String()
			seen[key] = true
			s, pinned := pins[key]
			if !pinned {
				s = HashSlice(key, n)
			}
			ps = append(ps, placed{key: key, domain: d, slice: s, ok: s < n})
		}
	}
	for _, key := range slices.Sorted(maps.Keys(pins)) {
		if s := pins[key]; !seen[key] {
			ps = append(ps, placed{key: key, domain: keyDomain(key), slice: s, ok: s < n})
		}
	}
	return ps
}

// keyDomain is the domain part of a slice key: the key itself for a primary.
func keyDomain(key string) string {
	if CanonicalSID(key) {
		return key
	}
	if i := strings.LastIndexByte(key, '-'); i >= 0 {
		return key[:i]
	}
	return key
}

// occupancy counts the placed keys on each slice, leaving out ps[skip].
func occupancy(ps []placed, skip int) map[uint64]uint64 {
	occ := make(map[uint64]uint64, len(ps))
	for i, k := range ps {
		if i != skip && k.ok {
			occ[k.slice]++
		}
	}
	return occ
}

// holders is the domains other than dir with a key on slice s, sorted.
func holders(ps []placed, s uint64, dir string) []string {
	var hs []string
	for _, k := range ps {
		if k.ok && k.slice == s && k.domain != dir && !slices.Contains(hs, k.domain) {
			hs = append(hs, k.domain)
		}
	}
	slices.Sort(hs)
	return hs
}

// cluster is a run of slices linear probing fills: size slices from first, or
// the whole ring when size is n. shared is its first slice, in its order, that
// two or more keys share.
type cluster struct {
	first, size uint64
	shared      uint64
	hasShared   bool
}

// clusters is the clusters the keys on the occupied slices spread over in a
// ring of n slices, computed over the occupied slices alone.
func clusters(n uint64, occ map[uint64]uint64) []cluster {
	occupied := slices.Sorted(maps.Keys(occ))
	var total uint64
	for _, c := range occ {
		total += c
	}
	if len(occupied) == 0 {
		return nil
	}
	if total >= n {
		c := cluster{size: n}
		for _, s := range occupied {
			if occ[s] > 1 {
				c.shared, c.hasShared = s, true
				break
			}
		}
		return []cluster{c}
	}
	// Start at the occupied slice just after the slice where the running sum of
	// (keys - 1) over slices 0.. is least: no probe passes that slice. The sum
	// only falls on a free slice, so its least value lies just before an
	// occupied slice or on slice n - 1 (start 0). n is added to keep it unsigned.
	start, best, before := 0, total, uint64(0)
	for i, s := range occupied {
		if v := before + n - s; s > 0 && v < best {
			start, best = i, v
		}
		before += occ[s]
	}
	var cs []cluster
	base := occupied[start]
	for j := range occupied {
		s := occupied[(start+j)%len(occupied)]
		pos := s // unwrapped: past n - 1 when the scan has wrapped
		if s < base {
			pos += n
		}
		keys := occ[s]
		if last := len(cs) - 1; last >= 0 && pos < cs[last].first+cs[last].size {
			cs[last].size += keys
		} else {
			cs = append(cs, cluster{first: pos, size: keys})
		}
		if c := &cs[len(cs)-1]; keys > 1 && !c.hasShared {
			c.shared, c.hasShared = s, true
		}
	}
	for i := range cs {
		cs[i].first %= n
	}
	return cs
}

// find is the cluster covering slice s, if any.
func find(cs []cluster, n, s uint64) (cluster, bool) {
	for _, c := range cs {
		if (s+n-c.first)%n < c.size {
			return c, true
		}
	}
	return cluster{}, false
}
