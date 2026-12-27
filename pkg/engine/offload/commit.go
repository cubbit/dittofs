package offload

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform"
)

// commit is one plan's Commit and Mark (RFC 8 §6.3): one metadata transaction
// under the guards of the plan's files, recording block name as put stored
// it, or, with no put, the zero-ref commit, which records no block. Each file's extents the commit names offloaded are reported as it
// lands, refs found already committed among them; a file it leaves out, at K
// or released, stays Dirty for a later pass. A failed report leaves its
// file's extents Dirty and fails that file alone. It answers an error only
// when the commit itself failed, which conflicts the store retries first; the
// caller then abandons the attempt.
func commit(ctx context.Context, d Deps, p Pass, offers map[journal.FileID]journal.Offer, a *assembly,
	pl carver.BlockPlan, name entity.BlockName, put Put) error {
	bc := entity.BlockCommit{Namespace: p.Namespace, Name: name}
	var err error
	if put != nil {
		if bc.Size, bc.Chunks, bc.Encodings, err = stored(put); err != nil {
			return err
		}
	}
	if bc.Files, err = fileCommits(p, offers, pl.Refs); err != nil {
		return err
	}
	files := bc.Files
	ids := make([]entity.FileID, len(files))
	for i, fc := range files {
		ids[i] = fc.File
	}
	slices.SortFunc(ids, func(x, y entity.FileID) int { return bytes.Compare(x[:], y[:]) })
	unlock, err := p.Guard(ctx, ids)
	if err != nil {
		return fmt.Errorf("offload: the guards of block %x's files: %w", name, err)
	}
	res, err := d.Store.Commit(ctx, bc)
	unlock()
	if err != nil {
		return fmt.Errorf("offload: commit block %x: %w", name, err)
	}
	for _, fc := range files {
		done := res[fc.File]
		if len(done) == 0 {
			continue
		}
		xs := make([]journal.Extent, len(done))
		for i, e := range done {
			xs[i] = journal.Extent{Off: e.Offset, Len: e.Length}
		}
		if err := a.report(journal.NewFileID(fc.File), xs); err != nil {
			a.failed.set(fc.File, fmt.Errorf("offload: report file %s's extents of block %x: %w", fc.File, name, err))
			continue
		}
		a.reported[fc.File] = append(a.reported[fc.File], done...)
	}
	return nil
}

// stored is what a stored put's commit records of its block: its encoded
// size, the place of each chunk's body in it, and its census as the block
// record keeps it (RFC 6 §2.3).
func stored(put Put) (size int64, chunks []entity.ChunkAt, encs []entity.Encoding, err error) {
	ranges, census := put.Stored()
	if len(ranges) == 0 {
		return 0, nil, nil, errors.New("offload: a stored put answers no chunk")
	}
	chunks = make([]entity.ChunkAt, len(ranges))
	for i, r := range ranges {
		chunks[i] = entity.ChunkAt{Hash: r.Hash, Position: r.Range.Off, Length: r.Range.Len}
		// The bodies follow the header in index order, so the block ends
		// where its last body does.
		size = max(size, r.Range.Off+r.Range.Len)
	}
	return size, chunks, encodings(census), nil
}

// encodings is census as the block record keeps it.
func encodings(census []transform.Encoded) []entity.Encoding {
	if len(census) == 0 {
		return nil
	}
	out := make([]entity.Encoding, len(census))
	for i, e := range census {
		out[i] = entity.Encoding{Transform: uint16(e.ID), Version: e.Version, Applied: e.Applied}
		for _, m := range e.Material {
			out[i].Material = append(out[i].Material, entity.MaterialRef{Kind: m.Kind, ID: m.ID, Fingerprint: m.Fingerprint})
		}
	}
	return out
}

// fileCommits is refs as each file's share of a commit, files in the order
// refs first name them: every ref at the content versions of the offered
// bytes under it, dirty and neighbours both, and born at the newest cut of
// its dirty extents.
//
// decision: an extent offered unstamped gives born the zero cut rather than
// one rebuilt from the file's record, since no snapshot cut exists to rebuild
// it from and every stamp is the zero cut until one does, so the two agree.
// Rebuild it by RFC 1 §3.11's rule once snapshots create cuts.
func fileCommits(p Pass, offers map[journal.FileID]journal.Offer, refs []carver.ChunkInfo) ([]entity.FileCommit, error) {
	var out []entity.FileCommit
	at := map[entity.FileID]int{}
	for _, r := range refs {
		o := offers[journal.NewFileID(r.File)]
		cr := entity.ChunkRef{File: r.File, Offset: r.Offset, Length: int64(r.Length)}
		if !r.Zero {
			cr.Chunk = r.Hash
		}
		end, seen := cr.End(), false
		version := func(v journal.Version) {
			jv := entity.JournalVersion(v.Bytes())
			if !seen || jv.Less(cr.Oldest) {
				cr.Oldest = jv
			}
			cr.Newest, seen = entity.MaxVersion(cr.Newest, jv), true
		}
		for _, x := range overlap(o.Dirty, func(x journal.OfferedExtent) journal.Extent { return x.Extent }, cr.Offset, end) {
			version(x.Version)
			if x.Stamped {
				cr.Born = max(cr.Born, entity.SnapshotCut(x.Cut))
			}
		}
		for _, x := range overlap(o.Neighbours, func(x journal.Held) journal.Extent { return x.Extent }, cr.Offset, end) {
			version(x.Version)
		}
		if !seen { // unreachable: Carve cuts chunks only from the offers
			return nil, fmt.Errorf("offload: ref [%d, +%d) of file %s over no offered byte", cr.Offset, cr.Length, r.File)
		}
		i, ok := at[r.File]
		if !ok {
			i, at[r.File] = len(out), len(out)
			out = append(out, entity.FileCommit{Share: p.Share, File: r.File, Epoch: p.Intent.Epoch})
		}
		out[i].Refs = append(out[i].Refs, cr)
	}
	return out, nil
}

// overlap is the elements of xs, in offset order, whose extents meet
// [off, end).
func overlap[T any](xs []T, ext func(T) journal.Extent, off, end int64) []T {
	i, _ := slices.BinarySearchFunc(xs, off, func(x T, o int64) int {
		e := ext(x)
		return cmp.Compare(e.Off+e.Len, o+1) // the first that ends past off
	})
	k := i
	for k < len(xs) && ext(xs[k]).Off < end {
		k++
	}
	return xs[i:k]
}

// abandon gives up block name's attempt for cause: its put intent, if it was
// recorded, is abandoned at once through the store (RFC 8 §6.3 O4), so its
// object, if any landed, is deleted without waiting for the shard's epoch. A
// commit that landed with its reply lost consumed the intent, so the abandon
// finds none and leaves the block and its refs as they are.
func abandon(ctx context.Context, d Deps, p Pass, name entity.BlockName, cause error) error {
	if err := d.Store.Abandon(ctx, p.Namespace, []entity.BlockName{name}); err != nil {
		return errors.Join(cause, fmt.Errorf("offload: abandon block %x's put intent: %w", name, err))
	}
	return cause
}
