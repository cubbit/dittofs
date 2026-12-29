package vfs

import (
	"context"

	"github.com/cubbit/dittofs/internal/vfs/authz"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The Locking area's byte-range locks. Each is admitted to the share its
// handle names and runs under the file's admission lock, the one every read
// and write holds from its conflict check to its I/O, so a lock is ordered
// wholly before or after each of them. Open state decides the rest: the
// owner's client and sequence, the open's opener, grace, and the conflict
// with every protocol's locks. A lock that waits holds nothing here: it is
// answered ErrBlocked at once, and its end reaches the client through
// LockWaitOver.
//
// decision: a lock under no open, NLM's, is decided as RFC 19 §3.8's: read
// data or ownership of the file, within the caller's share access, for a
// shared range, an exclusive one or a test alike. Asking write data for an
// exclusive range would refuse the lock-then-write of a file opened for read
// and later reopened for write. Through an open or a lock state, open state's
// opener check is the whole check, as the open was authorised for its access
// when granted, but for an open named by its ID, an SMB client's, which locks
// and unlocks only where it was granted read data or write data (RFC 22 §7):
// it may have been granted neither, as no NFSv4 open is. An unlock or a cancel
// decides no right of the caller's, as it only gives up what the owner holds.
// The no-open rule moves only with RFC 19 §3.8's; the rest is overturned if a
// client is seen locking through an open a range of access the open was not
// granted.

// Lock takes every range of r, or none, for r's owner on the file ref
// names, or with r.StateOwner for the owner of the lock state ref names, and
// answers the lock state's reference. A conflict is ErrLocked
// naming the holder; a single range asked to wait by callback is recorded
// and answered ErrBlocked. A lock refused before it reaches open state, at
// admission or reading the file, drops the record of a client whose record
// goes once it holds nothing, an NLM host's, if it holds nothing.
func (fs *Filesystem) Lock(ctx context.Context, c vfs.Call, ref vfs.OpenRef, r vfs.LockReq) (vfs.StateRef, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.StateRef{}, err
	}
	defer done()
	a, key, unlock, release, err := fs.lockable(ctx, c, ref, vfs.OpLock)
	if err != nil {
		err = fs.owed(ctx, c, nil, ref, vfs.LockOwner{}, r.Seqs, err)
		if c.Client != 0 {
			fs.clients.Idle(ctx, c.Client) // a notice client's first lock refused here leaves no record, as one open state refuses
		}
		return vfs.StateRef{}, err
	}
	defer release()
	defer unlock()
	res, err := fs.lockState.Lock(ctx, a.who(), key, openstate.LockReq{
		Owner: r.Owner, StateOwner: r.StateOwner, Open: ref, Ranges: r.Ranges, Wait: r.Wait, Seqs: r.Seqs, Reclaim: r.Reclaim, Replay: r.Replay,
	})
	if err == nil && res.Waiting {
		return vfs.StateRef{}, vfs.ErrBlocked
	}
	return res.Ref, openErr(err)
}

// CancelLock drops o's waiter for r on the file ref names, or reports that
// its lock was granted first: an adapter answers a waiting request other
// than as granted only once this has returned.
func (fs *Filesystem) CancelLock(ctx context.Context, c vfs.Call, ref vfs.OpenRef, o vfs.LockOwner, r vfs.ByteRange) (bool, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	a, key, unlock, release, err := fs.lockable(ctx, c, ref, vfs.OpCancelLock)
	if err != nil {
		return false, err
	}
	defer release()
	defer unlock()
	granted, err := fs.lockState.CancelLock(ctx, a.who(), key, o, r)
	return granted, openErr(err)
}

// TestLock is the lock that would refuse o's lock of r on the file ref
// names, or nil; it changes nothing.
func (fs *Filesystem) TestLock(ctx context.Context, c vfs.Call, ref vfs.OpenRef, o vfs.LockOwner, r vfs.ByteRange, exclusive bool) (*vfs.Lock, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	a, key, unlock, release, err := fs.lockable(ctx, c, ref, vfs.OpTestLock)
	if err != nil {
		return nil, err
	}
	defer release()
	defer unlock()
	l, err := fs.lockState.TestLock(ctx, a.who(), key, o, r, exclusive)
	return l, openErr(err)
}

// Unlock releases o's rs in order on the file ref names, a nil o's being
// the owner of the lock state ref names, and answers the lock state's new
// sequence. The waiters it frees are served under the admission lock it
// holds.
func (fs *Filesystem) Unlock(ctx context.Context, c vfs.Call, ref vfs.OpenRef, o *vfs.LockOwner, rs []vfs.ByteRange, q vfs.Seqs, replay *vfs.LockSequence) (uint32, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	a, key, unlock, release, err := fs.lockable(ctx, c, ref, vfs.OpUnlock)
	if err != nil {
		return 0, fs.owed(ctx, c, nil, ref, vfs.LockOwner{}, q, err)
	}
	defer release()
	defer unlock()
	seq, err := fs.lockState.Unlock(ctx, a.who(), key, ref, o, rs, q, replay)
	return seq, openErr(err)
}

// lockable admits a lock call for op through ref, takes the file's
// admission lock and reads the file, answering it as open state keys it. A
// directory holds no byte-range locks: ErrIsDir; nor does a file that holds
// no content, whose lock or test is refused ErrInvalid; each a TypeError.
// Under no open, a lock or a test is decided as read data, or for the file's
// owner as its share access alone; a cancel or an unlock decides nothing.
// Through an open named by its ID, a lock or an unlock is ErrAccess where the
// open was granted neither read data nor write data.
//
// decision: a cancel or an unlock reads the file as system, not as the
// caller, so a caller whose share grant is gone still gives up its locks:
// the store's read authorizes its caller against the grant, and an NLM
// lock, which has no open to close, would otherwise block every other
// client until its host restarts (RFC 19 §3.1's release-only calls).
// Admission still runs, share state, flavour and resolution included, though
// not the client rules' refusal, as for any call that only releases state
// (check), and open state still refuses a caller that is not the lock's
// owner. The read answers only the file's kind and key. Withdraw it if either
// call is made to return file data.
func (fs *Filesystem) lockable(ctx context.Context, c vfs.Call, ref vfs.OpenRef, op vfs.Op) (*admitted, openstate.FileKey, func(), func(), error) {
	releases := op == vfs.OpUnlock || op == vfs.OpCancelLock
	w := hostLock
	if releases {
		w |= releasing
	}
	a, unlock, release, err := fs.opened(ctx, c, ref, w)
	if err != nil {
		return nil, openstate.FileKey{}, nil, nil, err
	}
	fail := func(err error) (*admitted, openstate.FileKey, func(), func(), error) {
		unlock()
		release()
		return nil, openstate.FileKey{}, nil, nil, err
	}
	as := a.caller.Identity
	if releases {
		as = system
	}
	f, err := fs.meta.Files().Get(ctx, as, ref.Handle)
	if err != nil {
		return fail(storeErr(err))
	}
	if err := content(f); err != nil && (f.IsDir() || !releases) {
		return fail(err)
	}
	if ref.Kind == openstate.RefAnonymous && (op == vfs.OpLock || op == vfs.OpTestLock) {
		// The owner asks only what every caller is granted, so its decision
		// is the share grant's alone. Ownership is judged on the squashed
		// principal, so root squashed to nobody needs read data of its own file.
		want := entity.ReadData
		if f.Owner == a.caller.Principal {
			want = entity.ReadAttributes
		}
		if err := fs.authz.Decide(ctx, a.caller, op, ref.Handle, nil, nil, want); err != nil {
			return fail(storeErr(err))
		}
	}
	if op == vfs.OpLock || op == vfs.OpUnlock {
		grant, err := fs.grantOf(ctx, a, vfs.Target{H: ref.Handle, Open: &ref})
		if err != nil {
			return fail(err)
		}
		if grant != nil && !authz.Holds(*grant, entity.ReadData) && !authz.Holds(*grant, entity.WriteData) {
			return fail(vfs.ErrAccess)
		}
	}
	return a, keyOf(f), unlock, release, nil
}
