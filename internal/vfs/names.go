package vfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/internal/vfs/lockorder"
	"github.com/cubbit/dittofs/internal/vfs/pseudofs"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The Names area: one name per call, resolved, listed, added or removed
// through the store's Namespace, each change checked against open state
// first and made under the lock order. Every File answered here is the
// store's record joined with the engine's overlay, as GetAttr's.

// Lookup resolves one name in dir: "." is dir itself, ".." its parent, and a
// share's root's parent the pseudo directory the share is mounted in for a
// caller that sees the pseudo-filesystem, else the root itself. A pseudo
// directory's names are the pseudo-filesystem's. The caller needs traverse on
// dir; a dir that is no directory is refused ErrNotDir, a TypeError. A
// HostCall Lookup, MNT's walk below a share's root, meets none of the share's
// minimums, as its Root does.
func (fs *Filesystem) Lookup(ctx context.Context, c vfs.Call, dir vfs.Handle, name []byte) (vfs.Handle, vfs.File, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return nil, vfs.File{}, err
	}
	defer done()
	if pseudofs.IsHandle(dir) {
		return fs.pseudoLookup(ctx, c, dir, name)
	}
	a, release, err := fs.admitHandleFor(ctx, c, dir, hostMount)
	if err != nil {
		return nil, vfs.File{}, err
	}
	defer release()
	name = a.spelled(c, name)
	if err := fs.authz.Decide(ctx, a.caller, vfs.OpLookup, dir, nil, name, entity.Execute); err != nil {
		return nil, vfs.File{}, fs.notDir(ctx, a, dir, storeErr(err))
	}
	files := fs.meta.Files()
	if n := string(name); n == "." || n == ".." {
		d, err := files.Get(ctx, a.caller.Identity, dir)
		switch {
		case err != nil:
			return nil, vfs.File{}, storeErr(err)
		case !d.IsDir():
			return nil, vfs.File{}, typeErr(vfs.ErrNotDir, d)
		case n == ".." && d.IsRoot() && seesPseudoFS(c):
			return fs.mountParent(ctx, c, a.share.ID)
		case n == "." || d.IsRoot():
			return dir, d, nil
		}
		h := entity.NewHandle(a.share.ID, d.Parent)
		f, err := files.Get(ctx, a.caller.Identity, h)
		return h, f, storeErr(err)
	}
	h, f, err := fs.meta.Namespace().Lookup(ctx, a.caller.Identity, dir, name)
	if err != nil {
		return nil, vfs.File{}, fs.notDir(ctx, a, dir, storeErr(err))
	}
	if f, err = fs.joined(ctx, f); err != nil {
		return nil, vfs.File{}, err
	}
	return h, f, nil
}

// ReadDir lists dir after the cursor, at most max entries, every one when max
// is not positive, in the store's digest order, past max only to finish the
// collision chain the last entry is in. A cursor is the digest of the
// entry it follows, so it resumes in dir whatever it was taken from: an entry
// present throughout is listed once, before or after it. The caller needs
// list on dir; an entry's handle and File are filled only for a caller who
// may also traverse it, as Lookup would refuse them the same, and a caller
// who may not gets names, types and numbers alone, each type and number the
// one its entry row carries. Each File is joined with the engine's overlay, as
// GetAttr's. An entry listing hides from the caller is left out and does not
// count toward max.
//
// ponytail: a page reads past every hidden entry until it is full or dir
// ends, so one call may read a whole directory of them. End a page early,
// its cursor on a hidden entry, when such a listing shows in a profile.
//
// ponytail: the join reads the overlay one entry at a time, a read per file
// listed. Batch the overlay reads per primary when READDIRPLUS of a large
// directory shows them in a profile.
func (fs *Filesystem) ReadDir(ctx context.Context, c vfs.Call, dir vfs.Handle, after vfs.Cursor, max int, want vfs.EntryFields) (vfs.Page, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.Page{}, err
	}
	defer done()
	if pseudofs.IsHandle(dir) {
		return fs.pseudoReadDir(ctx, c, dir, after, max, want)
	}
	a, release, err := fs.admitHandle(ctx, c, dir)
	if err != nil {
		return vfs.Page{}, err
	}
	defer release()
	if want, err = fs.listable(ctx, a, vfs.OpReadDir, dir, nil, want); err != nil {
		return vfs.Page{}, err
	}
	ns := fs.listing(a, c)
	list := ns.Entries
	if want&vfs.EntryFile != 0 {
		list = ns.EntriesPlus
	}
	return fs.page(ctx, a, dir, list(ctx, a.caller.Identity, dir, uint64(after)), max, want)
}

// LookupEntry is ReadDir of one name: the entry name names in dir, compared
// as Lookup compares it, exactly as ReadDir lists it, on ReadDir's rights and
// with its fields. A name ReadDir would not list is ErrNotFound, "." and ".."
// and a name the share's rule refuses among them; a name listing hides is
// refused the same, so the caller cannot tell it from a missing one.
func (fs *Filesystem) LookupEntry(ctx context.Context, c vfs.Call, dir vfs.Handle, name []byte, want vfs.EntryFields) (vfs.DirEntry, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.DirEntry{}, err
	}
	defer done()
	if pseudofs.IsHandle(dir) {
		return fs.pseudoLookupEntry(ctx, c, dir, name, want)
	}
	a, release, err := fs.admitHandle(ctx, c, dir)
	if err != nil {
		return vfs.DirEntry{}, err
	}
	defer release()
	name = a.spelled(c, name)
	if want, err = fs.listable(ctx, a, vfs.OpLookupEntry, dir, name, want); err != nil {
		return vfs.DirEntry{}, err
	}
	row := func(yield func(metadata.Listed, error) bool) {
		yield(fs.listing(a, c).LookupEntry(ctx, a.caller.Identity, dir, name))
	}
	p, err := fs.page(ctx, a, dir, row, 0, want)
	if err != nil {
		return vfs.DirEntry{}, err
	}
	if len(p.Entries) == 0 { // the page left the entry out, so it is not listed
		return vfs.DirEntry{}, vfs.ErrNotFound
	}
	return p.Entries[0], nil
}

// listing is the store's names as c's listings read them: on a share with
// access-based enumeration, without the entries of files the caller cannot
// read, unless c states it lists every entry.
//
// decision: an entry hidden, or shown, emits no access event. The listing
// asked for the directory, and that decision is audited; which entries it
// names is a question of rights, which refuses nothing. Audit it if a policy
// is asked to record what a listing left out.
func (fs *Filesystem) listing(a *admitted, c vfs.Call) metadata.Namespace {
	ns := fs.meta.Namespace()
	if a.policy.SMB&entity.SMBAccessBasedEnumeration != 0 && !listsEveryEntry(c) {
		return ns.HidingUnreadable()
	}
	return ns
}

// listable decides op's listing of dir, of the one entry name when it is
// set: the caller needs list on dir, and want is answered without the handle
// and the File for a caller who may not also traverse it.
func (fs *Filesystem) listable(ctx context.Context, a *admitted, op vfs.Op, dir vfs.Handle, name []byte, want vfs.EntryFields) (vfs.EntryFields, error) {
	if err := fs.authz.Decide(ctx, a.caller, op, dir, nil, name, entity.ListDirectory); err != nil {
		return 0, fs.notDir(ctx, a, dir, storeErr(err))
	}
	if want&(vfs.EntryHandle|vfs.EntryFile) != 0 {
		got, err := fs.authz.Rights(ctx, a.caller, dir, nil, entity.Execute)
		if err != nil {
			return 0, storeErr(err)
		}
		if got&entity.Execute == 0 {
			want &^= vfs.EntryHandle | vfs.EntryFile
		}
	}
	return want, nil
}

// page is the page of at most max entries that rows, read from dir, makes,
// with the fields want names. Every entry a share lists is filled here, for
// ReadDir and LookupEntry alike.
func (fs *Filesystem) page(ctx context.Context, a *admitted, dir vfs.Handle, rows iter.Seq2[metadata.Listed, error], max int, want vfs.EntryFields) (vfs.Page, error) {
	page := vfs.Page{EOF: true}
	var files []vfs.File // each entry's record, when want asks for it
	for l, err := range rows {
		if err != nil {
			return vfs.Page{}, fs.notDir(ctx, a, dir, storeErr(err))
		}
		// A page ends only between two digests: the next call resumes after
		// the last one, so a page cut inside a collision chain would skip the
		// rest of the chain.
		if max > 0 && len(page.Entries) >= max && l.Cookie != uint64(page.Next) {
			page.EOF = false
			break
		}
		e := vfs.DirEntry{Name: l.Entry.Name, Cursor: vfs.Cursor(l.Cookie), Number: l.Entry.Number, Type: l.Entry.Type}
		if want&vfs.EntryHandle != 0 {
			e.Handle = entity.NewHandle(a.share.ID, l.Entry.Child)
		}
		if want&vfs.EntryFile != 0 {
			l.File.Target = nil // which GetAttr of the link tells, not a listing
			files = append(files, l.File)
		}
		page.Entries = append(page.Entries, e)
		page.Next = e.Cursor
	}
	// The page's records are joined once it is read, in one batch.
	if err := fs.joinAll(ctx, files); err != nil {
		return vfs.Page{}, err
	}
	for i := range files {
		page.Entries[i].File = &files[i]
	}
	return page, nil
}

// Create makes a new file named name in dir: the add right on dir decided
// first, then open state's refusal of a delete-pending dir, then the store's
// create, which validates the name, sets the owner and group, inherits the
// ACL or stores the one ca carries, and answers an exclusive create's retry
// with the file it made. A
// character or block device is made only for a privileged caller. An
// unchecked create naming a size sets it once the create has answered, as a
// SetAttr of the file it answered, so it is judged as one: the write right
// on the file, open state, and an unprivileged caller's setuid cleared.
func (fs *Filesystem) Create(ctx context.Context, c vfs.Call, dir vfs.Handle, name []byte, ca vfs.CreateArgs) (vfs.CreateResult, error) {
	r, err := fs.create(ctx, c, dir, name, ca)
	if err != nil || !ca.Unchecked || !ca.Attrs.Changes(entity.AttrSize) || r.File.Size == ca.Attrs.Size {
		return r, err
	}
	w, err := fs.SetAttr(ctx, c, vfs.Target{H: r.Handle}, vfs.AttrChange{Attrs: entity.Attrs{}.WithSize(ca.Attrs.Size)})
	if err != nil {
		return vfs.CreateResult{}, err
	}
	r.File = w.After
	return r, nil
}

// create is Create but an unchecked create's size.
func (fs *Filesystem) create(ctx context.Context, c vfs.Call, dir vfs.Handle, name []byte, ca vfs.CreateArgs) (vfs.CreateResult, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.CreateResult{}, err
	}
	defer done()
	a, release, err := fs.admitChange(ctx, c, dir)
	if err != nil {
		return vfs.CreateResult{}, err
	}
	defer release()
	name = a.spelled(c, name)
	if ca.Attrs, err = fs.owners(ctx, c, ca.Attrs, ca.Owners); err != nil {
		return vfs.CreateResult{}, err
	}
	unlock, err := fs.locks.Take(ctx, creating(dir))
	if err != nil {
		return vfs.CreateResult{}, errContended
	}
	defer unlock()
	return fs.createLocked(ctx, a, c, vfs.OpCreate, dir, name, ca, entity.FileID{})
}

// creating is the locks a create in dir takes: its admission lock, fold
// admission and accept lock. A create takes none of the new file's, as it
// does nothing with the file once its name commits; an open that creates
// draws the new file's ID first and adds its admission lock to the set, so
// it is taken in the one order with the directory's.
func creating(dir vfs.Handle) lockorder.Set {
	d := lockorder.Key(fileOf(dir))
	return lockorder.Set{Admit: []lockorder.Key{d}, Enter: []lockorder.Key{d}, Accept: []lockorder.Key{d}}
}

// createLocked is a create of name in dir for op, holding creating's locks:
// the add right and open state's refusal of a delete-pending dir, then one
// inode reserved, charged to the new file's owner and group, unless name is
// already in dir, where the create adds no file and the store answers the
// file an exclusive create's retry made, or ErrExist, and a check for name
// failing for any other cause fails the create; then the store's create of a
// file with ID id, or one the store draws when id is zero. The locks held
// keep any other call from adding name between the two. An unchecked create
// of a name holding a regular file answers that file, dir unchanged. Only a
// create that added name is reported to the watches.
func (fs *Filesystem) createLocked(ctx context.Context, a *admitted, c vfs.Call, op vfs.Op, dir vfs.Handle, name []byte, ca vfs.CreateArgs, id entity.FileID) (vfs.CreateResult, error) {
	nf, err := newFile(ca)
	if err != nil {
		return vfs.CreateResult{}, err
	}
	nf.ID = id
	var r vfs.CreateResult
	d, err := fs.addable(ctx, a, c, op, dir, name, addRight(nf.Type), &r.Dir)
	if err != nil {
		return r, err
	}
	// decision: a character or block device is made only for a privileged
	// caller, refused ErrPerm after the add right on dir is decided, as
	// POSIX's mknod(2) and Linux's vfs_mknod, which knfsd's MKNOD reaches,
	// ask privilege for one; a FIFO or socket needs only the add right. The
	// privilege is the share's, as every other privileged change here takes
	// it. Overturned if a share is to let its users make devices, which would
	// be a share setting, not a lighter rule here.
	if (nf.Type == entity.CharDevice || nf.Type == entity.BlockDevice) && !a.caller.Privileged {
		return r, vfs.ErrPerm
	}
	eh, ef, err := fs.meta.Namespace().Lookup(ctx, a.caller.Identity, dir, name)
	added := err != nil
	// decision: an unchecked create of a name already held is judged as a
	// create, the add right on dir included, though it adds nothing, as
	// knfsd's CREATE checks the directory before it looks the name up. A
	// caller who may open the file but not add to dir is refused, which fails
	// closed; a client reaching an existing name by LOOKUP first, as Linux's
	// does, never sends it. Judge it as an open of the file if a client is
	// seen failing an O_CREAT of an existing file in a directory it may not
	// write.
	if !added && ca.Unchecked && ef.IsRegular() {
		r.Handle, r.Dir.After = eh, d
		if r.File, err = fs.joined(ctx, ef); err != nil {
			return vfs.CreateResult{}, err
		}
		return r, nil
	}
	if added {
		if !merrs.IsNotFoundError(err) {
			return vfs.CreateResult{}, storeErr(err)
		}
		owner, err := fs.newOwner(ctx, a, d, ca)
		if err != nil {
			return vfs.CreateResult{}, err
		}
		// The inode is charged in the create's own transaction, so its
		// reservation is released once that has answered.
		res, err := fs.reserve(ctx, a, owner, entity.Usage{Files: 1})
		if err != nil {
			return vfs.CreateResult{}, err
		}
		defer res.Release()
	}
	r.Handle, r.File, err = fs.meta.Namespace().Create(ctx, a.caller.Identity, dir, name, nf)
	if err != nil {
		return vfs.CreateResult{}, storeErr(err)
	}
	// A file an exclusive create's retry answers may hold staged writes; a
	// file just made holds none.
	if !added {
		if r.File, err = fs.joined(ctx, r.File); err != nil {
			return vfs.CreateResult{}, err
		}
	}
	r.Dir.After = fs.attrs(ctx, a, dir)
	if added {
		fs.changedIn(ctx, dir, openstate.Change{What: openstate.ChangeAddEntry, Name: name})
	}
	return r, nil
}

// Link adds name in dir for target, a file of the same share that is not a
// directory.
//
// decision: Link asks nothing of target beyond a handle to it: the add right
// and traverse on dir are decided, and the store refuses a directory, a
// released file, an immutable or append-only one and another project's. A
// handle is a bearer token, as an NFS handle is, so a caller holding one may
// name the file, as POSIX's link(2) asks nothing of the file either. That
// holds only while every handle the filesystem answers reaches a caller who
// may traverse to the file, as Lookup and ReadDir decide. Ask more of target,
// such as ownership or read and write as Linux's protected_hardlinks does, if
// a handle is found to reach a caller who could not traverse to its file.
func (fs *Filesystem) Link(ctx context.Context, c vfs.Call, dir vfs.Handle, name []byte, target vfs.Handle) (vfs.CreateResult, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.CreateResult{}, err
	}
	defer done()
	a, release, err := fs.admitChange(ctx, c, dir)
	if err != nil {
		return vfs.CreateResult{}, err
	}
	defer release()
	name = a.spelled(c, name)
	if err := a.same(target); err != nil {
		return vfs.CreateResult{}, err
	}
	d, f := lockorder.Key(fileOf(dir)), lockorder.Key(fileOf(target))
	unlock, err := fs.locks.Take(ctx, lockorder.Set{Admit: []lockorder.Key{d, f}, Enter: []lockorder.Key{d}, Accept: []lockorder.Key{d, f}})
	if err != nil {
		return vfs.CreateResult{}, errContended
	}
	defer unlock()
	r := vfs.CreateResult{Handle: target}
	if _, err := fs.addable(ctx, a, c, vfs.OpLink, dir, name, entity.AddFile, &r.Dir); err != nil {
		return r, err
	}
	// A link changes target's link count and change time, which another
	// client's delegation or lease caches, so it is recalled first.
	t, err := fs.meta.Files().Get(ctx, a.caller.Identity, target)
	if err != nil {
		return vfs.CreateResult{}, storeErr(err)
	}
	if err := fs.checks.CheckChange(ctx, a.who(), keyOf(t), nil, openstate.ChangeAttrs); err != nil {
		return vfs.CreateResult{}, openErr(err)
	}
	if err := fs.meta.Namespace().Link(ctx, a.caller.Identity, dir, name, target); err != nil {
		err = storeErr(err)
		if errors.Is(err, vfs.ErrIsDir) { // the store's refusal of target, a directory
			err = &vfs.TypeError{Err: vfs.ErrIsDir}
		}
		return vfs.CreateResult{}, err
	}
	r.File = fs.attrs(ctx, a, target)
	r.Dir.After = fs.attrs(ctx, a, dir)
	fs.changedIn(ctx, dir, openstate.Change{What: openstate.ChangeAddEntry, Name: name})
	return r, nil
}

// Unlink removes the entry name in dir, a directory only when empty.
func (fs *Filesystem) Unlink(ctx context.Context, c vfs.Call, dir vfs.Target, name []byte) (vfs.UnlinkResult, error) {
	return fs.unlinkAt(ctx, c, dir, name, vfs.OpUnlink)
}

// Rmdir removes the entry name in dir, which must name an empty directory.
func (fs *Filesystem) Rmdir(ctx context.Context, c vfs.Call, dir vfs.Target, name []byte) (vfs.UnlinkResult, error) {
	return fs.unlinkAt(ctx, c, dir, name, vfs.OpRmdir)
}

// unlinkAt serves Unlink and Rmdir. It looks name up unlocked to learn
// which file's steps to take, takes them, and looks again: a name that moved
// in between starts it over. Under the steps it decides delete through dir,
// the sticky rule included, refuses a file holding the read-only marker,
// then asks open state, then unlinks, writing the file's opens durable when
// the unlink takes its last name, and releases a file left with no name and
// no open.
func (fs *Filesystem) unlinkAt(ctx context.Context, c vfs.Call, dir vfs.Target, name []byte, op vfs.Op) (vfs.UnlinkResult, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.UnlinkResult{}, err
	}
	defer done()
	a, release, err := fs.admitChange(ctx, c, dir.H)
	if err != nil {
		return vfs.UnlinkResult{}, err
	}
	defer release()
	name = a.spelled(c, name)
	fs.through(ctx, a, c, dir.Open)
	grant := func() (*entity.OpenGrant, bool, error) {
		if dir.Open == nil || dir.Open.Kind != openstate.RefOpened {
			return nil, false, nil
		}
		g, _, err := fs.opens.OpenGrant(ctx, a.who(), *dir.Open)
		return &g, false, openErr(err)
	}
	for {
		seen, err := fs.entry(ctx, a, dir.H, name)
		if err != nil {
			return vfs.UnlinkResult{}, err
		}
		r, again, err := fs.unlinkLocked(ctx, a, c, dir, name, seen, op, grant)
		if !again {
			return r, err
		}
	}
}

// unlinkLocked is one attempt of unlinkAt, holding the steps of dir and of
// seen, the file name named when looked up. again is set when name names
// another file by then. grant is asked under the steps for the grant of the open
// the unlink comes through, which then decides it, whatever rights the caller
// has left on dir: nil for none, the caller's own rights deciding, traverse of
// dir included, or again when that open's entry has moved.
func (fs *Filesystem) unlinkLocked(ctx context.Context, a *admitted, c vfs.Call, dir vfs.Target, name []byte, seen vfs.File, op vfs.Op, grant func() (*entity.OpenGrant, bool, error)) (_ vfs.UnlinkResult, again bool, _ error) {
	d, k := lockorder.Key(fileOf(dir.H)), lockorder.Key(seen.ID)
	unlock, err := fs.locks.Take(ctx, lockorder.Set{Admit: []lockorder.Key{d, k}, Enter: []lockorder.Key{d}, Accept: []lockorder.Key{d, k}})
	if err != nil {
		return vfs.UnlinkResult{}, false, errContended
	}
	defer unlock()
	g, again, err := grant()
	if err != nil || again {
		return vfs.UnlinkResult{}, again, err
	}
	var f vfs.File
	if g == nil {
		f, err = fs.entry(ctx, a, dir.H, name)
	} else if now, nerr := fs.named(ctx, dir.H, name); now != nil {
		f = *now
	} else if err = nerr; err == nil {
		err = vfs.ErrNotFound
	}
	if err != nil {
		return vfs.UnlinkResult{}, false, err
	}
	if f.ID != seen.ID {
		return vfs.UnlinkResult{}, true, nil
	}
	if op == vfs.OpRmdir && !f.IsDir() {
		return vfs.UnlinkResult{}, false, vfs.ErrNotDir
	}
	h := entity.NewHandle(a.share.ID, f.ID)
	if g != nil {
		err = fs.authz.DecideThrough(ctx, a.caller, op, *g, h, dir.H, name)
	} else {
		err = fs.authz.Decide(ctx, a.caller, op, h, dir.H, name, entity.Delete)
	}
	if err != nil {
		return vfs.UnlinkResult{}, false, storeErr(err)
	}
	if f.IsReadOnly() && (g == nil || !g.IgnoreReadOnly) {
		// The store's unlink refuses it too; refused here, the unlink
		// recalls nothing first (RFC 7 §7.9).
		return vfs.UnlinkResult{}, false, &vfs.AccessError{Cause: vfs.AccessReadOnly}
	}
	if op == vfs.OpSetAttr && f.IsDir() {
		// A disposition on a directory holding an entry is not empty first,
		// whatever is open in it, as one that marks is.
		switch held, err := fs.meta.Namespace().HasEntries(ctx, f.Share, f.ID); {
		case err != nil:
			return vfs.UnlinkResult{}, false, storeErr(err)
		case held:
			return vfs.UnlinkResult{}, false, vfs.ErrNotEmpty
		}
	}
	if err := onSession(c, dir.Open); err != nil {
		return vfs.UnlinkResult{}, false, err
	}
	if err := fs.checks.CheckChange(ctx, a.who(), keyOf(f), dir.Open, openstate.ChangeRemove); err != nil {
		return vfs.UnlinkResult{}, false, openErr(err)
	}
	var r vfs.UnlinkResult
	r.Dir.Before = fs.before(ctx, a, dir.H)
	orphan, err := fs.unlinkDurable(ctx, f, func(open []entity.OpenRecord) (metadata.Orphaned, error) {
		return fs.meta.Namespace().Unlink(ctx, a.caller.Identity, dir.H, name, g, open...)
	})
	if err != nil {
		return vfs.UnlinkResult{}, false, err
	}
	r.Dir.After = fs.attrs(ctx, a, dir.H)
	fs.changedIn(ctx, dir.H, openstate.Change{What: openstate.ChangeRemove, Name: name})
	fs.entryGone(ctx, a, f, fileOf(dir.H), name)
	fs.releaseOrphan(ctx, f, orphan)
	return r, false, nil
}

// Rename moves the entry fromName in from to toName in to, both of one
// share, replacing an entry there unless noReplace. Through an open named by
// its ID, from is that open's file and fromName is empty: the entry is the one
// the open was made through, as renames have moved it, and the open's grant
// stands for the caller's right to remove it. It takes the steps of
// both directories, the moved file and any file replaced, looks both names
// up again under them, and starts over if either moved. Then it decides
// delete through from and through to on the file replaced, refuses a file
// replaced that holds the read-only marker, answers a rename between two
// names of one file as done without changing anything, decides the add
// right on to, asks open state about to, the moved file and the replaced
// one, and renames through open state, which moves the opens made through the
// old name to the new and has their records written with the rename.
// Every rights decision, and the marker's, is made before open state is
// asked anything, so a rename refused a right recalls nothing.
func (fs *Filesystem) Rename(ctx context.Context, c vfs.Call, from vfs.Target, fromName []byte, to vfs.Handle, toName []byte, noReplace bool) (vfs.RenameResult, error) {
	ctx, done, err := fs.enter(ctx)
	if err != nil {
		return vfs.RenameResult{}, err
	}
	defer done()
	a, release, err := fs.admitChange(ctx, c, from.H)
	if err != nil {
		return vfs.RenameResult{}, err
	}
	defer release()
	fromName, toName = a.spelled(c, fromName), a.spelled(c, toName)
	fs.through(ctx, a, c, from.Open)
	if err := a.same(to); err != nil {
		return vfs.RenameResult{}, err
	}
	byID := namedByID(from.Open)
	if byID && len(fromName) != 0 {
		return vfs.RenameResult{}, vfs.ErrInvalid
	}
	at := from
	for {
		var src vfs.File
		if byID {
			at.Open = &openstate.OpenRef{Kind: openstate.RefOpened, Open: from.Open.Open, Handle: from.H}
			g, name, seen, err := fs.openEntry(ctx, a, vfs.OpRename, from.H, *at.Open)
			if err != nil {
				return vfs.RenameResult{}, err
			}
			if seen == nil {
				// The share's root, or a file whose entry is gone: MS-FSA
				// 2.1.5.15.12 refuses a rename through a deleted link's open.
				return vfs.RenameResult{}, vfs.ErrAccess
			}
			at.H, fromName, src = g.Via, name, *seen
		} else if src, err = fs.entry(ctx, a, from.H, fromName); err != nil {
			return vfs.RenameResult{}, err
		}
		dst, err := fs.entryIf(ctx, a, to, toName)
		if err != nil {
			return vfs.RenameResult{}, err
		}
		r, again, err := fs.renameLocked(ctx, a, c, at, fromName, to, toName, noReplace, src, dst)
		if !again {
			return r, err
		}
	}
}

// renameLocked is one attempt of Rename, holding the steps of both
// directories, of src and of dst, the files the names named when looked up,
// dst nil for none; again is set when either name has moved since. from is the
// entry's directory, also where the rename comes through an open.
func (fs *Filesystem) renameLocked(ctx context.Context, a *admitted, c vfs.Call, from vfs.Target, fromName []byte, to vfs.Handle, toName []byte, noReplace bool, src vfs.File, dst *vfs.File) (_ vfs.RenameResult, again bool, _ error) {
	fd, td := lockorder.Key(fileOf(from.H)), lockorder.Key(fileOf(to))
	files := []lockorder.Key{fd, td, lockorder.Key(src.ID)}
	if dst != nil {
		files = append(files, lockorder.Key(dst.ID))
	}
	set := lockorder.Set{Admit: files, Enter: []lockorder.Key{fd, td}, Accept: files}
	moves := src.IsDir() && fd != td
	if moves {
		set.Drain = []lockorder.Key{lockorder.Key(src.ID)}
	}
	unlock, err := fs.locks.Take(ctx, set)
	if err != nil {
		return vfs.RenameResult{}, false, errContended
	}
	defer unlock()
	var g *entity.OpenGrant // decides the entry's removal in place of the caller's rights; nil: no open named by its ID
	if namedByID(from.Open) {
		now, name, err := fs.opens.OpenGrant(ctx, a.who(), *from.Open)
		if err != nil {
			return vfs.RenameResult{}, false, openErr(err)
		}
		// The name comes from the open, so it is looked up whatever rights the
		// caller has left on the directory.
		s, err := fs.named(ctx, from.H, fromName)
		if err != nil || s == nil || s.ID != src.ID || !bytes.Equal(now.Via, from.H) || !bytes.Equal(name, fromName) {
			return vfs.RenameResult{}, err == nil, err
		}
		g = &now
	} else if s, err := fs.entry(ctx, a, from.H, fromName); err != nil || s.ID != src.ID {
		return vfs.RenameResult{}, err == nil, err
	}
	t, err := fs.entryIf(ctx, a, to, toName)
	if err != nil || (t == nil) != (dst == nil) || t != nil && t.ID != dst.ID {
		return vfs.RenameResult{}, err == nil, err
	}
	// same is one entry under two spellings its share folds together: a
	// respelling, which replaces nothing, so noReplace does not refuse it.
	same := fd == td && bytes.Equal(a.share.Fold.Fold(fromName), a.share.Fold.Fold(toName))
	if dst != nil && noReplace && !same {
		return vfs.RenameResult{}, false, vfs.ErrExist
	}
	srcH := entity.NewHandle(a.share.ID, src.ID)
	if g != nil {
		err = fs.authz.DecideThrough(ctx, a.caller, vfs.OpRename, *g, srcH, from.H, fromName)
	} else {
		err = fs.authz.Decide(ctx, a.caller, vfs.OpRename, srcH, from.H, fromName, entity.Delete)
	}
	if err != nil {
		return vfs.RenameResult{}, false, storeErr(err)
	}
	replaces := dst != nil && dst.ID != src.ID
	if replaces {
		if err := fs.authz.Decide(ctx, a.caller, vfs.OpRename, entity.NewHandle(a.share.ID, dst.ID), to, toName, entity.Delete); err != nil {
			return vfs.RenameResult{}, false, storeErr(err)
		}
		if t.IsReadOnly() {
			// The store's rename refuses it too, with no cause, as no delete;
			// refused here, the rename recalls nothing first (RFC 7 §7.9).
			return vfs.RenameResult{}, false, vfs.ErrAccess
		}
	}
	if dst != nil && same && bytes.Equal(fromName, toName) {
		// The caller may have named the entry by the new spelling already, so
		// whether this respells it is for the stored one to say.
		e, _, found, err := fs.meta.Namespace().Named(ctx, from.H, fromName)
		if err != nil || !found {
			return vfs.RenameResult{}, err == nil, storeErr(err)
		}
		fromName = e.Name
	}
	var r vfs.RenameResult
	if dst != nil && !replaces && (!same || bytes.Equal(fromName, toName)) {
		// Two names of one file, or one name to itself: the store changes
		// nothing, as POSIX has it, so open state is neither asked nor told.
		// A respelling of one entry to another goes on, as the store renames
		// it.
		//
		// decision: this success also answers a noReplace rename, and one of
		// a delete-pending file or directory, when both names are spelled
		// alike. POSIX makes a rename onto the same link a no-op that
		// succeeds, and a no-op cannot replace or revive anything. Refuse
		// here first if a protocol is found that expects EEXIST or a
		// delete-pending status for it.
		// Each directory's Before is its After, read under the steps that
		// held it unchanged, so a client sees the rename changed nothing.
		r.From.After, r.To.After = fs.attrs(ctx, a, from.H), fs.attrs(ctx, a, to)
		r.From.Before, r.To.Before = new(r.From.After), new(r.To.After)
		r.Kept = !same
		return r, false, nil
	}
	if _, err := fs.addable(ctx, a, c, vfs.OpRename, to, toName, addRight(src.Type), &r.To); err != nil {
		return vfs.RenameResult{}, false, err
	}
	if err := onSession(c, from.Open); err != nil {
		return vfs.RenameResult{}, false, err
	}
	if err := fs.checks.CheckChange(ctx, a.who(), keyOf(src), from.Open, openstate.ChangeRename); err != nil {
		return vfs.RenameResult{}, false, openErr(err)
	}
	if replaces {
		if err := fs.checks.CheckChange(ctx, a.who(), keyOf(*dst), nil, openstate.ChangeRemove|openstate.ChangeReplace); err != nil {
			return vfs.RenameResult{}, false, openErr(err)
		}
	}
	if fd == td {
		r.From.Before = r.To.Before // addable read it under this lock
	} else {
		r.From.Before = fs.before(ctx, a, from.H)
	}
	orphan, landed, err := fs.renameDurable(ctx, a, src, from.H, fromName, to, toName, dst, replaces, g)
	if !landed {
		return vfs.RenameResult{}, false, err
	}
	if err != nil {
		// The call answers its error, but the entry moved: what follows a
		// rename is still done, on time of its own, as the call's may be up.
		var cancel context.CancelFunc
		ctx, cancel = fs.settling(ctx)
		defer cancel()
	}
	r.From.After, r.To.After = fs.attrs(ctx, a, from.H), fs.attrs(ctx, a, to)
	if moves {
		r.Moved = &vfs.WCC{After: fs.attrs(ctx, a, srcH)}
	}
	if fd == td {
		fs.changedIn(ctx, from.H, openstate.Change{What: openstate.ChangeRename, Name: fromName, To: toName})
	} else {
		fs.changedIn(ctx, from.H, openstate.Change{What: openstate.ChangeRemove, Name: fromName})
		fs.changedIn(ctx, to, openstate.Change{What: openstate.ChangeAddEntry, Name: toName})
	}
	if replaces {
		fs.entryGone(ctx, a, *dst, fileOf(to), toName)
		fs.releaseOrphan(ctx, *dst, orphan)
	}
	if err != nil {
		return vfs.RenameResult{}, false, err
	}
	return r, false, nil
}

// renameWait is how long a rename whose commit has an unknown outcome waits to
// learn it, and then how long what follows the rename may take. The call's own
// deadline may be what left the outcome unknown.
const renameWait = 2 * time.Second

// settling is ctx with renameWait in place of the call's own end.
func (fs *Filesystem) settling(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := fs.detached(ctx)
	ctx, end := context.WithTimeout(ctx, renameWait)
	return ctx, func() { end(); cancel() }
}

// renameDurable runs the store's rename of src through open state, with dst's
// opens as the records the rename writes durable should it take the last name
// of dst, the file it replaces. landed is whether the rename was committed,
// which it may have been beside an error. The orphan is dst once it has no name;
// its release leaves it to its last close while an open holds it. g is the grant
// of the open the rename comes through, nil for none.
//
// ponytail: a rename whose outcome is learnt only after its call has answered
// moves the names of src's opens and no more. A file it replaced then keeps its
// opens' records past their closes, so its content is released at the end of
// the next start's grace, and no watch of the two directories reports the
// rename. Have open state report the late answer if a store is seen to leave
// outcomes unknown for longer than renameWait.
//
// ponytail: the rename's one transaction holds a record for each persistent open
// made through the entry, and for each open of a file it replaces. A file with
// more of them than the store takes in one transaction can't be renamed until
// some close. Write them in several, under a mark that a start finishes from, if
// a file is seen with that many.
func (fs *Filesystem) renameDurable(ctx context.Context, a *admitted, src vfs.File, from vfs.Handle, fromName []byte, to vfs.Handle, toName []byte, dst *vfs.File, replaces bool, g *entity.OpenGrant) (orphan metadata.Orphaned, landed bool, _ error) {
	var open []entity.OpenRecord
	if replaces {
		recs, commit, err := fs.opens.Durable(ctx, keyOf(*dst))
		if err != nil {
			return metadata.Orphaned{}, false, openErr(err)
		}
		open = recs
		defer func() { commit(landed && !orphan.File.IsZero()) }()
	}
	// The timer may ask Moved too, once the call has answered, and its caller may
	// reuse the bytes of the names and the handles by then.
	from, fromName, to, toName = bytes.Clone(from), bytes.Clone(fromName), bytes.Clone(to), bytes.Clone(toName)
	var stored error
	var moved atomic.Bool
	err := fs.opens.Renamed(ctx, keyOf(src), fileOf(from), fromName, fileOf(to), toName, a.share.Fold, &openstate.RenameTx{
		Write: func(ctx context.Context, recs []entity.OpenRecord) error {
			orphan, stored = fs.meta.Namespace().Rename(ctx, a.caller.Identity, from, fromName, to, toName, g, append(recs, open...)...)
			moved.Store(stored == nil)
			return stored
		},
		Moved: func(ctx context.Context) (bool, error) {
			if !errors.Is(stored, merrs.ErrInDoubt) {
				return false, nil // nothing was committed, and nothing will be
			}
			ctx, cancel := fs.settling(ctx)
			defer cancel()
			yes, err := fs.meta.Namespace().RenameLanded(ctx, src.ID, from, fromName, to, toName)
			if err != nil { // whatever ended the look, the rename may still have landed
				return false, fmt.Errorf("%w: %w", merrs.ErrInDoubt, err)
			}
			moved.Store(yes)
			return yes, nil
		},
	})
	if stored != nil {
		return orphan, moved.Load(), storeErr(stored)
	}
	return orphan, moved.Load(), openErr(err)
}

// entryGone tells open state that name in dir, an entry of f, is removed,
// so the opens made through it no longer name it.
func (fs *Filesystem) entryGone(ctx context.Context, a *admitted, f vfs.File, dir entity.FileID, name []byte) {
	if err := fs.opens.Renamed(ctx, keyOf(f), dir, name, entity.FileID{}, nil, a.share.Fold, nil); err != nil {
		// The entry is gone; an open's stale name only reports a change
		// through it under that name, or defers a delete on close to it,
		// which then removes nothing.
		fs.log.Warn("vfs: open names not dropped with their entry", "file", f.ID, "err", err)
	}
}

// admitChange admits a change to h, a directory or a file: ErrReadOnly for a
// pseudo directory, which no client may change.
//
// decision: a change in a pseudo directory is ErrReadOnly, not ErrAccess,
// since no caller may make it and an NFS client answers it read-only
// filesystem, as today's pseudo-filesystem does. Overturned if a client is
// found that retries a read-only refusal elsewhere.
func (fs *Filesystem) admitChange(ctx context.Context, c vfs.Call, h vfs.Handle) (*admitted, func(), error) {
	a, release, err := fs.admitHandle(ctx, c, h)
	if err == nil && a == nil {
		if _, err = fs.pseudoNode(ctx, h); err == nil {
			err = vfs.ErrReadOnly
		}
	}
	return a, release, err
}

// addable is the checks before a name is added in dir, in their order: the
// add right on dir, so a caller without it is refused that whatever else
// holds, then open state, which refuses a delete-pending dir. It reads dir
// under its accept lock and answers it, its attributes kept as w's Before.
func (fs *Filesystem) addable(ctx context.Context, a *admitted, c vfs.Call, op vfs.Op, dir vfs.Handle, name []byte, want vfs.Access, w *vfs.WCC) (vfs.File, error) {
	if err := fs.authz.Decide(ctx, a.caller, op, dir, nil, name, want|entity.Execute); err != nil {
		return vfs.File{}, fs.notDir(ctx, a, dir, storeErr(err))
	}
	d, err := fs.meta.Files().Get(ctx, a.caller.Identity, dir)
	if err != nil {
		return vfs.File{}, storeErr(err)
	}
	if !d.IsDir() {
		return vfs.File{}, typeErr(vfs.ErrNotDir, d)
	}
	if err := fs.checks.CheckChange(ctx, a.who(), keyOf(d), nil, openstate.ChangeAddEntry); err != nil {
		return vfs.File{}, openErr(err)
	}
	w.Before = &d
	return d, nil
}

// unlinkDurable runs remove, the store's unlink taking a name of
// f, with f's opens as the records it writes durable should it take f's
// last name, and tells open state whether it did.
func (fs *Filesystem) unlinkDurable(ctx context.Context, f vfs.File, remove func([]entity.OpenRecord) (metadata.Orphaned, error)) (metadata.Orphaned, error) {
	recs, commit, err := fs.opens.Durable(ctx, keyOf(f))
	if err != nil {
		return metadata.Orphaned{}, openErr(err)
	}
	orphan, err := remove(recs)
	commit(err == nil && !orphan.File.IsZero())
	if err != nil {
		return metadata.Orphaned{}, storeErr(err)
	}
	if len(recs) > 0 {
		// The last close releases it.
		orphan = metadata.Orphaned{}
	}
	return orphan, nil
}

// releaseOrphan runs f's release when a change left it orphan, with no name
// and no open, holding f's admission lock. The change has committed, so the
// call succeeds whatever the release answers (RFC 17 §5.3): a failure is
// logged, and f's pending release is left for the shard's rescan, or for the
// next start's recovery when its mark is kept.
func (fs *Filesystem) releaseOrphan(ctx context.Context, f vfs.File, orphan metadata.Orphaned) {
	if orphan.File.IsZero() {
		return
	}
	// The release outlives a client dropping, as a last close's does.
	ctx, cancel := fs.uncancelled(ctx)
	defer cancel()
	if err := fs.release(ctx, keyOf(f)); err != nil {
		fs.log.Warn("vfs: a release after a name's removal failed", "file", f.ID, "err", err)
	}
}

// before is dir's attributes as a WCC's Before, read under its accept lock:
// nil where the caller may not read them. A protocol that never reports a
// directory's Before drops it in its adapter.
func (fs *Filesystem) before(ctx context.Context, a *admitted, dir vfs.Handle) *vfs.File {
	f, err := fs.meta.Files().Get(ctx, a.caller.Identity, dir)
	if err != nil {
		return nil
	}
	return &f
}

// attrs is h's attributes, joined with the engine's overlay, once a change
// has committed, as a WCC's After.
//
// decision: an After the caller may not read, or the store or the engine
// fails to read, is left zero and the change answered as done, since it has
// committed and a retry of a name change does not do it again. Overturned if
// a reply is found that must refuse rather than omit its attributes.
func (fs *Filesystem) attrs(ctx context.Context, a *admitted, h vfs.Handle) vfs.File {
	f, err := fs.file(ctx, a, h)
	if err != nil {
		return vfs.File{}
	}
	return f
}

// entry is the file name names in dir.
func (fs *Filesystem) entry(ctx context.Context, a *admitted, dir vfs.Handle, name []byte) (vfs.File, error) {
	_, f, err := fs.meta.Namespace().Lookup(ctx, a.caller.Identity, dir, name)
	if err != nil {
		return vfs.File{}, fs.notDir(ctx, a, dir, storeErr(err))
	}
	return f, nil
}

// notDir is err, the service's refusal of a call that needs dir, one of its
// handles, to be a directory, as RFC 17 §4.3 has it answered: a TypeError
// naming dir's type when dir is none, whichever refused the call first, the
// store's not-a-directory or the chokepoint deciding a right on dir as on a
// file; err unchanged when dir is a directory, a not-a-directory refusal then
// being an entry's, and when the caller may not read dir's attributes. It
// reads dir only on a refusal, so a call that succeeds pays nothing.
//
// decision: a chokepoint's refusal on a dir that is no directory is answered
// as the type's, since the right it decided, traverse or add, is one only a
// directory carries, and a type refusal comes before an access check, as knfsd
// checks a handle's type before its permissions (from memory); the type is
// no secret from a caller that may read dir's attributes. The audit still
// records the chokepoint's access decision, made before the type is read,
// while the client is answered the type: reading the type first would put a
// read on every call's path. Answer the chokepoint's refusal instead if a
// client is found to rely on it, or read the type first if an audit is found
// to need the type's refusal.
func (fs *Filesystem) notDir(ctx context.Context, a *admitted, dir vfs.Handle, err error) error {
	if !errors.Is(err, vfs.ErrNotDir) && !errors.Is(err, vfs.ErrAccess) && !errors.Is(err, vfs.ErrPerm) && !errors.Is(err, vfs.ErrReadOnly) {
		return err
	}
	d, gerr := fs.meta.Files().Get(ctx, a.caller.Identity, dir)
	if gerr != nil || d.IsDir() {
		return err
	}
	return typeErr(vfs.ErrNotDir, d)
}

// entryIf is entry, nil where name names nothing.
func (fs *Filesystem) entryIf(ctx context.Context, a *admitted, dir vfs.Handle, name []byte) (*vfs.File, error) {
	f, err := fs.entry(ctx, a, dir, name)
	if errors.Is(err, vfs.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// named is entryIf without the traverse decision or dir's read: the file
// name names in dir, nil where it names nothing, for a caller that looked
// the name up through entryIf already, or has it from an open or its mark.
func (fs *Filesystem) named(ctx context.Context, dir vfs.Handle, name []byte) (*vfs.File, error) {
	_, f, found, err := fs.meta.Namespace().Named(ctx, dir, name)
	switch err = storeErr(err); {
	case errors.Is(err, vfs.ErrNotFound) || err == nil && !found:
		return nil, nil
	case err != nil:
		return nil, err
	}
	return &f, nil
}

// same refuses h unless it names a file of a's share: CrossShare for another
// share's or a pseudo directory's, ErrStale for no valid handle.
func (a *admitted) same(h vfs.Handle) error {
	if pseudofs.IsHandle(h) {
		return &vfs.CrossError{Kind: vfs.CrossShare}
	}
	share, _, err := h.Parse()
	switch {
	case err != nil:
		return vfs.ErrStale
	case share != a.share.ID:
		return &vfs.CrossError{Kind: vfs.CrossShare}
	}
	return nil
}

// who is the caller as open state takes it: the client the call names,
// whether it has a session or is judged by the holder, its Caps, whole, and
// the principal it maps to, never squashed.
func (a *admitted) who() openstate.Caller {
	return openstate.Caller{Client: a.client, Principal: a.caller.Mapped, Sessioned: a.sessioned, ByHolder: a.byHolder, Caps: a.caller.Caps}
}

// keyOf is f as open state names it.
func keyOf(f vfs.File) openstate.FileKey {
	return openstate.FileKey{Share: f.Share, Shard: openstate.ShardID(f.Shard), ID: f.ID}
}

// fileOf is the file a handle already admitted names.
func fileOf(h vfs.Handle) entity.FileID {
	_, f, _ := h.Parse()
	return f
}

// errContended is the answer of a call whose locks were not all taken by
// its deadline: a retry, so no two calls wait on each other past it.
var errContended = &vfs.Delay{Cause: vfs.DelayConflict}

// addRight is the right on a directory that adding an entry of type t needs.
func addRight(t entity.FileType) vfs.Access {
	if t == entity.Directory {
		return entity.AddSubdirectory
	}
	return entity.AddFile
}

// createTypes is the store's file type for each kind Create makes.
var createTypes = map[vfs.CreateKind]entity.FileType{
	vfs.CreateRegular: entity.Regular, vfs.CreateDir: entity.Directory, vfs.CreateSymlink: entity.Symlink,
	vfs.CreateFifo: entity.FIFO, vfs.CreateSocket: entity.Socket, vfs.CreateChar: entity.CharDevice,
	vfs.CreateBlock: entity.BlockDevice,
}

// newFile is what the store creates for ca: its mode from ca's attributes, a
// symlink's 0777 where they name none, a device number's major in its high
// 32 bits, as NFS's specdata pairs them, and ca's umask, ACL set and xattrs,
// which the store's create applies in its transaction. A symlink with no target
// is invalid.
func newFile(ca vfs.CreateArgs) (metadata.NewFile, error) {
	t, ok := createTypes[ca.Kind]
	if !ok || ca.Unchecked && (ca.Kind != vfs.CreateRegular || ca.Verifier != nil) || t == entity.Symlink && len(ca.Target) == 0 {
		return metadata.NewFile{}, vfs.ErrInvalid
	}
	nf := metadata.NewFile{
		Type: t, Mode: ca.Attrs.Mode, Attrs: ca.Attrs, Target: ca.Target,
		Device: entity.DeviceID{Major: uint32(ca.Dev >> 32), Minor: uint32(ca.Dev)},
		Umask:  ca.Umask, ACL: ca.ACL, Xattrs: ca.Xattrs,
	}
	if t == entity.Symlink && !ca.Attrs.Changes(entity.AttrMode) {
		nf.Mode = 0o777
	}
	if ca.Verifier != nil {
		nf.Verifier = ca.Verifier[:]
	}
	return nf, nil
}
