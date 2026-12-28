package smb_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// A LOCK that conflicts and need not fail at once waits, and is answered success once
// the range is free: under the AsyncId it was told, and holding the lock. An unlock of
// a range the open holds no lock of, sent meanwhile, ends nothing (RFC 22 §7). Catches
// a grant that never reaches the client, which waits for ever, and a wait an unlock
// ends.
func TestAWaitingLockIsGranted(t *testing.T) {
	for name, flags := range map[string]uint32{"exclusive": lockExclusive, "shared": lockShared} {
		t.Run(name, func(t *testing.T) {
			c := contend(t)
			q := c.on(cmdLock, c.element(contended, flags)...)
			c.sends(t, q)
			told := recv(t, c.Client)
			if len(told) != 1 || told[0].Status != statusPending || told[0].Async == 0 {
				t.Fatalf("a LOCK of a range another machine holds was answered %+v, want STATUS_PENDING under an AsyncId", told)
			}
			c.locks(t, 0)
			c.frees(t)
			if rs := recv(t, c.Client); len(rs) != 1 || rs[0].Status != 0 || rs[0].ID != q.ID || rs[0].Async != told[0].Async || !c.Signed(rs[0]) || !slices.Equal(rs[0].Body, empty) {
				t.Fatalf("once the range was free it was answered %+v, want a signed success under AsyncId %d", rs, told[0].Async)
			}
			<-c.words.taken
			if err := c.takes(t); !errors.Is(err, vfs.ErrLocked) {
				t.Errorf("the other machine's lock of the range the client was granted: %v, want %v", err, vfs.ErrLocked)
			}
			c.locks(t, 1)
			c.leavesNothing(t)
		})
	}
}

// ending is a way a waiting LOCK ends, and what its requests are answered.
type ending struct {
	// end ends the wait of q and returns what the requests it sent are answered.
	end func(t *testing.T, c *contest, q smbclient.Request) map[uint64]uint32
	// refused is q's answer where no lock was granted, and granted where one was.
	refused, granted uint32
	// holds is how many locks of the range the client has where one was granted:
	// none left where its open has ended.
	holds int
	// told is an end the service tells of, which has dropped the wait itself.
	told bool
	// gone is an end after which the other machine reaches the file no more, or
	// one the service was not asked for.
	gone bool
}

// sent is the statuses of requests that end sent.
func sent(status uint32, rs ...smbclient.Request) map[uint64]uint32 {
	m := map[uint64]uint32{}
	for _, r := range rs {
		m[r.ID] = status
	}
	return m
}

// endings is every way a waiting LOCK ends but its grant and its connection's end
// (RFC 22 §7).
func endings() map[string]ending {
	another := func(r vfs.ByteRange, flags, status uint32) func(*testing.T, *contest, smbclient.Request) map[uint64]uint32 {
		return func(t *testing.T, c *contest, _ smbclient.Request) map[uint64]uint32 {
			q := c.on(cmdLock, c.element(r, flags)...)
			c.sends(t, q)
			return sent(status, q)
		}
	}
	ends := func(cmd uint16) func(*testing.T, *contest, smbclient.Request) map[uint64]uint32 {
		return func(t *testing.T, c *contest, _ smbclient.Request) map[uint64]uint32 {
			q := c.on(cmd, empty...)
			c.sends(t, q)
			return sent(0, q)
		}
	}
	return map[string]ending{
		"its CANCEL": {end: func(t *testing.T, c *contest, q smbclient.Request) map[uint64]uint32 {
			send(t, c.Client, c.cancel(q))
			return nil
		}, refused: statusCancelled, holds: 1},
		"a LOCK of the same range that is to fail at once": {end: another(contended, lockExclusive|lockFailNow, statusLockNotGranted), refused: statusLockNotGranted, holds: 1},
		"a LOCK of another range":                          {end: another(vfs.ByteRange{Offset: 20, Length: 1}, lockShared, 0), refused: statusLockNotGranted, holds: 1},
		"the CLOSE of its open": {end: func(t *testing.T, c *contest, _ smbclient.Request) map[uint64]uint32 {
			q := c.on(cmdClose, closeOf(c.id)...)
			c.sends(t, q)
			return sent(0, q)
		}, refused: statusRangeNotLocked},
		"the end of its tree":    {end: ends(cmdTreeDisconnect), refused: statusRangeNotLocked},
		"the end of its session": {end: ends(cmdLogoff), refused: statusRangeNotLocked},
		"the end of its share": {end: func(t *testing.T, c *contest, _ smbclient.Request) map[uint64]uint32 {
			c.lending.svc.RemoveShare(t, c.lending.svc.Store.Share.ID)
			return nil
		}, refused: statusNetworkNameDeleted, granted: statusNetworkNameDeleted, told: true, gone: true},
		"an administrator's word": {end: func(t *testing.T, c *contest, _ smbclient.Request) map[uint64]uint32 {
			c.lending.svc.Revoke(t, c.call.Client)
			return nil
		}, refused: statusRangeNotLocked, granted: statusRangeNotLocked, told: true},
	}
}

// A wait that ends with no lock is answered why, once the service has dropped it: no
// lock is granted after, to a client that was told there is none. Catches an answer
// before the wait is taken back, a wait that nothing answers, and a later grant that
// keeps every other client out of a range nobody uses.
func TestAWaitThatEndsWithNoLock(t *testing.T) {
	for name, by := range endings() {
		t.Run(name, func(t *testing.T) {
			c := contend(t)
			q := c.waits(t, contended, lockExclusive)
			want := by.end(t, c, q)
			if want == nil {
				want = map[uint64]uint32{}
			}
			want[q.ID] = by.refused
			c.answered(t, want)
			if n := c.withdrawals(); (n == 0) != by.told {
				t.Errorf("the service was asked for the wait back %d times; want none, %t, where it dropped the wait itself", n, by.told)
			}
			if !by.gone {
				c.frees(t)
				c.leavesNothing(t)
			}
		})
	}
}

// A lock granted before its wait was ended is the client's: the request is answered
// success, unless the lock went with the client's state, and the service's word of the
// grant, which comes later, answers nothing more. Catches a client told it has no lock
// that holds one, which it never gives back, and one told it has a lock that is gone.
func TestAGrantThatCameFirstIsAnswered(t *testing.T) {
	for name, by := range endings() {
		t.Run(name, func(t *testing.T) {
			c := contend(t)
			open := c.words.over.holds(t)
			q := c.waits(t, contended, lockExclusive)
			c.frees(t)
			<-c.words.over.came // the lock is granted, and the server hears of it only once the gate opens
			want := by.end(t, c, q)
			if want == nil {
				want = map[uint64]uint32{}
			}
			want[q.ID] = by.granted
			c.answered(t, want)
			open()
			<-c.words.taken
			switch {
			case by.holds > 0:
				c.locks(t, by.holds)
			case !by.gone:
				c.leavesNothing(t)
			}
		})
	}
}

// A withdrawal the service is too busy for is sent again until it is taken, and the
// request answered only then. Catches a wait left behind by one that failed, granted
// later to no one.
func TestAWithdrawalIsSentAgain(t *testing.T) {
	c := contend(t)
	q := c.waits(t, contended, lockExclusive)
	c.calls.delays.Store(2)
	send(t, c.Client, c.cancel(q))
	c.answered(t, sent(statusCancelled, q))
	c.frees(t)
	c.leavesNothing(t)
}

// The service's word that a wait is over with no lock, for a grant it could not keep,
// and the end of a client's lease answer the request too. Catches a request that no
// one answers.
func TestTheServicesWordEndsAWait(t *testing.T) {
	for name, tc := range map[string]struct {
		says func(c *contest)
		want uint32
	}{
		"a grant it could not keep": {func(c *contest) {
			if _, err := c.words.LockWaitOver(t.Context(), c.waiter(contended), false); err != nil {
				t.Error(err)
			}
		}, statusLockNotGranted},
		"the end of the client's lease": {func(c *contest) {
			c.words.Revoked(t.Context(), vfs.Revocation{Client: c.call.Client, Reason: vfs.RevokedLeaseExpired})
		}, statusRangeNotLocked},
	} {
		t.Run(name, func(t *testing.T) {
			c := contend(t)
			q := c.waits(t, contended, lockExclusive)
			tc.says(c)
			c.answered(t, sent(tc.want, q))
		})
	}
}

// Another client's end leaves the client's wait as it is. Catches every waiting LOCK
// of the server ended with one client's state.
func TestAnotherClientsEndLeavesAWait(t *testing.T) {
	c := contend(t)
	q := c.waits(t, contended, lockExclusive)
	c.words.Revoked(t.Context(), vfs.Revocation{Client: c.other.Client, Reason: vfs.RevokedByAdmin})
	c.frees(t)
	c.answered(t, sent(0, q))
}

// The server remembers an open only while a LOCK waits on it: the end of its client's
// state, which closes every open remembered, then finds none. Catches one entry left
// for each open that ever waited, or could have.
func TestNoOpenIsRememberedPastItsWait(t *testing.T) {
	for name, before := range map[string]func(t *testing.T, c *contest){
		"a wait that was granted": func(t *testing.T, c *contest) {
			q := c.waits(t, contended, lockExclusive)
			c.frees(t)
			c.answered(t, sent(0, q))
		},
		"a LOCK that did not wait": func(t *testing.T, c *contest) {
			c.frees(t)
			if r := c.asks(t, cmdLock, c.tree, c.element(contended, lockExclusive)); r.Status != 0 {
				t.Fatalf("a LOCK of a free range was answered %#x, want a success", r.Status)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := contend(t)
			before(t, c)
			c.words.Revoked(t.Context(), vfs.Revocation{Client: c.call.Client, Reason: vfs.RevokedByAdmin})
			c.locks(t, 1)
			if r := c.asks(t, cmdLock, c.tree, c.element(contended, lockShared)); r.Status != 0 {
				t.Errorf("the open's next LOCK was answered %#x, want a success", r.Status)
			}
		})
	}
}

// waiter is the service's name for the client's wait for r.
func (c *contest) waiter(r vfs.ByteRange) vfs.LockWaiter {
	return vfs.LockWaiter{Owner: protocol.Open{Ref: c.ref}.LockOwner(c.call.Client), Open: uint64(c.ref.Open), Range: vfs.LockRange{ByteRange: r, Exclusive: true}}
}

// The word of an earlier wait never tells the client that a later one was granted,
// whoever holds the range by then. It may end a wait for the same range, whose lock is
// then not granted after, and leaves one for another range (RFC 22 §7). Catches the
// answer of one request given to another: a client that writes under a lock it does
// not hold.
func TestAWordOfAnEarlierWait(t *testing.T) {
	for name, tc := range map[string]struct {
		next vfs.ByteRange
		ends bool
	}{
		"the same range": {contended, true},
		"another range":  {vfs.ByteRange{Offset: 5, Length: 10}, false}, // half of it the other machine's
	} {
		t.Run(name, func(t *testing.T) {
			c := contend(t)
			open := c.words.over.holds(t)
			first := c.waits(t, contended, lockExclusive)
			c.frees(t)
			<-c.words.over.came
			send(t, c.Client, c.cancel(first))
			c.answered(t, sent(0, first)) // granted before its CANCEL
			c.locks(t, 1)
			if err := c.takes(t); err != nil {
				t.Fatal(err)
			}
			second := c.waits(t, tc.next, lockExclusive)
			open()
			<-c.words.taken
			if tc.ends {
				c.answered(t, sent(statusLockNotGranted, second))
				c.frees(t)
				c.leavesNothing(t)
				return
			}
			c.frees(t)
			c.answered(t, sent(0, second))
			if r := c.asks(t, cmdLock, c.tree, c.element(tc.next, lockUnlock)); r.Status != 0 {
				t.Errorf("the unlock of the second lock was answered %#x, want a success", r.Status)
			}
			c.leavesNothing(t)
		})
	}
}

// An open whose LOCK waits for a range may have the same LOCK sent again, as a client
// that heard nothing does. It is a new request: the first is answered, and the grant
// answers the second alone. Catches two requests on one wait, one of them answered by
// no one.
func TestALockSentAgainWhileItWaits(t *testing.T) {
	c := contend(t)
	first := c.waits(t, contended, lockExclusive)
	second := c.on(cmdLock, c.element(contended, lockExclusive)...)
	c.sends(t, second)
	c.answered(t, sent(statusLockNotGranted, first))
	// The first is answered before the second's wait begins, so its grant may come at once.
	c.frees(t)
	c.answered(t, sent(0, second))
	c.locks(t, 1)
	c.leavesNothing(t)
}

// A CANCEL that comes while its LOCK already gives way to the open's next one ends
// that LOCK alone. Catches a cancel that drops the wait of a request its client did
// not name.
func TestACancelLeavesTheNextLocksWait(t *testing.T) {
	c := contend(t)
	first := c.waits(t, contended, lockExclusive)
	came, on := make(chan struct{}, 2), make(chan struct{})
	c.calls.withdraws = func() {
		came <- struct{}{}
		<-on
	}
	second := c.on(cmdLock, c.element(contended, lockExclusive)...)
	c.sends(t, second)
	<-came
	send(t, c.Client, c.cancel(first))
	c.locks(t, 0) // answered after the CANCEL was read
	close(on)
	got := map[uint64]uint32{}
	for len(got) < 2 {
		for _, r := range recv(t, c.Client) {
			got[r.ID] = r.Status
		}
	}
	// The first may have given way before its CANCEL reached it.
	if st := got[first.ID]; (st != statusCancelled && st != statusLockNotGranted) || got[second.ID] != statusPending {
		t.Fatalf("the two LOCKs were answered %#x, want the first cancelled or not granted, and the second STATUS_PENDING", got)
	}
	c.frees(t)
	c.answered(t, sent(0, second))
	c.locks(t, 1)
}

// The service may grant a lock, and say so, before the server has put its request off.
// Catches a word that finds no request and is dropped, and the request then answered
// by no one.
func TestAGrantBeforeItsRequestWaits(t *testing.T) {
	c := contend(t)
	c.calls.blocked = func() {
		c.frees(t)
		<-c.words.over.came
	}
	q := c.on(cmdLock, c.element(contended, lockExclusive)...)
	c.sends(t, q)
	c.answered(t, sent(0, q))
	c.locks(t, 1)
	c.leavesNothing(t)
}

// A LOCK that would wait before the last member of a chain can't be put off: it is
// STATUS_INTERNAL_ERROR with its wait taken back, or success where the lock was granted
// first, and the member after it runs (RFC 22 §16.5). Catches a wait left behind, whose
// lock no request ever hears of.
func TestALockThatCannotWait(t *testing.T) {
	for name, granted := range map[string]bool{"not granted": false, "granted first": true} {
		t.Run(name, func(t *testing.T) {
			c := contend(t)
			want := uint32(statusInternalError)
			if granted {
				want, c.calls.blocked = 0, func() { c.frees(t) }
			}
			q, last := c.on(cmdLock, c.element(contended, lockExclusive)...), c.on(cmdLock, c.element(vfs.ByteRange{Offset: 20, Length: 1}, lockShared|lockFailNow)...)
			send(t, c.Client, c.Encode(q, last))
			c.answered(t, map[uint64]uint32{q.ID: want, last.ID: 0})
			if granted {
				<-c.words.taken
				c.locks(t, 1)
			} else {
				c.frees(t)
			}
			c.leavesNothing(t)
		})
	}
}

// A connection that ends takes its waits with it, and a drain does: neither is answered,
// but for a lock granted before a drain ended its wait (RFC 22 §7, §16.5). Catches a wait
// that outlives its client and is then granted to no one.
func TestAWaitEndsWithItsConnection(t *testing.T) {
	t.Run("closed", func(t *testing.T) {
		c := contend(t)
		c.waits(t, contended, lockExclusive)
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		<-c.calls.withdrawn
		c.frees(t)
		c.leavesNothing(t)
	})
	for name, granted := range map[string]bool{"drained": false, "drained after its grant": true} {
		t.Run(name, func(t *testing.T) {
			c := contend(t)
			open := c.words.over.holds(t)
			q := c.waits(t, contended, lockExclusive)
			if granted {
				c.frees(t)
				<-c.words.over.came
			}
			stopped := make(chan error, 1)
			go func() { stopped <- c.srv.Stop(context.Background()) }()
			if granted {
				c.answered(t, sent(0, q))
			}
			if err := closed(c.Client); err != nil {
				t.Errorf("a client whose LOCK waited as the drain began: %v", err)
			}
			open()
			if err := <-stopped; err != nil {
				t.Error(err)
			}
			if !granted {
				c.frees(t)
			}
			c.leavesNothing(t)
		})
	}
}

// A client whose state was released, and whose server has not heard of it yet, has its
// waiting LOCK answered as one with no lock, whatever ends the wait first. Catches a
// grant answered success whose lock went with the client, and a request left unanswered.
func TestAWaitOfAReleasedClient(t *testing.T) {
	t.Run("its CANCEL", func(t *testing.T) {
		c := contend(t)
		open := c.words.released.holds(t)
		q := c.waits(t, contended, lockExclusive)
		c.lending.svc.Revoke(t, c.call.Client)
		<-c.words.released.came
		send(t, c.Client, c.cancel(q))
		c.answered(t, sent(statusCancelled, q))
		open()
	})
	t.Run("the word of its grant", func(t *testing.T) {
		c := contend(t)
		over, released := c.words.over.holds(t), c.words.released.holds(t)
		q := c.waits(t, contended, lockExclusive)
		c.frees(t)
		<-c.words.over.came
		c.lending.svc.Revoke(t, c.call.Client)
		<-c.words.released.came
		over()
		c.answered(t, sent(statusLockNotGranted, q))
		released()
		c.leavesNothing(t)
	})
}

// A LOCK over another client's lease waits until that client has answered its break
// (RFC 22 §7). Catches a lock granted over what the other client still caches.
func TestALockWaitsForABreak(t *testing.T) {
	c := contend(t)
	if _, err := c.lending.svc.Close(t.Context(), c.other, c.theirs, vfs.Seqs{}); err != nil { // and its lock with it
		t.Fatal(err)
	}
	res := opens(t, c.lending.svc, c.other, c.file, key, nil, vfs.GrantRead|vfs.GrantHandle)
	q := c.waits(t, contended, lockExclusive)
	if err := c.lending.svc.AckRecall(t.Context(), c.other, res.Grant.ID, vfs.GrantNone); err != nil {
		t.Fatal(err)
	}
	c.answered(t, sent(0, q))
	c.locks(t, 1)
}

// races is how many times each race of a wait's end is run.
const races = 1000

// What ends a wait may meet the grant at any point of either. Each request is answered
// once, and the client holds a lock for each success it was answered and no other.
// Catches a lock that no request was told of, a success with no lock, and a request
// that is never answered.
func TestAWaitsEndMeetsItsGrant(t *testing.T) {
	// meets runs end beside the other machine's unlock, races times, and counts the
	// LOCKs answered success: those of the requests end returns, and the waiting one.
	meets := func(t *testing.T, end func(c *contest, q smbclient.Request) (locks, others []smbclient.Request)) {
		c := contend(t)
		for i := range races {
			q := c.waits(t, contended, lockExclusive)
			freed := make(chan struct{})
			go func() {
				defer close(freed)
				c.frees(t)
			}()
			locks, others := end(c, q)
			<-freed
			got := c.answers(t, 1+len(locks)+len(others))
			n := 0
			for _, l := range append(locks, q) {
				if got[l.ID] == 0 {
					n++
				}
			}
			for _, o := range others {
				if got[o.ID] != 0 {
					t.Fatalf("round %d: a request beside the LOCK was answered %#x, want a success", i, got[o.ID])
				}
			}
			if len(others) > 0 { // which ended the open, and its locks with it
				c.tree = c.connects(t, c.lending.svc.Store.Share.Name)
				c.reopens(t)
			} else {
				c.locks(t, n)
			}
			c.leavesNothing(t)
			if err := c.takes(t); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Run("its CANCEL", func(t *testing.T) {
		meets(t, func(c *contest, q smbclient.Request) (_, _ []smbclient.Request) {
			send(t, c.Client, c.cancel(q))
			return nil, nil
		})
	})
	for name, flags := range map[string]uint32{
		"a LOCK of the same type at once": lockExclusive | lockFailNow,
		"a LOCK of the other type":        lockShared | lockFailNow,
	} {
		t.Run(name, func(t *testing.T) {
			meets(t, func(c *contest, _ smbclient.Request) (locks, _ []smbclient.Request) {
				next := c.on(cmdLock, c.element(contended, flags)...)
				c.sends(t, next)
				return []smbclient.Request{next}, nil
			})
		})
	}
	t.Run("the end of its tree beside another LOCK", func(t *testing.T) {
		meets(t, func(c *contest, _ smbclient.Request) (locks, others []smbclient.Request) {
			next, gone := c.on(cmdLock, c.element(contended, lockExclusive)...), c.on(cmdTreeDisconnect, empty...)
			c.sends(t, next, gone)
			return []smbclient.Request{next}, []smbclient.Request{gone}
		})
	})
}
