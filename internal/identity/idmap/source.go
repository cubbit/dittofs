package idmap

import (
	"maps"
	"slices"

	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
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

// SourcePlan is the sssd plan of the directory's domain as m, the
// installation's IDMap record, holds it: its domain SID last read, none
// before the first read, and its past-table keys.
func SourcePlan(s identity.IDSource, m entity.IDMap) Plan {
	return NewPlan(SourceParams(s, m.PastTable), m.DomainSID)
}
