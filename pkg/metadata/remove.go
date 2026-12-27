package metadata

import (
	"context"
	"errors"
	"iter"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// Orphaned names the file an operation left with no entry; zero when none.
type Orphaned = entity.Orphaned

// Unlink removes a name. Its file's Nlink falls by one in the same
// transaction, and when it reaches zero a pending release is written. A
// directory must be empty, which this transaction proves under a range
// guard of its entries while writing its record: a create racing into it
// conflicts in either commit order.
//
// open is the file's opens, held only in memory at its primary, each of the
// file or of one of its named streams; an open of any other file is
// refused. When this unlink takes the file's last entry, each is written
// durable in the same transaction, since an open is the second holder of a
// file and the release finds its holders only in the store.
//
// A file or directory holding the read-only marker is refused, once the
// caller's right to remove it is decided (markedDelete).
//
// decision: the marker refuses every unlink, the deferred unlink of a delete
// on close included, though RFC 7 §7.9 lets a mark set before the marker, or
// one set with the ignore-read-only option, remove the file at its close:
// Unlink is not handed the marking open, so it cannot tell that unlink from a
// client's. A mark asked of a file already holding the marker is refused
// where the open or the disposition sets it; what still reaches a close is a
// mark set before the marker, whose unlink is refused there, the file kept
// and the refusal counted (RFC 7 §8.2), its client told nothing, and the
// ignore-read-only option, which no request carries yet. Both fail closed: no
// marked file loses its name. Overturned once Unlink takes the open a
// deferred unlink comes through: then skip the marker for that unlink, here
// and in the filesystem's check before it.
func (n Namespace) Unlink(ctx context.Context, id entity.Identity, dir entity.Handle, name []byte, open ...entity.OpenRecord) (_ Orphaned, err error) {
	defer opError(&err, "unlink", dir, name)
	var out Orphaned
	n.s.beginDirWrite(dir)
	// Marked as freeing space, so a full store still lets a client remove
	// its way out: the commit writes only the bounded records of one name.
	err = n.s.kv.Update(ctx, func(tx kv.Txn) error {
		tx.Freeing()
		share, d, err := dirIn(tx, dir)
		if err != nil {
			return err
		}
		b, err := n.s.bound(tx, share)
		if err != nil {
			return err
		}
		key, err := b.entryKeyFor(share, d.ID, name)
		if err != nil {
			return err
		}
		v, ok, err := get(tx, key)
		if err != nil {
			return err
		}
		if !ok {
			return merrs.NewNotFoundError(string(name), "entry")
		}
		e, err := decodeEntry(d.ID, v)
		if err != nil {
			return err
		}
		child, err := fileIn(tx, share, e.Child)
		if err != nil {
			return err
		}
		if err := mayRemove(tx, id, d, child); err != nil {
			return err
		}
		if child.IsReadOnly() {
			return markedDelete(child)
		}
		out, err = dropEntry(tx, b, key, child, open)
		if err != nil {
			return err
		}
		return touchDir(tx, share, d, -dirCount(child))
	})
	n.s.endDirWrite(dir)
	return out, err
}

// dropEntry deletes the entry at key naming child and takes one from
// child's Nlink, refusing a non-empty directory and an open of neither child
// nor one of its named streams. A last entry writes the pending release, and
// makes each of open durable under the file it opens. A delete-pending
// record naming this entry goes with it.
func dropEntry(tx kv.Txn, b bound, key []byte, child entity.File, open []entity.OpenRecord) (Orphaned, error) {
	shards := make([]uint64, len(open))
	for i, op := range open {
		shards[i] = child.Shard
		if op.File == child.ID {
			continue
		}
		// An open of one of child's named streams keeps child alive too.
		s, err := fileIn(tx, child.Share, op.File)
		if errors.Is(err, entity.ErrStale) || err == nil && s.StreamOf != child.ID {
			return Orphaned{}, merrs.NewInvalidArgumentError("an unlink's opens are of the file or its named streams")
		}
		if err != nil {
			return Orphaned{}, err
		}
		shards[i] = s.Shard
	}
	if child.IsDir() {
		if err := provedEmpty(tx, child); err != nil {
			return Orphaned{}, err
		}
	}
	if child.Nlink == 0 {
		return Orphaned{}, entity.ErrInconsistent
	}
	was := child.Version
	child.Nlink--
	child.Change = tx.Now()
	child.Version = nextFileVersion(tx, child.Version)
	if err := tx.Delete(key); err != nil {
		return Orphaned{}, err
	}
	if err := dropDeletePendingAt(tx, b, child, key); err != nil {
		return Orphaned{}, err
	}
	if err := putFile(tx, was, child); err != nil {
		return Orphaned{}, err
	}
	if child.Nlink > 0 {
		return Orphaned{}, nil
	}
	for i, op := range open {
		if err := putOpen(tx, child.Share, shards[i], op); err != nil {
			return Orphaned{}, err
		}
	}
	return Orphaned{File: child.ID}, putRelease(tx, child.Share, child.Shard, child.ID)
}

// provedEmpty refuses a directory that holds an entry, guarding its entries
// so an entry added after this snapshot aborts the removal.
func provedEmpty(tx kv.Txn, d entity.File) error {
	if err := tx.GuardRange(entriesPrefix(d.Share, d.ID)); err != nil {
		return err
	}
	held, err := holdsEntry(tx, d.Share, d.ID)
	if err == nil && held {
		err = merrs.NewNotEmptyError(d.ID.String())
	}
	return err
}

// holdsEntry reports whether dir holds an entry, reading at most one.
func holdsEntry(r kv.Reader, share entity.ShareID, dir entity.FileID) (bool, error) {
	for _, err := range r.Scan(entriesPrefix(share, dir), nil) {
		return err == nil, err
	}
	return false, nil
}

// HasEntries reports whether dir holds any entry, one no caller may list
// included, and checks no right. A file that is no directory holds none.
func (n Namespace) HasEntries(ctx context.Context, share entity.ShareID, dir entity.FileID) (held bool, err error) {
	err = n.s.kv.View(ctx, func(r kv.Reader) error {
		held, err = holdsEntry(r, share, dir)
		return err
	})
	return held, err
}

// Link adds a name for an existing file. It refuses a directory, which has
// exactly one entry, and a file with no entry left, which is released or
// about to be: a link racing the release would name a deleted file.
func (n Namespace) Link(ctx context.Context, id entity.Identity, dir entity.Handle, name []byte, target entity.Handle) (err error) {
	defer opError(&err, "link", dir, name)
	n.s.beginDirWrite(dir)
	defer n.s.endDirWrite(dir)
	return n.s.kv.Update(ctx, func(tx kv.Txn) error {
		share, d, err := dirIn(tx, dir)
		if err != nil {
			return err
		}
		_, f, err := resolveIn(tx, share, target)
		if err != nil {
			return err
		}
		switch {
		case f.IsDir():
			return merrs.NewIsDirectoryError(f.ID.String())
		case f.Nlink == 0:
			return entity.ErrStale
		case f.IsImmutable() || f.IsAppendOnly():
			return merrs.NewPermissionDeniedError("immutable or append-only " + f.ID.String())
		case f.Project != d.Project:
			return entity.ErrCrossProject
		}
		if err := authorize(tx, id, d, entity.AddFile|entity.Execute); err != nil {
			return err
		}
		b, err := n.s.bound(tx, share)
		if err != nil {
			return err
		}
		key, err := b.entryKeyFor(share, d.ID, name)
		if err != nil {
			return err
		}
		if _, ok, err := get(tx, key); err != nil {
			return err
		} else if ok {
			return merrs.NewAlreadyExistsError(string(name))
		}
		was := f.Version
		f.Nlink++
		f.Change = tx.Now()
		f.Version = nextFileVersion(tx, f.Version)
		if err := tx.Set(key, encodeEntry(entity.Entry{Parent: d.ID, Name: name, Child: f.ID, Type: f.Type, Number: f.Number})); err != nil {
			return err
		}
		if err := putFile(tx, was, f); err != nil {
			return err
		}
		return touchDir(tx, share, d, 0) // a link never names a directory
	})
}

// putRelease writes a file's pending release and its index entry; dropRelease
// deletes both. Every pending release is written and deleted through these,
// so the index never misses one.
func putRelease(tx kv.Txn, share entity.ShareID, shard uint64, id entity.FileID) error {
	if err := tx.Set(releaseKey(share, id), encodeRelease()); err != nil {
		return err
	}
	return tx.Set(releaseIndexKey(share, shard, id), encodeEmpty())
}

func dropRelease(tx kv.Txn, share entity.ShareID, shard uint64, id entity.FileID) error {
	if err := tx.Delete(releaseKey(share, id)); err != nil {
		return err
	}
	return tx.Delete(releaseIndexKey(share, shard, id))
}

// PendingReleases lists the files in one shard of a share that lost their
// last entry and are not yet released, for a primary's recovery after a
// crash, from that shard's range of the pending-release index: it reads one
// key per pending release, whatever the share's size, in pages.
func (n Namespace) PendingReleases(ctx context.Context, share entity.ShareID, shard uint64) iter.Seq2[entity.FileID, error] {
	prefix := keys.Uint64(shareKey(share, keys.SPr), shard)
	return pages(ctx, n.s.kv, prefix, nil, func(_ kv.Reader, row kv.KeyValue) (entity.FileID, error) {
		id, _, err := keys.ReadID(row.Key[len(prefix):], keys.IDLen)
		return entity.FileID(id), err
	})
}
