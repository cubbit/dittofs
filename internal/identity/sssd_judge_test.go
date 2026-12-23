package identity_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/internal/identity/directory"
	pid "github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// installationKey is the installation record's key as a store fault names it.
const installationKey = "IN"

// faultDirStore is dirStore read through a fault wrapper the test sets.
func faultDirStore(t *testing.T) (*metadata.Store, uuid.UUID, *kvtest.FaultKV) {
	t.Helper()
	ctx := context.Background()
	db, err := badgerkv.Open(badgerkv.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	inst := uuid.New()
	if err := metadata.Init(ctx, db, inst); err != nil {
		t.Fatal(err)
	}
	f := kvtest.NewFaultKV(db)
	st, err := metadata.Open(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	return st, inst, f
}

// failInstallation fails every op on the installation record from now on.
func failInstallation(t *testing.T, f *kvtest.FaultKV, op string) {
	t.Helper()
	s, err := sim.NewSchedule(1, sim.NewTestClock(time.Unix(0, 0)),
		sim.Rule{Op: op, Key: installationKey, Action: sim.FaultAction{Err: errors.New("injected store fault")}})
	if err != nil {
		t.Fatal(err)
	}
	f.SetFault(s)
}

// RFC 18 §4.7's "Collisions", against the record: a mint judges its numbers
// against the IDMap record the store holds, not the State's copy. A
// past-table key another node's mint recorded, which this server's State has
// not applied, gives a RID whose key shares its slice an allocated uid; so
// does one an earlier entry of the same batch records; and a domain SID the
// record took between a mint's plan and its commit sends the mint round
// again under it. Catches a mint judged against a stale plan, a batch whose
// later entries miss its earlier entries' keys, and a commit of a batch the
// record no longer gives.
func TestMintJudgedAgainstTheStoredRecord(t *testing.T) {
	t.Run("another node's past-table key", func(t *testing.T) {
		e := newSSSD(t, dom515, sssdSource(nil), entity.IDRange{})
		e.entry(t, "near", 1000042, false, nil)
		if err := e.st.Minter().Create(context.Background(), entity.MintBatch{PastTable: map[uint32]uint32{11: 2200042}}); err != nil {
			t.Fatal(err)
		}
		e.logs.take()
		if got := e.stored(t, e.mintRID(t, 1000042), entity.SchemeUID); !allocated(got) {
			t.Errorf("RID 1000042, its key on a stored past-table key's slice, minted with uid %d, want one from the id_range", got)
		}
		e.reasons(t, "RID 1000042", "collision")
	})

	t.Run("one batch", func(t *testing.T) {
		e := newSSSD(t, dom515, sssdSource(nil), entity.IDRange{})
		dn := e.entry(t, "past", 2200042, false, nil)
		e.entry(t, "near", 1000042, true, map[string][][]byte{"member": {[]byte(dn)}})
		e.logs.take()
		e.mintRID(t, 2200042)
		g, err := e.find(t, e.sidOfRID(t, 1000042), false)
		if err != nil {
			t.Fatalf("group RID 1000042 after its member's mint: %v, want minted with the closure", err)
		}
		if got := e.stored(t, g, entity.SchemeGID); !allocated(got) {
			t.Errorf("group RID 1000042, minted in the batch that recorded k 11, holds gid %d, want one from the id_range", got)
		}
		e.reasons(t, "RID 2200042 with group RID 1000042", "past_table", "collision")
	})

	t.Run("one batch, the past key last", func(t *testing.T) {
		e := newSSSD(t, dom515, sssdSource(nil), entity.IDRange{})
		dn := e.entry(t, "near", 1000042, false, nil)
		e.entry(t, "past", 2200042, true, map[string][][]byte{"member": {[]byte(dn)}})
		e.logs.take()
		if got := e.stored(t, e.mintRID(t, 1000042), entity.SchemeUID); !allocated(got) {
			t.Errorf("user RID 1000042, minted in the batch whose group RID 2200042 recorded k 11, holds uid %d, want one from the id_range", got)
		}
		e.reasons(t, "RID 1000042 with group RID 2200042", "collision", "past_table")
	})

	t.Run("a domain SID stored before the commit", func(t *testing.T) {
		e := newSSSD(t, dom789, sssdSource(nil), entity.IDRange{})
		e.entry(t, "u1107", 1107, false, nil)
		var once sync.Once
		var stored error
		e.s.OnCreate(func(entity.MintBatch) {
			once.Do(func() { stored = e.st.Minter().SetIDMapDomainSID(context.Background(), dom2153) })
		})
		p := e.mintRID(t, 1107)
		if stored != nil {
			t.Fatalf("store %s before the commit: %v", dom2153, stored)
		}
		if got := e.stored(t, p, entity.SchemeUID); !allocated(got) {
			t.Errorf("RID 1107 of %s, its commit after the record took %s, minted with uid %d, want one from the id_range", dom789, dom2153, got)
		}
	})
}

// RFC 18 §4.7's "Under sssd, the apply reads the directory's domain SID at
// once", its mint half: a mint whose State's plan does not hold the domain
// yet, its apply's read having failed, stores the SID it read itself and
// mints the formula ID; and when that store fails it is refused
// ErrUnavailable and mints nothing. Catches a mint allocating, for good, a
// number the formula gives.
func TestMintStoresTheDomainSIDFirst(t *testing.T) {
	down := sim.Rule{Op: "dial", Key: "*", Count: 1, Action: sim.FaultAction{Err: errors.New("the directory is down")}}
	st, inst, f := faultDirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.entry(t, "u1107", 1107, false, nil)
	e.entry(t, "u1108", 1108, false, nil)
	e.fail(t, down)
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	if got := e.idMap(t).DomainSID; got != "" {
		t.Fatalf("IDMap.DomainSID after a failed read = %q, want none", got)
	}
	e.fail(t)

	failInstallation(t, f, kvtest.OpSet)
	if p, err := e.find(t, e.sidOfRID(t, 1108), true); !errors.Is(err, vfserr.ErrUnavailable) {
		t.Errorf("a mint of RID 1108 with the domain SID's store failing: %v, %v; want ErrUnavailable", p, err)
	}
	f.SetFault(nil)
	if p, err := e.find(t, e.sidOfRID(t, 1108), false); !errors.Is(err, vfserr.ErrUnknownPrincipal) {
		t.Errorf("RID 1108 after its refused mint: %v, %v; want ErrUnknownPrincipal, nothing minted", p, err)
	}

	if got := e.stored(t, e.mintRID(t, 1107), entity.SchemeUID); got != 1842601107 {
		t.Errorf("RID 1107 minted before the State held the domain: uid %d, want 1842601107", got)
	}
	if got := e.idMap(t).DomainSID; got != dom789 {
		t.Errorf("IDMap.DomainSID after the mint = %q, want %s", got, dom789)
	}
}

// An Apply whose read of the IDMap record fails keeps the applied State's
// record, so the plan still maps the directory's domain. Catches a failed
// read dropping the domain and every formula ID with it.
func TestIDMapKeptWhenItsReadFails(t *testing.T) {
	st, inst, f := faultDirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	e.entry(t, "u1107", 1107, false, nil)
	p := e.mintRID(t, 1107)
	failInstallation(t, f, kvtest.OpGet)
	e.apply(t, sssdSource(func(s *pid.IDSource) { s.Helpers = 9 }), entity.IDRange{})
	f.SetFault(nil)
	if got, err := e.find(t, pid.Spelling{Scheme: pid.SchemeUID, Num: 1842601107}, false); err != nil || got != p {
		t.Errorf("uid 1842601107 after an Apply whose IDMap read failed: %v, %v; want RID 1107's %v", got, err, p)
	}
}

// A domain SID read whose directory client an Apply replaced while it ran
// stores nothing: the new client's directory may be another domain's.
// Catches a stale read overwriting the record and clearing its past table.
func TestReplacedClientStoresNoSID(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	other := e.rec
	other.Address = "ldaps://dc2.corp.example"
	e.fail(t, sim.Rule{Op: "dial", Key: other.Address, Action: sim.FaultAction{Err: errors.New("dc2 is down")}})
	applied := make(chan error, 1)
	var once sync.Once
	e.s.OnDomainSIDAnswer(func() {
		once.Do(func() {
			s := identity.DefaultSettings()
			s.IDSource = sssdSource(nil)
			applied <- e.s.Apply(identity.State{Settings: s, Directory: &other})
		})
	})
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t) // the replacement's read, failed at its dial
	e.awaitRead(t) // the replaced client's
	if err := <-applied; err != nil {
		t.Fatalf("Apply of the replacement directory: %v", err)
	}
	if got := e.idMap(t).DomainSID; got != "" {
		t.Errorf("IDMap.DomainSID after a replaced client's read = %q, want none", got)
	}
}

// The groups a resolution's directory step mints under sssd are minted only
// once the domain SID its closure was read under is stored: with the
// installation's store write failing the resolution is refused and no group
// is minted, and once it succeeds a group of the closure gets its formula
// gid. Catches a step's group allocated, for good, a number the formula
// gives, because the apply's read had not stored the SID.
func TestDirStepStoresTheDomainSIDFirst(t *testing.T) {
	st, inst, f := faultDirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	dn := e.entry(t, "u1107", 1107, false, nil)
	u := e.mintRID(t, 1107) // under attributes
	e.entry(t, "g1124", 1124, true, map[string][][]byte{"member": {[]byte(dn)}})

	again := newSSSDWith(t, st, inst, dom789, e.d)
	failInstallation(t, f, kvtest.OpSet)
	again.apply(t, sssdSource(nil), entity.IDRange{})
	again.awaitRead(t)
	if _, err := again.resolveAs(u, fileShare()); !errors.Is(err, vfserr.ErrUnavailable) {
		t.Errorf("a resolution minting group RID 1124 with the domain SID's store failing: %v, want ErrUnavailable", err)
	}
	f.SetFault(nil)
	if p, err := again.find(t, again.sidOfRID(t, 1124), false); !errors.Is(err, vfserr.ErrUnknownPrincipal) {
		t.Errorf("group RID 1124 after the refused resolution: %v, %v; want ErrUnknownPrincipal, nothing minted", p, err)
	}
	if _, err := again.resolveAs(u, fileShare()); err != nil {
		t.Fatalf("a resolution minting group RID 1124: %v", err)
	}
	g, err := again.find(t, again.sidOfRID(t, 1124), false)
	if err != nil {
		t.Fatalf("group RID 1124 after the resolution: %v, want minted", err)
	}
	if got := again.stored(t, g, entity.SchemeGID); got != 1842601124 {
		t.Errorf("group RID 1124 minted by a resolution with no stored domain SID: gid %d, want 1842601124", got)
	}
}

// Apply refuses, keeping the last applied State, a State under sssd that
// breaks one of id_source's rules across keys, as rows stored before the
// rule existed can: an id_range overlapping the span, no directory record,
// or a record of schema rfc2307. No formula ID is resolved under it.
// Catches the rules run at the write alone.
func TestApplyRefusesAnSSSDStateBreakingARule(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(*identity.State)
	}{
		{"id_range overlapping the span", func(st *identity.State) { st.Settings.IDRange = entity.IDRange{Lo: 1_000_000, Hi: 1_999_999} }},
		{"no directory record", func(st *identity.State) { st.Directory = nil }},
		{"schema rfc2307", func(st *identity.State) {
			d := *st.Directory
			d.Schema = directory.SchemaRFC2307
			st.Directory = &d
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, inst := dirStore(t)
			e := newSSSDOver(t, st, inst, dom789)
			e.entry(t, "u1107", 1107, false, nil)
			before := e.s.Current()
			s := identity.DefaultSettings()
			s.IDSource = sssdSource(nil)
			rec := e.rec
			next := identity.State{Settings: s, Directory: &rec}
			c.set(&next)
			if err := e.s.Apply(next); !errors.Is(err, identity.ErrIDSourceRule) {
				t.Fatalf("%s: Apply = %v, want ErrIDSourceRule", c.name, err)
			}
			if got := e.s.Current(); got != before {
				t.Errorf("%s: serial after the refused Apply = %d, want %d kept", c.name, got, before)
			}
			if got, err := e.find(t, pid.Spelling{Scheme: pid.SchemeUID, Num: 1842601107}, false); !errors.Is(err, vfserr.ErrUnknownPrincipal) {
				t.Errorf("%s: uid 1842601107 after the refused Apply: %v, %v; want ErrUnknownPrincipal, attributes kept", c.name, got, err)
			}
		})
	}
}
