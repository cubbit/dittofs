package vfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/cubbit/dittofs/internal/vfs/authz"
	"github.com/cubbit/dittofs/internal/vfs/lockorder"
	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// Opens and closes, and the release of a file nothing holds. An open
// resolves or creates its name, decides the rights it asks through the
// directory it resolved through, then has open state judge the deny modes
// held and record it, under the file's admission lock. A close drops the
// open there, then runs what open state left it once that lock is released:
// a deferred unlink, a release.

// errSnapshotOpen answers an open naming a snapshot.
//
// decision: an open of a snapshot is ErrNotFound, as no snapshot can be named
// before RFC 12's store view exists, so every token is one the service never
// issued. Open it read-only through that view once it lands.
var errSnapshotOpen = fmt.Errorf("vfs: no snapshot is served: %w", vfs.ErrNotFound)

// errStreamOpen answers an open naming a stream, which is never answered
// with the file itself.
//
// ponytail: every open naming a stream is ErrInvalid, as the store neither
// lists a file's streams nor creates one. Find the stream among the file's
// and pass its ID to open state once the store holds them.
var errStreamOpen = fmt.Errorf("vfs: no named stream is served: %w", vfs.ErrInvalid)

// Open opens the file req names, by Dir and Name or by H, creating it as its
// disposition allows, and answers the open, the file and the caller's
// maximal access to it. A reconnect attaches the durable open it names to
// the call's session instead. A numbered open refused before open state
// judged it, by admission, the lookup or the grant, still moves its owner's
// sequence (owed). A refused open of a client whose record goes once it holds
// nothing, an NLM host's, drops the record if it holds nothing, however early
// the refusal: a host's first share reservation refused at admission or for
// its rights leaves no record.
func (fs *Filesystem) Open(ctx context.Context, c vfs.Call, req vfs.OpenRequest) (_ vfs.OpenResult, err error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.OpenResult{}, err
	}
	defer done()
	defer func() {
		if err != nil && c.Client != 0 {
			fs.clients.Idle(ctx, c.Client)
		}
	}()
	at := req.H
	if len(req.Name) > 0 {
		at = req.Dir
	}
	var a *admitted
	defer func() {
		if err != nil && (a == nil || !a.sequenced) {
			err = fs.owed(ctx, c, a, vfs.Anonymous(at), req.Owner, req.Seqs, err)
		}
	}()
	switch {
	case req.Snapshot != nil:
		return vfs.OpenResult{}, errSnapshotOpen
	case len(req.Stream) > 0:
		return vfs.OpenResult{}, errStreamOpen
	}
	// A host's lock service opens an existing file by handle, for a share
	// reservation; any other HostCall open is refused at admission.
	w := how(0)
	if len(req.Name) == 0 && req.Disposition == vfs.OpenExisting && !req.DeleteOnClose && req.Reconnect == nil {
		w = hostLock
	}
	a, release, err := fs.admitHandleFor(ctx, c, at, w)
	if err != nil {
		return vfs.OpenResult{}, err
	}
	defer release()
	if a == nil {
		if !typesAgree(req) {
			return vfs.OpenResult{}, vfs.ErrInvalid
		}
		return vfs.OpenResult{}, fs.pseudoOpen(ctx, at, req.Disposition)
	}
	req.Name = a.spelled(c, req.Name)
	if req.Reconnect != nil {
		return fs.reconnect(ctx, a, c, req)
	}
	if r, done, err := fs.replay(ctx, a, c, req); done {
		return r, err
	}
	// The whole open, its lookup, create and truncate included, is decided
	// as the open is: unless privilege counts on every call, privileged only
	// with backup or restore intent.
	a.caller.Privileged = a.privileged && (privilegeOnEveryCall(c) || req.Backup)
	switch {
	case req.DeleteOnClose && req.Access&entity.Delete == 0:
		// Refused before anything is created, as an open asking delete on
		// close without delete opens nothing.
		return vfs.OpenResult{}, vfs.ErrInvalid
	case !typesAgree(req):
		return vfs.OpenResult{}, vfs.ErrInvalid
	case req.Access&^(entity.EntryRights|entity.SystemSecurity|vfs.MaximumAllowed) != 0:
		// A right no entry names is granted to no one on an existing file,
		// so a creating open, which decides nothing on the new file, is
		// refused it too.
		return vfs.OpenResult{}, vfs.ErrAccess
	case req.Access&entity.SystemSecurity != 0 && !a.caller.Admin:
		// Only an admin reads or writes the audit list, as SetACL guards it,
		// so a creating open, which decides nothing on the new file, cannot
		// hand it to another caller either.
		return vfs.OpenResult{}, &vfs.AccessError{Cause: vfs.AccessSystemSecurity}
	case len(req.Name) == 0:
		return fs.openHandle(ctx, a, c, req)
	}
	if creates(req.Disposition) {
		if req.Create.Attrs, err = fs.owners(ctx, c, req.Create.Attrs, req.Create.Owners); err != nil {
			return vfs.OpenResult{}, err
		}
	}
	for {
		seen, err := fs.entryIf(ctx, a, req.Dir, req.Name)
		if err != nil {
			return vfs.OpenResult{}, err
		}
		r, again, err := fs.openLocked(ctx, a, c, req, seen)
		if !again {
			return r, err
		}
	}
}

// openLocked is one attempt of an open by name, seen the file the name named
// when looked up, nil for none. It holds the directory's admission lock and
// seen's, or, to create, the directory's create locks and the admission lock
// of the ID the new file will take, or of seen for an exclusive create, and
// reads what the name names again under them: again is set when it moved. An
// exclusive create, CreateNew with a verifier, of a name already taken is
// ErrExist before any right is decided where the file's verifier is not the
// request's, but for a link RefuseSymlink refuses, and otherwise still made as a create, so the store answers the
// file it made: the retry of a create whose answer was lost (RFC 7 section
// 2.10).
//
// decision: the retry is granted as the create was where the caller owns
// the file, its creator retrying, and decided as an open of an existing file
// otherwise, since a verifier is the client's own choice and may be guessed
// or quoted by another caller (RFC 7 section 2.10). The check is by
// principal alone: every caller a share squashes, a None caller among them,
// is the share's one Anonymous principal (RFC 18 section 6.2), so the check
// does not separate squashed callers, and any of them quoting the verifier
// is granted as the create was. Overturned if a client is seen creating a
// file another principal owns and failing its retry, or if squashed callers
// must be told apart.
func (fs *Filesystem) openLocked(ctx context.Context, a *admitted, c vfs.Call, req vfs.OpenRequest, seen *vfs.File) (_ vfs.OpenResult, again bool, _ error) {
	id := entity.NewFileID()
	exclusive := req.Disposition == vfs.CreateNew && req.Create.Verifier != nil
	set := creating(req.Dir)
	set.Admit = append(set.Admit, lockorder.Key(id))
	switch {
	case seen != nil && exclusive:
		set.Admit[len(set.Admit)-1] = lockorder.Key(seen.ID)
	case seen != nil:
		k := lockorder.Key(seen.ID)
		set = lockorder.Set{Admit: []lockorder.Key{lockorder.Key(fileOf(req.Dir)), k}}
		if overwrites(req.Disposition) {
			set.Accept = []lockorder.Key{k}
		}
	}
	unlock, err := fs.locks.Take(ctx, set)
	if err != nil {
		return vfs.OpenResult{}, false, errContended
	}
	var undone func()
	defer func() { runAfter(undone) }() // deferred first, so it runs after unlock
	defer unlock()
	// decision: under the locks the name is confirmed with one entry read and
	// the file's, not looked up again: traverse on req.Dir was decided by the
	// lookup that found seen, and is not decided again here, so a traverse
	// right withdrawn between that lookup and the locks does not refuse this
	// open, as a path walk's search checks are not repeated at the open that
	// follows it. Every right on the file itself is still decided under the
	// locks, by grant. Nor is req.Dir read: an open that creates nothing,
	// finding no name before or after req.Dir is removed in between, answers
	// ErrNotFound where the lookup answered ErrStale. Look the name up again
	// here if a client is found to rely on a withdrawn traverse right
	// refusing an open already under way, or on that ErrStale.
	// Asked again under the locks, which a first run still going held.
	if r, done, err := fs.replayed(ctx, a, c, req); done {
		return r, false, err
	}
	f, err := fs.named(ctx, req.Dir, req.Name)
	if err != nil || (f == nil) != (seen == nil) || f != nil && f.ID != seen.ID {
		return vfs.OpenResult{}, err == nil, err
	}
	switch {
	case f != nil && req.RefuseSymlink && f.IsSymlink():
		return vfs.OpenResult{File: *f}, false, typeErr(vfs.ErrInvalid, *f)
	case f != nil && req.Disposition == vfs.CreateNew && !exclusive,
		f != nil && exclusive && !bytes.Equal(f.CreateVerifier, req.Create.Verifier[:]):
		return vfs.OpenResult{}, false, vfs.ErrExist
	case f != nil && !exclusive:
		r, after, err := fs.grant(ctx, a, c, req, entity.NewHandle(a.share.ID, f.ID), *f, false)
		undone = after
		return r, false, err
	case overwrites(req.Disposition) && !creates(req.Disposition) && a.caller.ReadOnly != entity.NotNarrowed:
		// As on a file that is there: a read-only volume refuses an
		// overwrite before it looks for the file (MS-FSA 2.1.5.1).
		return vfs.OpenResult{}, false, vfs.ErrReadOnly
	case !creates(req.Disposition):
		return vfs.OpenResult{}, false, vfs.ErrNotFound
	}
	if req.DeleteOnClose && markers(req)&entity.FlagReadOnly != 0 {
		// Refused before the file is made, so nothing is left behind.
		return vfs.OpenResult{}, false, &vfs.AccessError{Cause: vfs.AccessReadOnly}
	}
	cr, err := fs.createLocked(ctx, a, c, vfs.OpOpen, req.Dir, req.Name, req.Create, id)
	if err != nil {
		return vfs.OpenResult{}, false, err
	}
	r, after, err := fs.grant(ctx, a, c, req, cr.Handle, cr.File, f == nil || cr.File.Owner == a.caller.Principal)
	undone = after
	if err == nil {
		r.Created, r.Dir = true, &cr.Dir
	}
	return r, false, err
}

// openHandle is an open by handle, which creates nothing, under the file's
// admission lock and, to overwrite it, its accept lock.
func (fs *Filesystem) openHandle(ctx context.Context, a *admitted, c vfs.Call, req vfs.OpenRequest) (vfs.OpenResult, error) {
	k := lockorder.Key(fileOf(req.H))
	set := lockorder.Set{Admit: []lockorder.Key{k}}
	if overwrites(req.Disposition) {
		set.Accept = []lockorder.Key{k}
	}
	unlock, err := fs.locks.Take(ctx, set)
	if err != nil {
		return vfs.OpenResult{}, errContended
	}
	var undone func()
	defer func() { runAfter(undone) }() // deferred first, so it runs after unlock
	defer unlock()
	// Asked again under the locks, which a first run still going held.
	if r, done, err := fs.replayed(ctx, a, c, req); done {
		return r, err
	}
	f, err := fs.meta.Files().Get(ctx, a.caller.Identity, req.H)
	switch {
	case err != nil:
		return vfs.OpenResult{}, storeErr(err)
	case req.RefuseSymlink && f.IsSymlink():
		return vfs.OpenResult{File: f}, typeErr(vfs.ErrInvalid, f)
	case req.Disposition == vfs.CreateNew:
		return vfs.OpenResult{}, vfs.ErrExist
	}
	r, undone, err := fs.grant(ctx, a, c, req, req.H, f, false)
	return r, err
}

// replay is replayed for a caller holding no lock: a replay's open is found,
// then asked for again under its file's admission lock, which the first run
// holds until it has truncated the file and answered, or failed and undone
// the open.
func (fs *Filesystem) replay(ctx context.Context, a *admitted, c vfs.Call, req vfs.OpenRequest) (_ vfs.OpenResult, done bool, _ error) {
	o, err := fs.askReplay(ctx, a, c, req)
	if err != nil || !o.Replayed {
		return vfs.OpenResult{}, err != nil, err
	}
	unlock, err := fs.locks.Take(ctx, lockorder.Set{Admit: []lockorder.Key{lockorder.Key(o.Open.File)}})
	if err != nil {
		return vfs.OpenResult{}, true, errContended
	}
	defer unlock()
	return fs.replayed(ctx, a, c, req)
}

// askReplay asks open state for the open req's create ID names.
func (fs *Filesystem) askReplay(ctx context.Context, a *admitted, c vfs.Call, req vfs.OpenRequest) (openstate.OpenResult, error) {
	o, err := fs.opens.Replay(ctx, a.who(), a.share.ID, openstate.OpenRequest{
		Lease: req.Lease, Durable: openstate.DurableKeys{Create: req.CreateID}, Session: c.Session, Replay: req.Replay,
	})
	if err != nil {
		return openstate.OpenResult{}, openErr(err)
	}
	return o, nil
}

// replayed answers a create whose create ID names an open the caller's client
// holds, before the create is judged and under the locks its first run takes:
// a replay with that open, its file as it stands and the caller's maximal
// access, any other refused. done is false where no open is named, and the
// create is made as any other. A failed read leaves the open held, as its
// client may hold the first answer.
func (fs *Filesystem) replayed(ctx context.Context, a *admitted, c vfs.Call, req vfs.OpenRequest) (_ vfs.OpenResult, done bool, _ error) {
	o, err := fs.askReplay(ctx, a, c, req)
	if err != nil || !o.Replayed {
		return vfs.OpenResult{}, err != nil, err
	}
	r, err := fs.heldOpen(ctx, a, c, o)
	return r, true, err
}

// heldOpen is the answer for o, an open the caller held before this call: its
// file as it stands, the access stored with it, its grant and durability, and
// the caller's maximal access, without privilege unless privilege counts on
// every call, as a new open answers it.
func (fs *Filesystem) heldOpen(ctx context.Context, a *admitted, c vfs.Call, o openstate.OpenResult) (vfs.OpenResult, error) {
	h := entity.NewHandle(a.share.ID, o.Open.File)
	var via vfs.Handle
	if !o.Open.Via.IsZero() {
		via = entity.NewHandle(a.share.ID, o.Open.Via)
	}
	r := vfs.OpenResult{
		Ref:     vfs.OpenRef{Kind: openstate.RefOpened, State: o.Open.Ref, Open: o.Open.ID, Handle: h},
		Granted: o.Open.Mode.Access, Grant: o.Grant, Durability: o.Open.Durability, Timeout: o.Open.Durable.Timeout,
		WriteThrough: o.Open.WriteThrough,
	}
	var err error
	if r.File, err = fs.file(ctx, a, h); err != nil {
		return r, err
	}
	r.MaximalAccess, err = fs.authz.Rights(ctx, forOpen(a.caller, c, false), h, via, entity.EntryRights)
	return r, storeErr(err)
}

// runAfter runs what an undone open left to run once its locks are released,
// if anything.
func runAfter(f func()) {
	if f != nil {
		f()
	}
}

// grant decides and records the open of f, which h names, holding f's
// admission lock: for a request stating the type it opens, f's type first,
// any other refused before anything is decided or recorded; the rights it
// asks, decided through the directory it was resolved through, an overwrite
// deciding write data besides; for a maximal
// open every right the caller holds besides; then open state's deny modes,
// which a handle-caching grant over a conflict breaks first, answering
// ErrDelay, an overwrite's truncate judged against them as a write; then the
// truncate, under f's accept lock. An overwrite holds only the access it
// asked: write data is the truncate's, not the open's. created is
// set for a file the open made. Over SMB the open is decided with the
// caller's privilege only on a backup or restore intent, and the maximal
// access it answers never with it. An open whose answer fails once open
// state recorded it is undone: an open the owner held goes back to what it
// held, and a new open is closed. What the undo leaves, a deferred unlink or
// a release, runs as after a Close (RFC 17 §5.3): through the func grant
// returns, which its caller runs once it has released its locks.
//
// decision: an open that created its file is granted what it asks without
// deciding it on the new file, as the add right on its directory was
// decided (RFC 19 §3.1): a create asking write with a mode granting none, as an extracting
// archiver sends, is granted, as POSIX's open with O_CREAT is. Its maximal
// access is still the file's own. Overturned by an inherited ACL found to
// deny its creator a right the create needs.
func (fs *Filesystem) grant(ctx context.Context, a *admitted, c vfs.Call, req vfs.OpenRequest, h vfs.Handle, f vfs.File, created bool) (vfs.OpenResult, func(), error) {
	overwrite := overwrites(req.Disposition) && !created
	var via vfs.Handle
	if len(req.Name) > 0 {
		via = req.Dir
	}
	// f is the call's subject whether a handle names it or the name reaches
	// it, so a refusal for its type is a TypeError either way (RFC 17 §4.3).
	switch {
	case req.DirectoryOnly && !f.IsDir():
		return vfs.OpenResult{}, nil, typeErr(vfs.ErrNotDir, f)
	case (req.RegularOnly || req.NonDirectory) && f.IsDir():
		return vfs.OpenResult{}, nil, typeErr(vfs.ErrIsDir, f)
	case req.RegularOnly && !f.IsRegular():
		return vfs.OpenResult{}, nil, typeErr(vfs.ErrInvalid, f)
	}
	if overwrite {
		if err := content(f); err != nil {
			return vfs.OpenResult{}, nil, err
		}
	}
	access := req.Access &^ vfs.MaximumAllowed
	cp := a.caller
	rights := fs.authz.Rights
	if created {
		rights = fs.authz.RightsCreated
	}
	max, err := rights(ctx, cp, h, via, entity.EntryRights)
	if err != nil {
		return vfs.OpenResult{}, nil, storeErr(err)
	}
	maximal := max
	if cp.Privileged && !privilegeOnEveryCall(c) {
		if maximal, err = rights(ctx, forOpen(cp, c, false), h, via, entity.EntryRights); err != nil {
			return vfs.OpenResult{}, nil, storeErr(err)
		}
	}
	if req.Access&vfs.MaximumAllowed != 0 {
		if max == 0 {
			return vfs.OpenResult{}, nil, vfs.ErrAccess
		}
		access |= max
	}
	if !created {
		need := access
		if overwrite {
			need |= entity.WriteData
			if req.OverwriteMarkers {
				need |= entity.WriteAttributes
			}
			if len(req.Create.Xattrs) != 0 {
				need |= entity.WriteNamedAttrs
			}
		}
		// Asking delete on close is decided as the unlink it defers too, so a
		// sticky directory refuses the open, not the close, which could tell no
		// client. A directory that holds an entry is no exception: it may hold
		// none by its close. The read-only marker has its own refusal below.
		if req.DeleteOnClose && via != nil && !f.IsReadOnly() {
			g := entity.OpenGrant{File: f.ID, Granted: access, Privileged: req.Backup && cp.Privileged, Via: via}
			err = fs.authz.DecideMarking(ctx, cp, g, h, via, req.Name, need)
		} else {
			err = fs.authz.Decide(ctx, cp, vfs.OpOpen, h, via, req.Name, need)
		}
		if err != nil {
			return vfs.OpenResult{}, nil, storeErr(err)
		}
	}
	if overwrite && req.OverwriteMarkers && f.Flags&^markers(req)&(entity.FlagHidden|entity.FlagSystem) != 0 {
		// A hidden or system file is overwritten only by a caller that says it
		// is one (RFC 17 §5.3).
		return vfs.OpenResult{}, nil, vfs.ErrAccess
	}
	if req.DeleteOnClose && f.IsReadOnly() {
		// The read-only marker refuses a delete-on-close mark where it is
		// set, as it refuses the delete the mark defers (RFC 7 §7.9).
		return vfs.OpenResult{}, nil, &vfs.AccessError{Cause: vfs.AccessReadOnly}
	}
	who := a.who()
	if overwrite {
		// No byte range: the deny modes of the opens held alone judge the
		// truncate here, and Open recalls the grants it breaks.
		anon := openstate.OpenRef{Kind: openstate.RefAnonymous, Handle: h}
		if _, err := fs.checks.CheckIO(ctx, who, keyOf(f), anon, openstate.ByteRange{}, entity.WriteData); err != nil {
			return vfs.OpenResult{}, nil, openErr(err)
		}
	}
	if f.IsDir() {
		// A directory is granted no caching grant and no durability, on any
		// share and from every protocol (RFC 14 §2.4, §8.1).
		req.Want, req.Lease, req.Durability = openstate.GrantNone, vfs.LeaseKey{}, entity.DurabilityNone
	}
	a.sequenced = true // open state judges the owner's number from here on
	// decision: the request's Conn is left empty, as vfs.Call carries no
	// principals of the other sessions signed in on the caller's connection:
	// an SMB open joins an existing lease only when its own principal is one
	// of the lease's openers', and any other is granted no grant. That fails
	// closed, costing a second user on one connection the shared cache.
	// Fill Conn once OpenRequest carries those principals, from the SMB adapter.
	o, err := fs.opens.Open(ctx, who, keyOf(f), openstate.OpenRequest{
		Unlinked: f.Nlink == 0 && !f.IsDir(), Via: fileOf(via), Name: req.Name,
		Privileged: req.Backup && a.caller.Privileged, Access: access, Deny: req.Deny, Overwrites: overwrite, DeleteOnClose: req.DeleteOnClose,
		Loss: fs.engine.LossSeq(f.Share, f.ID), Owner: req.Owner, Seqs: req.Seqs,
		Lease: req.Lease, Parent: req.Parent, Epoch: req.Epoch, Want: req.Want,
		SetID: f.Mode&(entity.ModeSetuid|entity.ModeSetgid) != 0, Reclaim: req.Reclaim,
		Durability: req.Durability, Durable: openstate.DurableKeys{Timeout: req.Timeout, Create: req.CreateID, Instance: req.Instance},
		Session: c.Session, Replay: req.Replay, MaxRead: max&entity.ReadData != 0, Channel: c.Channel.Seq,
		WriteThrough: req.WriteThrough,
	})
	if err != nil {
		return vfs.OpenResult{}, nil, openErr(err)
	}
	ref := vfs.OpenRef{Kind: openstate.RefOpened, State: o.Open.Ref, Open: o.Open.ID, Handle: h}
	var what openstate.ChangeMask
	if overwrite {
		what, err = fs.overwrite(ctx, a, req, h, f)
	}
	var file vfs.File
	if err == nil {
		file, err = fs.openedFile(ctx, a, h, f, overwrite, createdSize(req, f, created))
	}
	if what != 0 && via != nil {
		fs.changedIn(ctx, via, openstate.Change{What: what, Name: req.Name})
	}
	if err != nil {
		// No client holds the open's reference to undo it, so it is undone
		// here, on a context the call's end does not cancel, though Drain's
		// deadline does. The open is undone, not closed: it quotes no owner
		// number, as the open took the request's, and an open the owner held
		// goes back to what it held, a new open ending with its delete on
		// close dropped.
		actx, cancel := fs.detached(ctx)
		cr, cerr := fs.opens.Abandon(actx, who, ref, o.Prior)
		cancel()
		if cerr != nil {
			fs.log.Warn("vfs: a failed open not closed", "file", f.ID, "err", cerr)
			return vfs.OpenResult{}, nil, err
		}
		// A deferred unlink the undo left, a file marked delete pending while
		// the open was recorded, and the release of an f it alone held run as
		// after a Close, once the caller's locks are released: both take
		// them.
		return vfs.OpenResult{}, func() { fs.closed(ctx, f.Share, f.ID, cr) }, err
	}
	if file.IsReadOnly() && !file.IsDir() {
		maximal &^= entity.WriteData | entity.AppendData
	}
	return vfs.OpenResult{
		Ref: ref, File: file, Granted: o.Open.Mode.Access, MaximalAccess: maximal, Grant: o.Grant,
		Durability: o.Open.Durability, Timeout: o.Open.Durable.Timeout, WriteThrough: o.Open.WriteThrough, Confirm: o.Confirm,
	}, nil, nil
}

// markers is the markers req's Create.Attrs hold, a flag mask ignored, as a
// create stores them.
func markers(req vfs.OpenRequest) entity.FileFlags {
	if !req.Create.Attrs.Changes(entity.AttrFlags) {
		return 0
	}
	return req.Create.Attrs.Flags & entity.Markers
}

// overwrite truncates f, which h names, for an open recorded, applies the
// xattrs req carries first, so a refused list leaves the file as it was, and
// replaces its markers where req asks: hidden, system and archive before the truncate, the
// read-only one after it committed, as set before it would refuse the same open
// run again. what is what committed, a failure's part included.
//
// decision: a step that fails leaves the xattrs and the markers set before it
// (RFC 17 §5.3): putting the old ones back is a change of its own that can
// fail as well. Overturned if the store can commit them with the truncate.
func (fs *Filesystem) overwrite(ctx context.Context, a *admitted, req vfs.OpenRequest, h vfs.Handle, f vfs.File) (what openstate.ChangeMask, _ error) {
	const first = entity.Markers &^ entity.FlagReadOnly
	was, set := f.Flags, f.Flags
	if req.OverwriteMarkers {
		set = markers(req)
	}
	mark := func(mask entity.FileFlags) error {
		if (set^was)&mask == 0 {
			return nil
		}
		_, err := fs.meta.Files().OverwriteMarkers(ctx, a.caller.Identity, h, set, mask)
		if err == nil {
			what |= openstate.ChangeAttrs
		}
		return storeErr(err)
	}
	if xs := req.Create.Xattrs; len(xs) != 0 {
		if err := fs.meta.Files().ChangeXattrs(ctx, a.caller.Identity, h, xs, nil); err != nil {
			return what, storeErr(err)
		}
		what |= openstate.ChangeAttrs
	}
	if err := mark(first); err != nil {
		return what, err
	}
	if err := fs.truncate(ctx, a, vfs.Target{H: h}, f, entity.Attrs{}.WithSize(0), 0); err != nil {
		return what, err
	}
	what |= openstate.ChangeSize | openstate.ChangeTimes
	return what, mark(entity.FlagReadOnly)
}

// openedFile is the file an open of f, which h names, answers: read again after
// an overwrite, which has truncated it, or extended first to sized.Size for a
// file the open created with one. The create's times stand: the open being made
// has suspended no time yet, and an extension leaves alone a modify or access
// time the create set.
func (fs *Filesystem) openedFile(ctx context.Context, a *admitted, h vfs.Handle, f vfs.File, overwrite bool, sized *vfs.Attrs) (vfs.File, error) {
	switch {
	case overwrite:
	case sized != nil:
		var kept entity.TimeMask
		if sized.Changes(entity.AttrModify) {
			kept |= entity.TimeModify
		}
		if sized.Changes(entity.AttrAccess) {
			kept |= entity.TimeAccess
		}
		// The mode goes with the size, so the extension keeps the setuid and
		// setgid bits the create just set rather than clearing them as a
		// write's truncate does.
		if err := fs.truncate(ctx, a, vfs.Target{H: h}, f, entity.Attrs{}.WithSize(sized.Size).WithMode(f.Mode), kept); err != nil {
			return vfs.File{}, err
		}
	default:
		return fs.joined(ctx, f)
	}
	return fs.file(ctx, a, h)
}

// createdSize is the attributes of req's create when the open created f and
// they name a size f does not have, nil otherwise. NFSv4's OPEN sets a size
// its createattrs name on the file it creates, as knfsd does; the open sets it
// before it answers, so an NFSv4.0 open the owner has yet to confirm is
// extended as any other. An exclusive create is never sized: its retry by
// the file's owner counts as created though it finds the file made, maybe
// written since, and NFS sends no size with one (EXCLUSIVE4 carries no
// attributes, and EXCLUSIVE4_1's suppattr_exclcreat leaves size out).
func createdSize(req vfs.OpenRequest, f vfs.File, created bool) *vfs.Attrs {
	if !created || req.Create.Verifier != nil || !req.Create.Attrs.Changes(entity.AttrSize) || req.Create.Attrs.Size == f.Size {
		return nil
	}
	return &req.Create.Attrs
}

// reconnect attaches the durable open req names to the call's session, as
// open state matches it, the attach holding no lock: it changes no file. Its maximal
// access is the caller's without privilege unless privilege counts on every
// call, as a new open answers it. The reads after the attach run on a context the call's end does not
// cancel, though Drain's deadline does, so a client dropping mid-reconnect
// does not fail them.
//
// decision: a failure reading the file, its overlay or its rights after
// open state attached the open answers an error for a reconnect that
// happened, and the open is closed again, as a durable open that times out
// is: the client's retry is refused as no reclaim and it loses the durable
// handle, but nothing it cannot reach stays held. One cut short by Drain's
// deadline stays attached, as Drain leaves every open to the next start.
// Open state has no way to park the open again; park it on that failure
// once open state offers it, if such failures are seen.
func (fs *Filesystem) reconnect(ctx context.Context, a *admitted, c vfs.Call, req vfs.OpenRequest) (vfs.OpenResult, error) {
	m := openstate.ReconnectMatch{
		Share: a.share.ID, Create: req.CreateID, Lease: req.Lease,
		Name: append([]byte{}, req.Name...), // never nil: a reconnect naming nothing names another file than a lease's
		Fold: a.share.Fold, Adopt: req.Adopt,
	}
	o, err := fs.opens.Reconnect(ctx, a.who(), req.Reconnect.Open, m, c.Session)
	if err != nil {
		return vfs.OpenResult{}, openErr(err)
	}
	ctx, cancel := fs.detached(ctx)
	defer cancel()
	r, err := fs.heldOpen(ctx, a, c, o)
	if err != nil {
		if ctx.Err() != nil {
			// Drain's deadline ended the reads: the open stays attached, as
			// Drain leaves every open to the next start's grace.
			return vfs.OpenResult{}, err
		}
		// No client holds the reference to close it.
		unlock := fs.Admission(o.Open.File)
		cr, cerr := fs.opens.Close(ctx, a.who(), r.Ref, vfs.Seqs{})
		unlock()
		if cerr != nil {
			fs.log.Warn("vfs: a failed reconnect not closed", "file", o.Open.File, "err", cerr)
		} else {
			fs.closed(ctx, a.share.ID, o.Open.File, cr)
		}
		return vfs.OpenResult{}, err
	}
	return r, nil
}

// detached is ctx without the call's own end, for what a call finishes once
// open state recorded its open, an undo or a reconnect's close: Drain's
// deadline and Stop still end it, as they end every call.
func (fs *Filesystem) detached(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(fs.stop, cancel)
	return ctx, func() { stop(); cancel() }
}

// uncancelled is detached keeping ctx's deadline, for what a close or a
// name's removal leaves: a client dropping does not end it, while the
// call's deadline, Drain's and Stop still do (RFC 17 §5.3). A deferred
// unlink the call's deadline ends is refused and counted, as any refused
// one is.
func (fs *Filesystem) uncancelled(ctx context.Context) (context.Context, context.CancelFunc) {
	d, ok := ctx.Deadline()
	ctx, cancel := fs.detached(ctx)
	if !ok {
		return ctx, cancel
	}
	ctx, end := context.WithDeadline(ctx, d)
	return ctx, func() { end(); cancel() }
}

// forOpen is cp as an open by call c is decided: unless c states
// PrivilegeOnEveryCall, privilege is confined to a handle opened with backup
// or restore intent, so privileged only with that intent.
func forOpen(cp authz.Caller, c vfs.Call, backup bool) authz.Caller {
	if !privilegeOnEveryCall(c) && !backup {
		cp.Privileged = false
	}
	return cp
}

// pseudoOpen answers an open in the pseudo-filesystem, h a pseudo directory,
// of h itself or by a name in it.
//
// decision: an open there is refused, as every node is a directory no client
// may change: ErrReadOnly for one that may create, as a change there is,
// ErrIsDir otherwise, a TypeError, as NFSv4 never opens a directory and SMB
// never reaches the pseudo-filesystem. The name is not looked up, so one
// naming nothing is refused as a directory is. Overturned by an adapter
// opening a pseudo directory to list it.
func (fs *Filesystem) pseudoOpen(ctx context.Context, h vfs.Handle, d vfs.Disposition) error {
	if _, err := fs.pseudoNode(ctx, h); err != nil {
		return err
	}
	if creates(d) {
		return vfs.ErrReadOnly
	}
	return &vfs.TypeError{Err: vfs.ErrIsDir}
}

// creates reports whether d creates a file the name does not name.
func creates(d vfs.Disposition) bool {
	return d == vfs.CreateNew || d == vfs.OpenOrCreate || d == vfs.OverwriteOrCreate || d == vfs.Supersede
}

// typesAgree reports whether the types req states can be met together, and by
// the file req creates where it may create one: refused later, it would be
// left made.
func typesAgree(req vfs.OpenRequest) bool {
	if req.DirectoryOnly && (req.RegularOnly || req.NonDirectory) {
		return false
	}
	if !creates(req.Disposition) || len(req.Name) == 0 { // an open by handle creates nothing
		return true
	}
	switch kind := req.Create.Kind; {
	case req.DirectoryOnly && kind != vfs.CreateDir,
		req.NonDirectory && kind == vfs.CreateDir,
		req.RegularOnly && kind != vfs.CreateRegular,
		req.RefuseSymlink && kind == vfs.CreateSymlink:
		return false
	}
	return true
}

// overwrites reports whether d truncates a file the name names.
func overwrites(d vfs.Disposition) bool {
	return d == vfs.Overwrite || d == vfs.OverwriteOrCreate || d == vfs.Supersede
}

// Downgrade narrows the open ref names to access and deny, and answers its
// new reference sequence.
func (fs *Filesystem) Downgrade(ctx context.Context, c vfs.Call, ref vfs.OpenRef, q vfs.Seqs, access vfs.Access, deny vfs.Access) (uint32, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	a, unlock, release, err := fs.opened(ctx, c, ref, 0)
	if err != nil {
		return 0, fs.owed(ctx, c, nil, ref, vfs.LockOwner{}, q, err)
	}
	defer release()
	defer unlock()
	seq, err := fs.opens.Downgrade(ctx, a.who(), ref, q, access, deny)
	return seq, openErr(err)
}

// ConfirmOpen confirms the new owner of the open ref names, and answers the
// open's new reference sequence.
func (fs *Filesystem) ConfirmOpen(ctx context.Context, c vfs.Call, ref vfs.OpenRef, q vfs.Seqs) (uint32, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	a, unlock, release, err := fs.opened(ctx, c, ref, 0)
	if err != nil {
		return 0, fs.owed(ctx, c, nil, ref, vfs.LockOwner{}, q, err)
	}
	defer release()
	defer unlock()
	seq, err := fs.opens.ConfirmOpen(ctx, a.who(), ref, q)
	return seq, openErr(err)
}

// Close ends the open ref names, under its file's admission lock, then, with
// that lock released, runs what open state left: the deferred unlink of a
// delete-pending file, answered with its directory's WCC, and the release of
// a file left with no name and no open.
func (fs *Filesystem) Close(ctx context.Context, c vfs.Call, ref vfs.OpenRef, q vfs.Seqs) (*vfs.WCC, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	a, unlock, release, err := fs.opened(ctx, c, ref, releasing|hostLock)
	if err != nil {
		return nil, fs.owed(ctx, c, nil, ref, vfs.LockOwner{}, q, err)
	}
	defer release()
	cr, err := fs.opens.Close(ctx, a.who(), ref, q)
	unlock()
	if err != nil {
		return nil, openErr(err)
	}
	return fs.closed(ctx, a.share.ID, fileOf(ref.Handle), cr), nil
}

// Refuse advances the owner a numbered request names for a refusal the
// adapter made before any other call, admitted and routed by ref's handle as
// any call through it: RefusedInvalid as an ErrInvalid answer would,
// RefusedBadState not at all, as open state judges the owner's sequence. A
// Refuse its own admission refuses answers admission's refusal, and that
// answer, the one the client is given, moves the owner in the adapter's
// cause's place, as a call of the service's own refused there does (owed):
// through a pseudo directory's handle it is BadState, which moves nothing
// (RFC 14 §2.8).
func (fs *Filesystem) Refuse(ctx context.Context, c vfs.Call, ref vfs.OpenRef, o vfs.LockOwner, q vfs.Seqs, cause vfs.Refusal) error {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return err
	}
	defer done()
	var why error
	switch cause {
	case vfs.RefusedInvalid:
		why = openstate.ErrInvalid
	case vfs.RefusedBadState:
		why = openstate.ErrBadState
	default:
		return vfs.ErrInvalid
	}
	a, release, err := fs.admitRef(ctx, c, ref, 0)
	if err != nil {
		return fs.owed(ctx, c, nil, ref, o, q, err)
	}
	defer release()
	return fs.moved(ctx, c, a, ref, o, q, why)
}

// owed is err, a refusal of the numbered request q the service made before
// open state's step, answered once open state has moved the owner's
// sequence for it (moved). A number out of sequence, or an owner with
// another request in flight, is answered as the step answers it first.
func (fs *Filesystem) owed(ctx context.Context, c vfs.Call, a *admitted, ref vfs.OpenRef, o vfs.LockOwner, q vfs.Seqs, err error) error {
	if serr := fs.moved(ctx, c, a, ref, o, q, err); serr != nil {
		return serr
	}
	return err
}

// moved has open state advance the sequence of the owner of the numbered
// request q, refused before open state's step for cause, as the step's own
// refusal would (Opens.Refused): the owner o an open names, or else the owner
// of the state ref names. It answers the sequence's own refusal, BadSeqID out
// of sequence or Delay while another request of the owner is in flight, and
// nil otherwise. a is the call as admitted, nil where admission or a check
// before the file's own refused it. cause is open state's own error or the
// service's for it, which open state is handed as its own (openCause), so
// one rule there says which answers move nothing (RFC 14 §2.8).
//
// decision: a call with no admitted caller is judged as its identity maps
// under no share's policy, as a Clients call is, the same principal for a
// proven or claimed caller; a caller the share maps to an anonymous of its
// own then fails the opener check and advances nothing, nor does one whose
// identity does not resolve. Resolve it on the share its handle names if a
// client is seen answered NFS4ERR_BAD_SEQID after such a refusal.
func (fs *Filesystem) moved(ctx context.Context, c vfs.Call, a *admitted, ref vfs.OpenRef, o vfs.LockOwner, q vfs.Seqs, cause error) error {
	if q.Owner == nil {
		return nil
	}
	var who openstate.Caller
	if a != nil {
		who = a.who()
	} else if w, err := fs.who(ctx, c, c.Client); err == nil {
		who = w
	} else {
		return nil
	}
	var delay *openstate.DelayError
	switch serr := fs.opens.Refused(ctx, who, ref, o, q, openCause(cause)); {
	case errors.Is(serr, openstate.ErrBadSeqID), errors.As(serr, &delay):
		return openErr(serr)
	}
	return nil
}

// opened admits a call through the open ref names to the share of the
// handle it carries, and takes that file's admission lock. It answers the
// lock's release, then the call's uncount: a pseudo directory's handle holds
// no open, BadState. w is as admit
// takes it. Open state refuses the open to any client but its own
// and any principal but its opener, NotYours.
//
// decision: an NFSv4.0 call quoting an NFSv4.1 client's open is not refused
// here for its client. The client record's Adapter bytes carry the minor
// version that confirmed it, which the NFSv4 adapter reads before it names
// the call's client, refusing a stateid of a client confirmed under the
// other minor version itself; the service never reads those bytes. What the
// service refuses is state presented on no session that was created on one:
// a delegation here (onSession), and an open, lock state or grant by the
// mark open state keeps on it, both NotYours, Sessioned. Overturned if a
// second NFSv4 adapter is ever written that does not read them.
func (fs *Filesystem) opened(ctx context.Context, c vfs.Call, ref vfs.OpenRef, w how) (*admitted, func(), func(), error) {
	a, release, err := fs.admitRef(ctx, c, ref, w)
	if err != nil {
		return nil, nil, nil, err
	}
	unlock, err := fs.locks.Take(ctx, lockorder.Set{Admit: []lockorder.Key{lockorder.Key(fileOf(ref.Handle))}})
	if err != nil {
		release()
		return nil, nil, nil, errContended
	}
	return a, unlock, release, nil
}

// admitRef is opened short of the admission lock: the call admitted through
// ref, and its uncount.
func (fs *Filesystem) admitRef(ctx context.Context, c vfs.Call, ref vfs.OpenRef, w how) (*admitted, func(), error) {
	if err := onSession(c, &ref); err != nil {
		return nil, nil, err
	}
	a, release, err := fs.admitHandleFor(ctx, c, ref.Handle, w)
	if err == nil && a == nil {
		err = &vfs.StateError{Kind: vfs.StateBadState}
	}
	if err != nil {
		release()
		return nil, nil, err
	}
	fs.through(ctx, a, c, &ref)
	fs.heldBy(ctx, a, &ref)
	return a, release, nil
}

// heldBy names, as the client a's access events carry, the client a call
// judged by the holder of the state it presents is judged as: ref's holder.
// Open state is still handed the call as it came, and judges it so itself; a
// ref it does not find leaves the events naming none.
func (fs *Filesystem) heldBy(ctx context.Context, a *admitted, ref *vfs.OpenRef) {
	if ref == nil || !a.byHolder || a.sessioned || a.client != 0 {
		return
	}
	if cl, err := fs.opens.Holder(ctx, a.who(), *ref); err == nil {
		a.caller.Client = cl
	}
}

// through gives a caller whose privilege counts only on a backup-intent open
// that privilege back for a call through ref, when ref names an open granted
// privileged, or a lock state of one. A ref open state does not find leaves
// the caller unprivileged; the call's own open-state check refuses it.
func (fs *Filesystem) through(ctx context.Context, a *admitted, c vfs.Call, ref *vfs.OpenRef) {
	if ref == nil || !a.privileged || privilegeOnEveryCall(c) || ref.Kind == openstate.RefAnonymous {
		return
	}
	share, id, err := ref.Handle.Parse()
	if err != nil {
		return
	}
	f := openstate.FileKey{Share: share, Shard: ref.State.Shard, ID: id}
	if ok, err := fs.opens.Privileged(ctx, a.who(), f, *ref); err == nil && ok {
		a.caller.Privileged = true
	}
}

// closed runs what a close left file f of share, a close of the service's or
// one open state made itself, holding none of f's locks: the deferred unlink
// of a delete-pending f, then the release of an f left with no name and no
// open. It answers the directory's WCC when the deferred unlink ran at once.
// Both run on the call, on a context a client dropping does not cancel and
// the call's deadline still ends, so a client dropping once the close
// committed neither loses the delete on close nor leaves f's content held
// until the next start.
func (fs *Filesystem) closed(ctx context.Context, share entity.ShareID, f entity.FileID, cr openstate.CloseResult) *vfs.WCC {
	ctx, cancel := fs.uncancelled(ctx)
	defer cancel()
	var w *vfs.WCC
	if d := cr.Unlink; d != nil {
		w = fs.unlinkClosed(ctx, share, f, *d, 0)
	}
	if cr.Orphan {
		if err := fs.releaseAlone(ctx, share, f); err != nil {
			fs.log.Warn("vfs: a release after a last close failed", "file", f, "err", err)
		}
	}
	return w
}

// unlinkRetries is how many times a deferred unlink answered ErrDelay is
// tried again.
//
// decision: a deferred unlink open state delays, while it recalls a grant or
// breaks a lease, is tried again in the background, the first after 50ms and
// each later one after twice the wait before it, at most 2s: eight retries
// span about 7s. One met by grace is tried every 2s until the grace ends, as
// no client is left to retry it. One still delayed after the retries, or
// when the filesystem stops first, is refused. Overturned by a recall found
// to outlast them; then retry when open state reports the recall resolved.
//
// While a retry waits, the file is neither delete pending nor unlinked:
// open state handed the mark back at the close. A new open of it is
// granted, and the retry then removes the name from under that open; a
// create of its name is refused ErrExist rather than ErrDeletePending; a
// rename of it succeeds, and the retry then finds no entry, or another file
// created under the name, and removes nothing, the delete lost without being
// counted. Overturned by a delete on close found lost this way; then keep
// the file delete pending in open state until the service reports the
// unlink's outcome.
const unlinkRetries = 8

// unlinkRetry is the wait before a delayed deferred unlink's first retry,
// and unlinkWait the longest wait, which each try met by grace waits.
var unlinkRetry, unlinkWait = 50 * time.Millisecond, 2 * time.Second

// unlinkClosed is attempt try of the deferred unlink d records for f, and
// answers the directory's WCC when it ran. One delayed is retried in the
// background, answering nil. One refused, or delayed past unlinkRetries, is
// logged at Warn and counted, and f keeps its name: its client has closed,
// and no reply reaches it.
//
// ponytail: a directory is refused, and stays, while the store has not said
// whether a file open in it was renamed out of it, since that open still counts
// as made through it. Try such a refusal again too if directories are seen left
// behind by a store that is slow to say.
func (fs *Filesystem) unlinkClosed(ctx context.Context, share entity.ShareID, f entity.FileID, d entity.DeleteRecord, try int) *vfs.WCC {
	r, err := fs.deferredUnlink(ctx, share, f, d)
	var delay *vfs.Delay
	switch {
	case errors.As(err, &delay) && try < unlinkRetries, errors.Is(err, vfs.ErrGrace):
		next, wait := try+1, min(unlinkRetry<<min(try, 6), unlinkWait)
		if errors.Is(err, vfs.ErrGrace) {
			next, wait = try, unlinkWait // a grace answer spends no retry
		}
		call := ctx // the retry keeps the call's values, its protocol label among them
		if !fs.background(func(ctx context.Context) {
			t := time.NewTimer(wait)
			defer t.Stop()
			select {
			case <-t.C:
				defer fs.count(share)()
				rctx, cancel := fs.detached(call)
				defer cancel()
				fs.unlinkClosed(rctx, share, f, d, next)
			case <-ctx.Done():
				fs.refused(f, ctx.Err())
			}
		}) {
			fs.refused(f, err) // stopped: no retry runs
		}
		return nil
	case err != nil:
		fs.refused(f, err)
		return nil
	}
	if r == nil {
		return nil
	}
	return &r.Dir
}

// refused logs and counts a deferred unlink of f refused for err.
func (fs *Filesystem) refused(f entity.FileID, err error) {
	fs.refusals.Inc()
	fs.log.Warn("vfs: a delete on close refused after its last close", "file", f, "err", err)
}

// deferredUnlink is the delete on close d records for file f, run as an
// unlink of d's entry by the principal that marked f, through the
// directory's and f's locks taken afresh. An entry that no longer names f
// removes nothing, answering nil.
//
// The marking open's grant decides it, as recorded with the mark, not the
// rights the principal has left on the file or the directory (RFC 7 §8.2). The
// read-only marker does not refuse it: it was judged when the mark was set.
//
// decision: the marking principal is still resolved afresh, for its access to
// the share alone: one that lost its grant on the share since, or whose share
// has turned read-only, is refused, and the file keeps its name, since the
// share grant is applied on every call and no open outlives it. Overturned by
// a client found to rely on a delete outliving its access to the share.
func (fs *Filesystem) deferredUnlink(ctx context.Context, share entity.ShareID, f entity.FileID, d entity.DeleteRecord) (*vfs.UnlinkResult, error) {
	// A delete on close takes the name rules of an open that keeps its name.
	c := vfs.Call{Caps: vfs.OpenFilesKeepNames}
	a, err := fs.marker(ctx, c, share, d)
	if err != nil {
		return nil, err
	}
	dir := vfs.Target{H: entity.NewHandle(share, d.Parent)}
	grant := func() (*entity.OpenGrant, bool, error) {
		return &entity.OpenGrant{File: f, Granted: d.Access, Privileged: d.Privileged, Via: dir.H, IgnoreReadOnly: true}, false, nil
	}
	for {
		// The name is the mark's, so it is looked up whatever rights the
		// principal has left on the directory.
		seen, err := fs.named(ctx, dir.H, d.Name)
		if err != nil || seen == nil || seen.ID != f {
			return nil, err
		}
		r, again, err := fs.unlinkLocked(ctx, a, c, dir, d.Name, *seen, vfs.OpUnlink, grant)
		if !again {
			return &r, err
		}
	}
}

// marker is the admission, for the service's own call c, of the principal d
// names as marking a file of share delete on close, resolved on the share
// through ResolveMark, which does not hold it to identity.ntlm, and never
// from admission's cache.
func (fs *Filesystem) marker(ctx context.Context, c vfs.Call, share entity.ShareID, d entity.DeleteRecord) (*admitted, error) {
	sh, p, err := fs.meta.ShareIndex().Share(ctx, share)
	if err != nil {
		return nil, storeErr(err)
	}
	if err := sh.State.Gate(); err != nil {
		return nil, storeErr(err)
	}
	ro := identity.ReadOnlyNotNarrowed
	if p.ReadOnly {
		ro = identity.ReadOnlyShare
	}
	id := vfs.Identity{Proof: vfs.ProofSecret, Evidence: vfs.Evidence{Principal: d.By}}
	a := &admitted{share: sh, policy: p}
	a.caller = authz.Caller{Share: sh.ID, Proved: id, Caps: c.Caps}
	r, err := fs.identity.ResolveMark(ctx, d.By, p.SharePolicy(sh.GrantVersion), ro)
	if err != nil {
		return nil, err
	}
	if a.caller.Identity, err = acting(r, false); err != nil {
		return nil, err
	}
	a.caller.Mapped = r.Mapped
	return a, nil
}

// releaser marks a file being released, so no open lands between the
// release's check of its holders and the engine's Delete: held reports the
// file open, or its release already under way, and changes nothing; done
// ends the mark with the release's outcome.
type releaser interface {
	Releasing(ctx context.Context, f openstate.FileKey) (done func(released bool), held bool, err error)
}

// openMark is the releaser over open state's Opens.Releasing: a file open,
// a clone's hold included, or already being released is held.
type openMark struct{ opens openstate.Opens }

func (m openMark) Releasing(ctx context.Context, f openstate.FileKey) (func(bool), bool, error) {
	done, err := m.opens.Releasing(ctx, f)
	switch {
	case errors.Is(err, openstate.ErrFileOpen), errors.Is(err, openstate.ErrReleasing):
		return nil, true, nil
	case err != nil:
		return nil, false, err
	}
	return done, false, nil
}

// release runs the release of the file key names, holding its admission
// lock: marked as being released, then the engine's Delete, whose
// transaction re-checks the holders. A file found held is left to the close
// or release holding it. The release's outcome goes to the mark's done as
// RFC 17 §5.3 says: committed or aborted, it ends the mark; so does a Delay
// answered within the call, which dropped nothing, and the shard's rescan
// runs the release again; any other failure within the call keeps the mark,
// calling no done (RFC 8 §8.1, step 1), and the release is left to the next
// start's recovery. A release that cannot finish within the call answers a
// retry channel, waited on by awaitRelease, and release answers as if it were
// done.
//
// ponytail: the pending releases a release writes for the file's named
// streams are run by the shard's next rescan, not after it, as Delete
// reports none. Run each here once the engine's Delete reports them.
func (fs *Filesystem) release(ctx context.Context, key openstate.FileKey) error {
	done, held, err := fs.marks.Releasing(ctx, key)
	if err != nil || held {
		return openErr(err)
	}
	retry, err := fs.engine.Delete(ctx, key.Share, key.ID)
	switch {
	case retry != nil:
		fs.awaitRelease(key, done, retry)
		return nil
	case err == nil:
		done(true)
		return nil
	case errors.Is(err, vfserr.ErrFileOpen):
		done(false)
		return nil
	}
	var d *vfs.Delay
	if errors.As(err, &d) {
		done(false)
	}
	return storeErr(err)
}

// awaitRelease waits, in the background and never inside Sink.Closed, on the
// retry channel of key's pending release, which keeps its mark meanwhile
// (RFC 17 §5.3): committed or aborted, the outcome goes to done; a clone's
// delay goes to done(false) and the release is run again, marked anew, as a
// call the filesystem admits, so a drain refuses it or joins it and its
// deadline ends it; any other outcome is logged and keeps the mark, leaving
// the release to the next start's recovery. From Drain on no release is run
// again, and the wait ends at Stop without its done (RFC 17 §2.5).
func (fs *Filesystem) awaitRelease(key openstate.FileKey, done func(bool), retry <-chan error) {
	fs.background(func(ctx context.Context) {
		var out error
		select {
		case out = <-retry:
		case <-ctx.Done():
			return
		}
		var d *vfs.Delay
		switch {
		case out == nil:
			done(true)
		case errors.Is(out, vfserr.ErrFileOpen):
			done(false)
		case errors.As(out, &d) && d.Cause == vfs.DelayClone:
			done(false)
			ctx, end, err := fs.enter(ctx)
			if err != nil {
				return
			}
			defer end()
			if err := fs.releaseAlone(ctx, key.Share, key.ID); err != nil {
				fs.log.Warn("vfs: a release run again after a clone failed", "file", key.ID, "err", err)
			}
		default:
			fs.log.Warn("vfs: a pending release did not finish", "file", key.ID, "err", out)
		}
	})
}

// releaseAlone is release of file f of share, by a caller holding none of
// f's locks: it takes f's admission lock first, then reads f, so of two
// releases of one file the second finds it gone. A file already gone is
// released already.
func (fs *Filesystem) releaseAlone(ctx context.Context, share entity.ShareID, f entity.FileID) error {
	defer fs.Admission(f)()
	rec, err := fs.meta.Files().Get(ctx, system, entity.NewHandle(share, f))
	switch {
	case errors.Is(storeErr(err), vfs.ErrStale):
		return nil
	case err != nil:
		return storeErr(err)
	}
	return fs.release(ctx, keyOf(rec))
}

// system is the identity the service reads a file's record as, outside any
// call, to place it: privileged, holding an admin grant.
var system = entity.Identity{Privileged: true, Access: entity.AccessAdmin}

// Closed runs what a close open state made itself left file f, as Close
// runs a close's, on a goroutine of its own, counted against f's share.
//
// ponytail: f's share is found by reading f in each share listed, as the
// event names the file alone, O(shares) reads. Have the table name the share
// with the file once a node serves many shares.
func (fs *Filesystem) Closed(f entity.FileID, r openstate.CloseResult) {
	fs.background(func(ctx context.Context) {
		share, err := fs.shareOf(ctx, f)
		if err != nil {
			fs.log.Warn("vfs: a close open state made is not run", "file", f, "err", err)
			return
		}
		defer fs.count(share)()
		fs.closed(ctx, share, f, r)
	})
}

// shareOf is the listed share holding file f.
func (fs *Filesystem) shareOf(ctx context.Context, f entity.FileID) (entity.ShareID, error) {
	_, shares, err := fs.meta.ShareIndex().List(ctx)
	if err != nil {
		return entity.ShareID{}, storeErr(err)
	}
	for _, sh := range shares {
		if _, err := fs.meta.Files().Get(ctx, system, entity.NewHandle(sh.ID, f)); err == nil {
			return sh.ID, nil
		}
	}
	return entity.ShareID{}, vfs.ErrStale
}

// rescanMin and rescanMax bound the wait between two rescans of a shard's
// pending releases: rescanMin after one a release was refused in, doubling to
// rescanMax while any is, and rescanMax after one that refused none.
//
// ponytail: constants, at the values proposed for offload.retry_min and
// offload.retry_max, which no settings reader serves yet. Read those settings
// here once the shared work scheduler brings them.
const (
	rescanMin = time.Second
	rescanMax = time.Minute
)

// GraceEnded runs, on a goroutine of its own, the pending release of every
// file of share in its shard s, as nothing ran them before the restart, and
// then leaves the shard to rescan.
func (fs *Filesystem) GraceEnded(share entity.ShareID, s openstate.ShardID) {
	fs.background(func(ctx context.Context) {
		if refused, gone := fs.runReleases(ctx, share, s); !gone {
			fs.rescans.Go(func() { fs.rescan(ctx, share, s, refused) })
		}
	})
}

// rescan runs the pending releases of share in its shard s again and again,
// until Stop or the share's removal, so a release refused before it dropped
// anything is run again in this process; refused is whether the run before
// it was refused one. A file open, or whose mark is kept, is skipped as held.
// Each run is a call the filesystem admits, so a drain refuses it or joins
// it.
//
// ponytail: one rescan per GraceEnded, ended only by Stop or the share's
// removal, as a filesystem serves each share's shard once and keeps it. Once
// a shard can be served again or leave this node within one process, have the
// new rescan replace the old, and end it when the shard leaves.
func (fs *Filesystem) rescan(ctx context.Context, share entity.ShareID, s openstate.ShardID, refused bool) {
	wait := rescanMin
	for gone := false; !gone; {
		next := rescanMax
		if refused {
			next, wait = wait, min(2*wait, rescanMax)
		} else {
			wait = rescanMin
		}
		select {
		case <-fs.clock.After(next):
		case <-ctx.Done():
			return
		}
		call, end, err := fs.enter(ctx)
		if err != nil {
			continue // not serving: Stop ends the wait
		}
		refused, gone = fs.runReleases(call, share, s)
		end()
	}
}

// runReleases runs share's pending releases in shard s, read from the
// store's index of them, counted against the share. It reports whether any
// was refused, the share quiesced or the index not read, and whether the share is gone or being
// removed, which runs none.
func (fs *Filesystem) runReleases(ctx context.Context, share entity.ShareID, s openstate.ShardID) (refused, gone bool) {
	defer fs.count(share)() // before its state is read, as a removal waits on the count
	sh, _, err := fs.meta.ShareIndex().Share(ctx, share)
	switch {
	case errors.Is(storeErr(err), vfs.ErrNotFound), err == nil && sh.State != entity.ShareEnabled && sh.State != entity.ShareQuiesced:
		return false, true
	case err != nil:
		fs.log.Warn("vfs: pending releases not read", "share", share, "err", err)
		return true, false
	case sh.State == entity.ShareQuiesced:
		return true, false // refused as every call into it is, before the engine hears of the quiesce
	}
	for id, err := range fs.meta.Namespace().PendingReleases(ctx, share, uint64(s)) {
		if err != nil {
			fs.log.Warn("vfs: pending releases not read", "share", share, "err", err)
			return true, false
		}
		if err := fs.releaseAlone(ctx, share, id); err != nil {
			refused = true
			level := slog.LevelWarn
			if errors.As(err, new(*vfs.Delay)) {
				level = slog.LevelDebug // the next rescan runs it again
			}
			fs.log.Log(ctx, level, "vfs: a pending release failed", "file", id, "err", err)
		}
	}
	return refused, false
}

// onSession refuses ref, when it names a delegation, on a call with no
// session: NotYours, Sessioned. A delegation is its client's, not an
// opener's, and NFSv4.0, the one protocol naming a client with no session, is
// offered none, so a delegation's stateid on no session was created on a
// session and is never its holder's own.
func onSession(c vfs.Call, ref *vfs.OpenRef) error {
	if ref != nil && ref.Kind == vfs.RefDelegated && c.Session == (vfs.SessionRef{}) {
		return &vfs.StateError{Kind: vfs.StateNotYours, Sessioned: true}
	}
	return nil
}
