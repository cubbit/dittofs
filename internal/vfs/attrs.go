package vfs

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/cubbit/dittofs/internal/vfs/authz"
	"github.com/cubbit/dittofs/internal/vfs/lockorder"
	"github.com/cubbit/dittofs/internal/vfs/quota"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The Attributes area: a file's attributes, ACL, xattrs and streams, read
// from the store and, for its size, times and version, joined with the
// engine's overlay; each change made under the file's admission and accept
// locks, once open state admits it, and answered with the WCC read in that
// one hold.
//
// ponytail: no change draws a version from the engine: the store's SetAttrs,
// SetACL and xattr changes each draw their own. Draw one under the accept
// lock and hand it to the store once the store takes a version drawn by its
// caller.

// pseudoRights is what a caller may do in a pseudo directory, a read-only
// directory of mode 0555.
const pseudoRights = entity.ReadAttributes | entity.ReadACL | entity.Synchronize | entity.ListDirectory | entity.Execute

// GetAttr is h's attributes: the store's record joined with the engine's
// overlay of what is staged and not yet committed. A pseudo directory
// answers its own.
//
// ponytail: GetAttr decides read attributes through authz, so the decision is
// audited, and Files.Get decides it again inside: two reads of the file where
// one would do. Drop the outer decision once the store reports its own for
// audit, when GETATTR shows in a profile.
func (fs *Filesystem) GetAttr(ctx context.Context, c vfs.Call, h vfs.Handle) (vfs.File, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.File{}, err
	}
	defer done()
	// A host's lock service reads the file a blocking lock names first.
	a, release, err := fs.admitHandleFor(ctx, c, h, hostLock)
	if err != nil {
		return vfs.File{}, err
	}
	defer release()
	if a == nil {
		t, err := fs.tree(ctx)
		if err != nil {
			return vfs.File{}, err
		}
		n, ok := t.Node(h)
		if !ok {
			return vfs.File{}, vfs.ErrStale
		}
		return fs.pseudoFile(ctx, c, hostLock, t, n), nil
	}
	if err := fs.authz.Decide(ctx, a.caller, vfs.OpGetAttr, h, nil, nil, entity.ReadAttributes); err != nil {
		return vfs.File{}, storeErr(err)
	}
	return fs.file(ctx, a, h)
}

// DeletePending reports whether h's file is marked for delete, whichever open
// marked it, to a caller GetAttr would answer. A pseudo-filesystem node never
// is.
func (fs *Filesystem) DeletePending(ctx context.Context, c vfs.Call, h vfs.Handle) (bool, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	a, release, err := fs.admitHandle(ctx, c, h)
	if err != nil {
		return false, err
	}
	defer release()
	if a == nil {
		_, err := fs.pseudoNode(ctx, h)
		return false, err
	}
	if err := fs.authz.Decide(ctx, a.caller, vfs.OpDeletePending, h, nil, nil, entity.ReadAttributes); err != nil {
		return false, storeErr(err)
	}
	pending, err := fs.opens.DeletePending(ctx, openstate.FileKey{Share: a.share.ID, ID: fileOf(h)})
	return pending, openErr(err)
}

// file is h's record joined with the engine's overlay and with the access
// time a read moved and the store does not hold yet, both read first: a commit
// folds staged operations into the store before it takes them out of the
// overlay, as a stored access time leaves the held ones, so what they no
// longer hold is in a record read after them. A file neither regular nor a stream answers its
// record alone, whatever the overlay's read answered. The overlay is read
// before the type is known, so a GetAttr of a directory or a symlink calls
// the engine too. That is cheap: it enters the share's gate and looks the
// file up in the engine's table, which holds no entry for a directory or a
// symlink, so no entry lock is taken.
func (fs *Filesystem) file(ctx context.Context, a *admitted, h vfs.Handle) (vfs.File, error) {
	share, id, _ := h.Parse() // a handle that does not parse fails the Get
	o, pending, oerr := fs.engine.Overlay(ctx, share, id)
	access := fs.atimes.at(accessKey{share, id})
	fs.pause()
	f, err := fs.meta.Files().Get(ctx, a.caller.Identity, h)
	if err != nil {
		return vfs.File{}, storeErr(err)
	}
	if !f.IsRegular() && !f.IsStream() {
		return f, nil
	}
	if oerr != nil {
		return vfs.File{}, storeErr(oerr)
	}
	f.Access = later(f.Access, access)
	return withOverlay(f, o, pending), nil
}

// joined is f, a record already read, joined with the engine's overlay, as
// joinAll joins it.
func (fs *Filesystem) joined(ctx context.Context, f vfs.File) (vfs.File, error) {
	files := []vfs.File{f}
	err := fs.joinAll(ctx, files)
	return files[0], err
}

// joinAll joins each regular file and stream of files, records of one share
// already read, with the engine's overlay and the access times held: those read first, then the
// records read again in one batch, as file reads them, so a commit folding
// staged operations into the store after the first read of a record is in
// the second. A file gone since its first read keeps that record. Others are
// left as they are.
func (fs *Filesystem) joinAll(ctx context.Context, files []vfs.File) error {
	type overlaid struct {
		i       int
		o       Overlay
		pending bool
		access  time.Time
	}
	var reads []overlaid
	var ids []entity.FileID
	for i, f := range files {
		if !f.IsRegular() && !f.IsStream() {
			continue
		}
		o, pending, err := fs.engine.Overlay(ctx, f.Share, f.ID)
		if err != nil {
			return storeErr(err)
		}
		reads = append(reads, overlaid{i: i, o: o, pending: pending, access: fs.atimes.at(accessKey{f.Share, f.ID})})
		ids = append(ids, f.ID)
	}
	if len(reads) == 0 {
		return nil
	}
	fs.pause()
	again, err := fs.meta.Files().Records(ctx, files[reads[0].i].Share, ids)
	if err != nil {
		return storeErr(err)
	}
	for k, r := range reads {
		if again[k].ID != (entity.FileID{}) {
			files[r.i] = again[k]
		}
		files[r.i] = withOverlay(files[r.i], r.o, r.pending)
		files[r.i].Access = later(files[r.i].Access, r.access)
	}
	return nil
}

// pause runs the hook set between a join's overlay read and its record read,
// none outside tests.
func (fs *Filesystem) pause() {
	if fs.betweenReads != nil {
		fs.betweenReads()
	}
}

// withOverlay is f with the overlay o applied: the record alone when
// nothing is pending or the record has applied every operation the overlay
// replayed, as when a commit or a truncate's removal folded them between the
// overlay read and the record read; otherwise the overlay's size when a
// truncate is pending, else the larger of it and the record's; and Charged
// raised by the bytes the pending writes hold past the record's size, which
// their existence commit will charge, no higher than the size.
//
// ponytail: the pending writes below the record's size are not counted,
// since whether each fills a hole or overwrites charged bytes is known only
// to the existence commit's read of the file's holes; and a pending
// truncate or deallocate lowers the record's charge only as far as the
// size. So until those commit, a file's space used is short by the holes and
// lost runs its writes fill, and over by the committed bytes a deallocate frees. Read the
// holes under the pending writes, as the existence commit does, if a client
// is seen judging a file by its space used before its writes commit.
//
// decision: ctime and the version are the later of the overlay's and the
// record's, not the overlay's alone: a metadata change committed after a
// staged write stamps the record later than the overlay, and the overlay's
// would move ctime and the change attribute backward. Modify is the
// overlay's when a pending operation moved it, even past a time a client set
// in the future, as a write sets it to now (RFC 7 §9.5): no metadata change
// but an explicit set moves Modify, and SetAttr commits the writes staged
// before one first, so a pending operation's time is the newest. A clock
// stepped back can therefore move Modify back.
// Overturned once metadata changes draw from the engine's version counter and
// are replayed by the overlay in order.
//
// ponytail: the record's version counts store time while the overlay's counts
// the journal's operations on from its floor, so the record's is almost always
// the greater and an overlay's never moves it. The version is therefore the
// record's raised by one per pending operation it has not applied, which
// moves the change attribute with every staged write. It stays ahead of the
// version a commit stamps only while store time outruns the operations
// staged, so a stopped clock or one stepped back can repeat a value; and a
// write a loss drops stays counted until its batch removes it, which lowers
// the value by one. Drop the raise once record versions are drawn from the
// engine and order with the overlay's.
func withOverlay(f vfs.File, o Overlay, pending bool) vfs.File {
	if !pending || !f.Applied.Less(o.Version) {
		return f
	}
	charged := f.Charged + o.WrittenPast(f.Size)
	if o.SizeSet {
		f.Size = o.Size
	} else {
		f.Size = max(f.Size, o.Size)
	}
	f.Charged = min(charged, f.Size)
	if !o.Mtime.IsZero() {
		f.Modify = o.Mtime
	}
	f.Change = later(f.Change, o.Ctime)
	f.Version = entity.MaxVersion(o.Version, entity.VersionOf(f.Version.Counter()+uint64(o.Above(f.Applied))))
	return f
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// SetAttr changes t's attributes as ch names them, and applies the ACL set
// ch carries with them in the store's one transaction, or neither (RFC 17
// §3.1): the set's parts ask their own rights beside the attributes', and
// every part it does not name is left as stored. It admits the change,
// then, for an owner, group or mtime change, commits the file's pending existence,
// then takes t's admission and accept locks and runs, under them, the ctime
// guard, the rights the change asks, decided through authz, open state, for
// an owner or group change the file's charge reserved against the new owner
// and group, and last the change, whose value the store's ownership rules
// decide. A size change is the engine's Truncate, after an unprivileged
// caller's change has cleared setuid and setgid, in a change committed
// before the truncate is staged. DeleteOnClose, Suspend and
// Resume go to the open t names, and nowhere else. A truncate that fails
// once the store has applied the rest answers a PartialError naming what it
// applied.
//
// decision: the store's change is applied before the truncate is staged,
// not after, though a failed truncate then leaves it applied: a staged
// truncate cannot be withdrawn, and the store judges the change's values
// itself, so staging first would cut a file whose chown, chmod or time set
// the store then refuses. Overturned once the store's rules can be judged
// before the apply, or a staged truncate can be withdrawn.
//
// A change through an open t names by its ID is decided by that open's grant
// (named), whatever the file's mode or ACL says since, and whether or not it
// has since taken the read-only marker (RFC 17 §4.6, RFC 7 §7.9).
//
// decision: one through an open named otherwise, as an NFSv4 stateid names it,
// is decided against the file. So a truncate through one whose caller has since
// lost write on the file, or whose file has since taken the read-only marker,
// is refused. A time set through one by a caller the owner rule refuses, which
// RFC 7 §7.7 lets an open holding write attributes make whoever owns the file,
// is decided the same way, admitted by open state only when the open's grant
// holds write attributes, then written as privileged, since the store's owner
// rule cannot see the open; a change setting anything beside times keeps that
// rule. Overturned once every change through an open is decided by its grant.
func (fs *Filesystem) SetAttr(ctx context.Context, c vfs.Call, t vfs.Target, ch vfs.AttrChange) (w vfs.WCC, err error) {
	if (ch.IgnoreReadOnly || ch.DeleteNow) && (ch.DeleteOnClose == nil || !*ch.DeleteOnClose) {
		return vfs.WCC{}, vfs.ErrInvalid
	}
	if ch.DeleteNow {
		return fs.deleteNow(ctx, c, t, ch)
	}
	err = fs.held(ctx, c, []entity.FileID{fileOf(t.H)}, func(ctx context.Context) error {
		w, err = fs.setAttr(ctx, c, t, ch)
		return err
	})
	return w, err
}

// setAttr is one attempt of SetAttr, run again by held.
func (fs *Filesystem) setAttr(ctx context.Context, c vfs.Call, t vfs.Target, ch vfs.AttrChange) (vfs.WCC, error) {
	a, release, err := fs.admitTarget(ctx, c, t)
	if err != nil {
		return vfs.WCC{}, err
	}
	if ch.Attrs, err = fs.owners(ctx, c, ch.Attrs, ch.Owners); err != nil {
		release()
		return vfs.WCC{}, err
	}
	// An owner or group change, once admitted, commits the file's pending
	// existence, so the file's Charged holds every write staged before it
	// rather than leaving them to charge the new owner at their own commit.
	// So does an explicit mtime, so it is written after the staged writes'
	// times rather than overtaken by them, in the overlay and at their
	// commit, which each keep the later time. The commit joins the group
	// commit, so it runs before the admission lock is taken.
	//
	// decision: the commit runs for any admitted change naming the owner,
	// the group or the mtime, before the change is authorised and whether or
	// not it moves the charge, as the file is read only under the locks. It
	// writes nothing a caller's COMMIT could not, so it grants nothing. A
	// write staged between the commit and the locks overlaps the call, and
	// its later mtime reads as that write ordered after the change.
	// Overturned if an existence commit is ever found to be visible to a
	// client, or a caller allowed on the share is seen forcing journal syncs
	// with refused chowns or time sets.
	if ch.Mask&(entity.AttrOwner|entity.AttrGroup|entity.AttrModify) != 0 {
		if err := fs.engine.CommitExistence(ctx, a.share.ID, fileOf(t.H)); err != nil {
			release()
			return vfs.WCC{}, storeErr(err)
		}
	}
	a, f, release, err := fs.lockFile(ctx, a, t.H, release)
	if err != nil {
		return vfs.WCC{}, err
	}
	defer release()
	if ch.Guard != nil && !ch.Guard.Equal(f.Change) {
		return vfs.WCC{}, vfs.ErrGuardFailed
	}
	viaOpen := ch.DeleteOnClose != nil || ch.Suspend|ch.Resume != 0
	if viaOpen && (t.Open == nil || t.Open.Open == 0) {
		return vfs.WCC{}, vfs.ErrInvalid
	}
	// Refused before anything is decided or recalled, as the store refuses
	// them: an ACL set it cannot store as given and a mask with nothing to mask.
	if ch.ACL != nil {
		if err := ch.ACL.Check(); err != nil {
			return vfs.WCC{}, storeErr(err)
		}
	}
	if ch.ModeMask != nil && !ch.Changes(entity.AttrMode) || ch.FlagMask != nil && !ch.Changes(entity.AttrFlags) {
		return vfs.WCC{}, vfs.ErrInvalid
	}
	size := ch.Changes(entity.AttrSize)
	if ch.ShrinkOnly && !size {
		return vfs.WCC{}, vfs.ErrInvalid
	}
	if size {
		if err := content(f); err != nil {
			return vfs.WCC{}, err
		}
		if ch.Size < 0 {
			return vfs.WCC{}, vfs.ErrInvalid
		}
	}
	var grant *entity.OpenGrant // of the open that decides a change of the file
	if ch.ACL != nil || ch.Mask != 0 {
		if grant, err = fs.grantOf(ctx, a, t); err != nil {
			return vfs.WCC{}, err
		}
	}
	asked := rightsOf(grant == nil && a.caller.Principal == f.Owner, ch.Attrs)
	want, touch := asked, false
	// beside is ch without the parts that ask a right of their own: the ACL, the
	// size, and of a caller other than the owner, or through an open whose grant
	// decides, the mode, the owner and the group, as the store judges them.
	beside := ch.Attrs
	beside.Mask &^= entity.AttrSize
	if grant != nil || a.caller.Principal != f.Owner {
		beside.Mask &^= entity.AttrMode | entity.AttrOwner | entity.AttrGroup
	}
	if ch.ACL != nil {
		want |= partRights(ch.ACL.Parts, entity.WriteACL)
	}
	if beside.OnlyServerTimes() {
		// A writer sets the access and modify times to the server's on
		// write data alone (RFC 7 §7.7), as the store judges it: a caller
		// holding it is decided on it, one without on write attributes.
		//
		// ponytail: a touch, and a truncate that sets the server's time as
		// well, reads the file's rights twice, Rights then Decide. Decide
		// once on either right when the chokepoint takes a want any of whose
		// rights grants, if SETATTR shows in a profile.
		if grant != nil {
			touch = authz.Holds(*grant, entity.WriteData)
		} else {
			got, err := fs.authz.Rights(ctx, a.caller, t.H, nil, entity.WriteData)
			if err != nil {
				return vfs.WCC{}, storeErr(err)
			}
			touch = got != 0
		}
		if touch {
			want = want&^entity.WriteAttributes | entity.WriteData
		}
	}
	// A size change through a read delegation or a read open is refused
	// before rights are decided and before CheckChange recalls another
	// client's grant for it.
	if size && t.Open != nil {
		err := fs.checks.CheckMode(ctx, a.who(), keyOf(f), *t.Open, entity.WriteData)
		if err != nil {
			return vfs.WCC{}, openErr(err)
		}
	}
	if want != 0 {
		var err error
		if !viaOpen && turnsLockFlags(f, ch) {
			err = storeErr(fs.authz.DecideLockFlags(ctx, a.caller, t.H, grant))
		} else {
			err = fs.decide(ctx, a, vfs.OpSetAttr, t.H, want, grant)
		}
		if err != nil {
			if grant == nil && ownerOnly(a.caller.Identity, f, ch, asked) && errors.Is(err, vfs.ErrAccess) {
				err = vfs.ErrPerm
			}
			return vfs.WCC{}, err
		}
	}
	if f.IsDir() && ch.Names(entity.FlagSparse) {
		// The store refuses it too; refused here, the change recalls and marks
		// nothing first.
		return vfs.WCC{}, typeErr(vfs.ErrIsDir, f)
	}
	if ch.ShrinkOnly && ch.Size >= f.Size {
		size, ch.Mask = false, ch.Mask&^entity.AttrSize
	}
	who, key := a.who(), keyOf(f)
	// onOpen: times set by a caller other than the owner, through an open not
	// named by its ID or a lock state taken under one, which open state admits
	// only on a grant holding write attributes; any other change such an open
	// carries, a writer's touch and one through a delegation, which lends no
	// access, included, keeps the caller's own rights (RFC 17 §3.1).
	//
	// decision: a non-owner whose ACL entry grants write attributes is judged
	// on the open too, so its time set through an open lacking them is refused
	// though RFC 7 §7.7 lets its own rights make it, and the same set on no
	// open succeeds: the store's owner rule is not visible here. It fails
	// closed. Overturned once the store's owner rules are a read-only check
	// this can call.
	id := a.caller.Identity
	if grant != nil {
		id.Privileged = grant.Privileged // as the store judges it
	}
	onOpen := grant == nil && t.Open != nil && t.Open.Kind != openstate.RefDelegated && !touch && ch.Mask&^(attrTimes|entity.AttrSize) == 0 && ch.Mask&attrTimes != 0 && ch.ACL == nil &&
		!id.Privileged && id.Principal != f.Owner
	// decision: open state is asked, and a delete-on-close mark is set,
	// before the store's ownership rules judge the change's values, so a
	// chown or chgrp the store then refuses has still recalled other
	// clients' grants, and a delete-on-close sent with it stays marked
	// though the call answers the refusal. The recall costs a later grant
	// only; no protocol sends a disposition with an owner change in one
	// call. Judge the values first, through a read-only owner check the
	// store exposes, once a client is seen sending both together or a
	// recall storm is traced to refused chowns.
	if what := changeIn(ch); what != 0 {
		if !onOpen {
			what &^= openstate.ChangeTimes
		}
		if err := fs.checks.CheckChange(ctx, who, key, t.Open, what); err != nil {
			return vfs.WCC{}, openErr(err)
		}
	}
	var suspended entity.TimeMask
	if size {
		ref := openstate.OpenRef{Kind: openstate.RefAnonymous, Handle: t.H}
		if t.Open != nil {
			ref = *t.Open
		}
		cut := openstate.ByteRange{Offset: uint64(min(f.Size, ch.Size)), Length: ^uint64(0)}
		if err := fs.checks.CheckIO(ctx, who, key, ref, cut, entity.WriteData); err != nil {
			return vfs.WCC{}, openErr(err)
		}
		if suspended, err = fs.suspended(ctx, a, f, ref); err != nil {
			return vfs.WCC{}, err
		}
		if ch.Changes(entity.AttrModify) {
			suspended |= entity.TimeModify // the truncate staged after it keeps the mtime set with it
		}
	}
	// An owner or group change moves the file's charge, its bytes and one
	// inode, in the store's transaction. Under the admission lock the charge
	// is rehomed: Charged, which the existence commit above brought up to
	// date, and one inode are reserved against the owner and group the change
	// leaves, against only the scopes it moves into, together with every
	// write reservation the file still holds, which moves there. A write
	// staged since the commit therefore charges the new owner checked,
	// whatever its bytes fill. The lock is held to the store's apply, so no
	// write is staged between; the reservation is released once the store
	// has applied the change, and reverted, the writes moved back, when it
	// did not. A privileged caller is held to the limit as any other.
	//
	// A change of owner or group the store refuses with ErrPerm (RFC 7 §7.4)
	// is not rehomed, judged here by the store's own rule, so the quota of
	// the owner or group it names neither answers it nor shows through it.
	//
	// decision: Charged is the joined file's, which counts the bytes a write
	// staged between the existence commit and the locks holds past the
	// record's size, though that write's own reservation moves too: such a
	// write is reserved twice, so a change at the edge of a quota can be
	// refused for it. Both overlap the call. Overturned if a chown is seen
	// refused so, or the store's Charged is read here instead.
	refused := metadata.JudgeOwnerChange(id, f, ch.Attrs) != nil
	applied := false
	if mv, scopes := moved(f, ch.Attrs); len(scopes) > 0 && !refused {
		res, err := fs.rehome(ctx, a, mv, entity.Usage{Bytes: f.Charged, Files: 1}, scopes...)
		if err != nil {
			return vfs.WCC{}, err
		}
		defer func() {
			if applied {
				res.Release()
			} else {
				res.Revert()
			}
		}()
	}
	if viaOpen {
		// The open must be one of f, the file judged here, since open state
		// changes the file of the open its ID names.
		g, name, err := fs.opens.OpenGrant(ctx, who, openstate.OpenRef{Kind: openstate.RefOpened, Open: t.Open.Open, Handle: t.H})
		if err != nil {
			return vfs.WCC{}, openErr(err)
		}
		if ch.DeleteOnClose != nil && *ch.DeleteOnClose {
			// Decided as the unlink it defers will be, so a mark that unlink
			// would refuse is refused here. A stream's open and one whose
			// entry is gone are left to open state.
			if g.File == f.ID && g.Via != nil {
				if err := fs.authz.DecideThrough(ctx, a.caller, vfs.OpSetAttr, g, t.H, g.Via, name); err != nil {
					return vfs.WCC{}, storeErr(err)
				}
			}
			// The read-only marker refuses a delete-on-close mark where it
			// is set, not at the unlink the mark defers (RFC 7 §7.9).
			if f.IsReadOnly() && !ignoresReadOnly(ch, g) {
				return vfs.WCC{}, &vfs.AccessError{Cause: vfs.AccessReadOnly}
			}
		}
		u := openstate.OpenUpdate{Delete: ch.DeleteOnClose, Suspend: ch.Suspend, Resume: ch.Resume}
		if err := fs.opens.Update(ctx, who, t.Open.Open, u); err != nil {
			return vfs.WCC{}, openErr(err)
		}
	}
	set := fs.meta.Files().SetAttrs
	if size && !a.caller.Privileged && !id.Privileged { // those clearSetID clears for
		set = fs.meta.Files().SetAttrsTruncating
	}
	rest := ch.Attrs
	rest.Mask &^= entity.AttrSize
	left := f // f as the rest of the change leaves it
	if rest.Mask != 0 || ch.ACL != nil {
		if onOpen {
			id.Privileged = true
		}
		undo := func() {}
		if rest.Mask&(entity.AttrAccess|entity.AttrAccessNow) != 0 {
			undo = fs.atimes.drop(accessKey{f.Share, f.ID})
		}
		if left, err = set(ctx, id, t.H, rest, ch.ModeMask, ch.ACL, grant); err != nil {
			undo()
			return vfs.WCC{}, storeErr(err)
		}
		applied = true
	}
	if size {
		if err := fs.truncate(ctx, a, t, left, ch.Attrs, suspended); err != nil {
			if applied {
				// What the store committed is reported, as a full change is.
				part := ch
				part.Attrs = rest
				fs.entryChanged(ctx, a, t.Open, f, changeIn(part))
				return vfs.WCC{}, &vfs.PartialError{Applied: rest.Mask, Err: err}
			}
			return vfs.WCC{}, err
		}
	}
	w := fs.wcc(ctx, a, t.H, f)
	fs.entryChanged(ctx, a, t.Open, f, changeIn(ch))
	return w, nil
}

// grantOf is the grant of the open t names by its ID, which decides what is
// changed of its file through it, or read of its security (RFC 17 §4.6), and
// whether it may flush (§3.0); nil for a call through none, which is decided afresh. An open that is gone or
// disconnected, another caller's, or one of another file is refused. A named
// stream has no security of its own: its open's grant is on its file's.
//
// decision: only an open named by its ID decides one. An NFSv4 SETATTR's
// stateid names the open its size goes through (RFC 8881 §18.30), whose access
// is read and write alone, so deciding an ACL or an owner beside the size by it
// would refuse what the same request without the size is allowed. Overturned by
// a protocol that changes security through an open it names otherwise.
func (fs *Filesystem) grantOf(ctx context.Context, a *admitted, t vfs.Target) (*entity.OpenGrant, error) {
	if t.Open == nil || t.Open.Open == 0 {
		return nil, nil
	}
	g, _, err := fs.opens.OpenGrant(ctx, a.who(), openstate.OpenRef{Kind: openstate.RefOpened, Open: t.Open.Open, Handle: t.H})
	if err != nil {
		return nil, openErr(err)
	}
	g.File = fileOf(t.H)
	return &g, nil
}

// decide decides want of the file h for op: by grant, the one of the open the
// call names by its ID, or afresh for nil.
func (fs *Filesystem) decide(ctx context.Context, a *admitted, op vfs.Op, h vfs.Handle, want vfs.Access, grant *entity.OpenGrant) error {
	if grant != nil {
		return storeErr(fs.authz.DecideByGrant(ctx, a.caller, op, *grant, h, want))
	}
	return storeErr(fs.authz.Decide(ctx, a.caller, op, h, nil, nil, want))
}

// turnsLockFlags reports whether ch changes no more of f than its immutable and
// append-only flags, f holding one: the one SetAttr it accepts.
func turnsLockFlags(f vfs.File, ch vfs.AttrChange) bool {
	const lock = entity.FlagImmutable | entity.FlagAppendOnly
	return f.Flags&lock != 0 && ch.Mask == entity.AttrFlags && ch.ACL == nil && (ch.FlagsOver(f.Flags)^f.Flags)&^lock == 0
}

// partRights is what the parts named of an ACL ask of the chokepoint: access,
// read or write the ACL, for the access list, and the system-security right
// for the audit list (RFC 19 §3.5). A set of the audit list needs write the
// ACL in the caller's share grant too, which the store asks in the set's
// transaction, whatever the file's ACL gives the caller.
//
// decision: the audit list is guarded by the part a set names, not by what
// it carries: a set naming the access list alone keeps the stored audit list
// for every caller, an administrator included, rather than emptying it, so a
// tool that rebuilds the access list from scratch does not turn auditing off
// without saying so (RFC 21 §11.3). The cost, a ceiling: a protocol that
// cannot name the audit list apart, as NFSv4.0 cannot, gives an administrator
// no way to empty a non-empty one; it is emptied by a set naming it, as
// NFSv4.1's sacl or an SMB descriptor makes. Overturned if an administrator
// is shown to need to empty it over NFSv4.0.
func partRights(parts vfs.ACLParts, access vfs.Access) vfs.Access {
	var want vfs.Access
	if parts&entity.ACLAccess != 0 {
		want |= access
	}
	if parts&entity.ACLAudit != 0 {
		want |= entity.SystemSecurity
	}
	return want
}

// changeIn is what open state judges of ch: its attributes, the mode's bits
// outside a mask left out, and an ACL set as a change of security.
func changeIn(ch vfs.AttrChange) openstate.ChangeMask {
	a := ch.Attrs
	if ch.ModeMask != nil {
		a.Mode &= *ch.ModeMask
	}
	what := changeOf(a)
	if ch.ACL != nil {
		what |= openstate.ChangeAttrs | openstate.ChangeSecurity
	}
	return what
}

// moved is whom a change of f's owner or group moves its charge to, the
// owner and group it leaves, each f's own where ch does not change it, and
// the scopes it moves into: the user scope for a new owner and the group
// scope for a new group; none when it changes neither.
func moved(f vfs.File, ch vfs.Attrs) (c quota.Charge, scopes []vfs.QuotaScope) {
	c = charged(f)
	if ch.Changes(entity.AttrOwner) && ch.Owner != f.Owner {
		c.Owner = ch.Owner
		scopes = append(scopes, vfs.QuotaUser)
	}
	if ch.Changes(entity.AttrGroup) && ch.Group != f.Group {
		c.Group = ch.Group
		scopes = append(scopes, vfs.QuotaGroup)
	}
	return c, scopes
}

// truncate stages f's size change in the engine, once an unprivileged
// caller's change has cleared setuid and setgid in a committed change, as a
// write's does, which changes the mode alone; a change naming the mode has
// set or cleared them itself. f is the file as the rest of the change left it.
// It leaves alone the times suspended names.
func (fs *Filesystem) truncate(ctx context.Context, a *admitted, t vfs.Target, f vfs.File, ch vfs.Attrs, suspended entity.TimeMask) error {
	if !ch.Changes(entity.AttrMode) {
		if _, err := fs.clearSetID(ctx, a, t, f, false); err != nil {
			return err
		}
	}
	return storeErr(fs.engine.Truncate(engine.WithSuspended(ctx, suspended), f.Share, f.ID, ch.Size))
}

// attrTimes are the attributes that are times.
const attrTimes = entity.AttrBirth | entity.AttrAccess | entity.AttrModify | entity.AttrAccessNow | entity.AttrModifyNow

// rightsOf is what an attribute change asks of the chokepoint, each
// attribute its own right: a size write data; a mode write the ACL; an owner
// change the owner, of any caller but the file's owner (RFC 19 §3.1); a group
// change the owner, or write the ACL for the file's owner; anything else write
// attributes, which setAttr relaxes to write data for a writer setting the
// times to the server's. owner is whether the caller is the file's owner and
// comes through no open whose grant decides: there an owner and a group ask
// change the owner of its owner too (RFC 22 §11).
func rightsOf(owner bool, a vfs.Attrs) vfs.Access {
	var want vfs.Access
	if a.Changes(entity.AttrSize) {
		want |= entity.WriteData
	}
	if a.Changes(entity.AttrMode) {
		want |= entity.WriteACL
	}
	// decision: the file's owner asks nothing to set the owner, so its chown
	// to itself is allowed and its give-away is refused by the store with
	// ErrPerm, as chown(2) answers (RFC 7 §7.4); any other caller asks change
	// the owner, and the walk refuses one without it. The owner's change of
	// owner reaches no Decide, so it emits no access event; the store's
	// mayChange still applies the share grant, the client rule's narrowing
	// and the privilege rule. Withdraw it if an audit needs every owner
	// change.
	if a.Changes(entity.AttrOwner) && !owner {
		want |= entity.WriteOwner
	}
	if a.Changes(entity.AttrGroup) {
		if owner {
			want |= entity.WriteACL
		} else {
			want |= entity.WriteOwner
		}
	}
	if a.Mask&^(entity.AttrSize|entity.AttrMode|entity.AttrOwner|entity.AttrGroup) != 0 {
		want |= entity.WriteAttributes
	}
	return want
}

// ownerOnly reports whether ch, asking asked, is a change only the file's owner
// or a privileged caller may make, which a non-owner is refused ErrPerm
// whatever its access (RFC 7 §7.4, RFC 19 §4.1): a mode or a time the client
// gives, asking write the ACL or write attributes and nothing else. A size, a
// time set to the server's, which a writer may make, an owner or group change
// and an ACL set keep the walk's ErrAccess, as chmod(2) and utimensat(2)
// answer EPERM and truncate(2), a touch without write and an ACL set EACCES.
//
// decision: a non-owner granted write the ACL or write attributes by an ACL
// entry is allowed as before; only a refusal is answered ErrPerm, so the walk
// still decides who may, and a refusal by the share's grant reads as the owner
// rule's for a non-owner too. Withdraw it if a client is seen telling the two
// apart for a non-owner.
func ownerOnly(id entity.Identity, f vfs.File, ch vfs.AttrChange, asked vfs.Access) bool {
	return !id.Privileged && id.Principal != f.Owner && ch.ACL == nil && !ch.OnlyServerTimes() &&
		asked != 0 && asked&^(entity.WriteACL|entity.WriteAttributes) == 0
}

// changeOf is what open state judges of an attribute change: nothing for
// none.
func changeOf(a vfs.Attrs) openstate.ChangeMask {
	if a.Mask == 0 {
		return 0
	}
	what := openstate.ChangeAttrs
	if a.Changes(entity.AttrSize) {
		what |= openstate.ChangeSize
	}
	if a.Mask&attrTimes != 0 {
		what |= openstate.ChangeTimes
	}
	if a.Mask&(entity.AttrOwner|entity.AttrGroup|entity.AttrMode) != 0 {
		what |= openstate.ChangeSecurity
	}
	if a.Changes(entity.AttrMode) && a.Mode&(entity.ModeSetuid|entity.ModeSetgid) != 0 {
		what |= openstate.ChangeSetID
	}
	return what
}

// GetACL is the parts named of the ACL of t's file, no other part, and the
// owner and group of the same read: the stored ACL, or the one its mode
// implies. The access list asks read the ACL and the audit
// list the system-security right, which alone suffices to read it: ACLAudit
// without it is ErrAccess, and ACLAuditIfHeld leaves the list out instead.
// A read naming neither list is ErrInvalid. Through an open that t names by its
// ID, both are the rights that open was granted, whatever the file's ACL says
// now (RFC 17 §4.6). A pseudo directory's access list
// is the one mode 0555 implies, and its audit list is empty.
//
// decision: a pseudo directory's empty audit list is read by every caller
// naming it, not by an administrator alone, as no share grant there names
// any caller admin, so none can be told from another; an empty list shows
// nobody what is watched. Refuse it to a caller other than an administrator
// once the admin flag is known outside a share.
func (fs *Filesystem) GetACL(ctx context.Context, c vfs.Call, t vfs.Target, parts vfs.ACLParts) (vfs.ACLView, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.ACLView{}, err
	}
	defer done()
	if err := parts.CheckRead(); err != nil {
		return vfs.ACLView{}, storeErr(err)
	}
	a, release, err := fs.admitHandle(ctx, c, t.H)
	if err != nil {
		return vfs.ACLView{}, err
	}
	defer release()
	if a == nil {
		if _, err := fs.pseudoNode(ctx, t.H); err != nil {
			return vfs.ACLView{}, err
		}
		var acl vfs.ACL
		if parts&entity.ACLAccess != 0 {
			acl = entity.ACLFromMode(0o555, true)
			if parts&entity.ACLListFlags != 0 {
				acl.Flags = entity.ACLDefaulted
			}
		}
		return vfs.ACLView{ACL: acl}, nil
	}
	grant, err := fs.grantOf(ctx, a, t)
	if err != nil {
		return vfs.ACLView{}, err
	}
	if want := partRights(parts, entity.ReadACL); want != 0 {
		if err := fs.decide(ctx, a, vfs.OpGetACL, t.H, want, grant); err != nil {
			return vfs.ACLView{}, err
		}
	}
	view, err := fs.meta.Files().ACL(ctx, a.caller.Identity, t.H, parts, grant)
	return view, storeErr(err)
}

// SetACL stores acl on t's file, and the mode it implies, as SetAttr's set
// of the access list and its flags, with the audit list and its flags when
// acl carries audit entries: their rights are partRights', a set naming no
// audit list keeps the stored one for every caller, and one the store
// cannot store as given is ErrInvalid before anything is held or recalled.
func (fs *Filesystem) SetACL(ctx context.Context, c vfs.Call, t vfs.Target, acl vfs.ACL) (vfs.WCC, error) {
	set := vfs.ACLSet{ACL: acl, Parts: entity.ACLAccess | entity.ACLListFlags}
	if len(acl.Audit) > 0 {
		set.Parts |= entity.ACLAudit
	}
	check := func() error { return storeErr(set.Check()) }
	return fs.change(ctx, c, t, vfs.OpSetACL, partRights(set.Parts, entity.WriteACL), openstate.ChangeAttrs|openstate.ChangeSecurity, check,
		func(a *admitted, grant *entity.OpenGrant) error {
			_, err := fs.meta.Files().SetAttrs(ctx, a.caller.Identity, t.H, entity.Attrs{}, nil, &set, grant)
			return storeErr(err)
		})
}

// Xattrs is h's xattrs, in name order; a pseudo directory holds none.
func (fs *Filesystem) Xattrs(ctx context.Context, c vfs.Call, h vfs.Handle) (xs []vfs.Xattr, err error) {
	err = fs.readXattrs(ctx, c, vfs.OpXattrs, h, func(ctx context.Context, a *admitted) (err error) {
		xs, err = fs.xattrs(ctx, a, h)
		return err
	})
	return xs, err
}

// XattrSizes is a page of h's xattrs without their values, as the store's
// Files.XattrSizes cuts it.
func (fs *Filesystem) XattrSizes(ctx context.Context, c vfs.Call, h vfs.Handle, after []byte, room int) (xs []vfs.XattrSize, more bool, err error) {
	err = fs.readXattrs(ctx, c, vfs.OpXattrSizes, h, func(ctx context.Context, a *admitted) (err error) {
		xs, more, err = fs.meta.Files().XattrSizes(ctx, a.caller.Identity, h, after, room)
		return storeErr(err)
	})
	return xs, more, err
}

// XattrValues is the xattrs of h that want names, as the store's
// Files.XattrValues reads them.
func (fs *Filesystem) XattrValues(ctx context.Context, c vfs.Call, h vfs.Handle, want []vfs.XattrSize) (xs []vfs.Xattr, err error) {
	err = fs.readXattrs(ctx, c, vfs.OpXattrValues, h, func(ctx context.Context, a *admitted) (err error) {
		xs, err = fs.meta.Files().XattrValues(ctx, a.caller.Identity, h, want)
		return storeErr(err)
	})
	return xs, err
}

// readXattrs runs read once c is admitted to h and may read its xattrs. It
// does not run it for a pseudo directory, which holds none.
func (fs *Filesystem) readXattrs(ctx context.Context, c vfs.Call, op vfs.Op, h vfs.Handle, read func(context.Context, *admitted) error) error {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return err
	}
	defer done()
	a, release, err := fs.admitHandle(ctx, c, h)
	if err != nil || a == nil {
		return fs.pseudoOnly(ctx, h, err)
	}
	defer release()
	if err := fs.authz.Decide(ctx, a.caller, op, h, nil, nil, entity.ReadNamedAttrs); err != nil {
		return storeErr(err)
	}
	return read(ctx, a)
}

func (fs *Filesystem) xattrs(ctx context.Context, a *admitted, h vfs.Handle) ([]vfs.Xattr, error) {
	var xs []vfs.Xattr
	for x, err := range fs.meta.Files().Xattrs(ctx, a.caller.Identity, h) {
		if err != nil {
			return nil, storeErr(err)
		}
		xs = append(xs, x)
	}
	return xs, nil
}

// SetXattr sets one xattr of t's file. A name or value the store refuses is
// refused first, so its answer is never the mode's (RFC 17 §4.3); then
// XattrCreate refuses a name that exists, ErrExist, and XattrReplace one that
// does not, ErrNotFound. Both are judged under the file's accept lock, which
// every change of its xattrs holds.
func (fs *Filesystem) SetXattr(ctx context.Context, c vfs.Call, t vfs.Target, x vfs.Xattr, m vfs.XattrMode) (vfs.WCC, error) {
	return fs.change(ctx, c, t, vfs.OpSetXattr, entity.WriteNamedAttrs, openstate.ChangeAttrs, nil,
		func(a *admitted, grant *entity.OpenGrant) error {
			if err := metadata.CheckXattr(x); err != nil {
				return storeErr(err)
			}
			if m != vfs.XattrEither {
				xs, err := fs.xattrs(ctx, a, t.H)
				if err != nil {
					return err
				}
				has := false
				for _, y := range xs {
					has = has || bytes.Equal(y.Name, x.Name)
				}
				switch {
				case m == vfs.XattrCreate && has:
					return vfs.ErrExist
				case m == vfs.XattrReplace && !has:
					return vfs.ErrNotFound
				}
			}
			return storeErr(fs.meta.Files().SetXattr(ctx, a.caller.Identity, t.H, x, grant))
		})
}

// ChangeXattrs applies xs to t's file in one change of it, all or none, as the
// store's Files.ChangeXattrs matches and bounds them.
func (fs *Filesystem) ChangeXattrs(ctx context.Context, c vfs.Call, t vfs.Target, xs []vfs.Xattr) (vfs.WCC, error) {
	return fs.change(ctx, c, t, vfs.OpChangeXattrs, entity.WriteNamedAttrs, openstate.ChangeAttrs, nil,
		func(a *admitted, grant *entity.OpenGrant) error {
			return storeErr(fs.meta.Files().ChangeXattrs(ctx, a.caller.Identity, t.H, xs, grant))
		})
}

// RemoveXattr removes one xattr of t's file. A name SetXattr refuses is
// refused as SetXattr refuses it, ErrInvalid or ErrNameTooLong, since no
// such name is stored; one not there is ErrNotFound.
func (fs *Filesystem) RemoveXattr(ctx context.Context, c vfs.Call, t vfs.Target, name []byte) (vfs.WCC, error) {
	return fs.change(ctx, c, t, vfs.OpRemoveXattr, entity.WriteNamedAttrs, openstate.ChangeAttrs, nil,
		func(a *admitted, grant *entity.OpenGrant) error {
			if err := metadata.CheckXattr(vfs.Xattr{Name: name}); err != nil {
				return storeErr(err)
			}
			return storeErr(fs.meta.Files().RemoveXattr(ctx, a.caller.Identity, t.H, name, grant))
		})
}

// Streams is h's named streams.
//
// ponytail: answers none once admitted and decided: the store declares no
// Files.Streams and nothing creates a named stream yet. List them through
// Files.Streams, each joined with the overlay, once the store declares it.
func (fs *Filesystem) Streams(ctx context.Context, c vfs.Call, h vfs.Handle) ([]vfs.File, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	a, release, err := fs.admitHandle(ctx, c, h)
	if err != nil || a == nil {
		return nil, fs.pseudoOnly(ctx, h, err)
	}
	defer release()
	return nil, storeErr(fs.authz.Decide(ctx, a.caller, vfs.OpStreams, h, nil, nil, entity.ReadAttributes))
}

// Access is the part of want the caller is granted on h, delete through
// parent included; parent is nil when unknown. It refuses nothing: a right
// denied is left out. A pseudo directory grants reading and traversing it.
func (fs *Filesystem) Access(ctx context.Context, c vfs.Call, h, parent vfs.Handle, want vfs.Access) (vfs.Access, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	a, release, err := fs.admitHandle(ctx, c, h)
	if err != nil {
		return 0, err
	}
	defer release()
	if a == nil {
		if _, err := fs.pseudoNode(ctx, h); err != nil {
			return 0, err
		}
		return want & pseudoRights, nil
	}
	got, err := fs.authz.Rights(ctx, a.caller, h, parent, want)
	return got & want, storeErr(err)
}

// change is one change to t's file other than SetAttr's: check, when set,
// refusing its arguments before anything is held, then held as hold holds
// it, want decided for op, by the grant of the open t names by its ID where it
// names one, what admitted by open state, then do, handed that grant or nil,
// answered with the file's WCC.
func (fs *Filesystem) change(ctx context.Context, c vfs.Call, t vfs.Target, op vfs.Op, want vfs.Access, what openstate.ChangeMask, check func() error, do func(*admitted, *entity.OpenGrant) error) (vfs.WCC, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.WCC{}, err
	}
	defer done()
	if check != nil {
		if err := check(); err != nil {
			return vfs.WCC{}, err
		}
	}
	a, f, release, err := fs.hold(ctx, c, t)
	if err != nil {
		return vfs.WCC{}, err
	}
	defer release()
	grant, err := fs.grantOf(ctx, a, t)
	if err != nil {
		return vfs.WCC{}, err
	}
	if err := fs.decide(ctx, a, op, t.H, want, grant); err != nil {
		return vfs.WCC{}, err
	}
	if err := fs.checks.CheckChange(ctx, a.who(), keyOf(f), t.Open, what); err != nil {
		return vfs.WCC{}, openErr(err)
	}
	if err := do(a, grant); err != nil {
		return vfs.WCC{}, err
	}
	w := fs.wcc(ctx, a, t.H, f)
	fs.entryChanged(ctx, a, t.Open, f, what)
	return w, nil
}

// hold admits a change to t's file, takes the file's admission and accept
// locks, and reads its attributes under them: what a WCC's Before is. Its
// release drops both locks and uncounts the call.
func (fs *Filesystem) hold(ctx context.Context, c vfs.Call, t vfs.Target) (*admitted, vfs.File, func(), error) {
	a, release, err := fs.admitTarget(ctx, c, t)
	if err != nil {
		return nil, vfs.File{}, nil, err
	}
	return fs.lockFile(ctx, a, t.H, release)
}

// admitTarget admits a change to t's file, the first half of hold. On an
// error it has already uncounted the call.
func (fs *Filesystem) admitTarget(ctx context.Context, c vfs.Call, t vfs.Target) (*admitted, func(), error) {
	if err := onSession(c, t.Open); err != nil {
		return nil, nil, err
	}
	a, release, err := fs.admitChange(ctx, c, t.H)
	if err != nil {
		release()
		return nil, nil, err
	}
	fs.through(ctx, a, c, t.Open)
	fs.heldBy(ctx, a, t.Open)
	return a, release, nil
}

// lockFile is hold's second half for a call a admitted, whose release
// uncounts it: it takes h's admission and accept locks and reads h under
// them. On an error it has already called release.
func (fs *Filesystem) lockFile(ctx context.Context, a *admitted, h vfs.Handle, release func()) (*admitted, vfs.File, func(), error) {
	k := lockorder.Key(fileOf(h))
	unlock, err := fs.locks.Take(ctx, lockorder.Set{Admit: []lockorder.Key{k}, Accept: []lockorder.Key{k}})
	if err != nil {
		release()
		return nil, vfs.File{}, nil, errContended
	}
	f, err := fs.file(ctx, a, h)
	if err != nil {
		unlock()
		release()
		return nil, vfs.File{}, nil, err
	}
	return a, f, func() { unlock(); release() }, nil
}

// wcc is h's WCC once a change has committed, from before, read in the same
// hold. A protocol that never reports a directory's Before drops it in its
// adapter.
//
// decision: an After the store fails to read is left zero and the change
// answered as done, since it has committed. Overturned if a reply is found
// that must refuse rather than omit its attributes.
func (fs *Filesystem) wcc(ctx context.Context, a *admitted, h vfs.Handle, before vfs.File) vfs.WCC {
	w := vfs.WCC{Before: &before}
	w.After, _ = fs.file(ctx, a, h)
	return w
}
