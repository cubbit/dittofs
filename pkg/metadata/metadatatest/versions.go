package metadatatest

import (
	"errors"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// RFC 6 §10.1's Existence.Versions, one row per record that carries a
// version — a live ref's newest, an overwrite record, a committed hole, a
// removal not done, the removal floor — each laid down through the store's
// own calls. Two rows overlap two sources on one piece, one with the higher
// version checked first and one with it checked last, so the higher wins
// whatever the order. A file released and pruned answers ErrStale.
func testExistenceVersions(t *testing.T, kvo Opener) {
	const mib = 1 << 20
	v := entity.VersionOf
	exist := func(f *fs, file entity.FileID, ops ...metadata.PendingOp) {
		f.t.Helper()
		failed, err := f.s.Existence().Commit(ctx, []metadata.PendingExistence{{Share: f.share.ID, File: file, Ops: ops}}, nil)
		must(f.t, err)
		must(f.t, failed[file])
	}
	write := func(ver uint64, off, n int64) metadata.PendingOp {
		return metadata.PendingOp{Kind: metadata.OpWrite, Version: v(ver), Extent: entity.ExtentOf(off, off+n)}
	}
	var seq byte
	// commit offloads one 1 MiB chunk per ref, each ref's offset in MiB.
	commit := func(f *fs, file entity.FileID, oldest, newest uint64, offs ...int64) {
		f.t.Helper()
		seq++
		ns, name := shareNamespace(f.t, f.s, f.share.ID), entity.BlockName{0: 0xB1, 31: seq}
		must(f.t, f.s.Content().Intend(ctx, ns, name, metadata.Intent{Domain: metadata.DomainShard}))
		var chunks []metadata.ChunkAt
		var refs []entity.ChunkRef
		for i, off := range offs {
			h := entity.ChunkHash{0: seq, 31: byte(i)}
			chunks = append(chunks, metadata.ChunkAt{Hash: h, Position: int64(i) * mib, Length: mib})
			refs = append(refs, entity.ChunkRef{Offset: off * mib, Length: mib, Chunk: h, Oldest: v(oldest), Newest: v(newest)})
		}
		must(f.t, errOf(f.s.Content().Commit(ctx, metadata.BlockCommit{Namespace: ns, Name: name, Size: int64(len(offs)) * mib,
			Chunks: chunks, Files: []metadata.FileCommit{{Share: f.share.ID, File: file, Refs: refs}}})))
	}
	// release unlinks the file and runs a release's phase 1 at ver.
	release := func(f *fs, file entity.FileID, ver uint64) {
		f.t.Helper()
		must(f.t, errOf(f.s.Namespace().Unlink(ctx, f.admin, f.root, []byte("data"))))
		must(f.t, f.release(file, ver))
	}
	resume := func(f *fs, file entity.FileID) {
		f.t.Helper()
		must(f.t, errOf(f.s.Content().Resume(ctx, f.share.ID, file)))
	}

	for _, c := range []struct {
		name    string
		lay     func(*fs, entity.FileID)
		off, n  int64
		want    []metadata.VersionRun
		size    int64
		applied uint64
	}{
		{
			name: "live ref's newest, not its oldest",
			lay: func(f *fs, file entity.FileID) {
				// The v3 record lies past the ref, so only the ref's newest
				// can give its piece v3.
				exist(f, file, write(1, 0, 2*mib))
				exist(f, file, write(3, mib, mib))
				commit(f, file, 1, 3, 0)
			},
			n: 2 * mib, size: 2 * mib, applied: 3,
			want: []metadata.VersionRun{{Length: 2 * mib, Version: v(3)}},
		},
		{
			name: "overwrite record over a live ref",
			lay: func(f *fs, file entity.FileID) {
				exist(f, file, write(1, 0, 2*mib))
				commit(f, file, 1, 1, 0, 1)
				exist(f, file, write(4, 0, mib))
			},
			// From inside the overwrite record, which starts before off.
			off: mib / 2, n: 3 * mib / 2, size: 2 * mib, applied: 4,
			want: []metadata.VersionRun{{Offset: mib / 2, Length: mib / 2, Version: v(4)}, {Offset: mib, Length: mib, Version: v(1)}},
		},
		{
			name: "committed hole",
			lay: func(f *fs, file entity.FileID) {
				exist(f, file, metadata.PendingOp{Kind: metadata.OpGrow, Version: v(5), Size: 2 * mib})
			},
			n: 4 * mib, size: 2 * mib, applied: 5,
			want: []metadata.VersionRun{{Length: 2 * mib, Version: v(5)}},
		},
		{
			name: "removal not done",
			lay: func(f *fs, file entity.FileID) {
				exist(f, file, write(1, 0, 2*mib))
				release(f, file, 6)
			},
			n:    4 * mib,
			want: []metadata.VersionRun{{Length: 4 * mib, Version: v(6)}},
		},
		{
			name: "removal floor under a newer live ref",
			lay: func(f *fs, file entity.FileID) {
				exist(f, file, write(1, 0, 3*mib))
				must(f.t, f.s.Existence().Remove(ctx, f.share.ID, file, 0,
					metadata.RemoveOp{Version: v(2), Kind: entity.RemoveTruncate, Extent: entity.Extent{Offset: mib}}, nil, nil))
				resume(f, file)
				exist(f, file, write(3, mib, 2*mib))
				commit(f, file, 3, 3, 2)
			},
			n: 3 * mib, size: 3 * mib, applied: 3,
			want: []metadata.VersionRun{{Length: mib}, {Offset: mib, Length: mib, Version: v(2)}, {Offset: 2 * mib, Length: mib, Version: v(3)}},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFS(t, kvo, entity.FoldIdentity)
			_, file := f.create(f.admin, f.root, "data", regular(0o644))
			c.lay(f, file.ID)
			runs, size, applied, err := f.s.Existence().Versions(ctx, f.share.ID, file.ID, c.off, c.n)
			must(t, err)
			if !slices.Equal(runs, c.want) {
				t.Errorf("runs %+v, want %+v", runs, c.want)
			}
			if size != c.size || applied != v(c.applied) {
				t.Errorf("size %d applied %d, want %d and %d", size, applied.Counter(), c.size, c.applied)
			}
		})
	}

	t.Run("released and pruned", func(t *testing.T) {
		f := newFS(t, kvo, entity.FoldIdentity)
		_, file := f.create(f.admin, f.root, "data", regular(0o644))
		exist(f, file.ID, write(1, 0, mib))
		release(f, file.ID, 2)
		resume(f, file.ID)
		must(t, f.s.Content().PruneRemovals(ctx, f.share.ID, file.ID, v(2)))
		if _, _, _, err := f.s.Existence().Versions(ctx, f.share.ID, file.ID, 0, mib); !errors.Is(err, entity.ErrStale) {
			t.Errorf("Versions of a released file: %v, want ErrStale", err)
		}
	})
}
