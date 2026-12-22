package idmap

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// SSSD's values: the hash seed and the highest range_max, since SSSD reads
// ldap_idmap_range_min and ldap_idmap_range_max as signed ints.
const (
	sssdSeed    = 0xdeadbeef
	maxRangeMax = 1<<31 - 1
)

// DefaultRangeSize is SSSD's default ldap_idmap_range_size, the IDs in one
// slice.
const DefaultRangeSize = 200_000

// DefaultHelpers is SSSD's default ldap_idmap_helper_table_size, the secondary
// slices a client places per domain. maxHelpers is enough secondary slices at
// SSSD's default range_size to cover every 32-bit RID.
const (
	DefaultHelpers = 10
	maxHelpers     = math.MaxUint32 / DefaultRangeSize
)

// A domain SID SSSD maps: "S-1-5-21-" and exactly three sub-authorities.
const (
	domainPrefix         = "S-1-5-21-"
	domainSubAuthorities = 3
)

// Range is the sssd source's span: [Min, Max) cut into slices of Size.
type Range struct{ Min, Max, Size uint64 }

// Valid refuses a span SSSD refuses, each error opening with the setting it
// names and a colon: range_size 0, a range_min above 2^31 - 1, range_max at
// or below range_min, a span smaller than one slice, or a range_max above
// 2^31 - 1, since SSSD reads both ends as signed ints.
func (r Range) Valid() error {
	switch {
	case r.Size == 0:
		return errors.New("range_size: 0 gives no slice")
	case r.Min > maxRangeMax:
		return fmt.Errorf("range_min: %d is above %d", r.Min, maxRangeMax)
	case r.Max <= r.Min:
		return fmt.Errorf("range_max: %d is not above range_min %d", r.Max, r.Min)
	case r.Max-r.Min < r.Size:
		return fmt.Errorf("range_size: %d is above range_max - range_min, %d", r.Size, r.Max-r.Min)
	case r.Max > maxRangeMax:
		return fmt.Errorf("range_max: %d is above %d", r.Max, maxRangeMax)
	}
	return nil
}

// Slices is N = (Max-Min)/Size; IDs past the last whole slice are never given.
// r is Valid.
func (r Range) Slices() uint64 { return (r.Max - r.Min) / r.Size }

// Contains reports whether Min <= n < Max.
func (r Range) Contains(n uint32) bool { return r.Min <= uint64(n) && uint64(n) < r.Max }

// Key is a slice key: Domain alone (First 0, the primary) or Domain-First
// (k = 1 to helpers).
type Key struct {
	Domain string
	First  uint64
}

// String is the key as SSSD hashes it: the domain, then "-" and First for a
// secondary slice.
func (k Key) String() string {
	if k.First == 0 {
		return k.Domain
	}
	return k.Domain + "-" + strconv.FormatUint(k.First, 10)
}

// KeyOf is the key of RID rid in domain; false when k = rid/size is above helpers.
// size and helpers are from Params that pass Valid, so size is not 0 and
// helpers * size is at most 2^32 - 1, as Range.Slices assumes a Valid range.
//
// decision: a RID past the helpers secondary slices gets no key, although
// SSSD's get_range makes a slice for it on demand. Which slice that is depends
// on the order the client met such RIDs, which no server can reproduce, so
// callers allocate an ID and never fall back to another key. Overturned if SSSD
// makes those slices independent of request order.
func KeyOf(domain string, rid uint32, size, helpers uint64) (Key, bool) {
	k := uint64(rid) / size
	if k > helpers {
		return Key{}, false
	}
	return Key{Domain: domain, First: k * size}, true
}

// HashSlice is Murmur3(key, sssdSeed) % n. n is a Valid range's Slices, never 0.
func HashSlice(key string, n uint64) uint64 { return uint64(Murmur3([]byte(key), sssdSeed)) % n }

// FormulaID is Min + slice*Size + (rid - First). r is Valid, slice is below
// r.Slices(), and rid is a RID of key k (First <= rid < First+Size), so the ID
// is below r.Max, at most 2^31 - 1.
func FormulaID(r Range, slice uint64, k Key, rid uint32) uint32 {
	return uint32(r.Min + slice*r.Size + (uint64(rid) - k.First)) //nolint:gosec // below r.Max, at most 2^31 - 1, as above
}

// CanonicalSID reports whether s is a domain SID SSSD maps, "S-1-5-21-" and
// three sub-authorities, in its canonical text: decimal, no leading zero, each
// below 2^32. That text is the one keys are hashed in. It is stricter than
// SSSD's own parse, which also takes a sign, a leading zero or an empty last
// part: a directory never writes those, so refusing them costs nothing.
func CanonicalSID(s string) bool {
	rest, ok := strings.CutPrefix(s, domainPrefix)
	if !ok {
		return false
	}
	parts := strings.Split(rest, "-")
	if len(parts) != domainSubAuthorities {
		return false
	}
	for _, p := range parts {
		if _, ok := canonicalUint32(p); !ok {
			return false
		}
	}
	return true
}

// DomainRID splits a SID of a domain SSSD maps, "S-1-5-21-a-b-c-RID" in
// canonical text, into its domain part and its RID.
func DomainRID(s string) (domain string, rid uint32, ok bool) {
	i := strings.LastIndexByte(s, '-')
	if i < 0 || !CanonicalSID(s[:i]) {
		return "", 0, false
	}
	if rid, ok = canonicalUint32(s[i+1:]); !ok {
		return "", 0, false
	}
	return s[:i], rid, true
}

// canonicalUint32 parses p as a 32-bit decimal with no sign and no leading zero.
func canonicalUint32(p string) (uint32, bool) {
	v, err := strconv.ParseUint(p, 10, 32)
	if err != nil || strconv.FormatUint(v, 10) != p {
		return 0, false
	}
	return uint32(v), true
}
