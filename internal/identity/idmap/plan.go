package idmap

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Params is the decoded sssd source: range, the secondary slices per domain,
// the listed domains, the default domain and the pins.
type Params struct {
	Range Range
	// Helpers is ldap_idmap_helper_table_size, the secondary slices k = 1 to
	// Helpers. It has no default here: 0 maps no secondary slice. The
	// identity.id_source decode fills SSSD's default, DefaultHelpers, when the
	// field is absent, and keeps an explicit 0.
	Helpers uint64
	Domains []string // canonical domain SIDs; empty: the directory's domain alone
	// DefaultDomain is ldap_idmap_default_domain_sid, a domain SID whose primary
	// key every client puts on slice 0 before it registers any other domain;
	// empty for none.
	DefaultDomain string
	Pins          map[string]uint64 // slice key -> slice
	// PastTable is each k above Helpers of a RID of the directory's domain a
	// mint stored: its key D-k·range_size counts among the known keys at its
	// hashed slice, since a client that met the RID gave that key a slice. A
	// k at or below Helpers is one of the domain's own keys and is ignored.
	PastTable []uint64
}

// The most domains and pins Params takes, so a write's check and an apply
// judge at most 66 known domains, the listed ones, the directory's and the
// default domain, whatever N is.
const (
	maxDomains = 64
	maxPins    = 64
)

// Valid refuses what SSSD or the formula cannot take, each error opening with
// the setting it names and a colon: a range Range.Valid refuses, helpers above
// 21474, helpers * range_size above 2^32 - 1, which would make a key's first
// RID no RID, more than 64 domains or 64 pins, or a default_domain that is not
// a domain SID or that a non-empty Domains does not list.
func (p Params) Valid() error {
	if err := p.Range.Valid(); err != nil {
		return err
	}
	switch {
	case p.Helpers > maxHelpers:
		return fmt.Errorf("helpers: %d is above %d", p.Helpers, maxHelpers)
	case p.Helpers*p.Range.Size > math.MaxUint32:
		return fmt.Errorf("helpers: helpers * range_size, %d, is above %d", p.Helpers*p.Range.Size, uint64(math.MaxUint32))
	case len(p.Domains) > maxDomains:
		return fmt.Errorf("domains: %d listed, more than %d", len(p.Domains), maxDomains)
	case len(p.Pins) > maxPins:
		return fmt.Errorf("slices: %d pins, more than %d", len(p.Pins), maxPins)
	case p.DefaultDomain == "":
	case !CanonicalSID(p.DefaultDomain):
		return fmt.Errorf("default_domain: %q is not a domain SID", p.DefaultDomain)
	case len(p.Domains) > 0 && !slices.Contains(p.Domains, p.DefaultDomain):
		return fmt.Errorf("default_domain: %s is not listed in domains", p.DefaultDomain)
	}
	return nil
}

// Miss is why ID gives no formula ID.
type Miss int

const (
	MissNone          Miss = iota // a formula ID
	MissNoDomain                  // the directory's domain SID is not known or not one SSSD maps, or Valid refuses the settings
	MissOtherDomain               // the SID is not of the directory's domain
	MissPastSecondary             // the RID lies past the helpers secondary slices
	MissCollision                 // the RID's key is in collision
)

// Shared is a slice two or more known keys share.
type Shared struct {
	Slice uint64
	// Holders is the other domains with a key on Slice, sorted. The directory's
	// own domain is never named, so an empty list means only its own keys share it.
	Holders []string
}

// Collision is one of the directory domain's keys in collision.
type Collision struct {
	Key   string
	Slice uint64 // its formula slice: its pin or its hashed slice
	// Shared is the slices of its cluster two or more keys share, in the
	// cluster's order from its first slice; none for a key in no cluster, a pin
	// past the last slice, or one of an unlisted domain whose cluster shares none.
	Shared []Shared
}

// dirKey is one of the directory domain's keys as placed.
type dirKey struct {
	key       Key
	slice     uint64
	collision *Collision
}

// Plan is the directory domain's Helpers + 1 keys, each at its pin or its hashed
// slice and judged against every known key: in collision or free.
type Plan struct {
	r        Range
	helpers  uint64
	dir      string
	unlisted bool
	keys     []dirKey
	collided []int // the indexes in keys of the keys in collision, sorted by key
}

// domainKeys is domain's helpers + 1 slice keys under range_size size, by k:
// the primary, then k = 1 to helpers.
func domainKeys(domain string, size, helpers uint64) []Key {
	ks := make([]Key, helpers+1)
	for k := range ks {
		ks[k] = Key{Domain: domain, First: uint64(k) * size}
	}
	return ks
}

// ParseKey parses a slice key as KeyOf writes it under range_size size: a
// domain SID SSSD maps alone, the primary, or followed by "-" and k * size in
// canonical decimal for k from 1 to helpers. size and helpers are from Params
// that pass Valid, so size is not 0 and helpers * size is at most 2^32 - 1.
func ParseKey(s string, size, helpers uint64) (Key, bool) {
	if CanonicalSID(s) {
		return Key{Domain: s}, true
	}
	i := strings.LastIndexByte(s, '-')
	if i < 0 || !CanonicalSID(s[:i]) {
		return Key{}, false
	}
	first, err := strconv.ParseUint(s[i+1:], 10, 64)
	if err != nil || strconv.FormatUint(first, 10) != s[i+1:] || first%size != 0 {
		return Key{}, false
	}
	if k := first / size; k < 1 || k > helpers {
		return Key{}, false
	}
	return Key{Domain: s[:i], First: first}, true
}

// locate is the inverse of FormulaID: the slice n lies in and its offset in
// it; false when n is outside [Min, Max) or past the last whole slice. r is Valid.
func (r Range) locate(n uint32) (slice, off uint64, ok bool) {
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
// Each unpinned key of dir is judged twice, once with every pin at its slice and once
// with every pin set aside, and is in collision when either puts it there. The default
// domain's primary sits at slice 0 in both and is never in collision.
//
// decision: a directory domain SID SSSD does not map, or settings Valid refuses,
// plans no key, so every ID misses MissNoDomain: SSSD maps no principal of such a
// domain, and refused settings are never applied. Overturned if SSSD maps SIDs
// outside S-1-5-21 with three sub-authorities, or refused settings are ever applied.
func NewPlan(p Params, dir string) Plan {
	pl := Plan{r: p.Range, helpers: p.Helpers}
	if !CanonicalSID(dir) || p.Valid() != nil {
		return pl
	}
	pl.dir = dir
	pl.unlisted = len(p.Domains) > 0 && !slices.Contains(p.Domains, dir)
	known := knownDomains(append([]string{dir}, p.Domains...), p.DefaultDomain, p.Pins)
	pinned := newLayout(p, known, p.Pins)
	unmoved := newLayout(p, known, nil)
	// Every key of a cluster shares one list of its shared slices, built once,
	// so a ring full of the directory's keys costs one walk, not one per key.
	lists := map[*layout]map[int][]Shared{}
	pl.keys = make([]dirKey, p.Helpers+1)
	for i := range pl.keys {
		k := pinned.ps[i]
		pl.keys[i] = dirKey{key: Key{Domain: dir, First: uint64(i) * p.Range.Size}, slice: k.slice}
		l := &pinned
		c, collides := l.judge(i)
		if !collides && !k.pinned {
			if c2, ok := unmoved.judge(i); ok {
				l, c, collides = &unmoved, c2, true
			}
		}
		if !collides && !pl.unlisted {
			continue
		}
		var shared []Shared
		if k.ok && c.hasShared {
			if lists[l] == nil {
				lists[l] = l.sharedByCluster(dir)
			}
			shared = lists[l][l.at[k.slice]]
		}
		pl.keys[i].collision = &Collision{Key: k.key, Slice: k.slice, Shared: shared}
		pl.collided = append(pl.collided, i)
	}
	slices.SortFunc(pl.collided, func(a, b int) int { return strings.Compare(pl.keys[a].collision.Key, pl.keys[b].collision.Key) })
	return pl
}

// layout is the known keys placed under one set of pins, with their clusters.
type layout struct {
	n        uint64
	ps       []placed
	occ      map[uint64]uint64 // occupied slice -> the keys on it
	cs       []cluster
	at       map[uint64]int      // occupied slice -> its cluster in cs
	bySlice  map[uint64][]string // occupied slice -> the domains with a key on it
	inOthers func(int) bool
}

// newLayout places the known keys under pins, nil to set every pin aside; the
// default domain's primary sits at slice 0 either way.
func newLayout(p Params, known []string, pins map[string]uint64) layout {
	n := p.Range.Slices()
	ps := place(p.Range, p.Helpers, known, p.DefaultDomain, pins)
	if len(known) > 0 { // known[0] is the directory's domain
		ps = append(ps, pastKeys(p, known[0])...)
	}
	l := layout{n: n, ps: ps, occ: occupancy(ps), bySlice: map[uint64][]string{}, inOthers: pinsInOthers(n, ps)}
	l.cs, l.at = clusters(n, l.occ)
	for _, k := range ps {
		if k.ok && !slices.Contains(l.bySlice[k.slice], k.domain) {
			l.bySlice[k.slice] = append(l.bySlice[k.slice], k.domain)
		}
	}
	return l
}

// judge reports whether the key ps[i] is in collision in this layout, with the
// cluster that holds it.
//
// decision: a pinned key is in collision when its pin conflicts (PinConflict's
// rule), or lies past the last slice, though a write refuses both: the apply
// judges the directory's keys a write could not know, and a client fails to
// register such a pin. Overturned if SSSD moves a pinned key off a taken slice.
func (l layout) judge(i int) (cluster, bool) {
	k := l.ps[i]
	if !k.ok {
		return cluster{}, true
	}
	c := l.cs[l.at[k.slice]]
	// decision: the default domain's primary is never in collision, though
	// SSSD's sdap_idmap_init applies ldap_idmap_default_domain_sid only while the
	// client's idmap cache is empty: a client that cached its mappings before
	// default_domain was set keeps that domain on its hashed slice, and for it
	// the plan fails open. The rule holds because the RFC requires the operator
	// to clear every client's SSSD cache when setting default_domain. Withdraw
	// it if an installation cannot guarantee that.
	if k.fixed {
		return c, false
	}
	if k.pinned {
		return c, l.inOthers(i)
	}
	if !c.hasShared {
		return c, false
	}
	// Every client registers a domain's primary first, and no key reaches a
	// cluster's first slice from before it. A pinned key on that slice holds it
	// whatever the order, so it voids the exception, as another domain's key
	// does, the default domain's primary included.
	exempt := k.primary && c.size < l.n && c.first == k.slice && !slices.ContainsFunc(l.ps, func(o placed) bool {
		return o.ok && o.slice == k.slice && (o.domain != k.domain || o.pinned)
	})
	return c, !exempt
}

// sharedByCluster is, for each cluster index, the slices two or more keys
// share in it, in the cluster's order from its first slice, each with the
// domains other than dir on it, sorted; one walk of the occupied slices.
func (l layout) sharedByCluster(dir string) map[int][]Shared {
	by := map[int][]Shared{}
	for s, keys := range l.occ {
		if keys > 1 {
			hs := slices.DeleteFunc(slices.Clone(l.bySlice[s]), func(d string) bool { return d == dir })
			slices.Sort(hs)
			by[l.at[s]] = append(by[l.at[s]], Shared{Slice: s, Holders: hs})
		}
	}
	for at, ss := range by {
		first := l.cs[at].first
		slices.SortFunc(ss, func(a, b Shared) int {
			return cmp.Compare((a.Slice+l.n-first)%l.n, (b.Slice+l.n-first)%l.n)
		})
	}
	return by
}

// Domain is the directory's domain SID the plan maps; empty when it maps none.
func (pl Plan) Domain() string { return pl.dir }

// Unlisted reports whether Domains is not empty and does not list the directory's
// domain, which puts every key of it in collision.
func (pl Plan) Unlisted() bool { return pl.unlisted }

// ID is the formula ID of RID rid of domain, or why there is none.
func (pl Plan) ID(domain string, rid uint32) (uint32, Miss) {
	switch {
	case pl.dir == "":
		return 0, MissNoDomain
	case domain != pl.dir:
		return 0, MissOtherDomain
	}
	k, ok := KeyOf(domain, rid, pl.r.Size, pl.helpers)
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
	s, off, ok := pl.r.locate(n)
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

// Collisions is the count of the directory domain's keys in collision and
// the first n of them by key; all of them for a negative n. Each one's
// Shared is the plan's own list, which every key of its cluster shares:
// read only.
func (pl Plan) Collisions(n int) (int, []Collision) {
	idx := pl.collided
	if n >= 0 && n < len(idx) {
		idx = idx[:n]
	}
	cs := make([]Collision, len(idx))
	for j, i := range idx {
		cs[j] = *pl.keys[i].collision
	}
	return len(pl.collided), cs
}

// PinConflict refuses a pin past the last slice, or whose slice lies in a cluster of the
// other known keys, a slice one of them holds included, naming the pin's key; the known
// keys are the listed domains', the default domain's and every pinned domain's, Helpers
// + 1 of each. With a default domain it also refuses a pin of its primary key and a pin
// of any key to slice 0, its slice. The default domain itself is never refused for a
// cluster covering slice 0. It refuses settings Valid refuses first.
func PinConflict(p Params) error {
	if err := p.Valid(); err != nil {
		return err
	}
	n := p.Range.Slices()
	if p.DefaultDomain != "" {
		for _, key := range slices.Sorted(maps.Keys(p.Pins)) {
			switch {
			case key == p.DefaultDomain:
				return fmt.Errorf("slices: the pin of %s to slice %d pins default_domain's primary key", key, p.Pins[key])
			case p.Pins[key] == 0:
				return fmt.Errorf("slices: the pin of %s to slice 0 takes default_domain's slice", key)
			}
		}
	}
	ps := place(p.Range, p.Helpers, knownDomains(p.Domains, p.DefaultDomain, p.Pins), p.DefaultDomain, p.Pins)
	inOthers := pinsInOthers(n, ps)
	for i, k := range ps {
		switch {
		case !k.pinned:
		case !k.ok:
			return fmt.Errorf("slices: the pin of %s to slice %d is past the last slice, %d", k.key, k.slice, n-1)
		case inOthers(i):
			return fmt.Errorf("slices: the pin of %s to slice %d lies in a cluster of other keys", k.key, k.slice)
		}
	}
	return nil
}

// knownDomains is the domains SSSD maps among listed, the default domain and
// the domains of the pinned keys, each once, in that order.
//
// decision: a pinned domain is known with all helpers + 1 of its keys, listed or not,
// since a client mapping a pin maps every key of its domain. It fails closed:
// it can refuse a pin, or put a key in collision, that a client never meeting
// the rest of that domain would accept. Overturned if clients are shown to
// register a pinned key without its domain's other keys.
func knownDomains(listed []string, dflt string, pins map[string]uint64) []string {
	var ds []string
	add := func(d string) {
		if CanonicalSID(d) && !slices.Contains(ds, d) {
			ds = append(ds, d)
		}
	}
	for _, d := range listed {
		add(d)
	}
	add(dflt)
	for _, key := range slices.Sorted(maps.Keys(pins)) {
		add(keyDomain(key))
	}
	return ds
}

// pinsInOthers reports, for a pinned ps[i] on a slice below n, whether its slice lies
// in a cluster of the other keys, with the clusters computed once for every pin.
// Leaving out a key on slice s changes nothing before s, so s lies in a cluster of
// the others exactly when the cluster of all keys runs on past s: s is not its
// last slice. With more than n keys the others alone fill the ring.
func pinsInOthers(n uint64, ps []placed) func(int) bool {
	occ := occupancy(ps)
	var total uint64
	for _, c := range occ {
		total += c
	}
	if total > n {
		return func(int) bool { return true }
	}
	cs, at := spread(n, occ)
	return func(i int) bool {
		c := cs[at[ps[i].slice]]
		return (ps[i].slice+n-c.first)%n != c.size-1
	}
}

// placed is one known key at its pin or its hashed slice; ok is false for a pin
// past the last slice, which places it nowhere.
type placed struct {
	key, domain         string
	slice               uint64
	ok, pinned, primary bool
	fixed               bool // the default domain's primary, at slice 0 under every set of pins
}

// place is every key of domains, by domain and then by k, then each pin of a
// key outside them, sorted: a pin reserves its slice whoever's it is.
func place(r Range, helpers uint64, domains []string, dflt string, pins map[string]uint64) []placed {
	n := r.Slices()
	var ps []placed
	seen := map[string]bool{}
	for _, d := range domains {
		for _, k := range domainKeys(d, r.Size, helpers) {
			key := k.String()
			seen[key] = true
			s, pinned := pins[key]
			if !pinned {
				s = HashSlice(key, n)
			}
			fixed := key == dflt
			if fixed {
				s, pinned = 0, false
			}
			ps = append(ps, placed{key: key, domain: d, slice: s, ok: s < n, pinned: pinned, primary: k.First == 0, fixed: fixed})
		}
	}
	for _, key := range slices.Sorted(maps.Keys(pins)) {
		if s := pins[key]; !seen[key] {
			ps = append(ps, placed{key: key, domain: keyDomain(key), slice: s, ok: s < n, pinned: true})
		}
	}
	return ps
}

// pastKeys is the directory domain's past-table keys, each k above helpers
// once, at its hashed slice.
func pastKeys(p Params, dir string) []placed {
	n := p.Range.Slices()
	var ps []placed
	seen := map[uint64]bool{}
	for _, k := range p.PastTable {
		if k <= p.Helpers || seen[k] {
			continue
		}
		seen[k] = true
		key := Key{Domain: dir, First: k * p.Range.Size}.String()
		ps = append(ps, placed{key: key, domain: dir, slice: HashSlice(key, n), ok: true})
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

// occupancy counts the placed keys on each slice.
func occupancy(ps []placed) map[uint64]uint64 {
	occ := make(map[uint64]uint64, len(ps))
	for _, k := range ps {
		if k.ok {
			occ[k.slice]++
		}
	}
	return occ
}

// cluster is a run of slices linear probing fills: size slices from first, or
// the whole ring when size is n. hasShared reports whether two or more keys
// share one of its slices.
type cluster struct {
	first, size uint64
	hasShared   bool
}

// clusters is the clusters the keys on the occupied slices spread over in a
// ring of n slices, and the index of each occupied slice's cluster: with n or
// more keys the whole ring, one cluster.
func clusters(n uint64, occ map[uint64]uint64) ([]cluster, map[uint64]int) {
	var total uint64
	for _, c := range occ {
		total += c
	}
	if total < n {
		return spread(n, occ)
	}
	c := cluster{size: n}
	at := make(map[uint64]int, len(occ))
	for _, s := range slices.Sorted(maps.Keys(occ)) {
		at[s] = 0
		if occ[s] > 1 {
			c.hasShared = true
		}
	}
	return []cluster{c}, at
}

// spread is the clusters linear probing fills with at most n keys, computed over
// the occupied slices alone, and the index of each occupied slice's cluster.
func spread(n uint64, occ map[uint64]uint64) ([]cluster, map[uint64]int) {
	occupied := slices.Sorted(maps.Keys(occ))
	at := make(map[uint64]int, len(occupied))
	if len(occupied) == 0 {
		return nil, at
	}
	var total uint64
	for _, c := range occ {
		total += c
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
		if keys > 1 {
			cs[len(cs)-1].hasShared = true
		}
		at[s] = len(cs) - 1
	}
	for i := range cs {
		cs[i].first %= n
	}
	return cs, at
}
