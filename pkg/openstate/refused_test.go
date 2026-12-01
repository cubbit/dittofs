package openstate

import (
	"errors"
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
