package metadata

import (
	"bytes"
	"context"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// FoldDirectory folds a batch of a directory's time deltas into its record,
// within the key budget, and reports whether deltas are left: the record
// takes the latest times and the highest version among them, and each
// delta's version-index entry gives way to the directory's own. A read
// of its attributes answers the same before and after.
//
// decision: the store folds whenever it is asked, and its background fold
// (FoldDeltas) holds no create, link or rename into the directory while it
// runs, unlike RFC 16 §4.4's primary, which admits none until the fold
// commits so the fold never aborts the creates it folds. A create that races
// a fold conflicts on the directory record it guards and retries, which is
// correct, only slower. Hold them during the fold once those retries show in
// a busy directory's create latency.
//
// recount reports a directory whose Subdirs is below zero, after the fold or
// with nothing left to fold: a breach,
// stored as the deltas sum to rather than clamped, which the caller raises
// as a health condition and repairs with RecountSubdirs. Reads report the
// link count as 2 meanwhile, and nothing wedges.
func (n Namespace) FoldDirectory(ctx context.Context, share entity.ShareID, dir entity.FileID) (more, recount bool, err error) {
	err = n.s.kv.Update(ctx, func(tx kv.Txn) error {
		d, err := fileIn(tx, share, dir)
		if err != nil {
			return err
		}
		was := d.Version
		folded := 0
		// Each delta is two deletes, and the record with its two
		// version-index keys is three writes.
		if folded, more, err = foldDeltas(tx, &d, max(1, (n.s.k-3)/2)); err != nil {
			return err
		}
		// A recount that ran out of tries left it below zero with nothing to
		// fold, so it is asked for again.
		recount = d.Subdirs < 0
		if folded == 0 {
			return nil
		}
		return putFile(tx, was, d)
	})
	return more, recount, err
}

// RecountSubdirs repairs a directory's Subdirs from its entries: it counts
// those naming a directory, a page per transaction, then sets Subdirs so
// that with the deltas not yet folded it sums to that count. It reports
// whether it wrote a count, or found the stored one right.
//
// decision: the store recounts whenever asked, and its background fold
// (FoldDeltas) calls it while the directory's entries change, unlike RFC 16
// §4.4's primary, which admits no entry change of the directory until its
// fold commits. An entry change committed while the count runs is either in
// the deltas the write reads and not in the count, or folded into the
// record and not in the count, so the write commits only if the record's
// version and the number of the directory's deltas are those the count began
// with. Every create, link, unlink and rename into the directory adds a
// delta under a unique key; SetAttrs' and SetProject's folds delete deltas
// and raise the version; a release deletes the record. Only FoldDirectory
// may delete deltas and keep the version, and the one fold loop never runs
// it during a recount. So every change alters one or the other, and then
// the recount counts again, up to recountTries counts, and then
// reports false, writing nothing: Subdirs stays below zero, read as a link
// count of 2, and the caller tries again on its next turn. A change committed
// after the write's snapshot is in neither the count nor the deltas it read,
// so its own delta adds to a right total. Hold the directory's entry changes
// while it counts, as §4.4 has it, once recounts of busy directories keep
// running out of tries, or once a second folder runs FoldDirectory beside it.
//
// ponytail: the last transaction scans every unfolded delta of the
// directory, unbounded, as SetAttrs' fold does, and the first counts them;
// the primary's regular fold keeps them few. Bound it by K when a
// directory shows many.
func (n Namespace) RecountSubdirs(ctx context.Context, share entity.ShareID, dir entity.FileID) (bool, error) {
	for range recountTries {
		if done, err := n.recount(ctx, share, dir); done || err != nil {
			return done, err
		}
	}
	return false, nil
}

// recountTries bounds the counts one RecountSubdirs call makes of a
// directory whose entries keep changing while it counts.
const recountTries = 3

// recount is one count of RecountSubdirs, reporting false when the record or
// the deltas changed while it counted.
func (n Namespace) recount(ctx context.Context, share entity.ShareID, dir entity.FileID) (done bool, err error) {
	var was entity.JournalVersion
	began := 0
	if err := n.s.kv.View(ctx, func(r kv.Reader) error {
		d, err := fileIn(r, share, dir)
		if err != nil {
			return err
		}
		was, began = d.Version, 0
		for _, err := range r.Scan(deltasPrefix(share, dir), nil) {
			if err != nil {
				return err
			}
			began++
		}
		return nil
	}); err != nil {
		return false, err
	}
	var count int64
	for t, err := range pages(ctx, n.s.kv, entriesPrefix(share, dir), nil, func(_ kv.Reader, row kv.KeyValue) (entity.FileType, error) {
		e, err := decodeEntry(dir, row.Value)
		return e.Type, err
	}) {
		if err != nil {
			return false, err
		}
		if t == entity.Directory {
			count++
		}
	}
	err = n.s.kv.Update(ctx, func(tx kv.Txn) error {
		done = false
		d, err := fileIn(tx, share, dir)
		if err != nil || d.Version != was {
			return err
		}
		pending, seen := int64(0), 0
		for row, err := range tx.Scan(deltasPrefix(share, dir), nil) {
			if err != nil {
				return err
			}
			seen++
			x, err := decodeDelta(row.Value)
			if err != nil {
				return err
			}
			pending += x.Subdirs
		}
		if seen != began {
			return nil
		}
		done = true
		if d.Subdirs == count-pending {
			return nil
		}
		d.Subdirs = count - pending
		return putFile(tx, d.Version, d)
	})
	return done, err
}

// foldDeltas folds up to limit of d's deltas into d in memory, a negative
// limit meaning all, deleting each delta and its version-index entry. The
// caller writes d.
//
// ponytail: deltas are folded in key order, not in the order of the cut
// each was written after, since no snapshot cut is recorded yet and every
// delta carries the same one. Fold one cut's deltas per transaction, oldest
// first, and move the superseded record to history, when cuts land.
func foldDeltas(tx kv.Txn, d *entity.File, limit int) (folded int, more bool, err error) {
	pre := deltasPrefix(d.Share, d.ID)
	var keys [][]byte
	for row, err := range tx.Scan(pre, nil) {
		if err != nil {
			return 0, false, err
		}
		if limit >= 0 && folded == limit {
			more = true
			break
		}
		x, err := decodeDelta(row.Value)
		if err != nil {
			return 0, false, err
		}
		*d = applyDelta(*d, x)
		keys = append(keys, bytes.Clone(row.Key), deltaFloorKey(d.Share, d.ID, x.Version, [32]byte(row.Key[len(pre):])))
		folded++
	}
	for _, k := range keys {
		if err := tx.Delete(k); err != nil {
			return 0, false, err
		}
	}
	return folded, more, nil
}

// applyDelta is d with one delta applied: the latest times and the highest
// version win, and Subdirs takes the change.
func applyDelta(d entity.File, x delta) entity.File {
	d.Subdirs += x.Subdirs
	if x.Modify.After(d.Modify) {
		d.Modify = x.Modify
	}
	if x.Change.After(d.Change) {
		d.Change = x.Change
	}
	d.Version = entity.MaxVersion(d.Version, x.Version)
	return d
}
