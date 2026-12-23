package identity_test

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/identity/idmap"
	"github.com/cubbit/dittofs/pkg/health"
	pid "github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
)

// conditionIDSourceCollision is RFC 25's name for the condition.
const conditionIDSourceCollision = "id_source_collision"

// maxNamedCollisions is the most keys in collision the condition names.
const maxNamedCollisions = 16

// The slices and counts the condition rows name.
const (
	slice9743        = 9743
	slice9999        = 9999
	threeSliceKeys   = 11 // every key of the domain under range [0, 1000000, 300000]
	helpers20        = 20
	keysOfHelpers20  = helpers20 + 1
	ridPast11        = 2200000 // k = 11 under the defaults
	ridPast11Of515   = 2200042
	helpersCoverK11  = 11
	notADomainSID    = "S-1-5-21-1-2"
	domainSIDUnknown = "the directory's domain SID has not been read since this node started"
)

// undecodableSID is a domain SID the directory answers that no SID decoder
// reads: a revision byte and a sub-authority count with nothing after them.
var undecodableSID = []byte{1, 4}

// idSourceCondition is e's id_source_collision, if raised.
func (e *sssdEnv) idSourceCondition() (health.Condition, bool) {
	cs := e.s.Conditions(nil)
	i := slices.IndexFunc(cs, func(c health.Condition) bool { return c.Name == conditionIDSourceCollision })
	if i < 0 {
		return health.Condition{}, false
	}
	return cs[i], true
}

// namesKey is how the condition's Detail names a key in collision on slice s.
func namesKey(key string, s uint64) string {
	return key + " on slice " + strconv.FormatUint(s, 10)
}

// sharedWith is how the Detail names a shared slice and the domains on it.
func sharedWith(s uint64, holders ...string) string {
	if len(holders) == 0 {
		return strconv.FormatUint(s, 10) + " (its own keys)"
	}
	return strconv.FormatUint(s, 10) + " (" + strings.Join(holders, ", ") + ")"
}

// RFC 18 §10's "slice collisions and pins", its condition half: each row's
// settings and directory domain raise id_source_collision naming what the
// row names, or leave it cleared. Catches a collision with nothing to show
// it, a pin ignored, the cluster's shared slices or their holders left out,
// and the condition raised under attributes.
func TestIDSourceCollisionCondition(t *testing.T) {
	pins := func(ds []string, p map[string]uint64) func(*pid.IDSource) {
		return func(s *pid.IDSource) { s.Domains, s.Slices = ds, p }
	}
	for _, tc := range []struct {
		name   string
		domain string
		src    pid.IDSource
		want   []string // the Detail's substrings; none for cleared
	}{
		{name: "74 and 81, directory 81", domain: dom81, src: sssdSource(domainsOf(dom74, dom81)),
			want: []string{"1 slice key in collision", namesKey(dom81, slice2245), sharedWith(slice2245, dom74)}},
		{name: "81 and 74, directory 81", domain: dom81, src: sssdSource(domainsOf(dom81, dom74)),
			want: []string{namesKey(dom81, slice2245), sharedWith(slice2245, dom74)}},
		{name: "81 pinned to 2246", domain: dom81, src: sssdSource(pins([]string{dom74, dom81}, map[string]uint64{dom81: slice2246}))},
		{name: "81 pinned to 2246, directory 74", domain: dom74, src: sssdSource(pins([]string{dom74, dom81}, map[string]uint64{dom81: slice2246})),
			want: []string{namesKey(dom74, slice2245), sharedWith(slice2245, dom81)}},
		{name: "74 alone listed, directory 81", domain: dom81, src: sssdSource(domainsOf(dom74)),
			want: []string{"11 slice keys in collision", "the directory's domain " + dom81 + " is not listed in domains"}},
		{name: "540's secondary on its primary", domain: dom540, src: sssdSource(nil),
			want: []string{namesKey(dom540+"-800000", slice9743), sharedWith(slice9743)}},
		{name: "9501 pinned to 0, directory 23651", domain: dom23651, src: sssdSource(pins([]string{dom9501, dom23651}, map[string]uint64{dom9501: 0})),
			want: []string{namesKey(dom23651, slice9999), sharedWith(slice9999, dom9501)}},
		{name: "3912 in the cluster 2245 to 2247", domain: dom3912, src: sssdSource(domainsOf(dom74, dom81, dom3912)),
			want: []string{namesKey(dom3912, slice2246), sharedWith(slice2245, dom74, dom81)}},
		{name: "three slices", domain: dom789, src: sssdSource(func(s *pid.IDSource) { s.RangeMin, s.RangeMax, s.RangeSize = 0, 1000000, 300000 }),
			want: []string{strconv.Itoa(threeSliceKeys) + " slice keys in collision"}},
		{name: "a cluster wrapping from 49 onto 0", domain: dom7872, src: sssdSource(func(s *pid.IDSource) {
			s.RangeMin, s.RangeMax, s.RangeSize, s.Domains = 0, 10000000, 200000, []string{dom7872, dom9925, dom99129}
		}), want: []string{namesKey(dom7872, 0)}},
		{name: "7784 at s + 2 behind three keys", domain: dom7784, src: sssdSource(domainsOf(dom74, dom81, dom7784, dom6325)),
			want: []string{namesKey(dom7784, slice2245+2)}},
		{name: "11710 at s + 3 behind two pairs", domain: dom11710, src: sssdSource(domainsOf(dom74, dom81, dom11710, dom7251, dom13659)),
			want: []string{namesKey(dom11710, slice2245+3), sharedWith(slice2245, dom74, dom81), sharedWith(slice2246, dom13659, dom7251)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSSSD(t, tc.domain, tc.src, entity.IDRange{})
			c, raised := e.idSourceCondition()
			if len(tc.want) == 0 {
				if raised {
					t.Errorf("id_source_collision raised: %q, want it cleared", c.Detail)
				}
				return
			}
			if !raised {
				t.Fatalf("id_source_collision not raised, want it naming %q", tc.want)
			}
			if c.Subject.Scope != health.ScopeNode {
				t.Errorf("id_source_collision scope = %v, want the node", c.Subject.Scope)
			}
			for _, w := range tc.want {
				if !strings.Contains(c.Detail, w) {
					t.Errorf("id_source_collision detail = %q, want it to name %q", c.Detail, w)
				}
			}
		})
	}

	t.Run("attributes", func(t *testing.T) {
		st, inst := dirStore(t)
		e := newSSSDOver(t, st, inst, dom81)
		src := sssdSource(domainsOf(dom74, dom81))
		src.Source = pid.SourceAttributes
		e.apply(t, src, entity.IDRange{})
		if c, raised := e.idSourceCondition(); raised {
			t.Errorf("id_source_collision under attributes: %q, want it never raised", c.Detail)
		}
	})
}

// RFC 18 §4.7: the condition counts every key in collision and names the
// first 16 by key order. With 74 alone listed and helpers 20, all 21 of 81's
// keys are in collision. Catches a count of the named keys only, and keys
// named in another order or past the sixteenth.
func TestCollisionConditionCountsAndCuts(t *testing.T) {
	e := newSSSD(t, dom81, sssdSource(func(s *pid.IDSource) { s.Domains, s.Helpers = []string{dom74}, helpers20 }), entity.IDRange{})
	c, raised := e.idSourceCondition()
	if !raised {
		t.Fatal("id_source_collision not raised with 81 unlisted, want it")
	}
	if want := strconv.Itoa(keysOfHelpers20) + " slice keys in collision, the first " + strconv.Itoa(maxNamedCollisions) + " by key: "; !strings.Contains(c.Detail, want) {
		t.Errorf("id_source_collision detail = %q, want it to say %q", c.Detail, want)
	}
	var keys []string
	for k := range keysOfHelpers20 {
		keys = append(keys, idmap.Key{Domain: dom81, First: uint64(k) * idmap.DefaultRangeSize}.String())
	}
	slices.Sort(keys)
	for i, k := range keys {
		named := strings.Contains(c.Detail, k+" on slice ")
		if named != (i < maxNamedCollisions) {
			t.Errorf("id_source_collision names %s, key %d of %d by key order: %v, want %v", k, i+1, len(keys), named, i < maxNamedCollisions)
		}
	}
}

// RFC 18 §10's "slice collisions and pins", its past-table half: a mint of
// RID 2200000 (k = 11) names it in the condition with no new Apply; a new
// server on the store still names it; helpers 11 no longer does. In 515, a
// past-table RID's principal deleted and the server restarted, the RID is
// still named. Catches a RID past the table with nothing to show it, the
// condition not recomputed at the mint, the mark not read from the store,
// and the mark lowered by a delete.
func TestCollisionConditionPastTable(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	if c, raised := e.idSourceCondition(); raised {
		t.Fatalf("id_source_collision before any mint: %q, want it cleared", c.Detail)
	}
	e.entry(t, "past", ridPast11, false, nil)
	e.mintRID(t, ridPast11)
	past := "RID " + strconv.Itoa(ridPast11)
	if c, _ := e.idSourceCondition(); !strings.Contains(c.Detail, past) {
		t.Errorf("id_source_collision after the mint of RID %d = %q, want it naming %q", ridPast11, c.Detail, past)
	}

	again := newSSSDWith(t, st, inst, dom789, e.d)
	again.apply(t, sssdSource(nil), entity.IDRange{})
	again.awaitRead(t)
	if c, _ := again.idSourceCondition(); !strings.Contains(c.Detail, past) {
		t.Errorf("id_source_collision at a new server = %q, want it naming %q", c.Detail, past)
	}
	again.apply(t, sssdSource(func(s *pid.IDSource) { s.Helpers = helpersCoverK11 }), entity.IDRange{})
	if c, _ := again.idSourceCondition(); strings.Contains(c.Detail, past) {
		t.Errorf("id_source_collision with helpers %d = %q, want RID %d no longer named", helpersCoverK11, c.Detail, ridPast11)
	}

	st, inst = dirStore(t)
	e = newSSSDOver(t, st, inst, dom515)
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	e.entry(t, "past", ridPast11Of515, false, nil)
	first := e.mintRID(t, ridPast11Of515)
	u, err := st.Principals().User(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ControlPlane().DeleteUser(context.Background(), first, u.Generation); err != nil {
		t.Fatal(err)
	}
	restarted := newSSSDWith(t, st, inst, dom515, e.d)
	restarted.apply(t, sssdSource(nil), entity.IDRange{})
	restarted.awaitRead(t)
	past = "RID " + strconv.Itoa(ridPast11Of515)
	if c, _ := restarted.idSourceCondition(); !strings.Contains(c.Detail, past) {
		t.Errorf("id_source_collision after a delete and a restart = %q, want it naming %q", c.Detail, past)
	}
}

// RFC 18 §4.7 and §9.2: before the directory's domain SID is read the
// condition is raised, saying so, and the apply the read brings clears it;
// a directory whose domain SID SSSD maps no domain of raises it, saying the
// SID is not a domain SID. Catches a node that maps nothing with nothing
// to show it.
func TestCollisionConditionDomainSID(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.fail(t, sim.Rule{Op: "dial", Key: "*", Action: sim.FaultAction{Err: identitytest.ErrHold}})
	dialed := len(e.f.Dials())
	e.apply(t, sssdSource(nil), entity.IDRange{})
	if c, _ := e.idSourceCondition(); !strings.Contains(c.Detail, domainSIDUnknown) {
		t.Errorf("id_source_collision before the domain SID read = %q, want it saying %q", c.Detail, domainSIDUnknown)
	}
	// Advanced only once the held dial is armed, as TestDomainSIDStoredAndRead
	// explains: a dial outliving the read's bound would hold the next read.
	deadline := time.Now().Add(sidWaitBound)
	for len(e.f.Dials()) == dialed {
		if time.Now().After(deadline) {
			t.Fatal("the domain SID read never dialed the directory")
		}
		time.Sleep(time.Millisecond)
	}
	e.clock.Advance(domainSIDBound)
	e.awaitRead(t)
	e.fail(t)
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	if c, raised := e.idSourceCondition(); raised {
		t.Errorf("id_source_collision once the domain SID is read = %q, want it cleared", c.Detail)
	}

	st, inst = dirStore(t)
	bad := newSSSDOver(t, st, inst, notADomainSID)
	bad.apply(t, sssdSource(nil), entity.IDRange{})
	bad.awaitRead(t)
	want := notADomainSID + " is not a domain SID"
	if c, _ := bad.idSourceCondition(); !strings.Contains(c.Detail, want) {
		t.Errorf("id_source_collision with the directory's domain SID %s = %q, want it saying %q", notADomainSID, c.Detail, want)
	}

	// A SID that does not decode is not tried again, so the condition names
	// it as such rather than as a read yet to come.
	st, inst = dirStore(t)
	garbled := newSSSDWith(t, st, inst, dom789, identitytest.NewDirectoryIn("DC=corp,DC=example", undecodableSID))
	garbled.apply(t, sssdSource(nil), entity.IDRange{})
	garbled.awaitRead(t)
	want = fmt.Sprintf("%x does not decode", undecodableSID)
	if c, _ := garbled.idSourceCondition(); !strings.Contains(c.Detail, want) {
		t.Errorf("id_source_collision with an undecodable domain SID = %q, want it saying %q", c.Detail, want)
	}

	// A SID read whose store keeps failing is named, with the SID the plan
	// still maps: none on a fresh record, the old domain's once the directory
	// moved to another, so no principal of the new one is mapped unseen.
	fst, finst, f := faultDirStore(t)
	failInstallation(t, f, kvtest.OpSet)
	unstored := newSSSDOver(t, fst, finst, dom789)
	unstored.apply(t, sssdSource(nil), entity.IDRange{})
	unstored.awaitRead(t) // the hook reports the failed store before its retry
	want = dom789 + " is read but not yet stored; the plan maps none"
	if c, _ := unstored.idSourceCondition(); !strings.Contains(c.Detail, want) {
		t.Errorf("id_source_collision with the domain SID's store failing = %q, want it saying %q", c.Detail, want)
	}

	fst, finst, f = faultDirStore(t)
	old := newSSSDOver(t, fst, finst, dom789)
	old.apply(t, sssdSource(nil), entity.IDRange{})
	old.awaitRead(t)
	failInstallation(t, f, kvtest.OpSet)
	moved := newSSSDWith(t, fst, finst, dom515, newSSSDDirectory(t, dom515))
	moved.apply(t, sssdSource(nil), entity.IDRange{})
	moved.awaitRead(t)
	want = dom515 + " is read but not yet stored; the plan maps " + dom789
	if c, _ := moved.idSourceCondition(); !strings.Contains(c.Detail, want) {
		t.Errorf("id_source_collision with the directory moved from %s to %s and its store failing = %q, want it saying %q", dom789, dom515, c.Detail, want)
	}

	// A restarted node whose record holds the domain SID raises nothing
	// while its own read fails: the plan maps the record's SID, as the
	// decision on domainSIDReason says. Catches the condition raised at
	// every restart until the first read.
	st, inst = dirStore(t)
	first := newSSSDOver(t, st, inst, dom789)
	first.apply(t, sssdSource(nil), entity.IDRange{})
	first.awaitRead(t)
	restarted := newSSSDWith(t, st, inst, dom789, first.d)
	restarted.fail(t, sim.Rule{Op: "dial", Key: "*", Action: sim.FaultAction{Err: errDown}})
	restarted.apply(t, sssdSource(nil), entity.IDRange{})
	restarted.awaitRead(t) // the read failed; the record's SID is still mapped
	if c, raised := restarted.idSourceCondition(); raised {
		t.Errorf("id_source_collision at a restart, the record holding %s and the read failing = %q, want it cleared", dom789, c.Detail)
	}
}

// The most helpers Valid accepts, where every listed domain's keys fill the
// default ring, and the most a bounded Detail may take.
const (
	helpersMax     = math.MaxUint32 / idmap.DefaultRangeSize
	detailBytesMax = 16 * 1024
)

// The condition names at most four shared slices per key and four domains
// per slice, counting the rest, so its Detail stays bounded when the ring is
// one cluster shared by every listed domain. Catches a Detail that repeats
// a cluster's whole list for each of the 16 named keys.
func TestCollisionConditionDetailBounded(t *testing.T) {
	e := newSSSD(t, dom81, sssdSource(func(s *pid.IDSource) {
		s.Helpers, s.Domains = helpersMax, []string{dom74, dom81, dom540, dom3912, dom7784, dom6325}
	}), entity.IDRange{})
	c, raised := e.idSourceCondition()
	if !raised {
		t.Fatal("id_source_collision not raised with the ring full, want it")
	}
	if len(c.Detail) > detailBytesMax {
		t.Errorf("id_source_collision detail = %d bytes, want at most %d", len(c.Detail), detailBytesMax)
	}
	// Slice 0 holds five other domains: the first four by SID are named.
	firstFour := sharedWith(0, dom540, dom74, dom3912, dom6325+" and 1 more")
	for _, w := range []string{" more shared slices", firstFour} {
		if !strings.Contains(c.Detail, w) {
			t.Errorf("id_source_collision detail = %.300q..., want it to count the rest with %q", c.Detail, w)
		}
	}
}

// A mint's past-table RIDs are applied only to a State under the domain SID
// the mint judged them under. Here the record takes another domain SID
// between the mint's commit and its raise, the read that would restore it
// held: the RID, of the old domain, is not named as the new one's. Catches
// the raise merging the RIDs into whatever State it finds.
func TestPastRaiseDroppedUnderAnotherDomainSID(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom515)
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	e.entry(t, "past", ridPast11Of515, false, nil)

	held := make(chan struct{})
	t.Cleanup(func() { close(held) }) // before Stop, which waits for the held read
	answered := make(chan struct{})
	var answer sync.Once
	var raise sync.Once
	e.s.OnPastRaise(func() {
		raise.Do(func() {
			e.s.OnDomainSIDAnswer(func() { answer.Do(func() { close(answered) }); <-held })
			if err := st.Minter().SetIDMapDomainSID(context.Background(), dom789); err != nil {
				t.Errorf("SetIDMapDomainSID(%s): %v", dom789, err)
			}
			e.apply(t, sssdSource(nil), entity.IDRange{})
			select {
			case <-answered:
			case <-time.After(sidWaitBound):
				t.Error("the apply under the new domain SID started no read")
			}
		})
	})
	e.mintRID(t, ridPast11Of515)
	past := "RID " + strconv.Itoa(ridPast11Of515)
	if c, _ := e.idSourceCondition(); strings.Contains(c.Detail, past) {
		t.Errorf("id_source_collision after a mint judged under %s, applied under %s = %q, want %q not named", dom515, dom789, c.Detail, past)
	}
}
