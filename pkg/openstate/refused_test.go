package openstate

import (
	"errors"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// next is the number o's next request must carry, and whether o has a
// sequence at all.
func (f *fixture) next(o LockOwner, locks bool) (uint32, bool) {
	k := opensOwner(o)
	if locks {
		k = locksOwner(o)
	}
	f.smu.Lock()
	defer f.smu.Unlock()
	s, ok := f.seqs[k]
	return s.Next, ok
}

// Refused advances an owner's sequence for a refusal outside RFC 14 §2.8's
// exempt kinds, and keeps it for each of them, by the cause it is given; a
// number out of sequence is ErrBadSeqID and moves nothing.
func TestRefusedAdvancesByItsCause(t *testing.T) {
	for name, c := range map[string]struct {
		cause    error
		advances bool
	}{
		"ErrStaleClient": {ErrStaleClient, false},
		"ErrStaleState":  {ErrStaleState, false},
		"ErrBadState":    {ErrBadState, false},
		"ErrNotYours":    {ErrNotYours, false},
		"ErrBadSeqID":    {ErrBadSeqID, false},
		"ErrInvalid":     {ErrInvalid, true},
		"ErrAccess":      {ErrAccess, true},
		"ErrRevoked":     {&RevokedError{RevokedByAdmin}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			a := f.caller(t, nfs("a", 1, entity.NewUser()))
			oo := owner(a, "oo")
			o := f.mustOpen(t, a, anyFile(), OpenRequest{Access: rd, Owner: oo, Seqs: num(1)})
			if _, err := f.Opens().ConfirmOpen(ctx, a, refOf(o), num(2)); err != nil {
				t.Fatal(err)
			}
			if err := f.Opens().Refused(ctx, a, OpenRef{}, oo, num(3), c.cause); err != nil {
				t.Fatalf("Refused: %v", err)
			}
			want := uint32(3)
			if c.advances {
				want = 4
			}
			if got, _ := f.next(oo, false); got != want {
				t.Errorf("after a refusal %v at 3, the owner's next number is %d, want %d", c.cause, got, want)
			}
			if err := f.Opens().Refused(ctx, a, OpenRef{}, oo, num(9), ErrInvalid); !errors.Is(err, ErrBadSeqID) {
				t.Errorf("a refusal at a number out of sequence: %v, want ErrBadSeqID", err)
			}
			if got, _ := f.next(oo, false); got != want {
				t.Errorf("after a refusal out of sequence, the owner's next number is %d, want %d", got, want)
			}
		})
	}
}

// A refusal naming no owner but a reference moves the owner that reference's
// state numbers its requests by: an open's owner of opens, through the open,
// for a lock introducing a lock owner, which gets no sequence, and a lock
// state's owner of locks through the lock state. A new owner of opens gets
// none, and another principal's reference, marked, moves nothing.
func TestRefusedMovesTheOwnerItsReferenceNames(t *testing.T) {
	f := newFixture(t)
	a := f.caller(t, nfs("a", 1, entity.NewUser()))
	oo, lo := owner(a, "oo"), owner(a, "lo")
	file := anyFile()
	o := f.mustOpen(t, a, file, OpenRequest{Access: rd, Owner: oo, Seqs: num(1)})
	if _, err := f.Opens().ConfirmOpen(ctx, a, refOf(o), num(2)); err != nil {
		t.Fatal(err)
	}
	introducing := Seqs{Owner: ptr(uint32(3)), NewOwner: 1}
	if err := f.Opens().Refused(ctx, a, refOf(o), LockOwner{}, introducing, ErrInvalid); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.next(oo, false); got != 4 {
		t.Errorf("after a lock introducing an owner refused at 3, the owner of opens' next number is %d, want 4", got)
	}
	if _, ok := f.next(lo, true); ok {
		t.Error("a refused lock introducing an owner gave the owner of locks a sequence")
	}
	res := f.mustLock(t, a, file, LockReq{Owner: lo, Open: refOf(o), Ranges: []LockRange{x(0, 10)}, Seqs: Seqs{Owner: ptr(uint32(4)), NewOwner: 1}})
	byLock := OpenRef{Kind: RefLocked, State: res.Ref}
	byLock.State.Seq = 0
	if err := f.Opens().Refused(ctx, holderOf(a), byLock, LockOwner{}, num(2), ErrInvalid); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.next(lo, true); got != 3 {
		t.Errorf("after an unlock refused at 2 through the lock state, the owner of locks' next number is %d, want 3", got)
	}
	stranger := entity.NewUser()
	for _, who := range []Caller{holderOf(Caller{Principal: stranger}), {Client: a.Client, Principal: stranger, Caps: a.Caps}} {
		if err := f.Opens().Refused(ctx, who, byLock, LockOwner{}, num(3), ErrInvalid); err != nil {
			t.Fatal(err)
		}
		if got, _ := f.next(lo, true); got != 3 {
			t.Errorf("after another principal's refusal through the lock state, marked %v, the owner of locks' next number is %d, want 3", who.ByHolder, got)
		}
	}

	fresh := owner(a, "fresh")
	if err := f.Opens().Refused(ctx, a, OpenRef{Kind: RefAnonymous}, fresh, num(7), ErrInvalid); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.next(fresh, false); ok {
		t.Error("a refused first open of a new owner gave it a sequence")
	}
}

// An open refused ErrStaleClient, its client's lease ended, advances
// nothing, as the step's own refusal of it does.
func TestAnOpenOfAnEndedClientAdvancesNothing(t *testing.T) {
	f := newFixture(t)
	a := f.caller(t, nfs("a", 1, entity.NewUser()))
	oo := owner(a, "oo")
	o := f.mustOpen(t, a, anyFile(), OpenRequest{Access: rd, Owner: oo, Seqs: num(1)})
	if _, err := f.Opens().ConfirmOpen(ctx, a, refOf(o), num(2)); err != nil {
		t.Fatal(err)
	}
	f.pass(t, leasePeriod)
	if _, err := f.open(a, anyFile(), OpenRequest{Access: rd, Owner: oo, Seqs: num(3)}); !errors.Is(err, ErrStaleClient) {
		t.Fatalf("an open past the lease's end: %v, want ErrStaleClient", err)
	}
	if got, _ := f.next(oo, false); got != 3 {
		t.Errorf("after an open refused ErrStaleClient at 3, the owner's next number is %d, want 3", got)
	}
}

// Two requests of one owner, one refused before its step and one served, in
// either order, are each answered at their own number. A refusal arriving
// while the served request is between its check and its answer is ErrDelay
// and moves nothing, as a second numbered request of the owner then is, and
// the served one then moves the owner once; a refusal arriving first moves
// it, and the served request takes the next number.
func TestAnEarlyRefusalKeepsItsOwnersOrder(t *testing.T) {
	f := newFixture(t)
	a := f.caller(t, nfs("a", 1, entity.NewUser()))
	oo := owner(a, "oo")
	o := f.mustOpen(t, a, anyFile(), OpenRequest{Access: rd | wr, Owner: oo, Seqs: num(1)})
	if _, err := f.Opens().ConfirmOpen(ctx, a, refOf(o), num(2)); err != nil {
		t.Fatal(err)
	}

	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.onChecked(func() { once.Do(func() { close(reached); <-release }) })
	served := make(chan error, 1)
	go func() {
		_, err := f.Opens().Downgrade(ctx, a, refOf(o), num(3), rd|wr, 0)
		served <- err
	}()
	<-reached
	var delay *DelayError
	if err := f.Opens().Refused(ctx, a, OpenRef{}, oo, num(3), ErrInvalid); !errors.As(err, &delay) || delay.Cause != DelayConflict {
		t.Errorf("a refusal at 3 while the owner's request at 3 is in flight: %v, want ErrDelay (DelayConflict)", err)
	}
	close(release)
	if err := <-served; err != nil {
		t.Fatalf("the served request at 3: %v", err)
	}
	f.onChecked(nil)
	if got, _ := f.next(oo, false); got != 4 {
		t.Errorf("after the served request at 3 and the refusal it held off, the owner's next number is %d, want 4", got)
	}

	if err := f.Opens().Refused(ctx, a, OpenRef{}, oo, num(4), ErrInvalid); err != nil {
		t.Fatalf("a refusal at 4: %v", err)
	}
	if _, err := f.Opens().Downgrade(ctx, a, refOf(o), num(5), rd|wr, 0); err != nil {
		t.Errorf("the served request at 5, after the refusal at 4: %v", err)
	}
	if got, _ := f.next(oo, false); got != 6 {
		t.Errorf("after a refusal at 4 and a served request at 5, the owner's next number is %d, want 6", got)
	}
}

// A numbered request presenting a reference an administrator revoked is
// ErrRevoked and moves, once, the owner its revoked entry keeps, the one
// that numbers the requests on its state (RFC 14 §2.8 and §5.3). After the
// revoke the owners open and lock again; then a close, a downgrade and a
// confirm of the revoked open, each marked and naming the client, and a lock
// introducing an owner under it, move the owner of opens; a lock and an
// unlock through the revoked lock state move the owner of locks; and a
// refusal before the step moves either owner as its reference names it. A
// number out of sequence is ErrBadSeqID, and a close quoting the revoked
// lock state, even at its owner's number, or one from another principal,
// moves no owner.
func TestARevokedReferenceMovesItsOwner(t *testing.T) {
	f := newFixture(t)
	a := f.caller(t, nfs("a", 1, entity.NewUser()))
	oo, lo := owner(a, "oo"), owner(a, "lo")
	file := anyFile()
	file.Shard = 1
	openAndLock := func(at uint64) (OpenRef, OpenRef) {
		t.Helper()
		o := f.mustOpen(t, a, file, OpenRequest{Access: rd | wr, Owner: oo, Seqs: num(1)})
		if _, err := f.Opens().ConfirmOpen(ctx, a, refOf(o), num(2)); err != nil {
			t.Fatal(err)
		}
		l := f.mustLock(t, a, file, LockReq{Owner: lo, Open: refOf(o), Ranges: []LockRange{x(at, 10)}, Seqs: Seqs{Owner: ptr(uint32(3)), NewOwner: 1}})
		byLock := OpenRef{Kind: RefLocked, State: l.Ref}
		byLock.State.Seq = 0
		return refOf(o), byLock
	}
	opened, locked := openAndLock(0)
	if err := f.Revoke(ctx, a.Client); err != nil {
		t.Fatal(err)
	}
	again, _ := openAndLock(20) // the owners start again: their sequences ended with the revoke
	marked := holderOf(a)

	opensNext, locksNext := uint32(4), uint32(2)
	moves := func(name string, locks bool, err error) {
		t.Helper()
		want, next := &opensNext, oo
		if locks {
			want, next = &locksNext, lo
		}
		if !errors.Is(err, ErrRevoked) {
			t.Errorf("%s at %d: %v, want ErrRevoked", name, *want, err)
		}
		*want++
		if got, _ := f.next(next, locks); got != *want {
			t.Errorf("after %s, the owner's next number is %d, want %d", name, got, *want)
		}
	}
	for _, who := range []Caller{a, marked} {
		_, err := f.Opens().Close(ctx, who, opened, num(opensNext))
		moves("a close of the revoked open", false, err)
		_, err = f.Opens().Downgrade(ctx, who, opened, num(opensNext), rd, 0)
		moves("a downgrade of the revoked open", false, err)
		_, err = f.Opens().ConfirmOpen(ctx, who, opened, num(opensNext))
		moves("a confirm of the revoked open", false, err)
	}
	_, err := f.lock(a, file, LockReq{Owner: owner(a, "lo2"), Open: opened, Ranges: []LockRange{x(40, 10)}, Seqs: Seqs{Owner: ptr(opensNext), NewOwner: 1}})
	moves("a lock introducing an owner under the revoked open", false, err)
	_, err = f.lock(marked, file, LockReq{StateOwner: true, Open: locked, Ranges: []LockRange{x(40, 10)}, Seqs: num(locksNext)})
	moves("a lock through the revoked lock state", true, err)
	_, err = f.Locks().Unlock(ctx, marked, file, locked, nil, []ByteRange{br(0, 10)}, num(locksNext), nil)
	moves("an unlock through the revoked lock state", true, err)

	for _, r := range []struct {
		ref   OpenRef
		locks bool
	}{{opened, false}, {locked, true}} {
		n, next := opensNext, oo
		if r.locks {
			n, next = locksNext, lo
		}
		if err := f.Opens().Refused(ctx, marked, r.ref, LockOwner{}, num(n), ErrInvalid); err != nil {
			t.Fatalf("Refused through the revoked %v at %d: %v", r.ref.Kind, n, err)
		}
		if got, _ := f.next(next, r.locks); got != n+1 {
			t.Errorf("after a refusal through the revoked %v at %d, the owner's next number is %d, want %d", r.ref.Kind, n, got, n+1)
		}
	}
	opensNext++
	locksNext++

	if _, err := f.Opens().Close(ctx, a, opened, num(99)); !errors.Is(err, ErrBadSeqID) {
		t.Errorf("a close of the revoked open out of sequence: %v, want ErrBadSeqID", err)
	}
	stranger := entity.NewUser()
	for name, c := range map[string]struct {
		who Caller
		ref OpenRef
		n   uint32
	}{
		"quoting the revoked lock state": {a, OpenRef{Kind: RefOpened, State: locked.State}, locksNext},
		"from another principal":         {Caller{Client: a.Client, Principal: stranger, Caps: a.Caps}, opened, opensNext},
		"from another principal, marked": {holderOf(Caller{Principal: stranger}), opened, opensNext},
	} {
		_, _ = f.Opens().Close(ctx, c.who, c.ref, num(c.n))
		if got, _ := f.next(oo, false); got != opensNext {
			t.Errorf("after a close %s at %d, the owner of opens' next number is %d, want %d", name, c.n, got, opensNext)
		}
		if got, _ := f.next(lo, true); got != locksNext {
			t.Errorf("after a close %s, the owner of locks' next number is %d, want %d", name, got, locksNext)
		}
	}
	if _, err := f.Opens().Downgrade(ctx, a, again, num(opensNext), rd|wr, 0); err != nil {
		t.Errorf("the owner's downgrade of its new open at %d: %v, want served", opensNext, err)
	}
}
