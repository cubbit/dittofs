package idmap

import (
	"maps"
	"slices"

	"github.com/cubbit/dittofs/pkg/auth/sid"
	"github.com/cubbit/dittofs/pkg/identity"
)

// SourceParams is the formula's parameters s states, with each k of past,
// the IDMap record's past table, as a past-table key of the directory's
// domain.
func SourceParams(s identity.IDSource, past map[uint32]uint32) Params {
	p := Params{Range: Range{Min: s.RangeMin, Max: s.RangeMax, Size: s.RangeSize},
		Helpers: s.Helpers, Domains: s.Domains, DefaultDomain: s.DefaultDomain, Pins: s.Slices}
	for _, k := range slices.Sorted(maps.Keys(past)) {
		p.PastTable = append(p.PastTable, uint64(k))
	}
	return p
}

// SourcePlan is the sssd plan of the directory's domain domainSID, as the
// installation's IDMap record holds it with its past table past: no domain
// before the first read.
func SourcePlan(s identity.IDSource, domainSID string, past map[uint32]uint32) Plan {
	return NewPlan(SourceParams(s, past), domainSID)
}

// IDOfSID is the formula ID pl gives the binary SID b, with b's RID and the
// miss as ID answers it; MissOtherDomain too for a b that does not decode
// whole or is not a domain account's SID.
func (pl Plan) IDOfSID(b []byte) (n, rid uint32, miss Miss) {
	v, used, err := sid.DecodeSID(b)
	if err != nil || used != len(b) {
		return 0, 0, MissOtherDomain
	}
	domain, rid, ok := DomainRID(sid.FormatSID(v))
	if !ok {
		return 0, 0, MissOtherDomain
	}
	n, miss = pl.ID(domain, rid)
	return n, rid, miss
}
