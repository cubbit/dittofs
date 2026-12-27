package openstate

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate/conflict"
)

// Checks is the view the service asks before I/O and before a change.
type Checks interface {
	// CheckIO admits I/O to f through o, an open, a lock state or a
	// delegation, needing want: ReadData for a read, WriteData for a write
	// starting below the file's size, AppendData for one starting at or past
	// it. A reference that is not anonymous is ErrBadState when its
	// shard or its file is not f's; an anonymous one with no f.ID is
	// ErrBadState.
	// A lock state is judged as the open it was taken under: a granted open
	// is used only by its opener and only for the access it was granted,
	// with reading too for a caller stating WriteOpensRead when it writes,
	// ErrAccess otherwise, so one holding append data without write data can
	// only append; its deny modes were judged once, at open. An
	// anonymous read or write, and one through a delegation, is judged against every
	// deny mode held, per operation; a delegation writes only with write
	// caching. An anonymous one is ErrDelay while f's shard is not begun,
	// and in grace ErrGrace while the grace still waits for a client that
	// can reclaim a deny mode or a mandatory lock. Any is refused ErrLocked across a range a
	// mandatory lock forbids it, and recalls another holder's caching the I/O
	// conflicts with, answering ErrDelay until the recall ends. A range of no
	// byte crosses no lock and recalls nothing; access, grace and the deny
	// modes, with their handle-caching break, are judged as for any other.
	// writeThrough is whether the open the I/O goes through, a lock state's
	// included, is write-through as it is admitted; false through none.
	CheckIO(ctx context.Context, who Caller, f FileKey, o OpenRef, r ByteRange, want entity.AccessMask) (writeThrough bool, err error)
	// CheckChange admits a change to f, made through via, an open of f, or
	// through none: what the open state of f refuses. A lock state as via is
	// judged as the open it was taken under, and a delegation as via, held by
	// the caller's client and unrevoked, as no via, since it lends no access.
	// It recalls the caching grants the change conflicts with and never
	// waits, answering ErrDelay until each recall ends. Only a grant under
	// via's lease key, or the oplock over via, is the caller's own; with no
	// via, every grant of the caller's client is. Any change is ErrDelay
	// while f's shard is not begun, and in grace a remove or rename is
	// ErrGrace while the grace still waits for a client that can reclaim a
	// deny mode.
	CheckChange(ctx context.Context, who Caller, f FileKey, via *OpenRef, what ChangeMask) error
	// CheckMode judges only the mode o lends, before the caller's rights are
	// decided: through a delegation, once it resolves as CheckIO resolves it,
	// a want that writes (WriteData, AppendData) is ErrOpenMode unless the
	// delegation caches writes; through an open, or a lock state judged as
	// the open it was taken under, a want reading or writing what the open
	// was not granted is ErrOpenMode, a read through an open granted write
	// passing for a caller stating WriteOpensRead. A size change is judged as WriteData.
	// A read through a delegation, an anonymous reference, and an open or a
	// lock state that does not resolve to a confirmed open of f the caller
	// may use, are nil here, judged later by CheckIO or CheckChange. It only
	// reads: it recalls, refuses on deny modes or locks, and waits on grace
	// for nothing.
	CheckMode(ctx context.Context, who Caller, f FileKey, o OpenRef, want entity.AccessMask) error
}

type checks struct{ t *Table }

// Checks is the view of the checks before I/O and before a change.
func (t *Table) Checks() Checks { return checks{t} }

// ponytail: an anonymous check on a file with no state still creates and
// frees its entry, an allocation per NFSv3 read or write. Look the entry up
// without creating it when CheckIO shows in a profile.
func (v checks) CheckIO(ctx context.Context, who Caller, f FileKey, o OpenRef, r ByteRange, want entity.AccessMask) (writeThrough bool, err error) {
	t := v.t
	sink, err := t.running()
	if err != nil {
		return false, err
	}
	if who, err = t.judge(who, o); err != nil {
		return false, err
	}
	write := conflict.Of(want)&conflict.Write != 0
	keeps := GrantRead | GrantHandle
	if write {
		keeps = GrantNone
	}
	others := func(*grant) GrantKind { return keeps }
	var out outbox
	// decision: I/O of no byte conflicts with no grant, so it recalls none,
	// as MS-FSA answers a read or write of ByteCount zero before its oplock
	// break check and NFSv4 lets a count of 0 succeed subject to its
	// access checks. The deny-mode check stays, with the handle-caching break
	// it waits on. Overturned by a client found to rely on an empty write to
	// break another client's write caching.
	recall := func(e *entry, own func(*grant) bool) error {
		if r.Length == 0 {
			return nil
		}
		return t.recallOthers(ctx, e, own, others, &out)
	}
	through := func(e *entry, op *open) error {
		if e.file != f.ID || !t.confirmed(op) {
			return ErrBadState
		}
		if err := t.active(who); err != nil {
			return err
		}
		// decision: write data admits a write anywhere, and append data
		// alone only one at or past the size, so a want of append data is
		// admitted through an open holding write data without append data,
		// as Windows servers accept an SMB2 WRITE at the end of a file
		// opened for write data alone. It holds while write data is the
		// wider right, an overwrite being a superset of an append; overturned
		// by a client found to rely on such an open being refused appends.
		if conflict.Of(want)&^conflict.Of(who.granted(op.Mode.Access)) != 0 || want&^op.Mode.Access&entity.WriteData != 0 {
			return ErrAccess
		}
		if err := e.lockedOut(op.Ref.Token, r, write); err != nil {
			return err
		}
		writeThrough = op.WriteThrough
		return recall(e, func(g *grant) bool { return g.heldBy(op.Client, op.lease, op) })
	}
	// unopened is I/O through no open: anonymous, or through a delegation
	// own holds, which its holder's own deny modes do not refuse. It is I/O
	// of the base file, so only the base's opens are judged, not its streams'.
	unopened := func(e *entry, own func(*grant) bool) error {
		if e.file != f.ID {
			return ErrBadState
		}
		var hs []*open
		for _, h := range e.opens {
			if !h.Stream.IsZero() || o.Kind == RefDelegated && h.Client == who.Client {
				continue
			}
			if !conflict.Shares(want, 0, h.Mode.Access, h.Mode.Deny) {
				hs = append(hs, h)
			}
		}
		if err := t.breakHandles(ctx, e, hs, own, &out); err != nil {
			return err
		}
		if err := e.lockedOut(0, r, write); err != nil {
			return err
		}
		return recall(e, own)
	}
	if o.Kind != RefAnonymous && o.State.Shard != f.Shard {
		return false, ErrBadState
	}
	switch o.Kind {
	case RefAnonymous:
		if f.ID.IsZero() {
			err = ErrBadState
		}
		if err == nil {
			err = t.active(who)
		}
		if err == nil {
			err = t.guarded(f.Shard)
		}
		if err == nil {
			err = t.step(f.ID, func(e *entry) error {
				return unopened(e, func(g *grant) bool { return g.heldBy(who.Client, LeaseKey{}, nil) })
			})
		}
	case RefDelegated:
		err = t.throughGrant(who, o, write, unopened)
	case RefLocked:
		err = t.throughLockState(who, o, through)
	default:
		err = t.withOpen(who, o, nil, seqOther, through)
	}
	out.raise(t, sink)
	return writeThrough, err
}

func (v checks) CheckMode(
	_ context.Context, who Caller, f FileKey, o OpenRef, want entity.AccessMask,
) error {
	t := v.t
	if _, err := t.running(); err != nil {
		return err
	}

	switch o.Kind {
	case RefOpened, RefLocked:
		return t.openMode(who, f, o, want)
	case RefDelegated:
		if conflict.Of(want)&conflict.Write == 0 {
			return nil
		}
	default:
		return nil
	}

	if o.State.Shard != f.Shard {
		return ErrBadState
	}

	who, err := t.judge(who, o)
	if err != nil {
		return err
	}

	return t.throughGrant(who, o, false, func(e *entry, _ func(*grant) bool) error {
		switch {
		case e.file != f.ID:
			return ErrBadState
		case e.grants[o.State.Token].fsm.Kind&GrantWrite == 0:
			return ErrOpenMode
		}

		return nil
	})
}

// openMode is CheckMode through an open or a lock state: ErrOpenMode when
// want reads or writes what the open o resolves to was not granted, nil
// otherwise. What it was granted is Caller.granted's answer, so an NFSv4
// read through an open granted write passes (its decision: names why).
//
// decision: a reference that does not resolve, or resolves to an open the
// caller may not use, is nil here rather than its own error, so CheckMode
// changes no answer but the open mode's: CheckIO or CheckChange, run after
// the caller's rights, answers it as before. Answer it here if a client is
// seen relying on a bad stateid outranking an access refusal.
func (t *Table) openMode(who Caller, f FileKey, o OpenRef, want entity.AccessMask) error {
	if o.State.Shard != f.Shard {
		return nil
	}
	who, err := t.judge(who, o)
	if err != nil {
		return nil
	}
	lacks := func(e *entry, op *open) error {
		if e.file == f.ID && t.confirmed(op) && conflict.Of(want)&^conflict.Of(who.granted(op.Mode.Access)) != 0 {
			return ErrOpenMode
		}
		return nil
	}
	if o.Kind == RefLocked {
		err = t.throughLockState(who, o, lacks)
	} else {
		err = t.withOpen(who, o, nil, seqOther, lacks)
	}
	if errors.Is(err, ErrOpenMode) {
		return err
	}
	return nil
}

// throughGrant runs fn, as I/O through the delegation ref names, once it is
// found under its file's step: one without write caching is ErrAccess for a
// write, and a revoked one ErrRevoked.
func (t *Table) throughGrant(who Caller, ref OpenRef, write bool, fn func(e *entry, own func(*grant) bool) error) error {
	f, err := fileOf(ref)
	if err != nil {
		return err
	}
	h, err := t.resolve(who, f, ref.State)
	if err != nil {
		return err
	}
	return t.step(h.file, func(e *entry) error {
		if _, err := t.resolve(who, e.file, ref.State); err != nil {
			return err
		}
		g := e.grants[ref.State.Token]
		switch {
		case g == nil || g.covers():
			return ErrBadState
		case write && g.fsm.Kind&GrantWrite == 0:
			return ErrAccess
		}
		return fn(e, func(x *grant) bool { return x.heldBy(who.Client, LeaseKey{}, nil) })
	})
}

// decision: the step is released before the change commits, so the check
// holds only while the service keeps the file's admission lock from the
// check to the commit, as it does for every Checks call: an open granted in
// between would not be judged against the change. Hold the step to the
// commit, with a callback run under it, if a caller is found that changes a
// file without that lock.
//
// A remove or rename is refused against every open of the file denying
// delete but via, the open the change comes through: via's own deny modes
// were judged when it was opened, so judging them again would refuse a
// rename through an exclusive handle, and every other open shares delete
// with it or it was not granted. A change through no open, as NFS makes
// one, is judged against them all.
//
// decision: only a caller stating OpenFilesKeepNames is refused a remove or
// rename of a directory an open was made through, since POSIX allows a
// rename of a directory with open children; and only it is refused a rename
// replacing a file any client holds open, ChangeReplace, refused since the
// renamer never opened the target. Narrow either if a client is seen relying
// on a rename these refuse.
//
// A remove or rename through a named stream's open is ErrInvalid: the stream
// has no entry of its own, and the change would take its base file's.
//
// ChangeTimes through via names a time set made on via's grant, and is
// refused ErrAccess unless that grant holds write attributes, and always
// through a delegation, which lends none. A caller setting times on its own
// rights passes no ChangeTimes, or no via.
func (v checks) CheckChange(ctx context.Context, who Caller, f FileKey, via *OpenRef, what ChangeMask) error {
	t := v.t
	sink, err := t.running()
	if err != nil {
		return err
	}
	// A name may be held by a deny mode still to be reclaimed, or not yet
	// known in a shard not begun.
	var frozen *DelayError
	switch err := t.guarded(f.Shard); {
	case errors.As(err, &frozen), err != nil && what&(ChangeRemove|ChangeRename) != 0:
		return err
	}
	if via != nil {
		if who, err = t.judge(who, *via); err != nil {
			return err
		}
	}
	keep := who.keepsNames()
	var out outbox
	err = t.step(f.ID, func(e *entry) error {
		if err := e.unsettled(); err != nil {
			return err
		}
		own := func(g *grant) bool { return g.client == who.Client && (!g.covers() || e.openedBy(g, who.Principal)) }
		var through *open // the open the change comes through
		if via != nil {
			o, err := t.changedThrough(e, who, *via)
			if err != nil {
				return err
			}
			if o != nil {
				if !t.mayUse(o, who) {
					return ErrNotYours // an open is used only by its opener
				}
				if err := t.active(who); err != nil {
					return err
				}
				if what&(ChangeRemove|ChangeRename) != 0 && !o.Stream.IsZero() {
					return ErrInvalid
				}
				through = o
				own = func(g *grant) bool { return g.heldBy(who.Client, o.lease, o) }
			}
			// A time set through an open stores the client's times on the
			// open's grant rather than the caller's own rights, so the
			// grant must hold write attributes; a delegation lends none.
			if what&ChangeTimes != 0 && (o == nil || o.Mode.Access&entity.WriteAttributes == 0) {
				return ErrAccess
			}
		}
		// decision: a delete-pending directory also refuses an added name,
		// beyond RFC 14's opens and renames, as Windows answers a create in
		// one STATUS_DELETE_PENDING. Drop it if an NFS workload is shown to
		// create in a directory an SMB client has marked.
		if what&(ChangeRename|ChangeAddEntry) != 0 && e.pending != nil {
			return ErrDeletePending
		}
		if keep && what&ChangeReplace != 0 {
			for _, h := range e.opens {
				if h.Clone == nil { // a clone's hold denies nothing
					return ErrAccess
				}
			}
		}
		if what&(ChangeRemove|ChangeRename) != 0 {
			// Every open but via is judged, a named stream's too: a remove or
			// rename of the base is its delete.
			var hs []*open
			for _, h := range e.opens {
				if h != through && !conflict.Shares(entity.Delete, 0, h.Mode.Access, h.Mode.Deny) {
					hs = append(hs, h)
				}
			}
			if err := t.breakHandles(ctx, e, hs, own, &out); err != nil {
				return err
			}
		}
		if what&(ChangeRemove|ChangeRename) != 0 && keep {
			t.idx.Lock()
			children := t.via[f.ID] > 0
			t.idx.Unlock()
			if children {
				return ErrShareViolation
			}
		}
		return t.recallOthers(ctx, e, func(*grant) bool { return false }, func(g *grant) GrantKind {
			k := ^GrantNone
			if what&ChangeSetID != 0 {
				k &^= GrantWrite
			}
			if !own(g) && what&(ChangeRemove|ChangeRename|ChangeAttrs) != 0 {
				k = GrantNone
			}
			return k
		}, &out)
	})
	out.raise(t, sink)
	return err
}

// changedThrough is the open a change through ref comes through, found again
// under e's step: ref's open, or the open the lock state ref names was taken
// under, at the lock state's sequence; or none, nil, for a delegation of e's
// file that who's client holds unrevoked, which lends no access, as I/O
// through it is judged (RFC 14 §2.2). A lock state taken under no
// open, and a delegation covering opens, name nothing a change comes through,
// ErrBadState. Whether who may use the open is the caller's to judge.
func (t *Table) changedThrough(e *entry, who Caller, ref OpenRef) (*open, error) {
	switch ref.Kind {
	case RefDelegated:
		if _, err := t.resolve(who, e.file, ref.State); err != nil {
			return nil, err
		}
		if g := e.grants[ref.State.Token]; g == nil || g.covers() {
			return nil, ErrBadState
		}
		return nil, nil
	case RefLocked:
		op, _, cur, err := t.lockTarget(e, who, ref)
		switch {
		case err != nil:
			return nil, err
		case op == nil:
			return nil, ErrBadState
		}
		return op, seqErr(cur, ref.State.Seq)
	}
	_, k, err := t.findOpen(who, ref)
	if err != nil {
		return nil, err
	}
	if o := e.opens[k.token]; o != nil {
		return o, nil
	}
	return nil, ErrBadState
}

// throughLockState runs fn, as I/O through the open the lock state ref
// names was taken under, once that open is found and who may use it. A lock
// state taken under no open names nothing I/O runs through.
func (t *Table) throughLockState(who Caller, ref OpenRef, fn func(e *entry, op *open) error) error {
	f, err := fileOf(ref)
	if err != nil {
		return err
	}
	h, err := t.resolve(who, f, ref.State)
	if err != nil {
		return err
	}
	return t.step(h.file, func(e *entry) error {
		op, _, cur, err := t.lockTarget(e, who, ref)
		switch {
		case err != nil:
			return err
		case op == nil:
			return ErrBadState
		case !t.mayUse(op, who):
			return ErrNotYours
		}
		if err := seqErr(cur, ref.State.Seq); err != nil {
			return err
		}
		return fn(e, op)
	})
}
