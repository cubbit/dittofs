package identity_test

import (
	"errors"
	"testing"
	"time"

	pid "github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/sim"
)

// domainSIDBound is the bound of an apply's domain SID read (RFC 18 §5.1).
const domainSIDBound = 5 * time.Second

// claimUID resolves a claimed caller of uid n with gid 65534.
func (e *dirPrincipals) claimUID(t *testing.T, n uint32) entity.Principal {
	t.Helper()
	c, err := e.resolveClaim(claimFrom(hostA, n, 65534))
	if err != nil {
		t.Fatalf("claim of uid %d: %v", n, err)
	}
	return c.Mapped
}

// RFC 18 §10's "slice collisions and pins", its domain SID half: under sssd
// Apply returns while the directory holds its domain SID read, and a second
// Apply is not held by it. Before any read a claimed number inside the span
// names no one and asks nothing, and one outside it is unaffected. A failed
// read stores nothing; the first that returns stores the SID; and with it
// stored and the directory down, a new server on the same store maps a
// formula ID to its principal. A read of another SID, a re-join's,
// replaces it and clears the past table. Catches the read under Apply's
// lock, a guessed domain, a stored SID dropped while the directory is down,
// and a past table kept across domains.
func TestDomainSIDStoredAndRead(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.entry(t, "u1107", 1107, false, nil)
	e.entry(t, "u1108", 1108, false, nil)
	e.entry(t, "past", 2200000, false, nil)
	local := e.localUser(t, "local", 2000300000)
	e.fail(t, sim.Rule{Op: "dial", Key: "*", Action: sim.FaultAction{Err: identitytest.ErrHold}})
	dialed := len(e.f.Dials())
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.apply(t, sssdSource(func(s *pid.IDSource) { s.Helpers = 9 }), entity.IDRange{})

	sent := len(e.f.Queries())
	if got := e.claimUID(t, 1842601107); got != entity.AnonymousPrincipal {
		t.Errorf("a claim of 1842601107 before the domain SID is read = %v, want anonymous", got)
	}
	if got := len(e.f.Queries()) - sent; got != 0 {
		t.Errorf("a claim of 1842601107 before the domain SID is read sent %d queries, want 0", got)
	}
	if got := e.claimUID(t, 2000300000); got != local.Principal {
		t.Errorf("a claim of a local user's 2000300000 before the domain SID is read = %v, want %v", got, local.Principal)
	}

	// The held dial is armed on the client's 5-second query timeout after
	// the read's own bound of the same length, so the test waits for the
	// dial itself: advanced past the read's bound alone, the dial would
	// outlive it and hold the client's one connect for the next read.
	deadline := time.Now().Add(sidWaitBound)
	for len(e.f.Dials()) == dialed {
		if time.Now().After(deadline) {
			t.Fatal("the domain SID read never dialed the directory")
		}
		time.Sleep(time.Millisecond)
	}
	e.clock.Advance(domainSIDBound)
	e.awaitRead(t)
	if got := e.idMap(t).DomainSID; got != "" {
		t.Errorf("IDMap.DomainSID after a failed read = %q, want none", got)
	}
	e.fail(t)
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	if got := e.idMap(t).DomainSID; got != dom789 {
		t.Fatalf("IDMap.DomainSID after a read = %q, want %s", got, dom789)
	}
	p1108 := e.mintRID(t, 1108)
	e.mintRID(t, 2200000)

	down := newSSSDWith(t, st, inst, dom789, e.d)
	down.fail(t, sim.Rule{Op: "dial", Key: "*", Action: sim.FaultAction{Err: errors.New("the directory is down")}})
	down.apply(t, sssdSource(nil), entity.IDRange{})
	down.awaitRead(t)
	// Find maps the number by the rule a claim does; a claim's resolution
	// then asks the down directory for the user's groups, which this new
	// server holds no answer for.
	if got, err := down.find(t, pid.Spelling{Scheme: pid.SchemeUID, Num: 1842601108}, false); err != nil || got != p1108 {
		t.Errorf("a new server, the directory down: uid 1842601108 names %v, %v; want RID 1108's %v", got, err, p1108)
	}
	if got := down.idMap(t); got.DomainSID != dom789 || got.PastTable[11] != 2200000 {
		t.Errorf("IDMap after a failed read at a new server = %+v, want %s with {11: 2200000}", got, dom789)
	}

	other := newSSSDOver(t, st, inst, dom2153)
	other.apply(t, sssdSource(nil), entity.IDRange{})
	other.awaitRead(t)
	if got := other.idMap(t); got.DomainSID != dom2153 || len(got.PastTable) != 0 {
		t.Errorf("IDMap after a read of another domain SID = %+v, want %s and no past table", got, dom2153)
	}
}

// RFC 18 §7.2: a change of the ID source makes a new State, so a caller
// resolved under attributes is not served under sssd, and an Apply of the
// same settings keeps the serial. Catches the source left out of the State.
func TestIDSourceChangeIsANewState(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.localUser(t, "alice", 5000)
	c, err := e.resolveClaim(claimFrom(hostA, 5000, 65534))
	if err != nil {
		t.Fatal(err)
	}
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	after := e.s.Current()
	if after <= c.Built {
		t.Errorf("serial after a switch to sssd = %d, want above the caller's Built %d", after, c.Built)
	}
	e.apply(t, sssdSource(nil), entity.IDRange{})
	if got := e.s.Current(); got != after {
		t.Errorf("serial after an Apply of the same settings = %d, want %d", got, after)
	}
}
