package identity_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/identity"
	pid "github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
)

// domainSIDBound is the bound of an apply's domain SID read (RFC 18 §5.1).
const domainSIDBound = 5 * time.Second

// stopWait is how long a test waits to see Stop not return while a domain
// SID read it must join is held.
const stopWait = 100 * time.Millisecond

// domainSIDRetryFirst is the wait after a failed domain SID read before the
// next.
const domainSIDRetryFirst = 2 * time.Second

// retryRead waits for the failed read's wait to be armed, its channel from
// Armed, then advances the clock past it and waits for the next read to end.
func (e *sssdEnv) retryRead(t *testing.T, armed <-chan struct{}) {
	t.Helper()
	select {
	case <-armed:
	case <-time.After(sidWaitBound):
		t.Fatal("no wait after a failed domain SID read was armed")
	}
	e.clock.Advance(domainSIDRetryFirst)
	e.awaitRead(t)
}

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
// read stores nothing; the read tried again on the clock, with no new
// Apply, stores the SID; and with it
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
	retry := e.clock.Armed(domainSIDRetryFirst)
	e.clock.Advance(domainSIDBound)
	e.awaitRead(t)
	if got := e.idMap(t).DomainSID; got != "" {
		t.Errorf("IDMap.DomainSID after a failed read = %q, want none", got)
	}
	e.fail(t)
	e.retryRead(t, retry)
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

// RFC 18 §4.7 with §5.1's bound: a domain SID read that fails is tried
// again on the clock, the wait doubled after each failure, until one stores
// the SID; a formula ID then names its principal with no new Apply. Catches
// a failed first read never tried again, which leaves every number in the
// span anonymous after the domain controller returns.
func TestDomainSIDReadRetried(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.entry(t, "u1107", 1107, false, nil)
	e.fail(t, sim.Rule{Op: "dial", Key: "*", Action: sim.FaultAction{Err: errors.New("the directory is down")}})
	first := e.clock.Armed(domainSIDRetryFirst)
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	second := e.clock.Armed(2 * domainSIDRetryFirst)
	e.retryRead(t, first)
	if got := e.idMap(t).DomainSID; got != "" {
		t.Fatalf("IDMap.DomainSID after two failed reads = %q, want none", got)
	}
	e.fail(t)
	select {
	case <-second:
	case <-time.After(sidWaitBound):
		t.Fatal("no doubled wait after the second failed domain SID read was armed")
	}
	e.clock.Advance(2 * domainSIDRetryFirst)
	e.awaitRead(t)
	if got := e.idMap(t).DomainSID; got != dom789 {
		t.Fatalf("IDMap.DomainSID after the read tried again = %q, want %s", got, dom789)
	}
	want := e.mintRID(t, 1107)
	if got := e.claimUID(t, 1842601107); got != want {
		t.Errorf("a claim of 1842601107 after the read tried again = %v, want RID 1107's %v", got, want)
	}
}

// A domain SID read waiting to be tried again ends when an Apply replaces
// its directory client. Catches a replaced client's read retrying for the
// node's life.
func TestReplacedClientStopsRetrying(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.fail(t, sim.Rule{Op: "dial", Key: "*", Action: sim.FaultAction{Err: errors.New("the directory is down")}})
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	e.fail(t)
	other := e.rec
	other.Address = "ldaps://dc2.corp.example"
	s := identity.DefaultSettings()
	s.IDSource = sssdSource(nil)
	if err := e.s.Apply(identity.State{Settings: s, Directory: &other}); err != nil {
		t.Fatalf("Apply of the replacement directory: %v", err)
	}
	// No clock moves, so the replaced client's read ends only by the
	// replacement: the bounded wait is the assertion.
	e.awaitRead(t) // the replacement's read
	e.awaitRead(t) // the replaced client's, waiting to be tried again
	if got := e.idMap(t).DomainSID; got != dom789 {
		t.Errorf("IDMap.DomainSID after the replacement's read = %q, want %s", got, dom789)
	}
}

// Stop joins a domain SID read waiting to be tried again: it ends the read,
// closing its client, and returns only once the read has, so nothing the
// read does lands after Stop. Catches Stop returning with the read still
// running, free to store into a stopped server.
func TestStopJoinsRetryingRead(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.fail(t, sim.Rule{Op: "dial", Key: "*", Action: sim.FaultAction{Err: errors.New("the directory is down")}})
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	release := make(chan struct{})
	free := sync.OnceFunc(func() { close(release) })
	t.Cleanup(free) // before the env's Stop, which would wait on a held read
	e.hold.Store(&release)
	stopped := make(chan error, 1)
	go func() { stopped <- e.s.Stop(context.Background()) }()
	e.awaitRead(t) // the read's end, Stop having closed its client; held
	// Stop must not return while the read is held, and no clock reaches
	// Stop's wait: the bounded wait is the assertion.
	select {
	case err := <-stopped:
		t.Fatalf("Stop returned %v while its domain SID read still ran", err)
	case <-time.After(stopWait):
	}
	free()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
	case <-time.After(sidWaitBound):
		t.Fatal("Stop never returned once its domain SID read ended")
	}
	if got := e.idMap(t).DomainSID; got != "" {
		t.Errorf("IDMap.DomainSID after Stop = %q, want none", got)
	}
}

// RFC 18 §4.7: a directory whose domain SID is not of the form SSSD maps
// gives no formula ID to any principal. Its users are minted with an
// allocated ID, counted remapped, a number in the span names no one, even
// the holder of a formula ID the IDMap record's domain gives, and the read
// is not tried again; the read clears the IDMap record, as any change of the
// domain SID does. Catches the mint refused, a stored domain's formula ID
// still naming its holder, and an older domain's record kept for a restart.
func TestNotDomainSIDAllocates(t *testing.T) {
	const domNot = "S-1-5-21-123-456"
	st, inst := dirStore(t)
	prev := newSSSDOver(t, st, inst, dom789)
	prev.apply(t, sssdSource(nil), entity.IDRange{})
	prev.awaitRead(t)
	prev.entry(t, "u1107", 1107, false, nil)
	prev.entry(t, "past", 2200000, false, nil)
	held := prev.mintRID(t, 1107)
	prev.mintRID(t, 2200000)
	if got := prev.idMap(t); got.DomainSID != dom789 || len(got.PastTable) == 0 {
		t.Fatalf("IDMap before the directory changed = %+v, want %s with a past table", got, dom789)
	}

	e := newSSSDOver(t, st, inst, domNot)
	e.entry(t, "n1107", 1107, false, nil)
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	if got := e.idMap(t); got.DomainSID != "" || len(got.PastTable) != 0 {
		t.Errorf("IDMap after a read of a SID that is not a domain SID = %+v, want it cleared", got)
	}
	// A read that would be tried again reports with its slot held, before it
	// arms its wait; one given up reports with the slot free.
	if e.s.DomainSIDReading() {
		t.Error("the domain SID read's slot after a read of a SID that is not a domain SID: held, a wait to try it again; want it given up")
	}
	if got := e.claimUID(t, 1842601107); got != entity.AnonymousPrincipal {
		t.Errorf("a claim of 1842601107, %v's formula ID, under a directory SID that is not a domain SID = %v, want anonymous", held, got)
	}
	p := e.mintRID(t, 1107)
	rng := identity.DefaultSettings().IDRange
	if got := e.stored(t, p, entity.SchemeUID); got < rng.Lo || got > rng.Hi {
		t.Errorf("a user of a directory SID that is not a domain SID: uid %d, want one from the id_range [%d, %d]", got, rng.Lo, rng.Hi)
	}
	for _, kind := range []string{"user", "group"} {
		if got := e.remapped(t, kind); got != 1 {
			t.Errorf("identity_mints_remapped_total{kind=%s} after the mint of a user and Domain Users = %v, want 1", kind, got)
		}
	}
	e.reasons(t, "the mint of a user and Domain Users under a directory SID that is not a domain SID", "not_domain", "not_domain")
}

// An apply made while a failed domain SID read waits to be tried again
// wakes it: the read runs at once, with no clock moved, and stores the SID.
// Catches an apply's read deferred by up to the retry cap.
func TestApplyWakesWaitingRead(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.fail(t, sim.Rule{Op: "dial", Key: "*", Action: sim.FaultAction{Err: errors.New("the directory is down")}})
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	e.fail(t)
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	if got := e.idMap(t).DomainSID; got != dom789 {
		t.Errorf("IDMap.DomainSID after an apply woke the waiting read = %q, want %s", got, dom789)
	}
}

// A failed domain SID read is not tried again once the source leaves sssd
// over the same directory client, which no apply closes. Catches a read
// dialing a down directory for the node's life under attributes.
func TestReadStopsWhenSourceLeavesSSSD(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.fail(t, sim.Rule{Op: "dial", Key: "*", Action: sim.FaultAction{Err: errors.New("the directory is down")}})
	retry := e.clock.Armed(domainSIDRetryFirst)
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t)
	e.apply(t, pid.DefaultIDSource(), entity.IDRange{})
	dialed := len(e.f.Dials())
	e.retryRead(t, retry)
	if got := len(e.f.Dials()) - dialed; got != 0 {
		t.Errorf("dials after the source left sssd = %d, want 0", got)
	}
}

// stepPause pauses a domain SID read the first time it reaches step at,
// closing reached; it goes on once release is closed.
func stepPause(e *sssdEnv, at string) (reached, release chan struct{}) {
	reached, release = make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.s.OnDomainSIDStep(func(step string) {
		if step == at {
			once.Do(func() { close(reached); <-release })
		}
	})
	return reached, release
}

// await waits for ch to close, failing the test as what did not happen.
func await(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(sidWaitBound):
		t.Fatal(what)
	}
}

// awaitStored polls the IDMap record until it holds want, failing the test
// with why once the backstop passes.
func (e *sssdEnv) awaitStored(t *testing.T, want, why string) {
	t.Helper()
	deadline := time.Now().Add(sidWaitBound)
	for {
		got := e.idMap(t).DomainSID
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("IDMap.DomainSID = %q, want %s: %s", got, want, why)
		}
		time.Sleep(time.Millisecond)
	}
}

// A read that finds another read holding the slot when it takes a wake puts
// the wake back for that read. Here read A gives up as the source leaves
// sssd and frees the slot; read B starts at the apply that brings sssd back,
// fails, and is held before its wait; a third apply's wake is queued; A
// takes it and finds the slot B's. Catches A dropping the wake, which leaves
// B waiting out its backoff with the directory back.
func TestWakePutBackWhenAnotherReadHoldsTheSlot(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	e.fail(t, sim.Rule{Op: "dial", Key: "*", Action: sim.FaultAction{Err: errors.New("the directory is down")}})
	freed, releaseA := stepPause(e, "freed")
	retry := e.clock.Armed(domainSIDRetryFirst)
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t) // A failed, about to wait

	e.apply(t, pid.DefaultIDSource(), entity.IDRange{})
	await(t, retry, "read A armed no wait after its failed read")
	e.clock.Advance(domainSIDRetryFirst)
	await(t, freed, "read A never freed its slot once the source left sssd")

	hold := make(chan struct{})
	e.hold.Store(&hold)
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t) // B failed, held before its wait
	e.fail(t)
	e.apply(t, sssdSource(nil), entity.IDRange{}) // the wake, queued
	close(releaseA)
	e.awaitRead(t) // A ended, after taking the wake
	close(hold)
	e.awaitStored(t, dom789, "read B never read again once the apply's wake was taken by read A, with no clock moved")
}

// A read that gives up as the source leaves sssd keeps the wake of an apply
// that brought it back during the read: the read runs again for it. Catches
// the read draining that wake, which leaves sssd back with no read at all.
func TestReadKeepsTheWakeOfAnApplyBackToSSSD(t *testing.T) {
	st, inst := dirStore(t)
	e := newSSSDOver(t, st, inst, dom789)
	answered, releaseAnswer := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.s.OnDomainSIDAnswer(func() { once.Do(func() { close(answered); <-releaseAnswer }) })
	refreshed, releaseRefresh := stepPause(e, "refreshed")
	e.apply(t, sssdSource(nil), entity.IDRange{})
	await(t, answered, "the domain SID read was never answered")

	e.apply(t, pid.DefaultIDSource(), entity.IDRange{})
	close(releaseAnswer) // its store finds the source left sssd
	await(t, refreshed, "the domain SID read never ended once the source left sssd")
	e.apply(t, sssdSource(nil), entity.IDRange{}) // the wake, queued
	close(releaseRefresh)
	e.awaitStored(t, dom789, "the apply back to sssd woke no read")
}

// RFC 18 §4.7: a directory whose domain SID is not a domain SID gives no
// formula ID, even while the IDMap record still holds the previous domain,
// its clearing write failing: a number in the span names no one. Catches a
// claim judged on the record's plan alone.
func TestNotDomainSIDNamesNoOneBeforeTheRecordClears(t *testing.T) {
	const domNot = "S-1-5-21-123-456"
	st, inst, f := faultDirStore(t)
	prev := newSSSDOver(t, st, inst, dom789)
	prev.apply(t, sssdSource(nil), entity.IDRange{})
	prev.awaitRead(t)
	guid := [][]byte{[]byte("u1107-entry-guid")} // sixteen bytes, the same entry in both directories
	prev.entry(t, "u1107", 1107, false, map[string][][]byte{"objectGUID": guid})
	held := prev.mintRID(t, 1107)

	failInstallation(t, f, kvtest.OpSet)
	e := newSSSDOver(t, st, inst, domNot)
	// The held principal's entry is in the new directory too, so a claim the
	// stale plan names finds it rather than failing at its lookup.
	e.d.AddUser(t, "u1107", map[string][][]byte{"objectSid": {binSID(t, dom789+"-1107")}, "objectGUID": guid})
	e.apply(t, sssdSource(nil), entity.IDRange{})
	e.awaitRead(t) // read, its clearing write failed
	if got := e.idMap(t).DomainSID; got != dom789 {
		t.Fatalf("IDMap.DomainSID with its clearing write failing = %q, want %s still", got, dom789)
	}
	if got := e.claimUID(t, 1842601107); got != entity.AnonymousPrincipal {
		t.Errorf("a claim of 1842601107, %v's formula ID, under a directory SID that is not a domain SID, the record not yet cleared = %v, want anonymous", held, got)
	}
}
