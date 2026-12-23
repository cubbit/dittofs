package identity_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/internal/identity/idmap"
	"github.com/cubbit/dittofs/internal/prof"
	pid "github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/settings"
)

// The keys of the id_source rules.
const (
	idSourceKey = "identity.id_source"
	idRangeKey  = "identity.id_range"
	schemaKey   = "identity.directory.schema"
)

// Domain SIDs of RFC 18 §4.7's vectors, named by their last sub-authority.
const (
	sid74    = "S-1-5-21-1000-2000-74"
	sid81    = "S-1-5-21-1000-2000-81"
	sid789   = "S-1-5-21-123-456-789"
	sid3912  = "S-1-5-21-3000-4000-3912"
	sid9501  = "S-1-5-21-1000-2000-9501"
	sid23651 = "S-1-5-21-1000-2000-23651"
)

// Values the rows name.
const (
	sssdMin     = 200_000
	sssdMax     = 2_000_200_000
	sssdSize    = 200_000
	sssdSlices  = (sssdMax - sssdMin) / sssdSize // N under the defaults, 10000
	maxRangeMax = 1<<31 - 1
	bigSize     = 1_000_000
	slice2245   = 2245
	slice2246   = 2246
	slice7717   = 7717 // where S-1-5-21-123-456-789-200000 hashes
	slice5000   = 5000 // a slice no vector key holds or reaches
	cap64       = 64   // the most domains, and pins, id_source takes
	pinSpacing  = 100
	twoTo32     = 1 << 32 // one past the largest 32-bit value
)

// src is identity.id_source's JSON: the defaults under source, with edit.
func src(t *testing.T, source string, edit func(*pid.IDSource)) string {
	t.Helper()
	s := pid.DefaultIDSource()
	s.Source = source
	if edit != nil {
		edit(&s)
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// sssdOn stores a directory record of schema ad and id_source sssd at its
// defaults.
func sssdOn(t *testing.T, cp metadata.ControlPlane) {
	t.Helper()
	mustPut(t, cp, dcAddress, dcAddrJSON)
	mustPut(t, cp, idSourceKey, src(t, pid.SourceSSSD, nil))
}

// refusedLine asserts err is ErrInvalid and its line starts with key and
// then the field.
func refusedLine(t *testing.T, name string, err error, key, field string) {
	t.Helper()
	line := "setting (installation): " + key + ": " + field
	if !errors.Is(err, settings.ErrInvalid) || !strings.HasPrefix(err.Error(), line) {
		t.Errorf("%s: write of %s = %v, want ErrInvalid starting %q", name, key, err, line)
	}
}

// deleteSetting removes key as the API's route does: the table's Check, then
// the delete, in one Write.
func deleteSetting(cp metadata.ControlPlane, key string) error {
	return cp.Write(context.Background(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		if err := identityTable().Check(tx, entity.RoleAdmin, settings.Delete(installationScope, key), nil); err != nil {
			return err
		}
		cur, _, err := tx.Setting(installationScope, key)
		if err != nil {
			return err
		}
		return tx.DeleteSetting(installationScope, key, cur.Generation)
	})
}

// The value a node reads, through the settings table, and the API's
// encoding/json read agree: a field the stored value leaves out keeps its
// default, helpers 10 where it is absent, an explicit 0 stays 0, and no
// default_domain reads as none.
func TestIDSourceDecodeFillsDefaults(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		want        pid.IDSource
	}{
		{"source alone", `{"source":"sssd"}`, pid.IDSource{Source: "sssd", RangeMin: sssdMin, RangeMax: sssdMax, RangeSize: sssdSize, Helpers: 10}},
		{"helpers 0", `{"source":"sssd","helpers":0}`, pid.IDSource{Source: "sssd", RangeMin: sssdMin, RangeMax: sssdMax, RangeSize: sssdSize}},
		{"no default_domain", `{"source":"attributes","domains":["` + sid74 + `"]}`,
			pid.IDSource{Source: "attributes", RangeMin: sssdMin, RangeMax: sssdMax, RangeSize: sssdSize, Helpers: 10, Domains: []string{sid74}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got pid.IDSource
			if err := json.Unmarshal([]byte(tc.value), &got); err != nil {
				t.Fatalf("json.Unmarshal(%s): %v", tc.value, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("json.Unmarshal(%s) = %+v, want %+v", tc.value, got, tc.want)
			}

			prof.Watch(t, prof.Options{})
			st := newStore(t)
			cp := st.ControlPlane()
			mustPut(t, cp, dcAddress, dcAddrJSON)
			mustPut(t, cp, idSourceKey, tc.value)
			snap, refused, err := settings.Read(context.Background(), st.Nodes(), identityTable(), entity.NodeID{})
			if err != nil || len(refused) > 0 {
				t.Fatalf("settings.Read: %v, refused %v", err, refused)
			}
			s, err := identity.SettingsOf(snap, entity.NodeID{})
			if err != nil {
				t.Fatalf("SettingsOf: %v", err)
			}
			if !reflect.DeepEqual(s.IDSource, tc.want) {
				t.Errorf("the node's id_source read of %s = %+v, want %+v", tc.value, s.IDSource, tc.want)
			}
		})
	}
}

// identity.id_source's SSSD defaults, spelled in pkg/identity, agree with the
// formula's own: helpers and range_size.
func TestIDSourceDefaultsMatchIdmap(t *testing.T) {
	d := pid.DefaultIDSource()
	if d.Helpers != idmap.DefaultHelpers || d.RangeSize != idmap.DefaultRangeSize {
		t.Errorf("DefaultIDSource() helpers %d, range_size %d; want idmap's %d and %d",
			d.Helpers, d.RangeSize, idmap.DefaultHelpers, idmap.DefaultRangeSize)
	}
}

// Each field-local refusal of RFC 18 §10's "ID source settings" row, through
// the settings table's check on a real store: ErrInvalid, the line naming
// identity.id_source and then the field.
func TestIDSourceSettingsRefused(t *testing.T) {
	sixtyFive := func(s *pid.IDSource) {
		for i := range cap64 + 1 {
			s.Domains = append(s.Domains, fmt.Sprintf("S-1-5-21-1-1-%d", i))
		}
	}
	manyPins := func(s *pid.IDSource) {
		s.Slices = map[string]uint64{}
		for i := range cap64 + 1 {
			s.Slices[fmt.Sprintf("S-1-5-21-1-1-%d", i)] = uint64(i+1) * pinSpacing
		}
	}
	pin := func(key string, slice uint64) func(*pid.IDSource) {
		return func(s *pid.IDSource) { s.Slices = map[string]uint64{key: slice} }
	}
	cases := []struct {
		name   string
		source string
		edit   func(*pid.IDSource)
		field  string
	}{
		{"source none", "none", nil, "source"},
		{"range_size 0", pid.SourceAttributes, func(s *pid.IDSource) { s.RangeSize = 0 }, "range_size"},
		{"range_size 0 beside a pin", pid.SourceAttributes, func(s *pid.IDSource) { s.RangeSize, s.Slices = 0, map[string]uint64{sid789 + "-200000": 1} }, "range_size"},
		{"range_max equal to range_min", pid.SourceAttributes, func(s *pid.IDSource) { s.RangeMax = s.RangeMin }, "range_max"},
		{"span one below range_size", pid.SourceAttributes, func(s *pid.IDSource) { s.RangeMax = s.RangeMin + s.RangeSize - 1 }, "range_size"},
		{"range_max 2147483648", pid.SourceAttributes, func(s *pid.IDSource) { s.RangeMax = maxRangeMax + 1 }, "range_max"},
		{"domain with a leading zero", pid.SourceAttributes, func(s *pid.IDSource) { s.Domains = []string{"S-1-5-21-0123-456-789"} }, "domains"},
		{"domain listed twice", pid.SourceAttributes, func(s *pid.IDSource) { s.Domains = []string{sid74, sid81, sid74} }, "domains"},
		{"pin key not a multiple of range_size", pid.SourceAttributes, pin("S-1-5-21-1-2-3-150000", 1), "slices"},
		{"pin key in lower case", pid.SourceAttributes, pin("s-1-5-21-123-456-789", 1), "slices"},
		{"pin key k = 11", pid.SourceAttributes, pin(sid789+"-2200000", 1), "slices"},
		{"pin to slice 10000 under the defaults", pid.SourceAttributes, pin(sid789, sssdSlices), "slices"},
		{"two pins on one slice", pid.SourceAttributes, func(s *pid.IDSource) {
			s.Slices = map[string]uint64{sid789: slice5000, "S-1-5-21-1-2-3": slice5000}
		}, "slices"},
		{"pin of an unlisted domain", pid.SourceAttributes, func(s *pid.IDSource) {
			s.Domains, s.Slices = []string{sid74}, map[string]uint64{sid81: slice2246}
		}, "slices"},
		{"81 pinned onto 74's 2245", pid.SourceAttributes, func(s *pid.IDSource) {
			s.Domains, s.Slices = []string{sid74, sid81}, map[string]uint64{sid81: slice2245}
		}, "slices"},
		{"789 pinned onto its own secondary's 7717", pid.SourceAttributes, pin(sid789, slice7717), "slices"},
		{"3912 pinned into the cluster 2245 to 2246", pid.SourceAttributes, func(s *pid.IDSource) {
			s.Domains, s.Slices = []string{sid74, sid81, sid3912}, map[string]uint64{sid3912: slice2246}
		}, "slices"},
		{"65 domains", pid.SourceAttributes, sixtyFive, "domains"},
		{"65 pins", pid.SourceAttributes, manyPins, "slices"},
		{"default_domain of two sub-authorities", pid.SourceAttributes, func(s *pid.IDSource) { s.DefaultDomain = "S-1-5-21-1-2" }, "default_domain"},
		{"default_domain not listed", pid.SourceAttributes, func(s *pid.IDSource) { s.Domains, s.DefaultDomain = []string{sid74}, sid81 }, "default_domain"},
		{"a pin of default_domain's primary", pid.SourceAttributes, func(s *pid.IDSource) {
			s.DefaultDomain, s.Slices = sid789, map[string]uint64{sid789: slice5000}
		}, "slices"},
		{"a pin to default_domain's slice 0", pid.SourceAttributes, func(s *pid.IDSource) {
			s.DefaultDomain, s.Slices = sid789, map[string]uint64{sid74: 0}
		}, "slices"},
		{"range_min 4294967296", pid.SourceAttributes, func(s *pid.IDSource) { s.RangeMin = twoTo32 }, "range_min"},
		{"range_max 4294967296", pid.SourceAttributes, func(s *pid.IDSource) { s.RangeMax = twoTo32 }, "range_max"},
		{"range_size 4294967296", pid.SourceAttributes, func(s *pid.IDSource) { s.RangeSize = twoTo32 }, "range_size"},
		{"helpers 4294967296", pid.SourceAttributes, func(s *pid.IDSource) { s.Helpers = twoTo32 }, "helpers"},
		{"helpers 21475", pid.SourceAttributes, func(s *pid.IDSource) { s.Helpers = 21_475 }, "helpers"},
		{"helpers 4295 with range_size 1000000", pid.SourceAttributes, func(s *pid.IDSource) { s.Helpers, s.RangeSize = 4295, bigSize }, "helpers"},
	}
	for _, bad := range []string{"S-1-5-32-544", "S-1-5-21-1-2", "S-1-5-21-1-2-3-4", "S-1-3-21-1-2-3", "S-1-5-21-1-2-4294967296"} {
		cases = append(cases,
			struct {
				name   string
				source string
				edit   func(*pid.IDSource)
				field  string
			}{"domain " + bad, pid.SourceAttributes, func(s *pid.IDSource) { s.Domains = []string{bad} }, "domains"},
			struct {
				name   string
				source string
				edit   func(*pid.IDSource)
				field  string
			}{"pin key " + bad, pid.SourceAttributes, pin(bad, slice5000), "slices"})
	}
	// The rule each slices row must be refused by, since one field holds
	// several rules; a pin key row is refused as no slice key.
	rules := map[string]string{
		"pin to slice 10000 under the defaults":     "is past the last slice, 9999",
		"two pins on one slice":                     "lies in a cluster of other keys",
		"pin of an unlisted domain":                 "which domains does not list",
		"81 pinned onto 74's 2245":                  "lies in a cluster of other keys",
		"789 pinned onto its own secondary's 7717":  "lies in a cluster of other keys",
		"3912 pinned into the cluster 2245 to 2246": "lies in a cluster of other keys",
		"65 pins":                              "65 pins, more than 64",
		"a pin of default_domain's primary":    "pins default_domain's primary key",
		"a pin to default_domain's slice 0":    "takes default_domain's slice",
		"pin key not a multiple of range_size": "is not a slice key",
		"pin key in lower case":                "is not a slice key",
		"pin key k = 11":                       "is not a slice key",
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			cp := newStore(t).ControlPlane()
			mustPut(t, cp, dcAddress, dcAddrJSON)
			err := putSetting(cp, entity.RoleAdmin, idSourceKey, src(t, tc.source, tc.edit))
			refusedLine(t, tc.name, err, idSourceKey, tc.field+": ")
			rule, ok := rules[tc.name]
			if !ok && strings.HasPrefix(tc.name, "pin key ") {
				rule = "is not a slice key"
			}
			if err != nil && !strings.Contains(err.Error(), rule) {
				t.Errorf("%s: refused %v, want the rule %q", tc.name, err, rule)
			}
		})
	}
}

// The values RFC 18 §10's "ID source settings" row accepts, each under sssd
// over a directory record of schema ad, and an id_range under attributes
// that sssd's span would refuse.
func TestIDSourceSettingsAccepted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before map[string]string // stored first, after the directory record
		key    string
		value  func(t *testing.T) string
	}{
		{"the defaults", nil, idSourceKey, func(t *testing.T) string { return src(t, pid.SourceSSSD, nil) }},
		{"span equal to range_size", nil, idSourceKey, func(t *testing.T) string {
			return src(t, pid.SourceSSSD, func(s *pid.IDSource) { s.RangeMax = s.RangeMin + s.RangeSize })
		}},
		{"range_max 2147483647 above id_range [100000, 199999]", map[string]string{idRangeKey: idRange(100_000, 199_999)}, idSourceKey, func(t *testing.T) string {
			return src(t, pid.SourceSSSD, func(s *pid.IDSource) { s.RangeMax = maxRangeMax })
		}},
		{"81 pinned to 2246", nil, idSourceKey, func(t *testing.T) string {
			return src(t, pid.SourceSSSD, func(s *pid.IDSource) {
				s.Domains, s.Slices = []string{sid74, sid81}, map[string]uint64{sid81: slice2246}
			})
		}},
		{"default_domain 9501 beside 23651 on 9999", nil, idSourceKey, func(t *testing.T) string {
			return src(t, pid.SourceSSSD, func(s *pid.IDSource) { s.Domains, s.DefaultDomain = []string{sid9501, sid23651}, sid9501 })
		}},
		{"id_range [1000000, 1999999999] under attributes", nil, idRangeKey, func(*testing.T) string { return idRange(1_000_000, 1_999_999_999) }},
		{"helpers 0", nil, idSourceKey, func(t *testing.T) string { return src(t, pid.SourceSSSD, func(s *pid.IDSource) { s.Helpers = 0 }) }},
		{"64 domains", nil, idSourceKey, func(t *testing.T) string {
			return src(t, pid.SourceSSSD, func(s *pid.IDSource) {
				for i := range cap64 {
					s.Domains = append(s.Domains, fmt.Sprintf("S-1-5-21-1-1-%d", i))
				}
			})
		}},
		// Slices of one ID, so 64 domains' keys hash far apart and no pin
		// lands in another key's cluster.
		{"64 pins", nil, idSourceKey, func(t *testing.T) string {
			return src(t, pid.SourceSSSD, func(s *pid.IDSource) {
				s.RangeSize, s.Slices = 1, map[string]uint64{}
				for i := range cap64 {
					s.Slices[fmt.Sprintf("S-1-5-21-1-1-%d", i)] = uint64(i+1) * pinSpacing
				}
			})
		}},
		{"helpers 4294 with range_size 1000000", nil, idSourceKey, func(t *testing.T) string {
			return src(t, pid.SourceSSSD, func(s *pid.IDSource) { s.Helpers, s.RangeSize = 4294, bigSize })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			cp := newStore(t).ControlPlane()
			mustPut(t, cp, dcAddress, dcAddrJSON)
			for k, v := range tc.before {
				mustPut(t, cp, k, v)
			}
			if err := putSetting(cp, entity.RoleAdmin, tc.key, tc.value(t)); err != nil {
				t.Errorf("%s: put of %s: %v, want committed", tc.name, tc.key, err)
			}
		})
	}
}

// Under sssd an id_range overlapping the span is refused from either key's
// write: an id_range write under sssd, a sssd write over that id_range, and a
// range_max reaching the default id_range.
func TestIDSourceCrossChecksBothKeys(t *testing.T) {
	prof.Watch(t, prof.Options{})
	wide := idRange(1_000_000, 1_999_999_999)

	cp := newStore(t).ControlPlane()
	sssdOn(t, cp)
	refusedLine(t, "id_range under sssd", putSetting(cp, entity.RoleAdmin, idRangeKey, wide), idRangeKey, "id_range [1000000, 1999999999] overlaps")
	refusedLine(t, "range_max into the default id_range", putSetting(cp, entity.RoleAdmin, idSourceKey,
		src(t, pid.SourceSSSD, func(s *pid.IDSource) { s.RangeMax = 2_100_000_000 })), idSourceKey, "id_range [2000200000, 2147483647] overlaps")

	// The span is [range_min, range_max): an id_range ending at range_min
	// or starting at range_max - 1 overlaps it, one starting at range_max
	// does not.
	refusedLine(t, "id_range ending at range_min", putSetting(cp, entity.RoleAdmin, idRangeKey, idRange(100_000, sssdMin)),
		idRangeKey, "id_range [100000, 200000] overlaps")
	refusedLine(t, "id_range starting at range_max - 1", putSetting(cp, entity.RoleAdmin, idRangeKey, idRange(sssdMax-1, maxRangeMax)),
		idRangeKey, "id_range [2000199999, 2147483647] overlaps")
	if err := putSetting(cp, entity.RoleAdmin, idRangeKey, idRange(sssdMax, maxRangeMax)); err != nil {
		t.Errorf("id_range starting at range_max under sssd: %v, want committed", err)
	}

	cp = newStore(t).ControlPlane()
	mustPut(t, cp, dcAddress, dcAddrJSON)
	mustPut(t, cp, idRangeKey, wide)
	refusedLine(t, "sssd over that id_range", putSetting(cp, entity.RoleAdmin, idSourceKey, src(t, pid.SourceSSSD, nil)), idSourceKey, "id_range [1000000, 1999999999] overlaps")
}

// sssd needs a directory record whose schema is not rfc2307, judged from
// either side: sssd over an rfc2307 record, an rfc2307 schema under sssd, and
// sssd with no record, from an id_source write and an id_range write; a delete of the record's address under sssd is
// refused, and the record stays.
func TestIDSourceDirectoryFromEither(t *testing.T) {
	prof.Watch(t, prof.Options{})
	rfc2307 := `"` + directory.SchemaRFC2307 + `"`

	cp := newStore(t).ControlPlane()
	mustPut(t, cp, dcAddress, dcAddrJSON)
	mustPut(t, cp, schemaKey, rfc2307)
	refusedLine(t, "sssd over an rfc2307 record", putSetting(cp, entity.RoleAdmin, idSourceKey, src(t, pid.SourceSSSD, nil)), idSourceKey, "source sssd maps SIDs, and "+schemaKey+" is rfc2307")

	cp = newStore(t).ControlPlane()
	sssdOn(t, cp)
	refusedLine(t, "rfc2307 under sssd", putSetting(cp, entity.RoleAdmin, schemaKey, rfc2307), schemaKey, "schema rfc2307 has no domain SID, and "+idSourceKey+" is sssd")
	if err := deleteSetting(cp, dcAddress); !errors.Is(err, settings.ErrRequired) || !strings.Contains(fmt.Sprint(err), dcAddress) {
		t.Errorf("delete of %s under sssd: %v, want ErrRequired naming %s", dcAddress, err, dcAddress)
	}
	if err := cp.Write(context.Background(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		if _, found, err := tx.Setting(installationScope, dcAddress); err != nil || !found {
			t.Errorf("%s after its refused delete: found %t, err %v; want it kept", dcAddress, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	cp = newStore(t).ControlPlane()
	refusedLine(t, "sssd with no directory record", putSetting(cp, entity.RoleAdmin, idSourceKey, src(t, pid.SourceSSSD, nil)), idSourceKey, "source sssd maps SIDs of the directory's domain, and no directory record")

	// Every write of either key runs every rule: an id_range write over a
	// sssd row stored with no directory record, past the table's check, is
	// refused too.
	if err := cp.Write(context.Background(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		_, err := tx.PutSetting(entity.Setting{Scope: installationScope, Key: idSourceKey, Value: []byte(src(t, pid.SourceSSSD, nil))}, 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	refusedLine(t, "id_range under sssd with no directory record", putSetting(cp, entity.RoleAdmin, idRangeKey, idRange(sssdMax, maxRangeMax)),
		idRangeKey, "source sssd maps SIDs of the directory's domain, and no directory record")
}

// The sssd put's reads of id_range, the directory record's schema and its
// address are tracked: a raw write of one of those rows between its check and
// its commit, which raises no settings generation, retries the put on that
// read alone, and the second attempt is refused on what it now reads.
func TestCheckIDSourceReadTracked(t *testing.T) {
	for _, tc := range []struct {
		name, key   string
		raw, stored string // the raw row's value, then the value stored under it; raw "" deletes the row
		rule        string // what the second attempt's refusal says
	}{
		{"id_range", idRangeKey, idRange(1_000_000, 1_999_999_999), idRange(100_000, 199_999), "id_range [1000000, 1999999999] overlaps"},
		{"schema", schemaKey, `"` + directory.SchemaRFC2307 + `"`, `"` + directory.SchemaAD + `"`, "source sssd maps SIDs, and " + schemaKey + " is rfc2307"},
		{"address", dcAddress, "", dcAddrJSON, "source sssd maps SIDs of the directory's domain, and no directory record"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			ctx := context.Background()
			st, db := kvStore(t)
			cp := st.ControlPlane()
			mustPut(t, cp, dcAddress, dcAddrJSON)
			if tc.raw != "" {
				mustPut(t, cp, tc.key, tc.raw)
			}
			k, v := rawRow(t, db, tc.key)
			mustPut(t, cp, tc.key, tc.stored)
			attempts, err := putSettingWith(cp, entity.RoleAdmin, idSourceKey, src(t, pid.SourceSSSD, nil), func(attempt int) error {
				if attempt > 1 {
					return nil
				}
				return db.Update(ctx, func(tx kv.Txn) error {
					if tc.raw == "" {
						return tx.Delete(k)
					}
					return tx.Set(k, v)
				})
			})
			refusedLine(t, tc.name, err, idSourceKey, tc.rule)
			if attempts != 2 {
				t.Errorf("%s: attempts of the sssd put = %d, want 2: its read of %s must be tracked", tc.name, attempts, tc.key)
			}
		})
	}
}

// The other sides' reads are tracked too: a write of the directory record
// reads id_source, an id_range write reads the stored range for its orphan
// check and id_source for its overlap check. A raw write of that row
// between check and commit retries the write, and the second attempt is
// refused on what it now reads.
func TestIDSourceRulesReadTrackedFromEitherSide(t *testing.T) {
	sssd := func(t *testing.T) string { return src(t, pid.SourceSSSD, nil) }
	attrs := func(t *testing.T) string { return src(t, pid.SourceAttributes, nil) }
	for _, tc := range []struct {
		name        string
		readKey     string                                  // the row the write reads and the raw write changes
		raw, stored func(*testing.T) string                 // the raw row's value, then the value stored under it
		setup       func(metadata.ControlPlane, *testing.T) // stored after the stored row
		key, value  string                                  // the write
		rule        string                                  // what the second attempt's refusal says
	}{
		{"a directory write reads id_source", idSourceKey, sssd, attrs, nil,
			schemaKey, `"` + directory.SchemaRFC2307 + `"`, "schema rfc2307 has no domain SID"},
		{"an id_range write reads id_source", idSourceKey, sssd, attrs, nil,
			idRangeKey, idRange(1_000_000, 1_999_999_999), "id_range [1000000, 1999999999] overlaps"},
		{"an id_range write reads the stored range", idRangeKey,
			func(*testing.T) string { return idRange(1_000_000, maxRangeMax) },
			func(*testing.T) string { return idRange(sssdMax, maxRangeMax) },
			func(cp metadata.ControlPlane, t *testing.T) { spanUser(t, cp, "dirann", "1000005", "entry-ann") },
			idRangeKey, idRange(sssdMax+1, maxRangeMax), "the directory principal dirann holds uid 1000005"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prof.Watch(t, prof.Options{})
			ctx := context.Background()
			st, db := kvStore(t)
			cp := st.ControlPlane()
			mustPut(t, cp, dcAddress, dcAddrJSON)
			mustPut(t, cp, tc.readKey, tc.raw(t))
			k, v := rawRow(t, db, tc.readKey)
			mustPut(t, cp, tc.readKey, tc.stored(t))
			if tc.setup != nil {
				tc.setup(cp, t)
			}
			attempts, err := putSettingWith(cp, entity.RoleAdmin, tc.key, tc.value, func(attempt int) error {
				if attempt > 1 {
					return nil
				}
				return db.Update(ctx, func(tx kv.Txn) error { return tx.Set(k, v) })
			})
			refusedLine(t, tc.name, err, tc.key, tc.rule)
			if attempts != 2 {
				t.Errorf("%s: attempts of the %s write = %d, want 2: its read of %s must be tracked", tc.name, tc.key, attempts, tc.readKey)
			}
		})
	}
}

// spanUser creates a user holding uid and a SID, a directory principal when
// entry is not empty.
func spanUser(t *testing.T, cp metadata.ControlPlane, name, uid, entry string) {
	t.Helper()
	ids := fileIDs(uid)
	if entry != "" {
		ids = append(ids, entity.ProtocolID{Scheme: entity.SchemeDir, Value: entry})
	}
	if _, err := cp.PutUser(context.Background(), entity.User{Principal: entity.NewUser(), Name: name, IDs: ids}, 0, entity.Alloc{}); err != nil {
		t.Fatalf("create %s holding uid %s: %v", name, uid, err)
	}
}

// spanGroup creates a directory group holding gid.
func spanGroup(t *testing.T, cp metadata.ControlPlane, name, gid, entry string) {
	t.Helper()
	ids := entity.ProtocolIDs{{Scheme: entity.SchemeGID, Value: gid}, sidID("S-1-5-21-9-9-8-" + gid),
		{Scheme: entity.SchemeDir, Value: entry}}
	if _, err := cp.PutGroup(context.Background(), entity.Group{Principal: entity.NewGroup(), Name: name, IDs: ids}, 0, entity.Alloc{}); err != nil {
		t.Fatalf("create %s holding gid %s: %v", name, gid, err)
	}
}

// A write of id_range that would leave a directory principal's uid or gid
// inside the current range and outside the new one is refused naming it, a
// put and a delete back to the default alike, under either source; a local
// user holding such a number refuses nothing.
func TestIDRangeOrphansNoDirectoryPrincipal(t *testing.T) {
	// lowSpan is an sssd span below every range the rows store.
	lowSpan := func(s *pid.IDSource) { s.RangeMin, s.RangeMax = 0, bigSize }
	for _, source := range []string{pid.SourceAttributes, pid.SourceSSSD} {
		setup := func(t *testing.T) metadata.ControlPlane {
			prof.Watch(t, prof.Options{})
			cp := newStore(t).ControlPlane()
			mustPut(t, cp, dcAddress, dcAddrJSON)
			mustPut(t, cp, idSourceKey, src(t, source, lowSpan))
			return cp
		}
		t.Run(source+"/put", func(t *testing.T) {
			cp := setup(t)
			spanUser(t, cp, "dirbob", "2000200005", "entry-bob")
			refusedLine(t, "put past a directory uid", putSetting(cp, entity.RoleAdmin, idRangeKey, idRange(2_000_200_010, maxRangeMax)),
				idRangeKey, "the directory principal dirbob holds uid 2000200005")
		})
		t.Run(source+"/put past a group", func(t *testing.T) {
			cp := setup(t)
			spanGroup(t, cp, "dirstaff", "2000200007", "entry-staff")
			refusedLine(t, "put past a directory gid", putSetting(cp, entity.RoleAdmin, idRangeKey, idRange(2_000_200_010, maxRangeMax)),
				idRangeKey, "the directory principal dirstaff holds gid 2000200007")
		})
		t.Run(source+"/put below the top", func(t *testing.T) {
			cp := setup(t)
			spanUser(t, cp, "dircat", "2147000000", "entry-cat")
			refusedLine(t, "put below a directory uid at the top", putSetting(cp, entity.RoleAdmin, idRangeKey, idRange(2_000_200_000, 2_146_999_999)),
				idRangeKey, "the directory principal dircat holds uid 2147000000")
		})
		t.Run(source+"/delete", func(t *testing.T) {
			cp := setup(t)
			mustPut(t, cp, idRangeKey, idRange(1_000_000, maxRangeMax))
			spanUser(t, cp, "dirann", "1000005", "entry-ann")
			refusedLine(t, "delete leaving a directory uid", deleteSetting(cp, idRangeKey),
				idRangeKey, "the directory principal dirann holds uid 1000005")
		})
		t.Run(source+"/covered", func(t *testing.T) {
			cp := setup(t)
			spanUser(t, cp, "dirbob", "2000200005", "entry-bob")
			spanGroup(t, cp, "dirstaff", "2000200007", "entry-staff")
			// The top narrowed, the bottom widened, then both ends on the two
			// numbers: each range holds both numbers.
			for _, put := range []string{idRange(2_000_200_000, 2_100_000_000), idRange(bigSize, 2_100_000_000), idRange(2_000_200_005, 2_000_200_007)} {
				if err := putSetting(cp, entity.RoleAdmin, idRangeKey, put); err != nil {
					t.Errorf("put of %s that still covers dirbob's uid and dirstaff's gid: %v, want committed", put, err)
				}
			}
		})
		t.Run(source+"/local", func(t *testing.T) {
			cp := setup(t)
			spanUser(t, cp, "localbob", "2000200005", "")
			if err := putSetting(cp, entity.RoleAdmin, idRangeKey, idRange(2_000_200_010, maxRangeMax)); err != nil {
				t.Errorf("put past a local user's uid: %v, want committed", err)
			}
		})
	}
}

// A uid index row whose record is gone makes an id_range write that gives
// up its number fail, never skip it: the holder could be a directory
// principal the write orphans.
func TestIDRangeOrphansStaleIndexFails(t *testing.T) {
	prof.Watch(t, prof.Options{})
	st, db := kvStore(t)
	cp := st.ControlPlane()
	mustPut(t, cp, dcAddress, dcAddrJSON)
	p := entity.NewUser()
	ids := append(fileIDs("2000200005"), entity.ProtocolID{Scheme: entity.SchemeDir, Value: "entry-stale"})
	if _, err := cp.PutUser(context.Background(), entity.User{Principal: p, Name: "stale", IDs: ids}, 0, entity.Alloc{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(context.Background(), func(tx kv.Txn) error {
		return tx.Delete(keys.ID([]byte{keys.KindU}, p.ID[:]))
	}); err != nil {
		t.Fatal(err)
	}
	err := putSetting(cp, entity.RoleAdmin, idRangeKey, idRange(2_000_200_010, maxRangeMax))
	if err == nil || !strings.Contains(err.Error(), "which no record holds") {
		t.Errorf("id_range write giving up uid 2000200005, whose record is gone: %v, want an error naming the stale index row", err)
	}
}

// On an empty store, the default range gives a local user 2000200000, and a
// directory user whose entry holds no uidNumber, under attributes, the next.
func TestDefaultIDRange(t *testing.T) {
	e := newAD(t)
	ctx := context.Background()
	local := entity.NewUser()
	if _, err := e.st.ControlPlane().PutUser(ctx, entity.User{Principal: local, Name: "local"}, 0,
		entity.Alloc{UID: true, RID: true, Range: entity.DefaultIDRange}); err != nil {
		t.Fatal(err)
	}
	u, err := e.st.Principals().User(ctx, local)
	if err != nil {
		t.Fatal(err)
	}
	uid := ""
	if i := slices.IndexFunc(u.IDs, func(id entity.ProtocolID) bool { return id.Scheme == entity.SchemeUID }); i >= 0 {
		uid = u.IDs[i].Value
	}
	if uid != "2000200000" {
		t.Errorf("the local user's uid %q, want 2000200000", uid)
	}
	e.d.AddUser(t, "bob", nil)
	p := e.mustFind(t, sidOf(t, e.entry(t, directory.ByUserName, "bob")), true)
	if got := e.num(t, p, pid.SchemeUID); got != 2_000_200_001 {
		t.Errorf("bob's uid %d, want 2000200001, the next of the default range", got)
	}
}
