package metadata

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// RFC 6 §11.1's Existence.Versions row: an overwrite record at v7 over
// [0, 64K), a live ref with newest v9 over [32K, 128K), a hole at v5 over
// [128K, 256K), and an unfinished deallocate at v11 over [256K, 320K), with
// size 320K and applied v11. The runs split wherever the highest version
// changes, and the caller bounds the piece past size by applied.
func TestExistenceVersions(t *testing.T) {
	f := newContentFix(t, nil)
	file := f.file(320 << 10)
	ctx := context.Background()
	base := f.get(file)
	if err := f.s.kv.Update(ctx, func(tx kv.Txn) error {
		if err := tx.Set(overwriteKey(f.share, file, 0), encodeOverwrite(overwrite{
			Extent: entity.ExtentOf(0, 64<<10), Version: entity.VersionOf(7),
		})); err != nil {
			return err
		}
		if err := tx.Set(refKey(f.share, file, 32<<10), encodeRef(entity.ChunkRef{
			Offset: 32 << 10, Length: 96 << 10, Chunk: chunk(1),
			Oldest: entity.VersionOf(9), Newest: entity.VersionOf(9),
		})); err != nil {
			return err
		}
		if err := tx.Set(holeKey(f.share, file, 128<<10), encodeHole(hole{
			Extent: entity.ExtentOf(128<<10, 256<<10), Version: entity.VersionOf(5),
		})); err != nil {
			return err
		}
		m := entity.Removal{
			Version: entity.VersionOf(11), Extent: entity.ExtentOf(256<<10, 320<<10),
			Kind: entity.RemoveDeallocate, Cursor: 256 << 10, Shard: base.Shard,
		}
		if err := putRemoval(tx, f.share, file, m); err != nil {
			return err
		}
		next := base
		next.Applied = entity.VersionOf(11)
		return putFile(tx, base.Version, next)
	}); err != nil {
		t.Fatal(err)
	}

	runs, size, applied, err := f.s.Existence().Versions(ctx, f.share, file, 0, 384<<10)
	if err != nil {
		t.Fatalf("Versions: %v", err)
	}
	if size != 320<<10 || applied != entity.VersionOf(11) {
		t.Errorf("size %d applied %d, want %d and 11", size, applied.Counter(), 320<<10)
	}
	want := []VersionRun{
		{Offset: 0, Length: 32 << 10, Version: entity.VersionOf(7)},
		{Offset: 32 << 10, Length: 96 << 10, Version: entity.VersionOf(9)},
		{Offset: 128 << 10, Length: 128 << 10, Version: entity.VersionOf(5)},
		{Offset: 256 << 10, Length: 64 << 10, Version: entity.VersionOf(11)},
	}
	if !slices.Equal(runs, want) {
		t.Errorf("runs %+v, want %+v", runs, want)
	}

	f.resume(file) // finish the deallocate: a done removal masks nothing
	if err := f.s.kv.Update(ctx, func(tx kv.Txn) error {
		return tx.Delete(fileKey(f.share, file))
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := f.s.Existence().Versions(ctx, f.share, file, 0, 1); !errors.Is(err, entity.ErrStale) {
		t.Errorf("Versions of a deleted file: %v, want ErrStale", err)
	}
}

// A recorded removal floors the version metadata reports at and past
// RemovedFrom, so content held below that version is superseded rather than
// current; successive removals keep the lowest start and newest version.
func TestExistenceVersionsRemovalFloor(t *testing.T) {
	ctx := context.Background()
	versions := func(f *cfix, file entity.FileID, off, n int64) ([]VersionRun, int64, entity.JournalVersion) {
		f.t.Helper()
		runs, size, applied, err := f.s.Existence().Versions(ctx, f.share, file, off, n)
		if err != nil {
			f.t.Fatalf("Versions(%d, %d): %v", off, n, err)
		}
		return runs, size, applied
	}
	equal := func(t *testing.T, got, want []VersionRun) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("runs %+v, want %+v", got, want)
		}
	}

	t.Run("truncate to zero and rewrite", func(t *testing.T) {
		f := newContentFix(t, nil)
		file := f.file(0)
		const n = 8 << 10
		f.exist(file, write(1, 0, n))
		f.remove(file, truncate(2, 0))
		f.resume(file)
		f.exist(file, write(3, 0, n))
		runs, size, applied := versions(f, file, 0, n)
		if size != n || applied != entity.VersionOf(3) {
			t.Errorf("size %d applied %d, want %d and 3", size, applied.Counter(), n)
		}
		equal(t, runs, []VersionRun{{Offset: 0, Length: n, Version: entity.VersionOf(2)}})
	})

	t.Run("truncate keeps the part below RemovedFrom", func(t *testing.T) {
		f := newContentFix(t, nil)
		file := f.file(0)
		f.exist(file, write(1, 0, 10*mib))
		f.remove(file, truncate(4, 3*mib))
		f.resume(file)
		f.exist(file, write(5, 5*mib, mib))
		runs, size, _ := versions(f, file, 0, 6*mib)
		if size != 6*mib {
			t.Errorf("size %d, want %d", size, 6*mib)
		}
		equal(t, runs, []VersionRun{
			{Offset: 0, Length: 3 * mib, Version: entity.JournalVersion{}},
			{Offset: 3 * mib, Length: 2 * mib, Version: entity.VersionOf(5)},
			{Offset: 5 * mib, Length: mib, Version: entity.VersionOf(4)},
		})
		if runs, _, _ := versions(f, file, 6*mib, mib); len(runs) != 0 {
			t.Errorf("past size: runs %+v, want none", runs)
		}
	})

	t.Run("subrange splits and clips at RemovedFrom and size", func(t *testing.T) {
		f := newContentFix(t, nil)
		file := f.file(0)
		f.exist(file, write(1, 0, 10*mib))
		f.remove(file, truncate(4, 3*mib))
		f.resume(file)
		f.exist(file, write(5, 3*mib, 3*mib))
		runs, size, _ := versions(f, file, 2*mib, 2*mib)
		if size != 6*mib {
			t.Errorf("size %d, want %d", size, 6*mib)
		}
		equal(t, runs, []VersionRun{
			{Offset: 2 * mib, Length: mib, Version: entity.JournalVersion{}},
			{Offset: 3 * mib, Length: mib, Version: entity.VersionOf(4)},
		})
		equal(t, func() []VersionRun { r, _, _ := versions(f, file, 0, 2*mib); return r }(),
			[]VersionRun{{Offset: 0, Length: 2 * mib, Version: entity.JournalVersion{}}})
		equal(t, func() []VersionRun { r, _, _ := versions(f, file, 4*mib, 4*mib); return r }(),
			[]VersionRun{{Offset: 4 * mib, Length: 2 * mib, Version: entity.VersionOf(4)}})
	})

	t.Run("deallocate over-drops past its end", func(t *testing.T) {
		f := newContentFix(t, nil)
		file := f.file(0)
		f.exist(file, write(1, 0, 10*mib))
		f.remove(file, dealloc(5, 4*mib, 2*mib))
		f.resume(file)
		runs, _, _ := versions(f, file, 0, 10*mib)
		equal(t, runs, []VersionRun{
			{Offset: 0, Length: 4 * mib, Version: entity.JournalVersion{}},
			{Offset: 4 * mib, Length: 6 * mib, Version: entity.VersionOf(5)},
		})
	})

	t.Run("floor applies from phase 1", func(t *testing.T) {
		f := newContentFix(t, nil)
		file := f.file(0)
		f.exist(file, write(1, 0, 10*mib))
		f.remove(file, dealloc(5, 4*mib, 2*mib))
		runs, _, _ := versions(f, file, 7*mib, mib)
		equal(t, runs, []VersionRun{{Offset: 7 * mib, Length: mib, Version: entity.VersionOf(5)}})
	})

	t.Run("older records are raised to the floor", func(t *testing.T) {
		f := newContentFix(t, nil)
		file := f.file(0)
		f.exist(file, write(1, 0, 10*mib))
		a := chunk(1)
		f.commit(file, carry(a), ref(6*mib, 4*mib, a, 1, 1))
		f.exist(file, write(2, 7*mib, mib))
		f.remove(file, dealloc(5, 4*mib, 2*mib))
		f.resume(file)
		runs, _, _ := versions(f, file, 0, 10*mib)
		equal(t, runs, []VersionRun{
			{Offset: 0, Length: 4 * mib, Version: entity.JournalVersion{}},
			{Offset: 4 * mib, Length: 6 * mib, Version: entity.VersionOf(5)},
		})
	})

	t.Run("several removals keep the lowest start and newest version", func(t *testing.T) {
		f := newContentFix(t, nil)
		file := f.file(0)
		f.exist(file, write(1, 0, 10*mib))
		f.remove(file, truncate(2, 0))
		f.resume(file)
		f.exist(file, write(3, 0, 8*mib))
		f.remove(file, truncate(4, 3*mib))
		f.resume(file)
		if got := f.get(file); got.RemovedFrom != 0 || got.RemovedThrough != entity.VersionOf(4) {
			t.Fatalf("removedFrom %d removedThrough %d, want 0 and 4", got.RemovedFrom, got.RemovedThrough.Counter())
		}
		runs, _, _ := versions(f, file, 0, 3*mib)
		equal(t, runs, []VersionRun{{Offset: 0, Length: 3 * mib, Version: entity.VersionOf(4)}})
	})

	t.Run("clone floors from its destination", func(t *testing.T) {
		f := newContentFix(t, nil)
		src, dst := f.file(0), f.file(0)
		f.exist(src, write(1, 0, 4*mib))
		f.exist(dst, write(1, 0, 8*mib))
		f.clone(f.cloneOp(src, dst, 0, 2*mib, 4*mib, 5))
		f.resume(dst)
		runs, _, _ := versions(f, dst, 0, 8*mib)
		equal(t, runs, []VersionRun{
			{Offset: 0, Length: 2 * mib, Version: entity.JournalVersion{}},
			{Offset: 2 * mib, Length: 6 * mib, Version: entity.VersionOf(5)},
		})
	})

	t.Run("truncate up sets no floor", func(t *testing.T) {
		f := newContentFix(t, nil)
		file := f.file(0)
		f.exist(file, write(1, 0, mib))
		f.remove(file, truncate(2, 4*mib))
		if got := f.get(file); !got.RemovedThrough.IsZero() {
			t.Fatalf("removedThrough %d after truncate up, want zero", got.RemovedThrough.Counter())
		}
		runs, _, _ := versions(f, file, 0, mib)
		equal(t, runs, []VersionRun{{Offset: 0, Length: mib, Version: entity.JournalVersion{}}})
	})
}

// A file with no File record and a removal not done answers the removal's
// version over its extent, and zero size and applied: the caller drops what
// the removal took.
func TestExistenceVersionsPastSizeAndUnfinishedRemoval(t *testing.T) {
	f := newContentFix(t, nil)
	file := f.file(64 << 10)
	ctx := context.Background()
	base := f.get(file)
	if err := f.s.kv.Update(ctx, func(tx kv.Txn) error {
		for _, m := range []entity.Removal{
			{Version: entity.VersionOf(4), Extent: entity.ExtentOf(32<<10, 96<<10),
				Kind: entity.RemoveDeallocate, Cursor: 32 << 10, Shard: base.Shard},
			{Version: entity.VersionOf(6), Extent: entity.ExtentOf(32<<10, 64<<10),
				Kind: entity.RemoveDeallocate, Cursor: 32 << 10, Shard: base.Shard},
		} {
			if err := putRemoval(tx, f.share, file, m); err != nil {
				return err
			}
		}
		return tx.Delete(fileKey(f.share, file))
	}); err != nil {
		t.Fatal(err)
	}
	runs, size, applied, err := f.s.Existence().Versions(ctx, f.share, file, 0, 128<<10)
	if err != nil {
		t.Fatalf("Versions: %v", err)
	}
	if size != 0 || !applied.IsZero() {
		t.Errorf("size %d applied %v, want 0 and zero", size, applied)
	}
	want := []VersionRun{
		{Offset: 0, Length: 32 << 10},
		{Offset: 32 << 10, Length: 32 << 10, Version: entity.VersionOf(6)},
		{Offset: 64 << 10, Length: 32 << 10, Version: entity.VersionOf(4)},
		{Offset: 96 << 10, Length: 32 << 10},
	}
	if !slices.Equal(runs, want) {
		t.Errorf("runs %+v, want %+v", runs, want)
	}
}

// Over each piece the highest version among the records covering it wins,
// whichever started last: a lower overwrite record starting inside a higher
// live ref does not take its piece, and once the top record ends, every
// record ended under it leaves the sweep too, so a piece past them reads the
// ref under them.
func TestVersionRunsTakesTheHighestCoveringRecord(t *testing.T) {
	const kib = 1 << 10
	v := entity.VersionOf
	refs := []entity.ChunkRef{{Offset: 0, Length: 128 * kib, Newest: v(9)}}
	ovs := []overwrite{
		{Extent: entity.ExtentOf(16*kib, 32*kib), Version: v(12)},
		{Extent: entity.ExtentOf(16*kib, 48*kib), Version: v(11)},
		{Extent: entity.ExtentOf(20*kib, 24*kib), Version: v(10)}, // ends under v11 and v12
		{Extent: entity.ExtentOf(64*kib, 96*kib), Version: v(7)},
	}
	got := versionRuns(entity.ExtentOf(0, 128*kib), nil, refs, ovs, nil, entity.JournalVersion{}, 0)
	want := []VersionRun{
		{Offset: 0, Length: 16 * kib, Version: v(9)},
		{Offset: 16 * kib, Length: 16 * kib, Version: v(12)},
		{Offset: 32 * kib, Length: 16 * kib, Version: v(11)},
		{Offset: 48 * kib, Length: 80 * kib, Version: v(9)},
	}
	if !slices.Equal(got, want) {
		t.Errorf("versionRuns: runs %+v, want %+v", got, want)
	}
}
