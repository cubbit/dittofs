package vfs

import (
	"context"
	"errors"
	"time"

	"github.com/cubbit/dittofs/internal/vfs/authz"
	"github.com/cubbit/dittofs/internal/vfs/lockorder"
	"github.com/cubbit/dittofs/internal/vfs/quota"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The Data area: reads, writes, commits, hole punching and seeking. Each is
// admitted to the share its handle names, judged through the reference it
// carries, and runs under the file's admission lock from that judgement to
// the I/O it admits, so no open, lock or grant that conflicts lands between
// them. A change of content is staged under the file's accept lock too, and
// answered with the WCC read in that one hold. No sync runs under either: a
// commit, a stable write's included, runs once the admission lock is
// released, so an open, a close or a lock on the file never waits on one.
// Copy and clone (copy.go) are the exception: they hold both files'
// admission locks only until the engine has registered the clone, not to
// its I/O, and read the destination's WCC Before under the accept lock then
// and its After once the engine answers, in two holds.

// Read reads the file ref names into dst from off, and answers how many
// verified bytes it read, whether they reach the file's end, and the file as
// the read's judgement found it, in the hold that read the bytes, its access
// time the one the read then stored, if any (accessed). The engine
// may answer n bytes and then the error for the chunk after them; both are
// answered, and the bytes that failed are never padded. The engine writes
// every byte of dst[:n], as vfs.Data's Read promises; past n, dst may hold
// what the engine wrote before it stopped.
func (fs *Filesystem) Read(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, dst []byte) (r vfs.ReadResult, err error) {
	err = fs.held(ctx, c, []entity.FileID{fileOf(ref.Handle)}, func(ctx context.Context) error {
		r, err = fs.read(ctx, c, ref, off, dst)
		return err
	})
	return r, err
}

// read is one attempt of Read, run again by held.
func (fs *Filesystem) read(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, dst []byte) (vfs.ReadResult, error) {
	a, f, unlock, release, err := fs.io(ctx, c, ref, vfs.OpRead, off, int64(len(dst)), false)
	if err != nil {
		return vfs.ReadResult{}, err
	}
	defer release()
	defer unlock()
	if len(dst) == 0 { // a read of no byte returns once judged
		return vfs.ReadResult{EOF: off >= f.Size, File: f}, nil
	}
	n, err := fs.engine.Read(ctx, f.Share, f.ID, off, dst)
	if err == nil {
		f.Access = fs.accessed(ctx, a, f, ref)
	}
	return vfs.ReadResult{N: n, EOF: err == nil && off+int64(n) >= f.Size, File: f}, storeErr(err)
}

// accessAge is how old an access time grows before a read moves it whatever
// the file's other times: a day, as relatime has it.
const accessAge = 24 * time.Hour

// accessStale reports whether a read at now moves f's access time under the
// relative policy: it is not newer than the modify or the change time, or is
// a day old or more. So a file costs one store write per change read back, and
// one a day, never one per read.
//
// decision: a file whose modify time a client set ahead of the clock is
// written on every read until the clock passes it, as under relatime,
// since no access time the server draws is newer. Overturned if
// such files show as a write load.
func accessStale(f vfs.File, now time.Time) bool {
	return !f.Access.After(f.Modify) || !f.Access.After(f.Change) || now.Sub(f.Access) >= accessAge
}

// accessed moves f's access time for a read of it through ref that just
// succeeded, where the share's policy has it move, and answers the one the file then
// has, which the store holds within accessDelay (accessMoves). It asks the caller no right beyond the read's. A file in a read-only
// share, an immutable one and one read through an open that suspends its
// access time (RFC 14 §2.2) keep theirs. It runs under the read's hold of the
// admission lock, so no write lands between the bytes read and the time that
// says they were, and no Suspend between the question and the change.
//
// decision: a move the store refuses, as a full store does, fails nothing:
// the bytes were read. It stays held in memory and is tried again; past the
// bound of those, the time is left where it was and the next read tries again.
func (fs *Filesystem) accessed(ctx context.Context, a *admitted, f vfs.File, ref vfs.OpenRef) time.Time {
	if a.policy.ReadOnly || f.IsImmutable() || !accessStale(f, fs.clock.Now()) ||
		fs.movesAccess != nil && !fs.movesAccess(f.Share) {
		return f.Access
	}
	suspended, err := fs.suspended(ctx, a, f, ref)
	if err != nil || suspended&entity.TimeAccess != 0 {
		return f.Access
	}
	at, err := fs.moveAccess(ctx, ref.Handle, f.Access)
	if err != nil {
		fs.log.Debug("vfs: a read left the access time unmoved", "file", f.ID, "error", err)
		return f.Access
	}
	return at
}

// Write stages src at off in the file ref names, and answers the engine's
// verifier, sampled before the bytes were staged, with the file's WCC. What
// its commit will charge, the bytes it lands in holes and past the size its
// staged writes leave, is reserved against the quotas charging the file's
// owner, group and project before anything changes, and refused ErrQuota at
// once past them. A stable write is answered once the engine's Commit over
// its extent has, which runs after the file's admission lock is released. A Commit answering
// another verifier means a loss may have taken the write between staging and
// the sync, and a client does not consult a stable reply's verifier, so the
// write is answered ErrDelay (DelayCommit) for the client to resend, never
// as stable.
func (fs *Filesystem) Write(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, src []byte, st vfs.Stability) (wr vfs.WriteResult, err error) {
	err = fs.held(ctx, c, []entity.FileID{fileOf(ref.Handle)}, func(ctx context.Context) error {
		wr, err = fs.write(ctx, c, ref, off, src, st)
		return err
	})
	return wr, err
}

// write is one attempt of Write, run again by held.
func (fs *Filesystem) write(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, src []byte, st vfs.Stability) (vfs.WriteResult, error) {
	a, f, unlock, release, err := fs.io(ctx, c, ref, vfs.OpWrite, off, int64(len(src)), true)
	if err != nil {
		return vfs.WriteResult{}, err
	}
	defer release()
	if len(src) == 0 { // a write of no byte returns once judged: nothing reserved, cleared, timed or staged
		unlock()
		// decision: the verifier stays zero, as RFC 17 §5.1 has a write of
		// no byte call no engine Write, the only call that would sample one
		// for it; a copy of no extent still calls the engine's Copy for its
		// own (§5.8). A client comparing the zero against a later Commit's
		// resends no byte, as this write held none. Overturned by RFC 17
		// having a write of no byte answer the sampled verifier.
		return vfs.WriteResult{WCC: vfs.WCC{Before: &f, After: f}}, nil
	}
	suspended, err := fs.suspended(ctx, a, f, ref)
	if err != nil {
		unlock()
		return vfs.WriteResult{}, err
	}
	var res *quota.Reservation
	add, err := fs.charges(ctx, f, off, int64(len(src)))
	if err == nil {
		res, err = fs.reserve(ctx, a, charged(f), entity.Usage{Bytes: add})
	}
	if err != nil {
		unlock()
		return vfs.WriteResult{}, err
	}
	var wr vfs.WriteResult
	opts := WriteOpts{
		Suspend: suspended,
		// The reservation travels with the staged bytes: the engine's Done,
		// on the commit that charges them or on their drop, releases it,
		// never this call's return. A write the engine refused it never
		// calls, so that one is released here.
		Done: res.Release,
	}
	wr.WCC, err = fs.stage(ctx, c, a, ref, f, off, true, func() (err error) {
		wr.Verifier, err = fs.engine.Write(ctx, f.Share, f.ID, off, src, opts)
		return err
	})
	unlock()
	if err != nil {
		res.Release()
		return vfs.WriteResult{}, err
	}
	fs.entryChanged(ctx, a, &ref, f, written(wr.WCC))
	if stable(a, ref, st) {
		var v vfs.Verifier
		if v, _, err = fs.engine.Commit(ctx, f.Share, f.ID, off, int64(len(src))); err == nil && v != wr.Verifier {
			return vfs.WriteResult{}, &vfs.Delay{Cause: vfs.DelayCommit}
		}
	}
	wr.N = len(src)
	return wr, storeErr(err)
}

// charges is what a write of n bytes at off to f charges once committed:
// the bytes it lands in holes below f's size, as the engine's allocation
// answers them, and those past it; a gap it leaves past the size is a hole
// and charges nothing. A range the allocation answers no progress over is
// counted as holes.
//
// ponytail: a write below the size reads the allocation over its range on
// every write, whether or not any quota limits it. Skip the read for a
// charge no quota limits once it shows in a write profile.
func (fs *Filesystem) charges(ctx context.Context, f vfs.File, off, n int64) (int64, error) {
	end := min(off+n, f.Size)
	add := max(0, off+n-max(off, f.Size))
	for at := off; at < end; {
		sp, err := fs.engine.Allocation(ctx, f.Share, f.ID, at, end-at)
		if err != nil {
			return 0, storeErr(err)
		}
		next := min(sp.Offset+sp.Length, end)
		if next <= at {
			return add + end - at, nil
		}
		if sp.Class == entity.Hole {
			add += next - at
		}
		at = next
	}
	return add, nil
}

// stable reports whether a write asked st through ref must be stable before
// it is answered: when it asks so, and through any open on a continuously
// available share, whatever it asks.
//
// decision: a persistent open's write is made stable by its share's flag
// alone, as open state answers no open's durability. That holds while a
// persistent open is granted only on a continuously available share, as SMB
// grants one; overturned by a persistent open granted on any other share.
func stable(a *admitted, ref vfs.OpenRef, st vfs.Stability) bool {
	opened := ref.Kind == openstate.RefOpened || ref.Kind == openstate.RefLocked
	return st != vfs.Unstable || opened && a.policy.SMB&entity.SMBContinuouslyAvailable != 0
}

// Commit makes length bytes from off of the file ref names stable, length 0
// to its end, and answers the engine's verifier, sampled once the sync
// completed, which runs holding none of the file's locks. Through an open
// named by its OpenID, by a caller stating WantOpenID, it is a
// flush: open state answers ErrLost, once for the open, when content
// written while it was open was lost, judged under the admission lock taken
// again once the sync completed. A failed sync answers its own error, and
// still records the file's loss sequence for the open, so a loss is answered
// at most once, whether as ErrLost or as the failure; a retry, ErrDelay, or a
// cancelled call records nothing, so the retried flush still answers ErrLost.
//
// A flush is ErrAccess where the open was granted neither write data nor
// append data, a directory's or a symbolic link's too.
//
// decision: the open's grant alone decides a flush, and it is not audited, as a
// Write refused for its open's access is not. A share turned read-only since
// refuses the next Write and not the flush, which only makes durable what a Write
// was let in to stage. It departs from RFC 19 §3.1, where such a change holds from
// an open's next call. Overturned by a flush that changes anything else.
//
// decision: any other commit decides no right and asks open state nothing: it
// changes no content, only makes what was staged durable, so any caller
// admitted to the share may sync a file it can name. Overturned if syncing on
// demand is found to be a load a caller must hold a right for.
func (fs *Filesystem) Commit(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off, length int64) (vfs.Verifier, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.Verifier{}, err
	}
	defer done()
	a, unlock, release, err := fs.opened(ctx, c, ref, 0)
	if err != nil {
		return vfs.Verifier{}, err
	}
	defer release()
	// An open made with no name, or held when its file lost its last name,
	// has an OpenID whatever its caller states, so the caller decides.
	flushes := wantsOpenID(c) && ref.Kind == openstate.RefOpened && ref.Open != 0
	if flushes {
		grant, gerr := fs.grantOf(ctx, a, vfs.Target{H: ref.Handle, Open: &ref})
		if err = gerr; err == nil && !authz.Holds(*grant, entity.WriteData) && !authz.Holds(*grant, entity.AppendData) {
			err = vfs.ErrAccess
		}
	}
	var f vfs.File
	if err == nil {
		f, err = fs.file(ctx, a, ref.Handle)
	}
	if err == nil {
		err = content(f)
	}
	if err == nil && (off < 0 || length < 0) {
		err = vfs.ErrInvalid
	}
	unlock()
	if err != nil {
		return vfs.Verifier{}, err
	}
	v, loss, err := fs.engine.Commit(ctx, f.Share, f.ID, off, length)
	if err != nil {
		err = storeErr(err)
		if errors.Is(err, vfs.ErrDelay) || ctx.Err() != nil {
			return vfs.Verifier{}, err
		}
		// decision: any other failure counts as the report of the file's
		// loss, since the engine does not name a failed window's error. So a
		// flush failing for another reason, after a loss from a corrupt
		// record that failed no sync, marks that loss seen without ErrLost.
		// Overturned once the engine's Commit names the failed window's
		// error, when only that one should record the loss.
		loss = fs.engine.LossSeq(f.Share, f.ID)
	}
	if flushes {
		unlock, lerr := fs.locks.Take(ctx, lockorder.Set{Admit: []lockorder.Key{lockorder.Key(f.ID)}})
		if lerr != nil {
			return vfs.Verifier{}, errContended
		}
		defer unlock()
		if ferr := fs.opens.Flushed(ctx, a.who(), ref.Open, loss); err == nil && ferr != nil {
			return vfs.Verifier{}, openErr(ferr)
		}
	}
	if err != nil {
		return vfs.Verifier{}, err
	}
	return v, nil
}

// Deallocate punches a hole of length bytes from off in the file ref names,
// checked and ordered as a write is, and answers its WCC; an append-only file
// refuses any, ErrPerm, as one never appends. A hole of no byte, like a
// write of none, returns once judged and changes nothing.
func (fs *Filesystem) Deallocate(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off, length int64) (w vfs.WCC, err error) {
	err = fs.held(ctx, c, []entity.FileID{fileOf(ref.Handle)}, func(ctx context.Context) error {
		w, err = fs.deallocate(ctx, c, ref, off, length)
		return err
	})
	return w, err
}

// deallocate is one attempt of Deallocate, run again by held.
func (fs *Filesystem) deallocate(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off, length int64) (vfs.WCC, error) {
	a, f, unlock, release, err := fs.io(ctx, c, ref, vfs.OpDeallocate, off, length, true)
	if err != nil {
		return vfs.WCC{}, err
	}
	defer release()
	if length == 0 { // a hole of no byte returns once judged, as a write of none does
		unlock()
		return vfs.WCC{Before: &f, After: f}, nil
	}
	suspended, err := fs.suspended(ctx, a, f, ref)
	if err != nil {
		unlock()
		return vfs.WCC{}, err
	}
	w, err := fs.stage(ctx, c, a, ref, f, off, false, func() error {
		return fs.engine.Deallocate(engine.WithSuspended(ctx, suspended), f.Share, f.ID, off, length)
	})
	unlock()
	if err == nil {
		fs.entryChanged(ctx, a, &ref, f, written(w))
	}
	return w, err
}

// suspended is the times the open ref names suspends, which a change of
// content through it leaves alone (RFC 14 §2.2), the change time moving
// whatever it suspends: none for an anonymous or delegated reference, which
// names no open.
func (fs *Filesystem) suspended(ctx context.Context, a *admitted, f vfs.File, ref vfs.OpenRef) (entity.TimeMask, error) {
	if ref.Kind == openstate.RefAnonymous || ref.Kind == openstate.RefDelegated {
		return 0, nil
	}
	m, err := fs.opens.Suspended(ctx, a.who(), keyOf(f), ref)
	return m, openErr(err)
}

// Seek answers the first offset at or after off of the file ref names that
// holds data, or a hole, as what asks, from the engine's allocation, or the
// file's size with eof when it finds none before the end; a limit above 0 is
// how many bytes past off the caller needs, and when off+limit is below the
// size and it finds none before it, it answers off+limit without eof and
// looks no further. From an offset at or past the size it answers
// ErrPastEnd. The size it judges and answers is read under the file's
// admission lock, so an adapter reports end of file from the answer alone.
func (fs *Filesystem) Seek(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, what vfs.SeekWhat, limit int64) (at int64, eof bool, err error) {
	err = fs.held(ctx, c, []entity.FileID{fileOf(ref.Handle)}, func(ctx context.Context) error {
		at, eof, err = fs.seek(ctx, c, ref, off, what, limit)
		return err
	})
	return at, eof, err
}

// seek is one attempt of Seek, run again by held.
func (fs *Filesystem) seek(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, what vfs.SeekWhat, limit int64) (int64, bool, error) {
	_, f, unlock, release, err := fs.io(ctx, c, ref, vfs.OpSeek, off, 0, false)
	if err != nil {
		return 0, false, err
	}
	defer release()
	defer unlock()
	if limit < 0 {
		return 0, false, vfs.ErrInvalid
	}
	if off >= f.Size {
		return 0, false, vfs.ErrPastEnd
	}
	stop := f.Size // where the search ends: the size, or off+limit below it
	if limit > 0 && limit < f.Size-off {
		stop = off + limit
	}
	for off < stop {
		sp, err := fs.engine.Allocation(ctx, f.Share, f.ID, off, stop-off)
		if err != nil {
			return 0, false, storeErr(err)
		}
		if (sp.Class == entity.Hole) == (what == vfs.SeekHole) {
			return off, false, nil
		}
		end := sp.Offset + sp.Length
		if end <= off {
			return f.Size, true, nil // the allocation ends the file here
		}
		off = end
	}
	return stop, stop == f.Size, nil
}

// io admits I/O of n bytes from off to the file ref names for op, takes the
// file's admission lock and reads it, then judges the caller. A write is
// ErrReadOnly while the share or the client holds the caller to read-only,
// whatever it comes through. Through an open that may write it is ErrAccess while
// the caller's grant on the share is read-only now, whatever it was at the open
// (RFC 19 §3.1). Otherwise, through an open or a lock state, open state alone
// judges it, refusing any principal but the opener, NotYours, and any access
// the open was not granted: a write starting below the file's size wants
// write data, and one starting at or past it append data, so one holding
// append data without write data can only append, ErrAccess below the size,
// judged against the size read under the lock that every change of size takes.
// Anonymous or through a delegation, the chokepoint decides the caller's own
// right on the file first, by the same rule: write data admits a write
// anywhere, and append data alone one at or past the size; then open state
// judges it against every deny mode and mandatory lock held, breaking or
// recalling what conflicts. It answers the admission lock's unlock and the
// call's uncount apart, so a sync can run counted once the lock is dropped.
// A write takes the lock exclusive; a read or a seek takes it shared.
//
// decision: I/O that only reads holds the admission lock shared, from the
// check to the engine's answer, so reads of one file run side by side and a
// conflicting deny mode, mandatory lock or grant still lands wholly before the
// check or after the I/O. Sharing is sound because a read's check only relaxes
// state: open state changes the entry under its own mutex, a read keeps read
// and handle grants, so it only breaks or recalls write caching, and a recall
// never waits; two reads do to each other only what RFC 14 already allows
// between a check and its I/O. Overturned if a read's check ever adds state.
func (fs *Filesystem) io(ctx context.Context, c vfs.Call, ref vfs.OpenRef, op vfs.Op, off, n int64, write bool) (*admitted, vfs.File, func(), func(), error) {
	a, release, err := fs.admitRef(ctx, c, ref, 0)
	if err != nil {
		return nil, vfs.File{}, nil, nil, err
	}
	if off < 0 || n < 0 {
		release()
		return nil, vfs.File{}, nil, nil, vfs.ErrInvalid
	}
	k := []lockorder.Key{lockorder.Key(fileOf(ref.Handle))}
	set := lockorder.Set{AdmitRead: k}
	if write {
		set = lockorder.Set{Admit: k}
	}
	unlock, err := fs.locks.Take(ctx, set)
	if err != nil {
		release()
		return nil, vfs.File{}, nil, nil, errContended
	}
	f, err := fs.judge(ctx, a, ref, op, off, n, write)
	if err != nil {
		unlock()
		release()
		return nil, vfs.File{}, nil, nil, err
	}
	return a, f, unlock, release, nil
}

// judge is io's judgement once the file's admission lock is held: it reads
// the file ref names and judges the caller a admitted for op over n bytes
// from off, as io says.
func (fs *Filesystem) judge(ctx context.Context, a *admitted, ref vfs.OpenRef, op vfs.Op, off, n int64, write bool) (vfs.File, error) {
	fail := func(err error) (vfs.File, error) { return vfs.File{}, err }
	f, err := fs.file(ctx, a, ref.Handle)
	if err == nil {
		err = content(f)
	}
	if err != nil {
		return fail(err)
	}
	if write && a.caller.ReadOnly != entity.NotNarrowed {
		return fail(vfs.ErrReadOnly)
	}
	want := entity.ReadData
	if write {
		want = entity.WriteData
	}
	// I/O an open or a delegation was not granted, a write through a read
	// delegation or a read open, is refused open mode before the caller's
	// rights are decided, so it never reads as an access refusal; a read
	// through a write open is granted to a caller stating WriteOpensRead.
	if err := fs.checks.CheckMode(ctx, a.who(), keyOf(f), ref, want); err != nil {
		return fail(openErr(err))
	}
	// The chokepoint refuses, and audits, any write under a read-only grant, so
	// one through an open is put to it only then, and costs no read otherwise.
	underReadGrant := write && a.caller.Access == entity.AccessRead
	if ref.Kind == openstate.RefAnonymous || ref.Kind == openstate.RefDelegated || underReadGrant {
		ask := want
		if write && off >= f.Size {
			// Either right admits an append. Asking Rights, which audits
			// nothing, which one the caller holds lets Decide audit the
			// one decision that admits it, or append data's refusal.
			got, err := fs.authz.Rights(ctx, a.caller, ref.Handle, nil, entity.WriteData)
			if err != nil {
				return fail(storeErr(err))
			}
			if got&entity.WriteData == 0 {
				ask = entity.AppendData
			}
		}
		if err := fs.authz.Decide(ctx, a.caller, op, ref.Handle, nil, nil, ask); err != nil {
			return fail(storeErr(err))
		}
	}
	if write && off >= f.Size {
		want = entity.AppendData
	}
	r := openstate.ByteRange{Offset: uint64(off), Length: uint64(n)}
	if err := fs.checks.CheckIO(ctx, a.who(), keyOf(f), ref, r, want); err != nil {
		return fail(openErr(err))
	}
	return f, nil
}

// content refuses f, a file one of the call's handles names or the file an
// Open opens, when it holds no content: ErrIsDir for a directory, ErrInvalid
// for anything else but a regular file or a named stream, each a TypeError.
func content(f vfs.File) error {
	switch {
	case f.IsDir():
		return typeErr(vfs.ErrIsDir, f)
	case !f.IsRegular() && !f.IsStream():
		return typeErr(vfs.ErrInvalid, f)
	}
	return nil
}

// stage runs do, a change of the content of f, which ref names, at off, which
// may append only when appendable: an immutable file, or an append-only one
// for a change below its size or one that may not append, is ErrPerm before
// anything changes; then an unprivileged caller's change clears setuid and
// setgid in a committed change; then, under f's accept lock, the flags are
// checked again against the size the overlay leaves, the WCC's Before is
// read, do stages the change, and the After is read, all in that one hold.
func (fs *Filesystem) stage(ctx context.Context, c vfs.Call, a *admitted, ref vfs.OpenRef, f vfs.File, off int64, appendable bool, do func() error) (vfs.WCC, error) {
	before, unlock, err := fs.staging(ctx, a, ref, f, off, appendable)
	if err != nil {
		return vfs.WCC{}, err
	}
	defer unlock()
	if err := do(); err != nil {
		return vfs.WCC{}, storeErr(err)
	}
	return fs.wcc(ctx, a, ref.Handle, before), nil
}

// staging is stage's steps before the change: the flags, the clear, then
// under f's accept lock the flags again and the WCC's Before. It answers the
// Before and the accept lock's release.
func (fs *Filesystem) staging(ctx context.Context, a *admitted, ref vfs.OpenRef, f vfs.File, off int64, appendable bool) (vfs.File, func(), error) {
	if flagsRefuse(f, off, appendable) {
		return vfs.File{}, nil, vfs.ErrPerm
	}
	if _, err := fs.clearSetID(ctx, a, vfs.Target{H: ref.Handle, Open: &ref}, f, off >= f.Size); err != nil {
		return vfs.File{}, nil, err
	}
	unlock, err := fs.locks.Take(ctx, lockorder.Set{Accept: []lockorder.Key{lockorder.Key(f.ID)}})
	if err != nil {
		return vfs.File{}, nil, errContended
	}
	before, err := fs.file(ctx, a, ref.Handle)
	if err == nil && flagsRefuse(before, off, appendable) {
		err = vfs.ErrPerm
	}
	if err != nil {
		unlock()
		return vfs.File{}, nil, err
	}
	return before, unlock, nil
}

// flagsRefuse reports whether f's flags refuse a change of its content at off,
// which may append only when appendable: it is immutable, or append-only and
// the change below its size or not appendable.
func flagsRefuse(f vfs.File, off int64, appendable bool) bool {
	return f.IsImmutable() || f.IsAppendOnly() && (!appendable || off < f.Size)
}

// clearSetID clears setuid and setgid on f, which t names, for an
// unprivileged caller, the owner included, changing its content, in a change
// committed before the content's change is staged; it reports whether it
// cleared either. appends says the change starts at or past the size, which
// append data admits as well as write data.
//
// The clear takes the change's own access: through an open t names by its ID,
// that open's grant, whose privilege leaves the bits as a privileged caller's
// own does (RFC 19 §3.5).
//
// decision: any other is judged by ClearSetIDOpened on the file as it is now, so
// a file's owner clears setid after a chmod as the change itself is allowed, and
// any other caller that has since lost write data is refused, a write its open's
// grant allows included. The share and the flags still decide. The read-only
// marker does not: it was asked when the change was decided, and a write through
// an open that precedes it goes on (RFC 7 §7.9). Overturned once a write through
// an open named otherwise is judged by the open's stored grant.
func (fs *Filesystem) clearSetID(ctx context.Context, a *admitted, t vfs.Target, f vfs.File, appends bool) (bool, error) {
	if a.caller.Privileged || f.ClearSetID() == f.Mode {
		return false, nil
	}
	grant, err := fs.grantOf(ctx, a, t)
	if err != nil {
		return false, err
	}
	if grant != nil && grant.Privileged { // whatever its caller has lost since
		return false, nil
	}
	if _, err := fs.meta.Files().ClearSetIDOpened(ctx, a.caller.Identity, t.H, appends, grant); err != nil {
		return false, storeErr(err)
	}
	return true, nil
}
