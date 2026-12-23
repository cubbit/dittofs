package identity

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/cubbit/dittofs/internal/identity/idmap"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// IDSourceSetting is the installation setting naming where a directory
// principal's uid and gid come from, with the sssd source's range, slices
// and pins: identity's settings judge it, and the API reads it to keep a
// local principal's number out of the formula's span.
const IDSourceSetting = "identity.id_source"

// The two ID sources: the entry's uidNumber and gidNumber, or SSSD's
// algorithmic mapping of the SID.
const (
	SourceAttributes = "attributes"
	SourceSSSD       = "sssd"
)

// SSSD's defaults for ldap_idmap_range_min, ldap_idmap_range_max,
// ldap_idmap_range_size and ldap_idmap_helper_table_size.
const (
	sssdRangeMin  = 200_000
	sssdRangeMax  = 2_000_200_000
	sssdRangeSize = 200_000
	sssdHelpers   = 10
)

// IDSource is identity.id_source, one record written whole. Under
// attributes every field but Source is kept and read by nothing.
type IDSource struct {
	Source    string `json:"source"`
	RangeMin  uint64 `json:"range_min"`  // the first ID the formula may give, included
	RangeMax  uint64 `json:"range_max"`  // the first ID past the span, excluded
	RangeSize uint64 `json:"range_size"` // the IDs in one slice
	Helpers   uint64 `json:"helpers"`    // the secondary slices of each domain, k = 1 to Helpers
	// Domains is every domain SID the clients map; empty: the directory's
	// domain alone.
	Domains []string `json:"domains,omitempty"`
	// DefaultDomain is the domain SID whose primary slice every client puts
	// on slice 0; empty for none.
	DefaultDomain string            `json:"default_domain,omitempty"`
	Slices        map[string]uint64 `json:"slices,omitempty"` // pins: a slice key to the slice the clients moved it to
}

// DefaultIDSource is the value where no row sets identity.id_source:
// attributes, with SSSD's defaults kept for a switch to sssd.
func DefaultIDSource() IDSource {
	return IDSource{Source: SourceAttributes, RangeMin: sssdRangeMin, RangeMax: sssdRangeMax,
		RangeSize: sssdRangeSize, Helpers: sssdHelpers}
}

// UnmarshalJSON decodes b onto DefaultIDSource(), so a field b leaves out
// keeps its default: helpers absent is 10, helpers 0 is 0.
func (s *IDSource) UnmarshalJSON(b []byte) error {
	type plain IDSource // no UnmarshalJSON, so the decode below does not recurse
	v := plain(DefaultIDSource())
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*s = IDSource(v)
	return nil
}

// Span is [RangeMin, RangeMax), the IDs the formula may give; on is false
// under any source but sssd, where no number is the formula's.
func (s IDSource) Span() (lo, hi uint64, on bool) {
	return s.RangeMin, s.RangeMax, s.Source == SourceSSSD
}

// Params is the formula's parameters s states, with each k of past, the
// IDMap record's past table, as a past-table key of the directory's domain.
func (s IDSource) Params(past map[uint32]uint32) idmap.Params {
	p := idmap.Params{Range: idmap.Range{Min: s.RangeMin, Max: s.RangeMax, Size: s.RangeSize},
		Helpers: s.Helpers, Domains: s.Domains, DefaultDomain: s.DefaultDomain, Pins: s.Slices}
	for _, k := range slices.Sorted(maps.Keys(past)) {
		p.PastTable = append(p.PastTable, uint64(k))
	}
	return p
}

// Plan is the sssd plan of the directory's domain as m, the installation's
// IDMap record, holds it: its domain SID last read, none before the first
// read, and its past-table keys.
func (s IDSource) Plan(m entity.IDMap) idmap.Plan {
	return idmap.NewPlan(s.Params(m.PastTable), m.DomainSID)
}

// ErrIDSourceValue is StoredIDSource's error for a stored row that does not
// decode as an IDSource; any other error is the store's.
var ErrIDSourceValue = errors.New("the stored identity.id_source is not an ID source")

// StoredIDSource is identity.id_source as the installation's row holds it,
// read tracked in tx, so a write of it concurrently makes tx retry. Where no
// row is stored it is the zero IDSource, whose Span is off as attributes' is.
func StoredIDSource(tx entity.ControlPlaneTx) (IDSource, error) {
	row, found, err := tx.Setting(entity.SettingScope{Kind: entity.ScopeInstallation}, IDSourceSetting)
	if err != nil || !found {
		return IDSource{}, err
	}
	var src IDSource
	if err := json.Unmarshal(row.Value, &src); err != nil {
		return IDSource{}, fmt.Errorf("%w: %w", ErrIDSourceValue, err)
	}
	return src, nil
}
