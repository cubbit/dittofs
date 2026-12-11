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

// An open naming its client renews that client's lease; so do a lock naming
// it, under no open, once admitted, and a test of a lock, which changes
// nothing.
func TestAnOpenOrALockNamingItsClientRenewsItsLease(t *testing.T) {
	f := newFixture(t)
	c := f.caller(t, nfs("c", 1, entity.NewUser()))
	f.pass(t, 80*time.Second)
	f.mustOpen(t, c, in(5), OpenRequest{Access: rd})
	if got, want := f.expires(t, c.Client), 80*time.Second+leasePeriod; got != want {
		t.Errorf("after an open at 80s, the lease ends at %v, want %v", got, want)
	}
	f.pass(t, 80*time.Second)
	file := in(1)
	f.mustLock(t, c, file, LockReq{Owner: owner(c, "lo"), Ranges: []LockRange{x(0, 10)}})
	if got, want := f.expires(t, c.Client), 160*time.Second+leasePeriod; got != want {
		t.Errorf("after a lock at 160s, the lease ends at %v, want %v", got, want)
	}
	f.pass(t, 80*time.Second)
	if _, err := f.Locks().TestLock(ctx, c, file, owner(c, "lo"), br(20, 10), true); err != nil {
		t.Fatalf("TestLock: %v", err)
	}
	if got, want := f.expires(t, c.Client), 240*time.Second+leasePeriod; got != want {
		t.Errorf("after a test of a lock at 240s, the lease ends at %v, want %v", got, want)
	}
}

// A marked call renews its holder's lease once its step's own checks of the
// reference and the principal pass, and never when they refuse it: at an
// older or newer sequence, through an open its owner has not confirmed, as a
// confirm of an owner with nothing to confirm, as a nil-owner unlock or a
// lock for the state's owner through an open, or, naming the client, as
// another principal.
func TestACallRefusedForItsReferenceRenewsNothing(t *testing.T) {
	type state struct {
		f            *fixture
		c            Caller
		file, other  FileKey
		opened, held OpenRef // the confirmed open, and its lock state at seq 2
		unconfirmed  OpenRef // an open of another owner, not yet confirmed
	}
	at := func(r OpenRef, seq uint32) OpenRef {
		r.State.Seq = seq
		return r
	}
	for name, c := range map[string]struct {
		call func(s state) error
		want error // nil: served
	}{
		"a read through the open": {func(s state) error {
			return s.f.Checks().CheckIO(ctx, holderOf(s.c), s.file, s.opened, br(0, 1), rd)
		}, nil},
		"an anonymous read naming the client": {func(s state) error {
			return s.f.Checks().CheckIO(ctx, s.c, s.file, OpenRef{Kind: RefAnonymous, Handle: handle(s.file.ID)}, br(40, 1), rd)
		}, nil},
		"a read at a newer sequence": {func(s state) error {
			return s.f.Checks().CheckIO(ctx, holderOf(s.c), s.file, at(s.opened, 9), br(0, 1), rd)
		}, ErrBadState},
		"a read at an older sequence": {func(s state) error {
			return s.f.Checks().CheckIO(ctx, holderOf(s.c), s.file, at(s.opened, 1), br(0, 1), rd)
		}, ErrOldState},
		"a read through an unconfirmed open": {func(s state) error {
			return s.f.Checks().CheckIO(ctx, holderOf(s.c), s.other, s.unconfirmed, br(0, 1), rd)
		}, ErrBadState},
		"a read through the lock state": {func(s state) error {
			return s.f.Checks().CheckIO(ctx, holderOf(s.c), s.file, s.held, br(0, 1), rd)
		}, nil},
		"a read through the lock state at an older sequence": {func(s state) error {
			return s.f.Checks().CheckIO(ctx, holderOf(s.c), s.file, at(s.held, 1), br(0, 1), rd)
		}, ErrOldState},
		"a downgrade": {func(s state) error {
			_, err := s.f.Opens().Downgrade(ctx, holderOf(s.c), s.opened, num(4), rd|wr, 0)
			return err
		}, nil},
		"a downgrade at a newer sequence": {func(s state) error {
			_, err := s.f.Opens().Downgrade(ctx, holderOf(s.c), at(s.opened, 9), num(4), rd, 0)
			return err
		}, ErrBadState},
		"a confirm": {func(s state) error {
			_, err := s.f.Opens().ConfirmOpen(ctx, holderOf(s.c), s.unconfirmed, num(2))
			return err
		}, nil},
		"a confirm of a confirmed owner": {func(s state) error {
			_, err := s.f.Opens().ConfirmOpen(ctx, holderOf(s.c), s.opened, num(4))
			return err
		}, ErrBadState},
		"a numbered close of an unconfirmed open": {func(s state) error {
			_, err := s.f.Opens().Close(ctx, holderOf(s.c), s.unconfirmed, num(2))
			return err
		}, ErrBadState},
		"a close": {func(s state) error {
			_, err := s.f.Opens().Close(ctx, holderOf(s.c), s.opened, num(4))
			return err
		}, nil},
		"a close at an older sequence": {func(s state) error {
			_, err := s.f.Opens().Close(ctx, holderOf(s.c), at(s.opened, 1), num(4))
			return err
		}, ErrOldState},
		"a nil-owner unlock": {func(s state) error {
			_, err := s.f.Locks().Unlock(ctx, holderOf(s.c), s.file, s.held, nil, []ByteRange{br(0, 10)}, num(3), nil)
			return err
		}, nil},
		"a nil-owner unlock through the open": {func(s state) error {
			_, err := s.f.Locks().Unlock(ctx, holderOf(s.c), s.file, s.opened, nil, []ByteRange{br(0, 10)}, num(3), nil)
			return err
		}, ErrBadState},
		"a nil-owner unlock at an older sequence": {func(s state) error {
			_, err := s.f.Locks().Unlock(ctx, holderOf(s.c), s.file, at(s.held, 1), nil, []ByteRange{br(0, 10)}, num(3), nil)
			return err
		}, ErrOldState},
		"a marked lock through the open": {func(s state) error {
			_, err := s.f.Locks().Lock(ctx, holderOf(s.c), s.file, LockReq{StateOwner: true, Open: s.opened, Ranges: []LockRange{x(40, 10)}, Seqs: num(3)})
			return err
		}, ErrBadState},
		"a change through the open": {func(s state) error {
			return s.f.Checks().CheckChange(ctx, holderOf(s.c), s.file, &s.opened, ChangeAttrs)
		}, nil},
		"a change through the open by another principal naming the client": {func(s state) error {
			who := Caller{Client: s.c.Client, Principal: entity.NewUser(), Caps: caps.NFSv4Caps}
			return s.f.Checks().CheckChange(ctx, who, s.file, &s.opened, ChangeAttrs)
		}, ErrNotYours},
		"a change through the lock state": {func(s state) error {
			return s.f.Checks().CheckChange(ctx, holderOf(s.c), s.file, &s.held, ChangeAttrs|ChangeSize)
		}, nil},
		"a change through the lock state at an older sequence": {func(s state) error {
			older := at(s.held, 1)
			return s.f.Checks().CheckChange(ctx, holderOf(s.c), s.file, &older, ChangeAttrs)
		}, ErrOldState},
		"a change through the lock state by another principal naming the client": {func(s state) error {
			who := Caller{Client: s.c.Client, Principal: entity.NewUser(), Caps: caps.NFSv4Caps}
			return s.f.Checks().CheckChange(ctx, who, s.file, &s.held, ChangeAttrs)
		}, ErrNotYours},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			cl := f.caller(t, nfs("c", 1, entity.NewUser()))
			s := state{f: f, c: cl, file: in(5), other: in(5)}
			o := f.mustOpen(t, cl, s.file, OpenRequest{Access: rd | wr, Owner: owner(cl, "oo"), Seqs: num(1)})
			if _, err := f.Opens().ConfirmOpen(ctx, cl, refOf(o), num(2)); err != nil {
				t.Fatal(err)
			}
			s.opened = at(refOf(o), 0)
			lr := f.mustLock(t, cl, s.file, LockReq{Owner: owner(cl, "lo"), Open: s.opened, Ranges: []LockRange{x(0, 10)}, Seqs: Seqs{Owner: ptr(uint32(3)), NewOwner: 1}})
			s.held = OpenRef{Kind: RefLocked, State: lr.Ref}
			if _, err := f.lock(cl, s.file, LockReq{StateOwner: true, Open: s.held, Ranges: []LockRange{x(20, 10)}, Seqs: num(2)}); err != nil {
				t.Fatal(err)
			}
			s.held = at(s.held, 0)
			u := f.mustOpen(t, cl, s.other, OpenRequest{Access: rd, Owner: owner(cl, "new"), Seqs: num(1)})
			s.unconfirmed = at(refOf(u), 0)

			f.pass(t, 80*time.Second)
			err := c.call(s)
			if c.want == nil && err != nil || c.want != nil && !errors.Is(err, c.want) {
				t.Fatalf("%s: %v, want %v", name, err, c.want)
			}
			want := leasePeriod // as Connect armed it
			if c.want == nil {
				want = 80*time.Second + leasePeriod
			}
			if got := f.expires(t, cl.Client); got != want {
				t.Errorf("after %s answered %v at 80s, the lease ends at %v, want %v", name, err, got, want)
			}
		})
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
