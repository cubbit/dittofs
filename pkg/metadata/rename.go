package metadata

import (
	"bytes"
	"context"
	"errors"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// Rename moves an entry, in one transaction: the source entry goes, the
// destination entry is installed over any entry there, the replaced file's
// Nlink falls with a pending release on its last name, and a moved
// directory's parent follows it. Nothing but entries and the two files'
// records changes: no handle, lock or byte moves.
//
// The loop check walks the destination's ancestors inside the transaction,
// reading each, so two renames that would each put a directory under the
// other conflict and the second is refused, in either commit order.
//
// through, when set, is the open the rename comes through: its grant decides in
// place of the moved file's and its directory's rights, as for Unlink. What the
// rename adds to and what it replaces are still decided by the caller's own.
//
// recs is the open records written with it: those of the moved file and its
// named streams, which already carry the entry's new name, so a crash leaves
// the entry and the records under one name; and those of the file a rename
// replaces, as for Unlink, made durable when the rename takes that file's
// last entry.
func (n Namespace) Rename(ctx context.Context, id entity.Identity, from entity.Handle, fromName []byte, to entity.Handle, toName []byte, through *entity.OpenGrant, recs ...entity.OpenRecord) (_ Orphaned, err error) {
	defer opError(&err, "rename", from, fromName)
	var out Orphaned
	n.s.beginDirWrite(from, to)
	err = n.s.kv.Update(ctx, func(tx kv.Txn) (err error) {
		out, err = n.rename(tx, id, from, fromName, to, toName, through, recs)
		return err
	})
	n.s.endDirWrite(from, to)
	return out, err
}

func (n Namespace) rename(tx kv.Txn, id entity.Identity, from entity.Handle, fromName []byte, to entity.Handle, toName []byte, through *entity.OpenGrant, recs []entity.OpenRecord) (Orphaned, error) {
	share, sd, err := dirIn(tx, from)
	if err != nil {
		return Orphaned{}, err
	}
	toShare, dd, err := dirIn(tx, to)
	if err != nil {
		return Orphaned{}, err
	}
	if toShare != share {
		return Orphaned{}, entity.ErrWrongShare
	}
	b, err := n.s.bound(tx, share)
	if err != nil {
		return Orphaned{}, err
	}
	srcKey, err := b.entryKeyFor(share, sd.ID, fromName)
	if err != nil {
		return Orphaned{}, err
	}
	dstKey, err := b.entryKeyFor(share, dd.ID, toName)
	if err != nil {
		return Orphaned{}, err
	}
	v, ok, err := get(tx, srcKey)
	if err != nil {
		return Orphaned{}, err
	}
	if !ok {
		return Orphaned{}, merrs.NewNotFoundError(string(fromName), "entry")
	}
	src, err := decodeEntry(sd.ID, v)
	if err != nil {
		return Orphaned{}, err
	}
	child, err := fileIn(tx, share, src.Child)
	if err != nil {
		return Orphaned{}, err
	}
	if err := mayUnlink(tx, id, sd, child, through); err != nil {
		return Orphaned{}, err
	}
	own, open, err := splitRecords(tx, child, recs)
	if err != nil {
		return Orphaned{}, err
	}

	// The destination: the same entry under a new spelling, another name of
	// the same file, or an entry to replace.
	var replaced *entity.File
	if bytes.Equal(srcKey, dstKey) {
		if bytes.Equal(src.Name, toName) {
			// The entry is spelled so already, but an open may have been
			// made under another spelling.
			return Orphaned{}, own.put(tx, share)
		}
	} else if v, ok, err := get(tx, dstKey); err != nil {
		return Orphaned{}, err
	} else if ok {
		dst, err := decodeEntry(dd.ID, v)
		if err != nil {
			return Orphaned{}, err
		}
		if dst.Child == child.ID {
			return Orphaned{}, nil // two names of one file: POSIX changes nothing
		}
		f, err := fileIn(tx, share, dst.Child)
		if err != nil {
			return Orphaned{}, err
		}
		if err := replaceable(child, f); err != nil {
			return Orphaned{}, err
		}
		if err := mayRemove(tx, id, dd, f); err != nil {
			return Orphaned{}, err
		}
		if f.IsReadOnly() {
			// The read-only marker refuses a rename over its file or
			// directory, access denied with no cause: a protocol answers a
			// replaced target apart from a delete (RFC 7 §7.9).
			return Orphaned{}, merrs.NewAccessDeniedError("the read-only marker refuses replacing " + f.ID.String())
		}
		replaced = &f
		// Marked as freeing space, as Unlink is, only now that it removes a
		// target: a rename that replaces nothing frees nothing, and could
		// repeat without end below the floor.
		tx.Freeing()
	}

	want := entity.AddFile
	if child.IsDir() {
		want = entity.AddSubdirectory
	}
	if err := authorize(tx, id, dd, want|entity.Execute); err != nil {
		return Orphaned{}, err
	}
	// A file stays in its project, but a project's root, a directory in a
	// project its parent is not in, may move to any directory in none.
	root := child.Project != sd.Project
	if child.Project != dd.Project && (!root || dd.Project != 0) {
		return Orphaned{}, entity.ErrCrossProject
	}
	moved := child.IsDir() && sd.ID != dd.ID
	if moved {
		// Its ".." changes, which is a write of the directory itself.
		//
		// decision: the caller's own right is asked for it, through an open too.
		// A client opens a directory for delete alone to move it, so its grant
		// never holds the write, and Linux's rename(2) asks it of the mover. The
		// cost: a directory that an open's grant alone lets a client rename stays
		// in its parent, where MS-FSA 2.1.5.15.12 has it move. Overturned by a
		// client seen to be refused a move it could make on Windows.
		if err := authorize(tx, id, child, entity.WriteData); err != nil {
			return Orphaned{}, err
		}
		if err := notUnder(tx, share, dd, child.ID); err != nil {
			return Orphaned{}, err
		}
	}

	var out Orphaned
	if replaced != nil {
		if out, err = dropEntry(tx, b, dstKey, *replaced, open); err != nil {
			return Orphaned{}, err
		}
	}
	if !bytes.Equal(srcKey, dstKey) {
		if err := tx.Delete(srcKey); err != nil {
			return Orphaned{}, err
		}
	}
	if err := tx.Set(dstKey, encodeEntry(entity.Entry{Parent: dd.ID, Name: toName, Child: child.ID, Type: child.Type, Number: child.Number})); err != nil {
		return Orphaned{}, err
	}
	if err := own.put(tx, share); err != nil {
		return Orphaned{}, err
	}
	if moved {
		child.Parent = dd.ID
	}
	was := child.Version
	child.Change = tx.Now()
	child.Version = nextFileVersion(tx, child.Version)
	if err := putFile(tx, was, child); err != nil {
		return Orphaned{}, err
	}
	// The moved entry leaves sd and joins dd, and an empty directory it
	// replaces leaves dd: in one directory the two touches are one.
	left, joined := -dirCount(child), dirCount(child)
	if replaced != nil {
		joined -= dirCount(*replaced)
	}
	if dd.ID == sd.ID {
		return out, touchDir(tx, share, sd, left+joined)
	}
	if err := touchDir(tx, share, sd, left); err != nil {
		return Orphaned{}, err
	}
	if err := touchDir(tx, share, dd, joined); err != nil {
		return Orphaned{}, err
	}
	return out, nil
}

// shardedOpens is open records, each beside the shard of the file it opens.
type shardedOpens []struct {
	shard uint64
	op    entity.OpenRecord
}

func (o shardedOpens) put(tx kv.Txn, share entity.ShareID) error {
	for _, r := range o {
		if err := putOpen(tx, share, r.shard, r.op); err != nil {
			return err
		}
	}
	return nil
}

// splitRecords is the records of recs that open child, a file being moved,
// or one of its named streams, and the rest, which open what it replaces.
func splitRecords(tx kv.Txn, child entity.File, recs []entity.OpenRecord) (own shardedOpens, rest []entity.OpenRecord, err error) {
	var last entity.File // the last one read, since a file's records follow one another
	for _, op := range recs {
		f := child
		if op.File != child.ID {
			if op.File != last.ID {
				if last, err = fileIn(tx, child.Share, op.File); err != nil {
					return nil, nil, err
				}
			}
			f = last
		}
		if f.ID != child.ID && f.StreamOf != child.ID {
			rest = append(rest, op)
			continue
		}
		own = append(own, struct {
			shard uint64
			op    entity.OpenRecord
		}{f.Shard, op})
	}
	return own, rest, nil
}

// RenameLanded reports whether a rename of file from the entry fromName in
// from to toName in to, whose Rename answered an error that wraps
// kv.ErrInDoubt, was committed after all. An entry it finds where it was is
// written back unchanged: that rename read the entry, so a commit of it still
// in flight then conflicts and aborts, and false is final. Nothing else may
// move or remove the entry between the two calls.
func (n Namespace) RenameLanded(ctx context.Context, file entity.FileID, from entity.Handle, fromName []byte, to entity.Handle, toName []byte) (landed bool, err error) {
	defer opError(&err, "settle rename", from, fromName)
	// The commit may have landed since the rename's Update returned, with a Get
	// in between that found the directories clean.
	n.s.beginDirWrite(from, to)
	defer n.s.endDirWrite(from, to)
	err = n.s.kv.Update(ctx, func(tx kv.Txn) error {
		landed = false
		share, d, err := dirIn(tx, from)
		if errors.Is(err, entity.ErrStale) {
			landed = true // the directory is gone, so it held no entry
			return nil
		}
		if err != nil {
			return err
		}
		b, err := n.s.bound(tx, share)
		if err != nil {
			return err
		}
		key, err := b.entryKeyFor(share, d.ID, fromName)
		if err != nil {
			return err
		}
		v, ok, err := get(tx, key)
		if err != nil {
			return err
		}
		if !ok {
			landed = true
			return nil
		}
		e, err := decodeEntry(d.ID, v)
		if err != nil {
			return err
		}
		// A respelling leaves the entry under its key, with its new name.
		respelled := bytes.Equal(from, to) && bytes.Equal(e.Name, toName)
		if e.Child != file || respelled {
			landed = true
			return nil
		}
		tx.Freeing() // one bounded write, until which the file can't be removed
		return tx.Set(key, v)
	})
	return landed, err
}

// replaceable is whether child may replace f at a name: a directory only an
// empty directory, which dropEntry proves, and a non-directory only a
// non-directory.
func replaceable(child, f entity.File) error {
	switch {
	case child.IsDir() && !f.IsDir():
		return merrs.NewNotDirectoryError(f.ID.String())
	case !child.IsDir() && f.IsDir():
		return merrs.NewIsDirectoryError(f.ID.String())
	}
	return nil
}

// notUnder refuses a move of directory moving into dir when dir is moving
// itself or one of its descendants: it walks dir's parents to the root,
// reading each, so a concurrent rename that changes one of them conflicts
// with this one. The walk ends because a directory has exactly one entry.
func notUnder(r kv.Reader, share entity.ShareID, dir entity.File, moving entity.FileID) error {
	for cur := dir; ; {
		if cur.ID == moving {
			return merrs.NewInvalidArgumentError("a directory cannot move under itself")
		}
		if cur.IsRoot() {
			return nil
		}
		next, err := fileIn(r, share, cur.Parent)
		if err != nil {
			return err
		}
		cur = next
	}
}
