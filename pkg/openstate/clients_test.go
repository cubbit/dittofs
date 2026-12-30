package openstate

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/vfs/caps"
)

var addr = netip.MustParseAddr("192.0.2.1")

func nfs(name string, boot byte, owner entity.Principal) Client {
	return Client{ClientRecord: entity.ClientRecord{
		Protocol: entity.ProtocolNFSv4, Name: []byte(name), Boot: [8]byte{boot}, Owner: owner, Protect: !owner.IsZero(), Recovery: entity.RecoverStatus,
	}, Proved: !owner.IsZero()}
}

// holdOpen opens a file for client id, running as p, so the client holds
// state.
func (f *fixture) holdOpen(t *testing.T, id entity.ClientID, p entity.Principal) {
	t.Helper()
	f.mustOpen(t, Caller{Client: id, Principal: p, Caps: caps.NFSv4Caps}, in(1), OpenRequest{Access: rd})
}

// A name whose record is protected, and whose client holds state, is refused
// to its own principal when that caller does not prove the credential,
// whatever the boot: nothing is proposed, and the record stays. The same
// caller proving it is answered.
func TestProtectedNameRefusesUnprovedOwner(t *testing.T) {
	f := newFixture(t)
	alice := entity.NewUser()
	c := nfs("a", 1, alice)
	id := f.connect(t, c)
	f.holdOpen(t, id, alice)

	for _, boot := range []byte{1, 2} {
		u := nfs("a", boot, alice)
		u.Proved = false

		if _, err := f.Propose(ctx, u, addr); !errors.Is(err, ErrClientInUse) {
			t.Fatalf("boot %d unproved: %v, want ErrClientInUse", boot, err)
		}
	}

	if rec, err := f.Record(ctx, id); err != nil || rec.Boot != c.Boot {
		t.Fatalf("after the refusals: %+v, %v; want the record kept", rec.ClientRecord, err)
	}

	if _, err := f.Propose(ctx, nfs("a", 2, alice), addr); err != nil {
		t.Fatalf("proved: %v, want a proposal", err)
	}
}

// connect proposes c and confirms the proposal, failing the test on an error.
func (f *fixture) connect(t *testing.T, c Client) entity.ClientID {
	t.Helper()
	p, err := f.Propose(ctx, c, addr)
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	id, _, err := f.Connect(ctx, c, &p)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if id != p.Client {
		t.Fatalf("Connect answered %d, the proposal %d", id, p.Client)
	}
	return id
}

// An unproved caller's proposal that lands after the owner connected the
// protected record, as when both proposed before either connected, does not
// replace it while its client holds state: the confirm is ErrClientInUse and
// the record stays.
func TestProtectedRecordRefusesLateUnprovedConfirm(t *testing.T) {
	f := newFixture(t)
	alice := entity.NewUser()
	u := nfs("a", 2, alice)
	u.Proved = false

	pu, err := f.Propose(ctx, u, addr)
	if err != nil {
		t.Fatalf("unproved Propose on a free name: %v", err)
	}

	m := nfs("a", 1, alice)
	id := f.connect(t, m)
	f.holdOpen(t, id, alice)

	// the proposal of u was overwritten by m's; put it back as a write that
	// raced m's Connect would have left it
	key := keyOf(u.ClientRecord)

	f.cmu.Lock()
	f.pending[key] = pending{
		Pending: Pending{ID: pu.Client, Boot: u.Boot, Owner: alice, Confirm: pu.Confirm, Expires: f.d.Clock.Elapsed() + leasePeriod},
		source:  source(addr),
	}
	f.cmu.Unlock()

	if _, _, err := f.Connect(ctx, u, &pu); !errors.Is(err, ErrClientInUse) {
		t.Fatalf("late unproved confirm: %v, want ErrClientInUse", err)
	}

	if rec, err := f.Record(ctx, id); err != nil || rec.Boot != m.Boot || !rec.Protect {
		t.Fatalf("after the refusal: %+v, %v; want the protected record kept", rec.ClientRecord, err)
	}
}

// A Connect with no proposal is refused a protected name as Propose is: an
// unproved caller of the record's own principal, with a new Boot, does not
// reboot it, and the record stays.
func TestProtectedNameRefusesUnprovedDirectConnect(t *testing.T) {
	f := newFixture(t)
	alice := entity.NewUser()
	c := nfs("a", 1, alice)
	id := f.connect(t, c)

	u := nfs("a", 2, alice)
	u.Proved = false
	u.HeldID = id

	if _, _, err := f.Connect(ctx, u, nil); !errors.Is(err, ErrClientInUse) {
		t.Fatalf("unproved Connect with no proposal: %v, want ErrClientInUse", err)
	}

	if rec, err := f.Record(ctx, id); err != nil || rec.Boot != c.Boot || !rec.Protect {
		t.Fatalf("after the refusal: %+v, %v; want the protected record kept", rec.ClientRecord, err)
	}
}

// A proposal keeps what its caller proved: an unproved one made while the name
// was free, confirmed after a protected record holding state took the name,
// is refused.
func TestProposalKeepsWhatItsCallerProved(t *testing.T) {
	f := newFixture(t)
	alice := entity.NewUser()
	u := nfs("a", 2, alice)
	u.Proved = false

	pu, err := f.Propose(ctx, u, addr)
	if err != nil {
		t.Fatalf("Propose on a free name: %v", err)
	}

	m := nfs("a", 1, alice)
	m.ID = 900
	if err := f.d.Clients.Create(ctx, m.ClientRecord); err != nil {
		t.Fatalf("seed the protected record: %v", err)
	}
	if err := f.adopt(ctx, m.ID); err != nil {
		t.Fatalf("adopt the protected record: %v", err)
	}
	f.holdOpen(t, m.ID, alice)

	if _, _, err := f.Connect(ctx, u, &pu); !errors.Is(err, ErrClientInUse) {
		t.Fatalf("confirm of an unproved proposal over a protected record: %v, want ErrClientInUse", err)
	}
}

// A client is found by (protocol, name): the same Boot keeps its ID, after a
// restart too, with its Boot, Owner and Protect kept durably; a confirm
// writes the proposal's Adapter; another principal is refused while the
// client holds state; a new Boot is a reboot to a new ID, which ends the old
// one and releases its state.
func TestClientFoundByName(t *testing.T) {
	f := newFixture(t)
	alice, bob := entity.NewUser(), entity.NewUser()
	c := nfs("host-a", 1, alice)
	id := f.connect(t, c)

	c.Adapter = []byte{1, 2}
	if again := f.connect(t, c); again != id {
		t.Errorf("the same name, Boot and owner: ID %d, want %d", again, id)
	}
	f.holdOpen(t, id, alice)
	if _, err := f.Propose(ctx, nfs("host-a", 1, bob), addr); !errors.Is(err, ErrClientInUse) {
		t.Errorf("a proposal from another principal: %v, want ErrClientInUse", err)
	}

	other := nfs("host-a", 1, bob)

	other.HeldID = id
	if _, _, err := f.Connect(ctx, other, nil); !errors.Is(err, ErrClientInUse) {
		t.Errorf("a connect with no proposal from another principal: %v, want ErrClientInUse", err)
	}
	if rec, err := f.Record(ctx, id); err != nil || rec.Pending != nil {
		t.Errorf("after the refusals: pending %+v, %v; want none", rec.Pending, err)
	}

	g := reopen(t, f.fs, f.clock)
	rec, err := g.Record(ctx, id)
	if err != nil || rec.Boot != c.Boot || rec.Owner != alice || !rec.Protect || !bytes.Equal(rec.Adapter, c.Adapter) {
		t.Fatalf("after a restart: %+v, %v; want Boot, Owner, Protect and the re-confirm's Adapter kept", rec.ClientRecord, err)
	}
	if again := g.connect(t, c); again != id {
		t.Errorf("after a restart: ID %d, want %d", again, id)
	}

	f2 := entity.NewFileID()
	ref := mintIn(t, g.Table, f2, id, 0)
	rebooted := g.connect(t, nfs("host-a", 2, alice))
	if rebooted == id {
		t.Fatalf("a new Boot kept ID %d", id)
	}
	if _, err := g.Record(ctx, id); !errors.Is(err, ErrStaleClient) {
		t.Errorf("the old ID's record after the reboot: %v, want ErrStaleClient", err)
	}
	if _, err := g.Renew(ctx, id); !errors.Is(err, ErrStaleClient) {
		t.Errorf("renewing the old ID after the reboot: %v, want ErrStaleClient", err)
	}
	if _, err := g.resolve(Caller{Client: id}, f2, ref); !errors.Is(err, ErrBadState) {
		t.Errorf("the old ID's state after the reboot: %v, want released", err)
	}
	if n := len(g.sink.endedOf(id)); n != 1 {
		t.Errorf("the reboot raised ClientEnded for the old ID %d times, want once", n)
	}
}

// A name whose client holds no state passes to a caller it refuses, as one
// host's mounts under two security flavors send one name and one verifier:
// the proposal is a new owner's, under a new ID, and its confirm ends the old
// ID and writes the caller's record. A protected record holding none passes
// to another principal, and to its own principal unproved, alike (RFC 8881
// §2.4.3, §18.35.5 case 3; RFC 7530 §9.1.2).
func TestANameHoldingNoStatePassesToItsCaller(t *testing.T) {
	alice, bob := entity.NewUser(), entity.NewUser()
	unproved := nfs("host-a", 1, alice)
	unproved.Protect, unproved.Proved = false, false

	for name, tc := range map[string]struct {
		protect bool
		take    Client
	}{
		"another principal, the same Boot":             {take: nfs("host-a", 1, bob)},
		"another principal, a new Boot":                {take: nfs("host-a", 2, bob)},
		"another principal, a protected record":        {protect: true, take: nfs("host-a", 1, bob)},
		"a protected record's own principal, unproved": {protect: true, take: unproved},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			c := nfs("host-a", 1, alice)
			c.Protect = tc.protect
			old := f.connect(t, c)

			p, err := f.Propose(ctx, tc.take, addr)
			if err != nil {
				t.Fatalf("Propose: %v, want a proposal", err)
			}
			if p.Client == old {
				t.Fatalf("the proposal names the old ID %d, want a new one", old)
			}
			id, _, err := f.Connect(ctx, tc.take, &p)
			if err != nil || id != p.Client {
				t.Fatalf("the confirm answered %d, %v; want %d", id, err, p.Client)
			}
			if _, err := f.Record(ctx, old); !errors.Is(err, ErrStaleClient) {
				t.Errorf("the old ID's record after the confirm: %v, want ErrStaleClient", err)
			}
			if n := len(f.sink.endedOf(old)); n != 1 {
				t.Errorf("the confirm raised ClientEnded for the old ID %d times, want once", n)
			}
			if got, found := f.byName(t, tc.take); !found || got.ID != id || got.Owner != tc.take.Owner {
				t.Errorf("the name holds ID %d of %v (found %v), want ID %d of the caller", got.ID, got.Owner, found, id)
			}
		})
	}
}

// A new owner's proposal over a name whose client holds no state ends the old
// ID at once for a status client, so it is stale before any confirm (RFC 8881
// §18.35.5 case 3). A refusal client's old ID lasts until the new owner's
// confirm (RFC 7530 §16.33.5).
func TestANewOwnersProposalEndsAStatusClientAtOnce(t *testing.T) {
	for _, tc := range []struct {
		kind  entity.RecoveryKind
		ended bool
	}{{entity.RecoverStatus, true}, {entity.RecoverRefusal, false}} {
		t.Run(tc.kind.String(), func(t *testing.T) {
			f := newFixture(t)
			old := f.connect(t, nfsAs("host-a", tc.kind))
			take := nfsAs("host-a", tc.kind) // the same name, another principal

			if _, err := f.Propose(ctx, take, addr); err != nil {
				t.Fatalf("Propose: %v, want a proposal", err)
			}
			_, err := f.Record(ctx, old)
			if gone := errors.Is(err, ErrStaleClient); gone != tc.ended {
				t.Errorf("the old ID's record after the proposal: %v; ended %v, want %v", err, gone, tc.ended)
			}
			if n, want := len(f.sink.endedOf(old)), map[bool]int{true: 1}[tc.ended]; n != want {
				t.Errorf("the proposal raised ClientEnded for the old ID %d times, want %d", n, want)
			}
		})
	}
}

// While the client holding a name holds state and its lease runs, the name
// stays its own: another principal's proposal is ErrClientInUse, and so is
// the confirm of one a refusal client's name was proposed under before the
// state was taken, and the record stays with its state; a status client's
// name proposed while it held nothing has already ended. A session and
// nothing else is state too, as an NFSv4.1 client holds one before it opens
// anything (RFC 8881 §2.4.2, §18.35.5 case 3).
func TestANameHoldingStateStaysInUse(t *testing.T) {
	for name, take := range map[string]func(t *testing.T, f *fixture, a Caller, file FileKey){
		"a session": func(t *testing.T, f *fixture, a Caller, file FileKey) {
			if _, err := f.AddSession(ctx, a.Client, nodeOf(s1), nil, nil); err != nil {
				t.Fatalf("AddSession: %v", err)
			}
		},
		"an open": func(t *testing.T, f *fixture, a Caller, file FileKey) {
			f.mustOpen(t, a, file, OpenRequest{Access: rd})
		},
		"a lock": func(t *testing.T, f *fixture, a Caller, file FileKey) {
			f.mustLock(t, a, file, LockReq{Owner: owner(a, "lo"), Ranges: []LockRange{x(0, 10)}})
		},
	} {
		for _, kind := range []entity.RecoveryKind{entity.RecoverStatus, entity.RecoverRefusal} {
			t.Run(name+"/"+kind.String(), func(t *testing.T) {
				f := newFixture(t)
				c := nfsAs("host-a", kind)
				alice := c.Owner
				a := f.caller(t, c)
				other := nfsAs("host-a", kind) // the same name, another principal

				var early *Proposal
				if kind == entity.RecoverRefusal {
					p, err := f.Propose(ctx, other, addr)
					if err != nil {
						t.Fatalf("a proposal while the client holds nothing: %v, want one", err)
					}
					early = &p
				}
				take(t, f, a, in(1))

				if _, err := f.Propose(ctx, other, addr); !errors.Is(err, ErrClientInUse) {
					t.Errorf("a proposal while the client holds %s: %v, want ErrClientInUse", name, err)
				}
				if early != nil {
					if _, _, err := f.Connect(ctx, other, early); !errors.Is(err, ErrClientInUse) {
						t.Errorf("the confirm of a proposal made before %s was taken: %v, want ErrClientInUse", name, err)
					}
				}
				rec, err := f.Record(ctx, a.Client)
				if err != nil || rec.Owner != alice {
					t.Errorf("the record after the refusals: %+v, %v; want alice's kept", rec.ClientRecord, err)
				}
				held := f.holdsAny(a.Client) || len(rec.Reach.Sessions) > 0
				if ended := f.sink.endedOf(a.Client); !held || len(ended) != 0 {
					t.Errorf("after the refusals the client holds state %v, ended %v; want its state kept", held, ended)
				}
				if got, found, same, err := f.ByName(ctx, other.Protocol, other.Name, other.Owner); err != nil || !found || same || !got.HoldsState {
					t.Errorf("ByName for the other principal: HoldsState %v (found %v, same owner %v, %v), want true", got.HoldsState, found, same, err)
				}
			})
		}
	}
}

// A name whose NFSv4.1 client has ended its sessions and holds nothing else
// passes to another principal, as one host's mount under one flavor follows
// its unmount under another: refused while the session is listed, ByName
// reporting HoldsState, and once the last Disconnect takes the node out of
// Reach.Sessions the proposal is a new owner's and its confirm ends the old
// ID (RFC 8881 §2.4.2, §2.4.3).
func TestANameWhoseSessionsEndedPasses(t *testing.T) {
	f := newFixture(t)
	alice := entity.NewUser()
	old := f.connect(t, nfs("host-a", 1, alice))
	other := nfs("host-a", 1, entity.NewUser())
	rec, err := f.AddSession(ctx, old, nodeOf(s1), nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.Propose(ctx, other, addr); !errors.Is(err, ErrClientInUse) {
		t.Errorf("a proposal while the client holds a session: %v, want ErrClientInUse", err)
	}
	if got, _, _, err := f.ByName(ctx, other.Protocol, other.Name, other.Owner); err != nil || !got.HoldsState {
		t.Errorf("ByName while the client holds a session: HoldsState %v, %v; want true", got.HoldsState, err)
	}

	if _, err := f.Disconnect(ctx, old, s1, SessionEnd{Last: true, Gen: rec.Reach.GenOf(nodeOf(s1))}); err != nil {
		t.Fatal(err)
	}
	if got, _, _, err := f.ByName(ctx, other.Protocol, other.Name, other.Owner); err != nil || got.HoldsState {
		t.Errorf("ByName once the session ended: HoldsState %v, %v; want false", got.HoldsState, err)
	}
	p, err := f.Propose(ctx, other, addr)
	if err != nil || p.Client == old {
		t.Fatalf("a proposal once the session ended: ID %d, %v; want a new ID", p.Client, err)
	}
	if id, _, err := f.Connect(ctx, other, &p); err != nil || id != p.Client {
		t.Fatalf("the confirm answered %d, %v; want %d", id, err, p.Client)
	}
	if _, err := f.Record(ctx, old); !errors.Is(err, ErrStaleClient) {
		t.Errorf("the old ID's record after the confirm: %v, want ErrStaleClient", err)
	}
}

// A client a grace waits on to reclaim keeps its name though the restart
// took its state: another principal's proposal is ErrClientInUse until the
// client completes its reclaim, and the name then passes.
func TestANameOwingAReclaimStaysInUse(t *testing.T) {
	f := newFixture(t)
	a := f.caller(t, nfsAs("a", entity.RecoverStatus))
	f.mustLock(t, a, in(5), LockReq{Owner: owner(a, "lo"), Ranges: []LockRange{x(0, 10)}})
	g := f.restart(t)
	g.renew(t, a)
	other := nfs("a", 1, entity.NewUser())

	if g.holdsAny(a.Client) {
		t.Fatal("the client holds state after the restart, want its lock gone with it")
	}
	if _, err := g.Propose(ctx, other, addr); !errors.Is(err, ErrClientInUse) {
		t.Errorf("a proposal while the client owes a reclaim: %v, want ErrClientInUse", err)
	}
	if err := g.Recovery().ReclaimComplete(ctx, a, []GraceRef{{Shard: 5, Instance: g.shards[5].instance}}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Propose(ctx, other, addr); err != nil {
		t.Errorf("a proposal once the client completed its reclaim: %v, want one", err)
	}
}

// A record without an owner is found by its name alone, whoever names it,
// and a zero owner protects nothing.
func TestOwnerlessRecordIsFoundByName(t *testing.T) {
	f := newFixture(t)
	anon := nfs("host-n", 1, entity.Principal{})
	anon.Protect = true
	id := f.connect(t, anon)
	if rec, err := f.Record(ctx, id); err != nil || rec.Protect {
		t.Fatalf("an ownerless record: Protect %v, %v; want false", rec.Protect, err)
	}
	if again := f.connect(t, nfs("host-n", 1, entity.NewUser())); again != id {
		t.Errorf("the ownerless name from a principal: ID %d, want %d", again, id)
	}
}

// A proposal changes no state until its confirm: a new Boot writes nothing,
// keeps the old ID current with its state, and is held at this node; only its
// own principal, naming its ID and confirm within a lease period, confirms it.
// Another principal's confirm is ErrClientInUse and leaves the proposal.
func TestProposalChangesNothingUntilConfirmed(t *testing.T) {
	f := newFixture(t)
	alice := entity.NewUser()
	id := f.connect(t, nfs("host-a", 1, alice))
	file := entity.NewFileID()
	ref := mintIn(t, f.Table, file, id, 0)

	reboot := nfs("host-a", 2, alice)
	f.fs.Counts.Take()
	p, err := f.Propose(ctx, reboot, addr)
	if err != nil {
		t.Fatal(err)
	}
	if n := f.fs.Counts.Take(); n.Sets+n.Deletes != 0 {
		t.Errorf("a proposal wrote %d keys, want none", n.Sets+n.Deletes)
	}
	rec, err := f.Record(ctx, id)
	if err != nil || rec.Boot != [8]byte{1} || rec.Pending == nil || rec.Pending.Boot != reboot.Boot {
		t.Fatalf("after the proposal: Boot %v, pending %+v, %v; want the old Boot and the new one pending", rec.Boot, rec.Pending, err)
	}
	if _, err := f.Renew(ctx, id); err != nil {
		t.Errorf("the old ID after a proposal: %v", err)
	}
	if _, err := f.resolve(Caller{Client: id}, file, ref); err != nil {
		t.Errorf("the old ID's state after a proposal: %v", err)
	}

	if _, _, err := f.Connect(ctx, nfs("host-a", 2, entity.NewUser()), &p); !errors.Is(err, ErrClientInUse) {
		t.Errorf("confirm from another principal: %v, want ErrClientInUse", err)
	}
	if rec, err := f.Record(ctx, id); err != nil || rec.Pending == nil {
		t.Errorf("after another principal's confirm: pending %+v, %v; want the proposal kept", rec.Pending, err)
	}
	for _, tc := range []struct {
		name string
		c    Client
		p    Proposal
	}{
		{"another client ID", reboot, Proposal{Client: p.Client + 1, Confirm: p.Confirm}},
		{"another confirm", reboot, Proposal{Client: p.Client, Confirm: [8]byte{^p.Confirm[0]}}},
	} {
		if _, _, err := f.Connect(ctx, tc.c, &tc.p); !errors.Is(err, ErrStaleClient) {
			t.Errorf("confirm with %s: %v, want ErrStaleClient", tc.name, err)
		}
	}
	f.clock.advance(leasePeriod)
	if _, _, err := f.Connect(ctx, reboot, &p); !errors.Is(err, ErrStaleClient) {
		t.Errorf("confirm a lease period after the proposal: %v, want ErrStaleClient", err)
	}
}

// A confirm never brings back an ID that ended after its proposal: a
// proposal under the same Boot names the existing ID, and once that client,
// a status one, has expired or been destroyed, the confirm is ErrStaleClient
// and the ID stays ended.
func TestConfirmAfterExpiryIsStale(t *testing.T) {
	for name, end := range map[string]func(t *testing.T, f *fixture, c Client, id entity.ClientID){
		"expired": func(_ *testing.T, f *fixture, _ Client, _ entity.ClientID) {
			f.clock.advance(2 * time.Second) // past the lease, within the proposal's period
			f.sweep(ctx)
		},
		"destroyed": func(t *testing.T, f *fixture, c Client, id entity.ClientID) {
			if err := f.Destroy(ctx, Caller{Client: id, Principal: c.Owner}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			c := nfs("host-a", 1, entity.NewUser())
			id := f.connect(t, c)
			f.clock.advance(leasePeriod - time.Second)
			p, err := f.Propose(ctx, c, addr)
			if err != nil || p.Client != id {
				t.Fatalf("a proposal under the same Boot: %d, %v; want %d", p.Client, err, id)
			}
			end(t, f, c, id)
			if got, _, err := f.Connect(ctx, c, &p); !errors.Is(err, ErrStaleClient) {
				t.Errorf("confirm after the client ended: %d, %v; want ErrStaleClient", got, err)
			}
			if _, err := f.Record(ctx, id); !errors.Is(err, ErrStaleClient) {
				t.Errorf("the ended ID after the confirm: %v, want still ended", err)
			}
		})
	}
}

// A refusal client's lease that ends between its proposal and the confirm does
// not end the client: the confirm keeps its ID (RFC 7530 §16.34.5). Its state
// goes all the same, at the sweep or, with none between, at the confirm:
// another client is granted what it refused (§9.6.3.1), it has no mark left to
// reclaim by, and ClientEnded is raised once, with its shard. Until the
// confirm the lease stays ended, so nothing else renews it, and after it the
// client takes state again.
func TestAConfirmKeepsAClientWhoseLeaseEndedSinceTheProposal(t *testing.T) {
	for name, swept := range map[string]bool{"swept before the confirm": true, "confirmed before a sweep": false} {
		t.Run(name, func(t *testing.T) { confirmsPastItsLease(t, swept) })
	}
}

func confirmsPastItsLease(t *testing.T, swept bool) {
	f0 := newFixture(t)
	f := unstarted(t, f0.fs, f0.clock)
	f.serveWith(f.sink) // no lease timer: this test's own sweep is the only one
	if err := f.Recovery().ServeShard(ctx, f.fs.Share.ID, in(1).Shard, instances.Add(1)); err != nil {
		t.Fatal(err)
	}
	c := nfs("host-a", 1, entity.NewUser())
	c.Recovery = entity.RecoverRefusal
	who, file := f.caller(t, c), in(1)
	id := who.Client
	f.mustOpen(t, who, file, OpenRequest{Access: wr})
	other := f.caller(t, nfs("host-b", 1, entity.NewUser()))
	denies := func(when string) {
		t.Helper()
		if _, err := f.open(other, file, OpenRequest{Access: rd, Deny: wr}); err != nil {
			t.Errorf("another client's deny-write open %s: %v, want granted", when, err)
		}
	}
	f.clock.advance(leasePeriod - time.Second)
	if _, err := f.Renew(ctx, other.Client); err != nil {
		t.Fatal(err)
	}
	p, err := f.Propose(ctx, c, addr)
	if err != nil || p.Client != id {
		t.Fatalf("a proposal under the same Boot: %d, %v; want %d", p.Client, err, id)
	}
	f.clock.advance(2 * time.Second)
	if swept {
		f.sweep(ctx)
		f.sweep(ctx)
		denies("before the confirm")
	}
	if _, err := f.Renew(ctx, id); !errors.Is(err, ErrStaleClient) {
		t.Errorf("renewing the ended lease before the confirm: %v, want ErrStaleClient", err)
	}
	if got, _, err := f.Connect(ctx, c, &p); err != nil || got != id {
		t.Fatalf("the confirm after the lease ended: %d, %v; want %d", got, err, id)
	}
	if rec, err := f.Record(ctx, id); err != nil || len(rec.Shards) != 0 {
		t.Errorf("the record after the confirm: marks %v, %v; want none, to reclaim nothing by", rec.Shards, err)
	}
	if !swept {
		denies("after the confirm")
	}
	f.sweep(ctx)
	if _, err := f.Renew(ctx, id); err != nil {
		t.Errorf("renewing the lease after the confirm: %v", err)
	}
	f.mustOpen(t, who, in(1), OpenRequest{Access: rd})
	if rec, err := f.Record(ctx, id); err != nil || len(rec.Shards) != 1 {
		t.Errorf("the record once it opened a file again: marks %v, %v; want its shard's", rec.Shards, err)
	}
	if e := f.sink.endedOf(id); len(e) != 1 || !slices.Equal(e[0].shards, []ShardID{file.Shard}) {
		t.Errorf("ClientEnded for the client kept: %+v, want once with shard %v", e, file.Shard)
	}
}

// A client whose confirm keeps its ID can let its lease end under that ID again:
// each end raises a ClientEnded of its own, and grants the lock a waiter was held
// back from.
func TestEachLeaseEndUnderAKeptIDIsRaisedAndServesWaiters(t *testing.T) {
	f0 := newFixture(t)
	f := unstarted(t, f0.fs, f0.clock)
	f.serveWith(f.sink) // no lease timer: this test's own sweep is the only one
	f.Table.order = f.order.order
	if err := f.Recovery().ServeShard(ctx, f.fs.Share.ID, in(1).Shard, instances.Add(1)); err != nil {
		t.Fatal(err)
	}
	c := nfs("host-a", 1, entity.NewUser())
	c.Recovery = entity.RecoverRefusal
	who, h, all := f.caller(t, c), f.host(t, "h", 1), x(0, 10)
	for end := 1; end <= 2; end++ {
		file := in(1)
		f.mustOpen(t, who, file, OpenRequest{Access: wr})
		f.mustLock(t, who, file, LockReq{Owner: owner(who, "a"), Ranges: []LockRange{all}})
		if res := f.mustLock(t, h, file, LockReq{Owner: owner(h, "h"), Ranges: []LockRange{all}, Wait: WaitCallback}); !res.Waiting {
			t.Fatalf("the lock behind the client's, before end %d: %+v, want Waiting", end, res)
		}
		f.clock.advance(leasePeriod - time.Second)
		p, err := f.Propose(ctx, c, addr)
		if err != nil || p.Client != who.Client {
			t.Fatalf("proposal %d: %d, %v; want the client's ID %d", end, p.Client, err, who.Client)
		}
		f.clock.advance(2 * time.Second)
		f.sweep(ctx)
		f.timer.Wait() // the sweep serves waiters on a goroutine of its own
		if got := granted(t, f.sink.takeWaits()); !slices.Equal(got, []string{"h"}) {
			t.Errorf("waiters granted at end %d: %v, want h", end, got)
		}
		if e := f.sink.endedOf(who.Client); len(e) != end {
			t.Errorf("ClientEnded raised %d times after %d lease ends, want one for each", len(e), end)
		}
		if got, _, err := f.Connect(ctx, c, &p); err != nil || got != who.Client {
			t.Fatalf("confirm %d: %d, %v; want %d", end, got, err, who.Client)
		}
	}
}

// A refusal client's confirm that keeps its ID leaves the lease it has: the client
// is stale once that ends. A confirm after the lease ended, one of a new instance
// and one on a node that holds no lease for the client each start a full one, as
// does any confirm of a status client.
func TestAConfirmThatKeepsTheIDRenewsNoLease(t *testing.T) {
	const left = 10 * time.Second
	for _, tc := range []struct {
		name   string
		kind   entity.RecoveryKind
		boot   byte
		before func(f *fixture, id entity.ClientID) // between the proposal and the confirm
		full   bool
	}{
		{"while the lease runs", entity.RecoverRefusal, 1, func(*fixture, entity.ClientID) {}, false},
		{"after it ended", entity.RecoverRefusal, 1, func(f *fixture, _ entity.ClientID) { f.clock.advance(left) }, true},
		{"of a new instance", entity.RecoverRefusal, 2, func(*fixture, entity.ClientID) {}, true},
		{"with no lease on the node", entity.RecoverRefusal, 1, func(f *fixture, id entity.ClientID) { delete(f.leases, id) }, true},
		{"of a status client", entity.RecoverStatus, 1, func(*fixture, entity.ClientID) {}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f0 := newFixture(t)
			f := unstarted(t, f0.fs, f0.clock) // no lease timer to end the client first
			f.serveWith(f.sink)
			c := nfsAs("host-a", tc.kind)
			who := f.caller(t, c)
			f.clock.advance(leasePeriod - left)
			c.Boot = nfs("host-a", tc.boot, c.Owner).Boot
			p, err := f.Propose(ctx, c, addr)
			if err != nil {
				t.Fatal(err)
			}
			tc.before(f, who.Client)
			id, _, err := f.Connect(ctx, c, &p)
			if err != nil {
				t.Fatal(err)
			}
			want := left
			if tc.full {
				want = leasePeriod
			}
			if rec, err := f.Record(ctx, id); err != nil || rec.Expires-f.clock.Elapsed() != want {
				t.Errorf("the lease ends %v after the confirm (%v), want %v", rec.Expires-f.clock.Elapsed(), err, want)
			}
		})
	}
}

// A refusal client that comes back in a grace starts a full lease with the confirm
// that answers the restart, since every call it made before was refused and renewed
// nothing. A second confirm in that grace leaves the lease as it is.
func TestAConfirmThatAnswersARestartStartsALease(t *testing.T) {
	const later = 10 * time.Second
	f0 := newFixture(t)
	c := nfsAs("host-a", entity.RecoverRefusal)
	who, file := f0.caller(t, c), in(1)
	f0.mustOpen(t, who, file, OpenRequest{Access: wr})
	f0.Stop()
	f := unstarted(t, f0.fs, f0.clock) // no lease timer to end the client first
	f.serveWith(f.sink)
	if err := f.Recovery().ServeShard(ctx, f.fs.Share.ID, file.Shard, instances.Add(1)); err != nil {
		t.Fatal(err)
	}
	for _, confirm := range []struct {
		name string
		want time.Duration
	}{{"the first confirm in the grace", leasePeriod}, {"the second", leasePeriod - later}} {
		f.clock.advance(later)
		p, err := f.Propose(ctx, c, addr)
		if err != nil {
			t.Fatal(err)
		}
		if id, _, err := f.Connect(ctx, c, &p); err != nil || id != who.Client {
			t.Fatalf("%s: %d, %v; want %d", confirm.name, id, err, who.Client)
		}
		if rec, err := f.Record(ctx, who.Client); err != nil || rec.Expires-f.clock.Elapsed() != confirm.want {
			t.Errorf("the lease ends %v after %s (%v), want %v", rec.Expires-f.clock.Elapsed(), confirm.name, err, confirm.want)
		}
	}
}

// A confirm that came before the lease ended is in time, though the lease ends
// while it runs: the client keeps its ID, its state and its marks, and no end is
// raised.
func TestAConfirmInTimeKeepsTheClientsState(t *testing.T) {
	f0 := newFixture(t)
	f := unstarted(t, f0.fs, f0.clock)
	f.serveWith(f.sink) // no lease timer: this test's own sweep is the only one
	if err := f.Recovery().ServeShard(ctx, f.fs.Share.ID, in(1).Shard, instances.Add(1)); err != nil {
		t.Fatal(err)
	}
	c := nfs("host-a", 1, entity.NewUser())
	c.Recovery = entity.RecoverRefusal
	who, file := f.caller(t, c), in(1)
	f.mustOpen(t, who, file, OpenRequest{Access: wr})
	f.clock.advance(leasePeriod - time.Second)
	p, err := f.Propose(ctx, c, addr)
	if err != nil {
		t.Fatal(err)
	}
	f.onNameRead(func() { f.clock.advance(2 * time.Second) })
	got, _, err := f.Connect(ctx, c, &p)
	f.onNameRead(nil)
	if err != nil || got != who.Client {
		t.Fatalf("the confirm: %d, %v; want %d", got, err, who.Client)
	}
	f.sweep(ctx)
	if _, err := f.Renew(ctx, who.Client); err != nil {
		t.Errorf("renewing the client after the confirm: %v", err)
	}
	other := f.caller(t, nfs("host-b", 1, entity.NewUser()))
	if _, err := f.open(other, file, OpenRequest{Access: rd, Deny: wr}); err == nil {
		t.Error("another client's deny-write open was granted, want the client's open to refuse it")
	}
	if rec, err := f.Record(ctx, who.Client); err != nil || len(rec.Shards) != 1 {
		t.Errorf("the record after the confirm: marks %v, %v; want its shard's", rec.Shards, err)
	}
	if e := f.sink.endedOf(who.Client); len(e) != 0 {
		t.Errorf("ClientEnded for the client confirmed in time: %+v, want none", e)
	}
}

// The confirm of a client whose lease ended since its proposal changes nothing
// until the client's callbacks were told of that end, whether a sweep raised it
// or the confirm itself did: one whose context ends first, and one repeated
// meanwhile, leave the proposal to be confirmed, so nothing told for the end
// reaches what the confirm brings.
func TestAConfirmWaitsForItsClientsEndToBeTold(t *testing.T) {
	for name, swept := range map[string]bool{"swept before the confirm": true, "confirmed before a sweep": false} {
		t.Run(name, func(t *testing.T) { confirmWaits(t, swept) })
	}
}

func confirmWaits(t *testing.T, swept bool) {
	f0 := newFixture(t)
	f := unstarted(t, f0.fs, f0.clock)
	f.serveWith(f.sink) // no lease timer: this test's own sweep is the only one
	c := nfs("host-a", 1, entity.NewUser())
	c.Recovery = entity.RecoverRefusal
	id := f.connect(t, c)
	f.clock.advance(leasePeriod - time.Second)
	p, err := f.Propose(ctx, c, addr)
	if err != nil {
		t.Fatal(err)
	}
	f.clock.advance(time.Second)
	raised, finish, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	f.sink.onEnded = func(entity.ClientID) {
		close(raised)
		<-finish
	}
	go func() {
		defer close(returned)
		if swept {
			f.sweep(ctx)
			return
		}
		if got, _, err := f.Connect(ctx, c, &p); err != nil || got != id {
			t.Errorf("the confirm that ended the lapsed lease: %d, %v; want %d", got, err, id)
		}
	}()
	<-raised
	// bounded wait is the assertion: a confirm that does not wait answers at once
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if got, _, err := f.Connect(short, c, &p); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a confirm while the callbacks are told: %d, %v; want its context's end", got, err)
	}
	if _, err := f.Renew(ctx, id); !errors.Is(err, ErrStaleClient) {
		t.Errorf("renewing the client before its callbacks were told: %v, want ErrStaleClient", err)
	}
	close(finish)
	<-returned
	if swept {
		if got, _, err := f.Connect(ctx, c, &p); err != nil || got != id {
			t.Errorf("the confirm once they were told: %d, %v; want %d", got, err, id)
		}
	}
}

// A client whose record a delete took, though it answered an error, has its
// state released at its lease's end all the same while its confirm is awaited.
func TestALapsedClientsStateGoesThoughItsRecordHas(t *testing.T) {
	f0 := newFixture(t)
	f := unstarted(t, f0.fs, f0.clock)
	f.serveWith(f.sink) // no lease timer: this test's own sweep is the only one
	file := in(1)
	if err := f.Recovery().ServeShard(ctx, f.fs.Share.ID, file.Shard, instances.Add(1)); err != nil {
		t.Fatal(err)
	}
	c := nfs("host-a", 1, entity.NewUser())
	c.Recovery = entity.RecoverRefusal
	who := f.caller(t, c)
	f.mustOpen(t, who, file, OpenRequest{Access: wr})
	f.clock.advance(leasePeriod - time.Second)
	if _, err := f.Propose(ctx, c, addr); err != nil {
		t.Fatal(err)
	}
	if err := f.fs.Store.Clients().Delete(ctx, who.Client); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(time.Second)
	f.sweep(ctx)
	if _, err := f.open(f.caller(t, nfs("host-b", 1, entity.NewUser())), file, OpenRequest{Access: rd, Deny: wr}); err != nil {
		t.Errorf("another client's deny-write open after the sweep: %v, want granted", err)
	}
}

// A proposal keeps a client whose lease has ended only while it is that
// client's own and held: one never confirmed ends the client a lease period
// after it was made, one made after the lease's end names a new ID and keeps
// nothing, nor does another principal's or another Boot's, and none keeps a
// status client.
func TestAProposalKeepsALapsedClientOnlyWhileHeld(t *testing.T) {
	owner := entity.NewUser()
	refusal := nfs("host-a", 1, owner)
	refusal.Recovery = entity.RecoverRefusal
	rebooted, other := refusal, refusal
	rebooted.Boot = [8]byte{2}
	other.Owner = entity.NewUser()
	for name, tc := range map[string]struct {
		c       Client
		replace *Client       // proposed once the lease has ended
		wait    time.Duration // from the lease's end to the sweep
		ended   bool
	}{
		"held":                          {c: refusal, wait: leasePeriod - 2*time.Second},
		"never confirmed":               {c: refusal, wait: leasePeriod - time.Second, ended: true},
		"proposed again":                {c: refusal, replace: &refusal, ended: true},
		"replaced by a new Boot":        {c: refusal, replace: &rebooted, ended: true},
		"replaced by another principal": {c: refusal, replace: &other, ended: true},
		"a status client":               {c: nfs("host-a", 1, owner), ended: true},
	} {
		t.Run(name, func(t *testing.T) {
			f0 := newFixture(t)
			f := unstarted(t, f0.fs, f0.clock)
			f.serveWith(f.sink) // no lease timer: this test's own sweep is the only one
			id := f.connect(t, tc.c)
			b := refusal // whose own proposal is held throughout, keeping no one else
			b.Name = []byte("host-b")
			f.connect(t, b)
			f.clock.advance(leasePeriod - time.Second)
			if _, err := f.Propose(ctx, b, addr); err != nil {
				t.Fatal(err)
			}
			if p, err := f.Propose(ctx, tc.c, addr); err != nil || p.Client != id {
				t.Fatalf("a proposal under the same Boot: %d, %v; want %d", p.Client, err, id)
			}
			f.clock.advance(time.Second)
			if tc.replace != nil {
				if p, err := f.Propose(ctx, *tc.replace, addr); err != nil || p.Client == id {
					t.Fatalf("a proposal after the lease ended: %d, %v; want a new ID", p.Client, err)
				}
			}
			f.clock.advance(tc.wait)
			f.sweep(ctx)
			if _, err := f.Record(ctx, id); errors.Is(err, ErrStaleClient) != tc.ended {
				t.Errorf("the client's record after the sweep: %v, want ended %v", err, tc.ended)
			}
		})
	}
}

// expiringRand is a Deps.Rand that runs expire before its first read.
type expiringRand struct {
	expire func()
	r      io.Reader
}

func (r *expiringRand) Read(p []byte) (int, error) {
	if expire := r.expire; expire != nil {
		r.expire = nil
		expire()
	}
	return r.r.Read(p)
}

// A proposal reads its client's lease and is held in one step: a lease that
// ends between the two leaves no room for an expiry that finds no proposal.
func TestNoExpiryLandsInsideAProposal(t *testing.T) {
	f := newFixture(t)
	c := nfs("host-a", 1, entity.NewUser())
	c.Recovery = entity.RecoverRefusal
	id := f.connect(t, c)
	f.d.Rand = &expiringRand{r: f.d.Rand, expire: func() {
		f.clock.mu.Lock()
		f.clock.now += leasePeriod // no timer fired, so only this expires it
		f.clock.mu.Unlock()
		if !f.cstep.TryLock() {
			return // the proposal holds the client step, so no expiry can run
		}
		f.cstep.Unlock()
		if _, err := f.expireLapsed(ctx, f.sink, id); err != nil {
			t.Errorf("expireLapsed: %v", err)
		}
	}}
	p, err := f.Propose(ctx, c, addr)
	if err != nil || p.Client != id {
		t.Fatalf("a proposal under the same Boot: %d, %v; want %d", p.Client, err, id)
	}
	if got, _, err := f.Connect(ctx, c, &p); err != nil || got != id {
		t.Errorf("the confirm of a proposal the lease ended during: %d, %v; want %d", got, err, id)
	}
}

// A client whose lease has lapsed is gone before the sweep too: proposing and
// confirming its name again, as a client told it is stale does at once, gets
// a new ID, and the old ID stays ended, its state released and ClientEnded
// raised for it once. A proposal made before the lapse confirms nothing.
func TestLapsedClientIsNotRevived(t *testing.T) {
	f0 := newFixture(t)
	f := unstarted(t, f0.fs, f0.clock)
	f.serveWith(f.sink) // no lease timer: this test's own sweep is the only one
	c, b := nfs("host-a", 1, entity.NewUser()), nfs("host-b", 1, entity.NewUser())
	id, bid := f.connect(t, c), f.connect(t, b)
	file := entity.NewFileID()
	ref := mintIn(t, f.Table, file, id, 0)
	f.clock.advance(leasePeriod - time.Second)
	pb, err := f.Propose(ctx, b, addr)
	if err != nil || pb.Client != bid {
		t.Fatalf("a proposal under the same Boot: %d, %v; want %d", pb.Client, err, bid)
	}
	f.clock.advance(2 * time.Second)
	if _, _, err := f.Connect(ctx, b, &pb); !errors.Is(err, ErrStaleClient) {
		t.Errorf("confirming a proposal for a client since lapsed: %v, want ErrStaleClient", err)
	}
	if _, err := f.Renew(ctx, id); !errors.Is(err, ErrStaleClient) {
		t.Fatalf("renewing a lapsed lease: %v, want ErrStaleClient", err)
	}
	if again := f.connect(t, c); again == id {
		t.Errorf("connecting the lapsed client's name again kept ID %d", id)
	}
	if _, err := f.Renew(ctx, id); !errors.Is(err, ErrStaleClient) {
		t.Errorf("the old ID after the name connected again: %v, want ErrStaleClient", err)
	}
	if _, err := f.resolve(Caller{Client: id}, file, ref); !errors.Is(err, ErrBadState) {
		t.Errorf("the old ID's state: %v, want released", err)
	}
	f.sweep(ctx)
	for _, c := range []entity.ClientID{id, bid} {
		if n := len(f.sink.endedOf(c)); n != 1 {
			t.Errorf("ClientEnded raised %d times for lapsed client %d, want once", n, c)
		}
	}
}

// Every bit of a confirm is read from Deps.Rand: a failed read proposes
// nothing.
func TestConfirmReadsDepsRand(t *testing.T) {
	f := newFixture(t)
	f.d.Rand = io.LimitReader(rand.Reader, 8)
	if _, err := f.Propose(ctx, nfs("host-a", 1, entity.NewUser()), addr); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Propose(ctx, nfs("host-b", 1, entity.NewUser()), addr); err == nil {
		t.Fatal("a proposal past the end of Deps.Rand succeeded")
	}
	if len(f.pending) != 1 {
		t.Errorf("after a failed proposal: %d pending, want the first one", len(f.pending))
	}
}

// A node holds a bounded number of proposals, and so does each source, an
// IPv6 /64 counting as one; a replacement for a held name is not charged
// again, and a proposal a lease period old is dropped with its charge. A name
// is 1 to 1,024 bytes, an Adapter at most 4 KiB.
func TestProposalBounds(t *testing.T) {
	f := newFixture(t)
	owner := entity.NewUser()
	propose := func(name string, from string) error {
		_, err := f.Propose(ctx, nfs(name, 1, owner), netip.MustParseAddr(from))
		return err
	}
	delayed := func(err error) bool {
		var d *DelayError
		return errors.Is(err, ErrDelay) && errors.As(err, &d) && d.Cause == DelayResources
	}
	for i := range maxPerSource {
		if err := propose(fmt.Sprint("v6-", i), fmt.Sprintf("2001:db8::%x", i+1)); err != nil {
			t.Fatal(err)
		}
		if err := propose(fmt.Sprint("v4-", i), "192.0.2.1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := propose("v6-over", "2001:db8::ffff:1"); !delayed(err) {
		t.Errorf("a proposal past the cap from one /64: %v, want ErrDelay(DelayResources)", err)
	}
	f.fs.Counts.Take()
	if err := propose("v4-over", "192.0.2.1"); !delayed(err) {
		t.Errorf("a proposal past the cap from one IPv4 address: %v, want ErrDelay(DelayResources)", err)
	}
	if n := f.fs.Counts.Take(); n != (kv.Counts{}) {
		t.Errorf("a proposal refused at the cap touched the store: %+v, want nothing", n)
	}
	if err := propose("v6-0", "2001:db8::1"); err != nil {
		t.Errorf("replacing a held proposal at its source's cap: %v", err)
	}
	if err := propose("v6-other", "2001:db8:0:1::1"); err != nil {
		t.Errorf("a proposal from another /64: %v", err)
	}
	if err := propose("v4-other", "192.0.2.2"); err != nil {
		t.Errorf("a proposal from another IPv4 address: %v", err)
	}

	for i := 0; len(f.pending) < maxPending; i++ {
		if err := propose(fmt.Sprint("fill-", i), fmt.Sprintf("10.%d.%d.%d", i>>16&255, i>>8&255, i&255)); err != nil {
			t.Fatal(err)
		}
	}
	if err := propose("node-over", "198.51.100.1"); !delayed(err) {
		t.Errorf("a proposal past the node's cap: %v, want ErrDelay(DelayResources)", err)
	}
	f.clock.advance(leasePeriod)
	f.sweep(ctx)
	if err := propose("v6-again", "2001:db8::1"); err != nil {
		t.Errorf("a proposal once the old ones lapsed: %v", err)
	}

	big := nfs("big", 1, owner)
	big.Adapter = make([]byte, entity.MaxAdapter+1)
	norecovery := nfs("norecovery", 1, owner)
	norecovery.Recovery = 0
	for name, c := range map[string]Client{
		"no Recovery":             norecovery,
		"no name":                 nfs("", 1, owner),
		"a name past 1,024 bytes": nfs(string(make([]byte, maxName+1)), 1, owner),
		"an Adapter past 4 KiB":   big,
	} {
		if _, err := f.Propose(ctx, c, addr); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
	if _, err := f.Propose(ctx, nfs(string(make([]byte, maxName)), 1, owner), netip.MustParseAddr("203.0.113.1")); err != nil {
		t.Errorf("a name of %d bytes: %v", maxName, err)
	}
}

// SetProposalsPerSource takes a cap from 1 to MaxProposalsPerSource and
// refuses any other, keeping the cap it had; a source is then held to the
// cap set, not the default.
func TestSetProposalsPerSource(t *testing.T) {
	f := newFixture(t)
	if got := f.ProposalsPerSource(); got != DefaultProposalsPerSource {
		t.Fatalf("a new table's per-source cap: %d, want %d", got, DefaultProposalsPerSource)
	}
	for _, c := range []struct {
		n  int
		ok bool
	}{
		{0, false},
		{-1, false},
		{1, true},
		{MaxProposalsPerSource, true},
		{MaxProposalsPerSource + 1, false},
	} {
		before := f.ProposalsPerSource()
		err := f.SetProposalsPerSource(c.n)
		if (err == nil) != c.ok {
			t.Errorf("SetProposalsPerSource(%d): %v, want accepted %v", c.n, err, c.ok)
		}
		if want := map[bool]int{true: c.n, false: before}[c.ok]; f.ProposalsPerSource() != want {
			t.Errorf("after SetProposalsPerSource(%d), the cap is %d, want %d", c.n, f.ProposalsPerSource(), want)
		}
	}

	const raised = 2 * DefaultProposalsPerSource
	if err := f.SetProposalsPerSource(raised); err != nil {
		t.Fatal(err)
	}
	owner, from := entity.NewUser(), netip.MustParseAddr("192.0.2.7")
	for i := range raised {
		if _, err := f.Propose(ctx, nfs(fmt.Sprint("raised-", i), 1, owner), from); err != nil {
			t.Fatalf("proposal %d of a source capped at %d: %v", i+1, raised, err)
		}
	}
	var d *DelayError
	if _, err := f.Propose(ctx, nfs("raised-over", 1, owner), from); !errors.As(err, &d) || d.Cause != DelayResources {
		t.Errorf("proposal %d of a source capped at %d: %v, want ErrDelay(DelayResources)", raised+1, raised, err)
	}
}

// AddSession writes its bytes only over the bytes its caller read, and
// otherwise answers ErrRecordChanged with the current record; what it wrote
// is the record after a restart.
func TestAddSessionWritesOverWhatItRead(t *testing.T) {
	f := newFixture(t)
	id := f.connect(t, nfs("host-a", 1, entity.NewUser()))
	n1, n2 := entity.NodeID{15: 1}, entity.NodeID{15: 2}
	if _, err := f.AddSession(ctx, id, n1, nil, []byte{1}); err != nil {
		t.Fatal(err)
	}
	cur, err := f.AddSession(ctx, id, n2, nil, []byte{2})
	if !errors.Is(err, ErrRecordChanged) || !bytes.Equal(cur.Adapter, []byte{1}) {
		t.Errorf("over bytes no longer stored: Adapter %v, %v; want ErrRecordChanged with the first's [1]", cur.Adapter, err)
	}
	if _, err := f.AddSession(ctx, id, n2, []byte{1}, make([]byte, entity.MaxAdapter+1)); !errors.Is(err, ErrInvalid) {
		t.Errorf("an Adapter past 4 KiB: %v, want ErrInvalid", err)
	}
	rec, err := reopen(t, f.fs, f.clock).Record(ctx, id)
	if err != nil || !bytes.Equal(rec.Adapter, []byte{1}) || len(rec.Reach.Sessions) != 1 {
		t.Errorf("after a restart: Adapter %v, sessions %v, %v; want [1] and one session", rec.Adapter, rec.Reach.Sessions, err)
	}
}

// A lease runs on Deps.Clock.Elapsed and a renewal writes nothing. A client
// silent for a lease period is expired by the lease timer: its state
// released, its record deleted, and ClientEnded raised with its shards. After
// a restart a client that renews is kept, its lease a full period from then.
func TestLeaseExpiresASilentClient(t *testing.T) {
	f := newFixture(t)
	quiet := f.connect(t, nfs("quiet", 1, entity.NewUser()))
	busy := f.connect(t, nfs("busy", 1, entity.NewUser()))
	if err := f.fs.Store.Clients().MarkShard(ctx, quiet, entity.ShardMark{Shard: 5}); err != nil {
		t.Fatal(err)
	}
	file := entity.NewFileID()
	ref := mintIn(t, f.Table, file, quiet, 5)

	f.fs.Counts.Take()
	for range 100 {
		if _, err := f.Renew(ctx, busy); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.fs.Counts.Take(); n.Sets+n.Deletes != 0 {
		t.Errorf("100 renewals wrote %d keys, want none", n.Sets+n.Deletes)
	}

	f.clock.advance(leasePeriod - time.Second)
	if _, err := f.Renew(ctx, busy); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(2 * time.Second)
	if _, err := f.Renew(ctx, quiet); !errors.Is(err, ErrStaleClient) {
		t.Errorf("renewing a lease that has ended: %v, want ErrStaleClient", err)
	}
	f.sweep(ctx)
	// The lease timer, woken by the same advance, may be the sweep that ends
	// the client. It drops the lease before it releases the client's state,
	// so this test's sweep can find nothing lapsed and return while the
	// timer is still releasing. Whichever sweep ends the client raises
	// ClientEnded only after deleting the record and releasing the state, so
	// wait for the event before judging either.
	e := f.sink.endedOf(quiet)
	for deadline := time.Now().Add(5 * time.Second); len(e) == 0 && time.Now().Before(deadline); e = f.sink.endedOf(quiet) {
		time.Sleep(time.Millisecond)
	}
	if _, err := f.Record(ctx, quiet); !errors.Is(err, ErrStaleClient) {
		t.Errorf("the expired client's record: %v, want gone", err)
	}
	if _, err := f.resolve(Caller{Client: quiet}, file, ref); !errors.Is(err, ErrBadState) {
		t.Errorf("the expired client's state: %v, want released", err)
	}
	if len(e) != 1 || len(e[0].shards) != 1 || e[0].shards[0] != 5 {
		t.Errorf("ClientEnded for the expired client: %+v, want once with shard 5", e)
	}
	if _, err := f.Renew(ctx, busy); err != nil {
		t.Errorf("a client that renewed within the lease: %v", err)
	}
	// The other sweep, if it lost, ends nothing: read the events again.
	if again := f.sink.endedOf(quiet); len(e) == 1 && len(again) != 1 {
		t.Errorf("ClientEnded for the expired client, read again: %d events, want still one", len(again))
	}

	g := reopen(t, f.fs, f.clock)
	g.clock.advance(leasePeriod - time.Second)
	if _, err := g.Renew(ctx, busy); err != nil {
		t.Fatalf("renewing after a restart: %v", err)
	}
	g.clock.advance(leasePeriod - time.Second)
	g.sweep(ctx)
	if _, err := g.Renew(ctx, busy); err != nil {
		t.Errorf("within a lease period of its renewal after a restart: %v", err)
	}
	g.clock.advance(leasePeriod)
	g.sweep(ctx)
	if _, err := g.Record(ctx, busy); !errors.Is(err, ErrStaleClient) {
		t.Errorf("silent for a lease period after a restart: %v, want expired", err)
	}
}

// A reboot never leaves both IDs current: a renewal of the old ID racing
// the new Boot's confirm, on a node that has not yet seen the old one since
// its restart, does not keep it.
func TestRebootRaceLeavesOneID(t *testing.T) {
	f := newFixture(t)
	owner := entity.NewUser()
	for i := range 2000 {
		name := fmt.Sprint("host-", i)
		old := f.connect(t, nfs(name, 1, owner))
		g := reopenServing(t, f.fs, f.clock, nil)
		file := entity.NewFileID()
		ref := mintIn(t, g.Table, file, old, 0)
		p, err := g.Propose(ctx, nfs(name, 2, owner), addr)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Go(func() { _, _ = g.Renew(ctx, old) })
		if _, _, err := g.Connect(ctx, nfs(name, 2, owner), &p); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if _, err := g.Renew(ctx, old); !errors.Is(err, ErrStaleClient) {
			t.Fatalf("round %d: the old ID after the reboot: %v, want ErrStaleClient", i, err)
		}
		if _, err := g.Renew(ctx, p.Client); err != nil {
			t.Fatalf("round %d: the new ID: %v", i, err)
		}
		if _, err := g.resolve(Caller{Client: old}, file, ref); !errors.Is(err, ErrBadState) {
			t.Fatalf("round %d: the old ID's state: %v, want released", i, err)
		}
		g.Stop()
	}
}

// Destroy deletes a client only while it holds no session and no state, and
// a protected one only for its owner; a refused Destroy releases nothing.
func TestDestroy(t *testing.T) {
	f := newFixture(t)
	alice := entity.NewUser()
	withSession := f.connect(t, nfs("session", 1, alice))
	if _, err := f.AddSession(ctx, withSession, entity.NodeID{15: 1}, nil, nil); err != nil {
		t.Fatal(err)
	}
	withState := f.connect(t, nfs("state", 1, alice))
	file := entity.NewFileID()
	ref := mintIn(t, f.Table, file, withState, 0)
	idle := f.connect(t, nfs("idle", 1, alice))

	for _, c := range []entity.ClientID{withSession, withState} {
		if err := f.Destroy(ctx, Caller{Client: c, Principal: alice}); !errors.Is(err, ErrClientBusy) {
			t.Errorf("Destroy of client %d: %v, want ErrClientBusy", c, err)
		}
		if _, err := f.Record(ctx, c); err != nil {
			t.Errorf("client %d after a refused Destroy: %v", c, err)
		}
	}
	if _, err := f.resolve(Caller{Client: withState}, file, ref); err != nil {
		t.Errorf("state after a refused Destroy: %v", err)
	}
	if err := f.Destroy(ctx, Caller{Client: idle, Principal: entity.NewUser()}); !errors.Is(err, ErrNotYours) {
		t.Errorf("Destroy of a protected client by another principal: %v, want ErrNotYours", err)
	}
	if err := f.Destroy(ctx, Caller{Client: idle, Principal: alice}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Renew(ctx, idle); !errors.Is(err, ErrStaleClient) {
		t.Errorf("a destroyed client: %v, want ErrStaleClient", err)
	}
}

// A Disconnect with Last takes its session's node out of the client's
// Reach.Sessions in the same call, and the client's Destroy, refused while
// the node was listed, then succeeds; one without Last leaves it listed.
func TestLastDisconnectLetsDestroyThrough(t *testing.T) {
	f := newFixture(t)
	alice := entity.NewUser()
	id := f.connect(t, nfs("laptop", 1, alice))
	rec, err := f.AddSession(ctx, id, nodeOf(s1), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Disconnect(ctx, id, s1, SessionEnd{}); err != nil {
		t.Fatal(err)
	}
	if err := f.Destroy(ctx, Caller{Client: id, Principal: alice}); !errors.Is(err, ErrClientBusy) {
		t.Fatalf("Destroy with a node listed: %v, want ErrClientBusy", err)
	}
	if _, err := f.Disconnect(ctx, id, s1, SessionEnd{Last: true, Gen: rec.Reach.GenOf(nodeOf(s1))}); err != nil {
		t.Fatal(err)
	}
	if rec, err := f.Record(ctx, id); err != nil || len(rec.Reach.Sessions) != 0 {
		t.Fatalf("after the last Disconnect: sessions %v, %v; want none", rec.Reach.Sessions, err)
	}
	if err := f.Destroy(ctx, Caller{Client: id, Principal: alice}); err != nil {
		t.Errorf("Destroy after the last Disconnect: %v", err)
	}
}

// The last Disconnect of an NFSv4.1 client's session closes none of its
// opens, which are the client ID's (RFC 8881 §2.10.2.2, §18.37.3): Destroy
// is then ErrClientBusy, the session is ended, so no open attaches to it,
// the open and its lock state serve the client's next session and keep
// their mark, and once the open is closed Destroy succeeds.
func TestNFSv41SessionEndKeepsItsOpens(t *testing.T) {
	f := newFixture(t)
	alice := entity.NewUser()
	id := f.connect(t, nfs("laptop", 1, alice))
	rec, err := f.AddSession(ctx, id, nodeOf(s1), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	on := Caller{Client: id, Principal: alice, Sessioned: true}
	file := anyFile()
	o := f.mustOpen(t, on, file, OpenRequest{Access: rd, Session: s1})
	ls := f.mustLock(t, on, file, LockReq{Owner: owner(on, "lo"), Open: refOf(o), Ranges: []LockRange{x(0, 10)}, Seqs: Seqs{NewOwner: 1}})
	if _, err := f.Disconnect(ctx, id, s1, SessionEnd{Last: true, Gen: rec.Reach.GenOf(nodeOf(s1))}); err != nil {
		t.Fatal(err)
	}
	if err := f.Destroy(ctx, Caller{Client: id, Principal: alice}); !errors.Is(err, ErrClientBusy) {
		t.Fatalf("Destroy with the open held: %v, want ErrClientBusy", err)
	}
	if _, err := f.open(on, anyFile(), OpenRequest{Access: rd, Session: s1}); !errors.Is(err, ErrStaleClient) {
		t.Errorf("an open on the ended session: %v, want ErrStaleClient", err)
	}
	locked := OpenRef{Kind: RefLocked, State: ls.Ref, Handle: handle(file.ID)}
	for name, ref := range map[string]OpenRef{"open": refOf(o), "lock state": locked} {
		if err := f.Checks().CheckIO(ctx, on, file, ref, br(0, 1), entity.ReadData); err != nil {
			t.Errorf("I/O through the %s on the next session: %v", name, err)
		}
		bare := on
		bare.Sessioned = false
		if err := f.Checks().CheckIO(ctx, bare, file, ref, br(0, 1), entity.ReadData); !errors.Is(err, ErrNotYoursSessioned) {
			t.Errorf("I/O through the %s with no session: %v, want ErrNotYoursSessioned", name, err)
		}
	}
	f.close(t, on, o)
	if err := f.Destroy(ctx, Caller{Client: id, Principal: alice}); err != nil {
		t.Errorf("Destroy after the close: %v", err)
	}
}

// A Reach.Sessions entry recorded under an earlier start's node epoch counts
// as absent: after a restart the client's Destroy goes through, though the
// entry is still written, and a session recorded again keeps it busy.
func TestAnEntryUnderAnOldEpochIsAbsent(t *testing.T) {
	f := newFixture(t)
	alice := entity.NewUser()
	id := f.connect(t, nfs("laptop", 1, alice))
	again := f.connect(t, nfs("desktop", 1, alice))
	for _, c := range []entity.ClientID{id, again} {
		if _, err := f.AddSession(ctx, c, entity.NodeID{}, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	f.Stop()
	g := reopen(t, f.fs, f.clock)
	if rec, err := g.Record(ctx, id); err != nil || len(rec.Reach.Sessions) != 1 {
		t.Fatalf("after a restart: sessions %v, %v; want the entry still written", rec.Reach.Sessions, err)
	}
	if _, err := g.AddSession(ctx, again, entity.NodeID{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := g.Destroy(ctx, Caller{Client: again, Principal: alice}); !errors.Is(err, ErrClientBusy) {
		t.Errorf("Destroy of a client listed again after the restart: %v, want ErrClientBusy", err)
	}
	if err := g.Destroy(ctx, Caller{Client: id, Principal: alice}); err != nil {
		t.Errorf("Destroy of a client listed only under the old epoch: %v, want it through", err)
	}
}

// A last Disconnect at a Gen a later listing raised removes nothing: the
// session set up meanwhile keeps the node listed, and the Disconnect of that
// session, at its own Gen, then unlists it.
func TestALastDisconnectAtAStaleGenKeepsTheEntry(t *testing.T) {
	f := newFixture(t)
	id, first, err := f.Connect(ctx, smb("pc-a"), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, second, err := f.Connect(ctx, smb("pc-a"), nil)
	if err != nil || second <= first {
		t.Fatalf("a second session's Connect: Gen %d after %d, %v; want it raised", second, first, err)
	}
	this := entity.SessionRef{ID: 1}
	if gen, err := f.Disconnect(ctx, id, this, SessionEnd{Last: true, Gen: first}); err != nil || gen != second {
		t.Fatalf("a last Disconnect at the stale Gen: Gen %d, %v; want the entry's current Gen %d", gen, err, second)
	}
	if rec, err := f.Record(ctx, id); err != nil || rec.Reach.GenOf(nodeOf(this)) != second {
		t.Fatalf("after a last Disconnect at the stale Gen: sessions %v, %v; want the newer entry kept", rec.Reach.Sessions, err)
	}
	if gen, err := f.Disconnect(ctx, id, this, SessionEnd{Last: true, Gen: second}); err != nil || gen != 0 {
		t.Fatalf("a last Disconnect at the current Gen: Gen %d, %v; want zero, the entry gone", gen, err)
	}
	if _, err := f.Record(ctx, id); !errors.Is(err, ErrStaleClient) {
		t.Errorf("after a last Disconnect at the current Gen: %v, want the record released, ErrStaleClient", err)
	}
	if _, err := f.Disconnect(ctx, id, this, SessionEnd{Last: true, Gen: second}); !errors.Is(err, ErrStaleClient) {
		t.Errorf("a repeat of the last Disconnect after the release: %v, want ErrStaleClient", err)
	}
}

// A second session's listing, which Connect writes outside the client step,
// landing between a last Disconnect's unlisting and its release keeps the
// record: the Disconnect returns the new entry's Gen.
func TestALastDisconnectRacingAListingKeepsTheRecord(t *testing.T) {
	f := newFixture(t)
	id, first, err := f.Connect(ctx, smb("pc-a"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var second uint64
	f.onLeaving(func() {
		f.onLeaving(nil)
		rec, err := f.Record(ctx, id)
		if err == nil {
			rec, err = f.AddSession(ctx, id, entity.NodeID{}, rec.Adapter, rec.Adapter)
		}
		if err != nil {
			t.Fatalf("the racing listing: %v", err)
		}
		second = rec.Reach.GenOf(entity.NodeID{})
	})
	this := entity.SessionRef{ID: 1}
	if gen, err := f.Disconnect(ctx, id, this, SessionEnd{Last: true, Gen: first}); err != nil || gen == 0 || gen != second {
		t.Fatalf("a last Disconnect racing a listing: Gen %d, %v; want the listed Gen %d", gen, err, second)
	}
	if rec, err := f.Record(ctx, id); err != nil || rec.Reach.GenOf(nodeOf(this)) != second {
		t.Errorf("after the race: sessions %v, %v; want the record kept with the new entry", rec.Reach.Sessions, err)
	}
}

// An entry removed and listed again takes a Gen above every one the record
// gave, so a repeat of the Disconnect that removed it cannot remove the new
// entry.
func TestAnEntryListedAgainTakesAHigherGen(t *testing.T) {
	f := newFixture(t)
	id := f.connect(t, nfs("laptop", 1, entity.NewUser()))
	rec, err := f.AddSession(ctx, id, nodeOf(s1), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	first := rec.Reach.GenOf(nodeOf(s1))
	if _, err := f.Disconnect(ctx, id, s1, SessionEnd{Last: true, Gen: first}); err != nil {
		t.Fatal(err)
	}
	if rec, err = f.AddSession(ctx, id, nodeOf(s1), nil, nil); err != nil {
		t.Fatal(err)
	}
	if again := rec.Reach.GenOf(nodeOf(s1)); again <= first {
		t.Errorf("the entry listed again after its removal: Gen %d, want above %d", again, first)
	}
}

// An SMB Connect at a new node epoch lists the node again under that epoch,
// replacing its older-epoch entry rather than taking the node as listed
// already, at a raised Gen; the entry then counts, so Destroy is refused.
func TestAConnectAtANewEpochReplacesTheEntry(t *testing.T) {
	f := newFixture(t)
	id, gen, err := f.Connect(ctx, smb("pc-a"), nil)
	if err != nil {
		t.Fatal(err)
	}
	old, err := f.Record(ctx, id)
	if err != nil || len(old.Reach.Sessions) != 1 {
		t.Fatalf("after the first Connect: sessions %v, %v; want one", old.Reach.Sessions, err)
	}
	f.Stop()
	g := reopen(t, f.fs, f.clock)
	if _, again, err := g.Connect(ctx, smb("pc-a"), nil); err != nil || again <= gen {
		t.Fatalf("a Connect at the new epoch: Gen %d after %d, %v; want it raised", again, gen, err)
	}
	rec, err := g.Record(ctx, id)
	if err != nil || len(rec.Reach.Sessions) != 1 || rec.Reach.Sessions[0].Epoch <= old.Reach.Sessions[0].Epoch {
		t.Fatalf("after a Connect at the new epoch: sessions %v, %v; want one entry, above epoch %d", rec.Reach.Sessions, err, old.Reach.Sessions[0].Epoch)
	}
	if err := g.Destroy(ctx, Caller{Client: id}); !errors.Is(err, ErrClientBusy) {
		t.Errorf("Destroy of a client listed again at the new epoch: %v, want ErrClientBusy", err)
	}
}

// An SMB record holding no open is not released while a node is still
// listed in its Reach.Sessions: only the last node's last Disconnect
// releases it.
func TestAnSMBRecordStaysWhileANodeIsListed(t *testing.T) {
	f := newFixture(t)
	id := f.connect(t, smb("pc-a")) // lists this node, node zero
	on1, on2 := entity.SessionRef{ID: 1}, entity.SessionRef{Node: 2, ID: 1}
	rec, err := f.Record(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if rec, err = f.AddSession(ctx, id, nodeOf(on2), rec.Adapter, rec.Adapter); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Disconnect(ctx, id, on1, SessionEnd{Last: true, Gen: rec.Reach.GenOf(nodeOf(on1))}); err != nil {
		t.Fatal(err)
	}
	if rec, err := f.Record(ctx, id); err != nil || len(rec.Reach.Sessions) != 1 || rec.Reach.Sessions[0].Node != nodeOf(on2) {
		t.Fatalf("with node 2 still listed: sessions %v, %v; want the record kept, listing node 2", rec.Reach.Sessions, err)
	}
	if _, err := f.Disconnect(ctx, id, on2, SessionEnd{Last: true, Gen: rec.Reach.GenOf(nodeOf(on2))}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Record(ctx, id); !errors.Is(err, ErrStaleClient) {
		t.Errorf("with no node listed and no open: %v, want the record released, ErrStaleClient", err)
	}
}

// Every mutating call before Start and after Stop is ErrStopped, a table
// starts once, and Start's timer expires clients on the table's clock.
func TestStartAndStop(t *testing.T) {
	f := newFixture(t)
	id := f.connect(t, nfs("host-a", 1, entity.NewUser()))
	g := unstarted(t, f.fs, f.clock)
	file := anyFile()
	calls := map[string]func() error{
		"Propose":    func() error { _, err := g.Propose(ctx, nfs("host-b", 1, entity.NewUser()), addr); return err },
		"Connect":    func() error { _, _, err := g.Connect(ctx, nfs("host-b", 1, entity.Principal{}), nil); return err },
		"AddSession": func() error { _, err := g.AddSession(ctx, id, entity.NodeID{15: 1}, nil, []byte{1}); return err },
		"Renew":      func() error { _, err := g.Renew(ctx, id); return err },
		"Expire":     func() error { return g.Expire(ctx, id) },
		"Destroy":    func() error { return g.Destroy(ctx, Caller{Client: id}) },
		"Open":       func() error { _, err := g.Opens().Open(ctx, Caller{Client: id}, file, OpenRequest{}); return err },
		"Downgrade": func() error {
			_, err := g.Opens().Downgrade(ctx, Caller{Client: id}, OpenRef{Kind: RefOpened, Open: 1}, Seqs{}, 0, 0)
			return err
		},
		"Update": func() error { return g.Opens().Update(ctx, Caller{Client: id}, 1, OpenUpdate{}) },
		"Close": func() error {
			_, err := g.Opens().Close(ctx, Caller{Client: id}, OpenRef{Kind: RefOpened, Open: 1}, Seqs{})
			return err
		},
		"Durable":   func() error { _, _, err := g.Opens().Durable(ctx, file); return err },
		"Releasing": func() error { _, err := g.Opens().Releasing(ctx, file); return err },
		"ConfirmOpen": func() error {
			_, err := g.Opens().ConfirmOpen(ctx, Caller{Client: id}, OpenRef{Kind: RefOpened, Open: 1}, Seqs{})
			return err
		},
		"Lock": func() error {
			_, err := g.Locks().Lock(ctx, Caller{Client: id}, file, LockReq{Owner: LockOwner{Client: id}, Ranges: []LockRange{{}}})
			return err
		},
		"CancelLock": func() error {
			_, err := g.Locks().CancelLock(ctx, Caller{Client: id}, file, LockOwner{Client: id}, ByteRange{})
			return err
		},
		"WaitAnswered": func() error {
			return g.Locks().WaitAnswered(ctx, Caller{Client: id}, LockWaiter{File: file.ID, Owner: LockOwner{Client: id}}, true)
		},
		"Unlock": func() error {
			_, err := g.Locks().Unlock(ctx, Caller{Client: id}, file, OpenRef{}, new(LockOwner{Client: id}), nil, Seqs{}, nil)
			return err
		},
		"ReleaseLockOwner": func() error { return g.Locks().ReleaseLockOwner(ctx, Caller{Client: id}, LockOwner{Client: id}) },
		"AckRecall":        func() error { return g.Grants().AckRecall(ctx, Caller{Client: id}, GrantID{}, GrantNone) },
		"Revoke":           func() error { return g.Revoke(ctx, id) },
		"Rebind":           func() error { return g.Rebind(ctx, Caller{Client: id}, entity.NodeID{1}) },
		"FreeState":        func() error { return g.Recovery().FreeState(ctx, Caller{Client: id}, StateRef{}) },
		"CheckIO": func() error {
			return g.Checks().CheckIO(ctx, Caller{Client: id}, file, OpenRef{Kind: RefAnonymous, Handle: handle(file.ID)}, ByteRange{}, entity.WriteData)
		},
		"CheckChange": func() error { return g.Checks().CheckChange(ctx, Caller{Client: id}, file, nil, ChangeAttrs) },
		"Watch":       func() error { _, err := g.Watches().Watch(ctx, Caller{Client: id}, file, false, names); return err },
		"Unwatch":     func() error { return g.Watches().Unwatch(ctx, Caller{Client: id}, WatchID{}) },
		"DropShare":   func() error { return g.Recovery().DropShare(ctx, f.fs.Share.ID, ShareRemoved, netip.Addr{}) },
		"CloneOpen":   func() error { _, err := g.Opens().CloneOpen(ctx, file, CloneSource{}); return err },
		"CloneClose":  func() error { return g.Opens().CloneClose(ctx, 1) },
		"Channel":     func() error { _, _, err := g.Opens().Channel(ctx, Caller{Client: id}, 1, 0, false); return err },
		"Disconnect":  func() error { _, err := g.Disconnect(ctx, id, entity.SessionRef{}, SessionEnd{}); return err },
		"ChannelDown": func() error { return g.ChannelDown(ctx, id) },
		"Reconnect": func() error {
			_, err := g.Opens().Reconnect(ctx, Caller{Client: id}, 1, ReconnectMatch{}, entity.SessionRef{})
			return err
		},
		"Flushed": func() error { return g.Opens().Flushed(ctx, Caller{Client: id}, 1, 0) },
		"Renamed": func() error {
			return g.Opens().Renamed(ctx, file, entity.FileID{}, nil, entity.FileID{}, nil, entity.FoldIdentity, nil)
		},
		"Entry": func() error {
			_, _, err := g.Opens().Entry(ctx, Caller{Client: id}, file, OpenRef{Kind: RefAnonymous})
			return err
		},
		"ServeShard":      func() error { return g.Recovery().ServeShard(ctx, f.fs.Share.ID, 0, 1) },
		"ReclaimComplete": func() error { return g.Recovery().ReclaimComplete(ctx, Caller{Client: id}, nil) },
	}
	check := func(when string) {
		for name, call := range calls {
			if err := call(); !errors.Is(err, ErrStopped) {
				t.Errorf("%s %s: %v, want ErrStopped", name, when, err)
			}
		}
	}
	check("before Start")
	if err := g.Start(ctx, g.sink, nil); err == nil {
		t.Error("a Start with no Order was accepted")
	}
	if err := g.Start(ctx, g.sink, g.order.order); err != nil {
		t.Fatal(err)
	}
	if err := g.Start(ctx, g.sink, g.order.order); err == nil {
		t.Error("a second Start was accepted")
	}
	g.Stop()
	if err := g.Start(ctx, g.sink, g.order.order); err == nil {
		t.Error("a Start after Stop was accepted")
	}
	check("after Stop")
	if _, err := f.Record(ctx, id); err != nil {
		t.Fatalf("calls on a stopped table changed the store: %v", err)
	}

	for deadline := time.Now().Add(5 * time.Second); ; {
		f.clock.advance(SweepEvery)
		if _, err := f.Record(ctx, id); errors.Is(err, ErrStaleClient) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the client was not expired after the clock passed its lease")
		}
		time.Sleep(time.Millisecond)
	}
}

// The lease timer outlives the ctx Start was given: once that is cancelled,
// a client silent for a lease period is still expired.
func TestStartContextDoesNotStopTheTimer(t *testing.T) {
	f0 := newFixture(t)
	f := unstarted(t, f0.fs, f0.clock)
	sctx, cancel := context.WithCancel(ctx)
	if err := f.Start(sctx, f.sink, f.order.order); err != nil {
		t.Fatal(err)
	}
	id := f.connect(t, nfs("host-a", 1, entity.NewUser()))
	cancel()
	for deadline := time.Now().Add(5 * time.Second); ; {
		f.clock.advance(SweepEvery)
		if len(f.sink.endedOf(id)) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the client was not expired after Start's ctx was cancelled")
		}
		time.Sleep(time.Millisecond)
	}
}

// No Sink method runs under a table lock: a Sink that calls back into the
// table from ClientEnded deadlocks nothing, whether the sweep or a confirm
// that expires a lapsed client raised it.
func TestSinkMayCallBack(t *testing.T) {
	f0 := newFixture(t)
	f := unstarted(t, f0.fs, f0.clock)
	f.serveWith(f.sink) // no lease timer: this test's own sweep is the only one
	owner := entity.NewUser()
	id := f.connect(t, nfs("host-a", 1, owner))
	f.sink.onEnded = func(c entity.ClientID) {
		_ = f.Expire(ctx, c)
		_, _ = f.Record(ctx, c)
		_, _ = f.Renew(ctx, c)
		_, _ = f.Propose(ctx, nfs("host-b", 1, owner), addr)
		_ = f.step(entity.NewFileID(), func(*entry) error { return nil })
	}
	done := make(chan struct{})
	go func() {
		f.clock.advance(leasePeriod)
		f.sweep(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the expiry did not return: a Sink calling back into the table deadlocked")
	}
	if n := len(f.sink.endedOf(id)); n != 1 {
		t.Fatalf("ClientEnded raised %d times, want once", n)
	}

	id = f.connect(t, nfs("host-a", 1, owner))
	f.clock.advance(leasePeriod)
	done = make(chan struct{})
	go func() {
		rebind := nfs("host-a", 1, owner)
		rebind.HeldID = id
		_, _, _ = f.Connect(ctx, rebind, nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the confirm did not return: a Sink calling back into the table deadlocked")
	}
	if n := len(f.sink.endedOf(id)); n != 1 {
		t.Fatalf("ClientEnded raised %d times by the confirm, want once", n)
	}
}

// Expire is node-local: it releases the client's state here and drops its
// lease here, so it is granted nothing more here, but deletes no record and
// raises no ClientEnded, which are the lease timer's.
func TestExpireIsNodeLocal(t *testing.T) {
	f := newFixture(t)
	id := f.connect(t, nfs("host-a", 1, entity.NewUser()))
	file := entity.NewFileID()
	ref := mintIn(t, f.Table, file, id, 0)
	if err := f.Expire(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.resolve(Caller{Client: id}, file, ref); !errors.Is(err, ErrBadState) {
		t.Errorf("state after Expire: %v, want released", err)
	}
	if _, err := f.Record(ctx, id); err != nil {
		t.Errorf("record after Expire: %v, want kept for the lease owner", err)
	}
	if n := len(f.sink.endedOf(id)); n != 0 {
		t.Errorf("Expire raised ClientEnded %d times, want none", n)
	}
	f.cmu.Lock()
	_, leased := f.leases[id]
	f.cmu.Unlock()
	if leased {
		t.Error("Expire kept the lease")
	}
	if f.current(id) {
		t.Error("Expire left the client current here, so it could still be granted an open")
	}
}

// A reboot ends the old ID at once: it is granted no open, and the opens it
// held are released, each file a close left to unlink raised Closed.
func TestRebootEndsTheOldID(t *testing.T) {
	f := newFixture(t)
	c := nfs("host-a", 1, entity.NewUser())
	old := f.caller(t, c)
	marked, dir := anyFile(), entity.NewFileID()
	f.mustOpen(t, old, marked, OpenRequest{Via: dir, Name: []byte("m"), Access: del, DeleteOnClose: true})
	c.Boot = [8]byte{2}
	f.connect(t, c)
	if _, err := f.open(old, anyFile(), OpenRequest{Access: rd}); !errors.Is(err, ErrStaleClient) {
		t.Errorf("an open by the ID a reboot ended: %v, want ErrStaleClient", err)
	}
	var unlinked bool
	for _, cl := range f.sink.closed {
		unlinked = unlinked || cl.f == marked.ID && cl.r.Unlink != nil && cl.r.Unlink.Parent == dir
	}
	if !unlinked {
		t.Errorf("Closed after the reboot: %+v, want the marked file's unlink", f.sink.closed)
	}
}

// After Expire the client is in none of the indexes: no reference, count,
// lease key or grant budget names it, as the rebuild from the entries
// agrees.
func TestExpiredClientLeavesNoIndex(t *testing.T) {
	f := newFixture(t)
	a, b := f.caller(t, nfs("a", 1, entity.NewUser())), f.caller(t, nfs("b", 1, entity.NewUser()))
	file, held := in(1), in(1)
	o, g := f.grantOpen(t, a, file, OpenRequest{Access: rd, Via: entity.NewFileID(), Owner: owner(a, "oo"), Want: GrantRead})
	if g == nil {
		t.Fatal("no grant offered")
	}
	f.mustLock(t, a, file, LockReq{Owner: owner(a, "lo"), Open: refOf(o), Ranges: []LockRange{sh(0, 10)}})
	f.mustLock(t, b, held, LockReq{Owner: owner(b, "lo"), Ranges: []LockRange{x(0, 10)}})
	if _, err := f.lock(a, held, LockReq{Owner: owner(a, "w"), Ranges: []LockRange{x(0, 10)}, Wait: WaitPoll}); lockedBy(err) != "lo" {
		t.Fatalf("waiter: %v", err)
	}
	f.watch(t, a, in(1), false, names)

	if err := f.Expire(ctx, a.Client); err != nil {
		t.Fatal(err)
	}
	x := f.kept()
	for k, h := range x.refs {
		if h.client == a.Client {
			t.Errorf("reference %+v still names the client", k)
		}
	}
	for k := range x.held {
		if k.client == a.Client {
			t.Errorf("count %+v still names the client", k)
		}
	}
	for k := range x.owners {
		if k.client == a.Client {
			t.Errorf("owner %+v still names the client", k)
		}
	}
	if _, ok := x.granted[a.Client]; ok || len(x.keys) > 0 || len(x.via) > 0 {
		t.Errorf("grant budget %v, lease keys %v, counts per Via %v after the expiry", x.granted, x.keys, x.via)
	}
}

// A confirm the store refuses leaves its proposal: another principal's
// confirm of it is refused, and the same confirm retried connects the client.
func TestRefusedConfirmMayBeRetried(t *testing.T) {
	fs, st := failingFS(t)
	f := reopen(t, fs, &fakeClock{})
	c := nfs("host-a", 1, entity.NewUser())
	p, err := f.Propose(ctx, c, addr)
	if err != nil {
		t.Fatal(err)
	}
	st.fail.Store(true)
	_, _, err = f.Connect(ctx, c, &p)
	st.fail.Store(false)
	if !errors.Is(err, errWrite) {
		t.Fatalf("a confirm over a refusing store: %v, want its error", err)
	}
	if _, _, err := f.Connect(ctx, nfs("host-a", 1, entity.NewUser()), &p); !errors.Is(err, ErrClientInUse) {
		t.Errorf("another principal's confirm of the name: %v, want ErrClientInUse", err)
	}
	if id, _, err := f.Connect(ctx, c, &p); err != nil || id != p.Client {
		t.Errorf("the same confirm retried: %d, %v; want %d", id, err, p.Client)
	}
}

// An SMB Connect that a node's last Disconnect lands inside, between its
// connect and its listing, is not refused: the listing is under the client
// step, so the Disconnect runs after it, finds the node listed again and
// keeps the record (RFC 14 §2.1, L52).
func TestAConnectRacingTheLastDisconnectIsListed(t *testing.T) {
	f := newFixture(t)
	id, first, err := f.Connect(ctx, smb("pc-a"), nil)
	if err != nil {
		t.Fatal(err)
	}
	this := entity.SessionRef{ID: 1}
	type result struct {
		gen uint64
		err error
	}
	done := make(chan result, 1)
	connectListHook = func() {
		connectListHook = nil
		go func() {
			gen, err := f.Disconnect(ctx, id, this, SessionEnd{Last: true, Gen: first})
			done <- result{gen, err}
		}()
		select { // gives an unlocked listing the time to lose the race
		case r := <-done:
			done <- r
		case <-time.After(200 * time.Millisecond):
		}
	}
	t.Cleanup(func() { connectListHook = nil })
	again, second, err := f.Connect(ctx, smb("pc-a"), nil)
	if err != nil {
		t.Fatalf("a Connect racing the last Disconnect: %v, want it listed", err)
	}
	r := <-done
	if r.err != nil || again != id || r.gen != second {
		t.Fatalf("the racing Disconnect: Gen %d, %v (client %d, Connect's %d); want the record kept at Gen %d", r.gen, r.err, id, again, second)
	}
	if rec, err := f.Record(ctx, id); err != nil || rec.Reach.GenOf(nodeOf(this)) != second {
		t.Errorf("after the race: sessions %v, %v; want the node listed at Gen %d", rec.Reach.Sessions, err, second)
	}
}

// Session setups racing a node's last logoff through the public calls never
// fail: each Connect lists its node whichever way the race goes (L52).
func TestConnectsRacingLastDisconnectsAreNeverRefused(t *testing.T) {
	f := newFixture(t)
	this := entity.SessionRef{ID: 1}
	for i := range 500 {
		id, gen, err := f.Connect(ctx, smb("pc-a"), nil)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = f.Disconnect(ctx, id, this, SessionEnd{Last: true, Gen: gen})
		}()
		again, _, err := f.Connect(ctx, smb("pc-a"), nil)
		wg.Wait()
		if err != nil {
			t.Fatalf("round %d: a Connect racing the last Disconnect: %v", i, err)
		}
		rec, err := f.Record(ctx, again)
		if err != nil || len(rec.Reach.Sessions) == 0 {
			t.Fatalf("round %d: the racing Connect's client: sessions %v, %v; want its node listed", i, rec.Reach.Sessions, err)
		}
		if _, err := f.Disconnect(ctx, again, this, SessionEnd{Last: true, Gen: rec.Reach.GenOf(nodeOf(this))}); err != nil {
			t.Fatalf("round %d: the closing Disconnect: %v", i, err)
		}
	}
}

// A second Start is refused before it changes the store: the node epoch it
// would raise is left where the first Start put it.
func TestASecondStartRaisesNoEpoch(t *testing.T) {
	f := newFixture(t)
	if err := f.Start(ctx, f.sink, (&orderLog{}).order); err == nil {
		t.Fatal("a second Start succeeded")
	}
	next, err := f.d.Records.RaiseNodeEpoch(ctx, f.d.Node)
	if err != nil {
		t.Fatal(err)
	}
	if next != f.Epoch()+1 {
		t.Errorf("the epoch after a refused second Start: next raise %d, want %d", next, f.Epoch()+1)
	}
}

// ByName finds the confirmed record under (protocol, name) and says whether
// the caller is its owner: another principal still gets the record, and a
// record with no owner is anyone's. It writes nothing.
func TestByNameFindsTheConfirmedRecordAndItsOwner(t *testing.T) {
	f := newFixture(t)
	alice, bob := entity.NewUser(), entity.NewUser()
	id := f.connect(t, nfs("host-a", 7, alice))
	anon := f.connect(t, nfs("host-n", 3, entity.Principal{}))

	f.fs.Counts.Take()
	for _, tc := range []struct {
		name      string
		who       entity.Principal
		want      entity.ClientID
		boot      byte
		sameOwner bool
	}{
		{"host-a", alice, id, 7, true},
		{"host-a", bob, id, 7, false},
		{"host-n", bob, anon, 3, true},
	} {
		c, found, same, err := f.ByName(ctx, entity.ProtocolNFSv4, []byte(tc.name), tc.who)
		if err != nil || !found || same != tc.sameOwner || c.ID != tc.want || c.Boot != [8]byte{tc.boot} {
			t.Errorf("%s: id %d boot %v found %v sameOwner %v, %v; want id %d boot %d found, sameOwner %v",
				tc.name, c.ID, c.Boot, found, same, err, tc.want, tc.boot, tc.sameOwner)
		}
		if c.Pending != nil {
			t.Errorf("%s: a proposal came back with the record: %+v", tc.name, c.Pending)
		}
	}
	if n := f.fs.Counts.Take(); n.Sets+n.Deletes != 0 {
		t.Errorf("ByName wrote %d keys, want none", n.Sets+n.Deletes)
	}
}

// A name nobody confirmed, one held only by a proposal, another protocol's
// name and a record whose lease has lapsed are not found.
func TestByNameIgnoresProposalsOtherProtocolsAndLapsedLeases(t *testing.T) {
	f := newFixture(t)
	alice := entity.NewUser()
	if _, err := f.Propose(ctx, nfs("only-pending", 1, alice), addr); err != nil {
		t.Fatal(err)
	}
	f.connect(t, nfs("host-a", 1, alice))

	if _, found, _, err := f.ByName(ctx, entity.ProtocolNFSv4, []byte("nobody"), alice); err != nil || found {
		t.Errorf("an unknown name: found %v, %v; want not found", found, err)
	}
	if c, found, _, err := f.ByName(ctx, entity.ProtocolNFSv4, []byte("only-pending"), alice); err != nil || found {
		t.Errorf("a name only a proposal holds: found %v (%+v), %v; want not found", found, c.ClientRecord, err)
	}
	if _, found, _, err := f.ByName(ctx, entity.ProtocolSMB, []byte("host-a"), alice); err != nil || found {
		t.Errorf("the same name under another protocol: found %v, %v; want not found", found, err)
	}

	f.clock.advance(leasePeriod + time.Second)
	if _, found, _, err := f.ByName(ctx, entity.ProtocolNFSv4, []byte("host-a"), alice); err != nil || found {
		t.Errorf("a record whose lease lapsed: found %v, %v; want not found", found, err)
	}
}

// An expiry is seen whole or not at all: one that could run between a read
// by name and the lease read would leave the record with no lease, which
// reads as one that never lapses.
func TestByNameAndProposeNeverSeeAnExpiryHalfDone(t *testing.T) {
	f := newFixture(t)
	alice, bob := entity.NewUser(), entity.NewUser()
	id := f.connect(t, nfs("host-a", 1, alice))
	// A shard mark keeps Propose from adopting, and so re-reading, the record.
	if err := f.markShard(ctx, id, testShards[0]); err != nil {
		t.Fatal(err)
	}

	// The lease lapses with no timer fired, so only the hook expires it.
	f.clock.mu.Lock()
	f.clock.now += leasePeriod + time.Second
	f.clock.mu.Unlock()
	f.onNameRead(func() {
		// The sweep can expire the client here only if the client step is free.
		if !f.cstep.TryLock() {
			return
		}
		f.cstep.Unlock()
		if _, err := f.expireLapsed(ctx, f.sink, id); err != nil {
			t.Errorf("expireLapsed: %v", err)
		}
	})

	if _, found, _, err := f.ByName(ctx, entity.ProtocolNFSv4, []byte("host-a"), alice); err != nil || found {
		t.Errorf("ByName during an expiry: found %v, %v; want not found", found, err)
	}
	if _, err := f.Propose(ctx, nfs("host-a", 1, bob), addr); err != nil {
		t.Errorf("another principal's Propose during an expiry: %v; want a proposal", err)
	}
}
