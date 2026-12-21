package idmap

import (
	"encoding/binary"
	"strconv"
	"strings"

	"github.com/cubbit/dittofs/pkg/auth/sid"
)

// SSSD's values: the hash seed, the secondary slices mapped per domain
// (ldap_idmap_helper_table_size), and the default span
// (ldap_idmap_range_min, ldap_idmap_range_max, ldap_idmap_range_size).
const (
	sssdSeed           = 0xdeadbeef
	maxSecondarySlices = 10
	sssdRangeMin       = 200_000
	sssdRangeMax       = 2_000_200_000
	sssdRangeSize      = 200_000
)

// authorityLowBytes is the offset of the identifier authority's low four bytes,
// the only ones SSSD writes into a SID's text form.
const authorityLowBytes = 2

// decision: the formula's functions have no caller in the server yet, so only
// their tests hold their signatures up; the ID source's mint, claim and remap
// paths are their callers. Revisit the surface if those land without needing
// one of them.

// Range is the sssd source's span: [Min, Max) cut into slices of Size. Size is
// never 0; the settings' validation refuses one.
type Range struct{ Min, Max, Size uint64 }

// Slices is N = (Max-Min)/Size; IDs past the last whole slice are never given.
func (r Range) Slices() uint64 { return (r.Max - r.Min) / r.Size }

// Contains reports whether Min <= n < Max.
func (r Range) Contains(n uint32) bool { return r.Min <= uint64(n) && uint64(n) < r.Max }

// Key is a slice key: Domain alone (First 0, the primary) or Domain-First (k = 1..10).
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

// KeyOf is the key of RID rid in domain; false when k = rid/Size is above 10.
func KeyOf(domain string, rid uint32, size uint64) (Key, bool) {
	k := uint64(rid) / size
	if k > maxSecondarySlices {
		return Key{}, false
	}
	return Key{Domain: domain, First: k * size}, true
}

// HashSlice is Murmur3(key, sssdSeed) % n.
func HashSlice(key string, n uint64) uint64 { return uint64(Murmur3([]byte(key), sssdSeed)) % n }

// FormulaID is Min + slice*Size + (rid - First). The caller passes a slice
// below r.Slices() and a rid of key k, so the ID is below r.Max, which the
// settings hold at or below 2^32 - 1.
func FormulaID(r Range, slice uint64, k Key, rid uint32) uint32 {
	return uint32(r.Min + slice*r.Size + (uint64(rid) - k.First)) //nolint:gosec // below r.Max, at most 2^32 - 1, as above
}

// CanonicalSID reports whether s is a SID in SSSD's canonical text form
// (S-, decimal parts, no leading zero, an authority below 2^32), the form keys
// are hashed in.
func CanonicalSID(s string) bool {
	p, err := sid.ParseSIDString(s)
	return err == nil && sssdText(p, len(p.SubAuthorities)) == s
}

// DomainRID splits a SID into its domain part, in SSSD's canonical text form,
// and its last sub-authority. s is in the text form sid.FormatSID writes, which
// equals SSSD's except for an authority of 2^32 or more.
func DomainRID(s string) (domain string, rid uint32, ok bool) {
	p, err := sid.ParseSIDString(s)
	n := 0
	if err == nil {
		n = len(p.SubAuthorities)
	}
	if n == 0 || sid.FormatSID(p) != s {
		return "", 0, false
	}
	return sssdText(p, n-1), p.SubAuthorities[n-1], true
}

// sssdText writes p with its first n sub-authorities as SSSD's
// sss_idmap_dom_sid_to_sid does: every part in decimal, and the authority as
// the unsigned value of its low four bytes alone, so one of 2^32 or more is
// written modulo 2^32.
func sssdText(p *sid.SID, n int) string {
	var b strings.Builder
	b.WriteString("S-")
	b.WriteString(strconv.FormatUint(uint64(p.Revision), 10))
	b.WriteByte('-')
	b.WriteString(strconv.FormatUint(uint64(binary.BigEndian.Uint32(p.IdentifierAuthority[authorityLowBytes:])), 10))
	for _, sa := range p.SubAuthorities[:n] {
		b.WriteByte('-')
		b.WriteString(strconv.FormatUint(uint64(sa), 10))
	}
	return b.String()
}
