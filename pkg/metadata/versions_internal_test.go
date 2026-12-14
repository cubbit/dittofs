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
