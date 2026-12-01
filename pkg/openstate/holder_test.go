package openstate

import (
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/caps"
)

// holderOf is who's principal on no session, naming no client, marked to be
// judged by the holder of the state it presents, as an NFSv4.0 operation
// naming only a stateid is.
func holderOf(who Caller) Caller {
	return Caller{Principal: who.Principal, ByHolder: true, Caps: caps.NFSv4Caps}
}

// expires is the Elapsed reading c's lease ends at.
func (f *fixture) expires(t *testing.T, c entity.ClientID) time.Duration {
	t.Helper()
	rec, err := f.Record(ctx, c)
	if err != nil {
		t.Fatalf("Record %d: %v", c, err)
	}
	return rec.Expires
}

// A marked call's I/O renews its holder's lease, writing nothing, at most
// once per renewal interval: a hundred within one interval move the lease's
// end once. Refused for its principal, marked or naming the client, it
// renews nothing; from a client whose lease has ended, it is ErrStaleClient
// and the lease's end stays.
func TestAMarkedCallRenewsItsHoldersLease(t *testing.T) {
	f := newFixture(t)
	c := f.caller(t, nfs("c", 1, entity.NewUser()))
	file := in(5)
	o := f.mustOpen(t, c, file, OpenRequest{Access: rd})
	read := func(who Caller) error { return f.Checks().CheckIO(ctx, who, file, refOf(o), br(0, 1), rd) }

	f.pass(t, 80*time.Second)
	f.fs.Counts.Take()
	if err := read(holderOf(c)); err != nil {
		t.Fatalf("the opener's marked read: %v", err)
	}
	if n := f.fs.Counts.Take(); n.Sets+n.Deletes != 0 {
		t.Errorf("the renewing read wrote %d keys, want none", n.Sets+n.Deletes)
	}
	if got, want := f.expires(t, c.Client), 80*time.Second+leasePeriod; got != want {
		t.Errorf("after a marked read at 80s, the lease ends at %v, want %v", got, want)
	}
	f.pass(t, renewalInterval-time.Second)
	for range 100 {
		if err := read(holderOf(c)); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := f.expires(t, c.Client), 80*time.Second+leasePeriod; got != want {
		t.Errorf("after 100 reads within the renewal interval, the lease ends at %v, want %v", got, want)
	}
	f.pass(t, time.Second)
	if err := read(holderOf(c)); err != nil {
		t.Fatal(err)
	}
	if got, want := f.expires(t, c.Client), 80*time.Second+renewalInterval+leasePeriod; got != want {
		t.Errorf("after a read a renewal interval later, the lease ends at %v, want %v", got, want)
	}

	before := f.expires(t, c.Client)
	f.pass(t, renewalInterval)
	stranger := holderOf(Caller{Principal: entity.NewUser()})
	if err := read(stranger); !errors.Is(err, ErrNotYours) {
		t.Errorf("another principal's marked read: %v, want ErrNotYours", err)
	}
	if got := f.expires(t, c.Client); got != before {
		t.Errorf("after a read refused NotYours, the lease ends at %v, want %v", got, before)
	}
	named := Caller{Client: c.Client, Principal: entity.NewUser(), Caps: caps.NFSv4Caps}
	if err := read(named); !errors.Is(err, ErrNotYours) {
		t.Errorf("another principal's read naming the client: %v, want ErrNotYours", err)
	}
	if got := f.expires(t, c.Client); got != before {
		t.Errorf("after a read naming the client refused NotYours, the lease ends at %v, want %v", got, before)
	}

	f.pass(t, leasePeriod)
	ended := f.expires(t, c.Client)
	if err := read(holderOf(c)); !errors.Is(err, ErrStaleClient) {
		t.Errorf("a marked read past the lease's end: %v, want ErrStaleClient", err)
	}
	if got := f.expires(t, c.Client); got != ended {
		t.Errorf("after a read past the lease's end, the lease ends at %v, want %v", got, ended)
	}
}

// An open naming its client renews that client's lease; so does a lock
// naming it, under no open, once admitted, writing nothing beyond the lock.
func TestAnOpenOrALockNamingItsClientRenewsItsLease(t *testing.T) {
	f := newFixture(t)
	c := f.caller(t, nfs("c", 1, entity.NewUser()))
	f.pass(t, 80*time.Second)
	f.mustOpen(t, c, in(5), OpenRequest{Access: rd})
	if got, want := f.expires(t, c.Client), 80*time.Second+leasePeriod; got != want {
		t.Errorf("after an open at 80s, the lease ends at %v, want %v", got, want)
	}
	f.pass(t, 80*time.Second)
	f.mustLock(t, c, in(1), LockReq{Owner: owner(c, "lo"), Ranges: []LockRange{x(0, 10)}})
	if got, want := f.expires(t, c.Client), 160*time.Second+leasePeriod; got != want {
		t.Errorf("after a lock at 160s, the lease ends at %v, want %v", got, want)
	}
}

// A revoked reference presented by a marked call is judged by the client and
// principal its revoked entry keeps: ErrRevoked for the opener, ErrNotYours
// for any other principal, whose FreeState frees nothing; a marked FreeState
// as the opener frees it. A held lock state is freed, marked, only for its
// open's principal.
func TestAMarkedCallIsJudgedAsItsStatesPrincipal(t *testing.T) {
	f := newFixture(t)
	c := f.caller(t, nfs("c", 1, entity.NewUser()))
	stranger := holderOf(Caller{Principal: entity.NewUser()})
	file := in(5)
	o := f.mustOpen(t, c, file, OpenRequest{Access: rd, Owner: owner(c, "oo")})
	lr := f.mustLock(t, c, file, LockReq{Owner: owner(c, "lo"), Open: refOf(o), Ranges: []LockRange{x(0, 10)}})
	locked := lr.Ref
	locked.Seq = 0
	if _, err := f.Locks().Unlock(ctx, c, file, OpenRef{Kind: RefLocked, State: locked}, nil, []ByteRange{br(0, 10)}, Seqs{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.Recovery().FreeState(ctx, stranger, locked); !errors.Is(err, ErrNotYours) {
		t.Errorf("another principal's marked FreeState of a lock state holding nothing: %v, want ErrNotYours", err)
	}
	if err := f.Recovery().FreeState(ctx, holderOf(c), locked); err != nil {
		t.Errorf("the opener's marked FreeState of its lock state holding nothing: %v, want freed", err)
	}

	if err := f.Revoke(ctx, c.Client); err != nil {
		t.Fatal(err)
	}
	read := func(who Caller) error { return f.Checks().CheckIO(ctx, who, file, refOf(o), br(0, 1), rd) }
	var rev *RevokedError
	if err := read(holderOf(c)); !errors.As(err, &rev) {
		t.Errorf("the opener's marked read of its revoked open: %v, want ErrRevoked", err)
	}
	if err := read(stranger); !errors.Is(err, ErrNotYours) {
		t.Errorf("another principal's marked read of the revoked open: %v, want ErrNotYours", err)
	}
	if err := f.Recovery().FreeState(ctx, stranger, o.Ref); !errors.Is(err, ErrNotYours) {
		t.Errorf("another principal's marked FreeState of the revoked open: %v, want ErrNotYours", err)
	}
	if err := f.Recovery().FreeState(ctx, holderOf(c), o.Ref); err != nil {
		t.Errorf("the opener's marked FreeState of its revoked open: %v, want freed", err)
	}
	if err := read(holderOf(c)); !errors.Is(err, ErrBadState) {
		t.Errorf("the freed open's next use: %v, want ErrBadState", err)
	}
}
