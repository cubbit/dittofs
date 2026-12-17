package metadata

import (
	"context"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// floorBuckets is B, the buckets a share's version index spreads over, so
// its commits, which all write near the top of the version order, land in B
// key ranges rather than one. It is part of the store format.
const floorBuckets = 16

// floorBucket hashes a file's identity into its bucket. A minted ID ends in
// random bits, so its last byte is already a uniform hash of it.
func floorBucket(id entity.FileID) uint64 { return uint64(id[15]) % floorBuckets }

func floorBucketPrefix(share entity.ShareID, bucket uint64) []byte {
	return keys.Uint64(shareKey(share, keys.SVf), bucket)
}

// floorKey is a File's entry in the version index, at its stored Version.
func floorKey(share entity.ShareID, file entity.FileID, v entity.JournalVersion) []byte {
	return keys.ID(keys.Version(floorBucketPrefix(share, floorBucket(file)), v), file[:])
}

// deltaFloorKey is an unfolded directory delta's entry, under the delta's
// own unique suffix.
func deltaFloorKey(share entity.ShareID, dir entity.FileID, v entity.JournalVersion, unique [32]byte) []byte {
	return append(floorKey(share, dir, v), unique[:]...)
}

// putFile writes a File record and, when its Version changed from was, moves
// its version-index entry in the same transaction: every transaction that
// raises a Version goes through here, so the index never misses one. A zero
// was is a file with no entry yet.
func putFile(tx kv.Txn, was entity.JournalVersion, f entity.File) error {
	if err := tx.Set(fileKey(f.Share, f.ID), encodeFile(f)); err != nil {
		return err
	}
	return moveFloor(tx, f.Share, f.ID, was, f.Version)
}

// moveFloor moves a file's version-index entry from was to v.
func moveFloor(tx kv.Txn, share entity.ShareID, file entity.FileID, was, v entity.JournalVersion) error {
	if was == v {
		return nil
	}
	if !was.IsZero() {
		if err := tx.Delete(floorKey(share, file, was)); err != nil {
			return err
		}
	}
	return tx.Set(floorKey(share, file, v), encodeEmpty())
}

// VersionFloor is the highest version the store records for any file of
// the shares: every File's Version and every unfolded directory delta's,
// which bound every ref's newest and every applied. A journal opens above
// it, and raises its counter above a share's floor before it serves a share
// it did not serve when it opened. It reads the highest key of each bucket:
// B seeks per share, whatever the share's size, each share in a read
// transaction of its own.
//
// decision: one transaction per share, not one for all, so no read grows with
// the number of shares: FoundationDB fails a read transaction older than 5 s,
// and View retries it from the start, so one over every share of a large
// installation would fail on every retry and never return. The shares' floors
// are then read at different moments, which is safe because a version only
// rises, and the reader needs a floor at or above each one's when it opens,
// before it writes any. Overturned if a caller ever needs the floors of
// several shares from one snapshot.
func (s *Store) VersionFloor(ctx context.Context, shares []entity.ShareID) (floor entity.JournalVersion, err error) {
	for _, share := range shares {
		v, err := s.shareFloor(ctx, share)
		if err != nil {
			return entity.JournalVersion{}, err
		}
		floor = entity.MaxVersion(floor, v)
	}
	return floor, nil
}

// shareFloor is VersionFloor of one share, read in one transaction.
func (s *Store) shareFloor(ctx context.Context, share entity.ShareID) (floor entity.JournalVersion, err error) {
	err = s.kv.View(ctx, func(r kv.Reader) error {
		floor = entity.JournalVersion{}
		for b := range uint64(floorBuckets) {
			pre := floorBucketPrefix(share, b)
			// Every version's epoch half is zero, so 0xFF sorts above
			// every key under the bucket.
			last, ok, err := r.Before(pre, append(pre, 0xFF))
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			v, _, err := keys.ReadVersion(last.Key[len(pre):])
			if err != nil {
				return err
			}
			floor = entity.MaxVersion(floor, v)
		}
		return nil
	})
	return floor, err
}

// VersionFloor is the store's VersionFloor, through block metadata's content
// view.
func (c Content) VersionFloor(ctx context.Context, shares []entity.ShareID) (entity.JournalVersion, error) {
	return c.s.VersionFloor(ctx, shares)
}

func versionLimitKey(share entity.ShareID) []byte { return shareKey(share, keys.SVl) }

func encodeVersion(v entity.JournalVersion) []byte { return codec.NewWriter(v1).Fixed(v[:]).Encode() }

func decodeVersion(b []byte) (entity.JournalVersion, error) {
	r, err := open(b)
	if err != nil {
		return entity.JournalVersion{}, err
	}
	v := readVersion(r)
	return v, checkEpochs(r, v)
}
