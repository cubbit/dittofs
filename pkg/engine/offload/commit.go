package offload

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform"
)

// commit is one plan's Commit and Mark (RFC 8 §6.3): one metadata transaction
// under the guards of the plan's files, recording block name as put stored
// it, or, with no put, the zero-ref commit, which records no block. Each
// file's extents the commit names offloaded are reported as it lands, refs
// found already committed among them; a file it leaves out, at K
// or released, stays Dirty for a later pass. A failed report leaves its
// file's extents Dirty and fails that file alone. It answers an error only
// when the commit itself failed, which conflicts the store retries first; the
// caller then abandons the attempt.
func commit(ctx context.Context, d Deps, p Pass, offers map[journal.FileID]journal.Offer, a *assembly,
	pl carver.BlockPlan, name entity.BlockName, put Put) error {
	bc := entity.BlockCommit{Namespace: p.Namespace, Name: name}
	var err error
	if put != nil {
		if bc.Size, bc.Chunks, bc.Encodings, err = stored(put, pl.Carried); err != nil {
			return err
		}
	}
	if bc.Files, err = fileCommits(p, offers, pl.Refs); err != nil {
		return err
	}
	ids := make([]entity.FileID, len(bc.Files))
	for i, fc := range bc.Files {
		ids[i] = fc.File
	}
	slices.SortFunc(ids, func(x, y entity.FileID) int { return bytes.Compare(x[:], y[:]) })
	// decision: the commit waits on a guard a removal holds, as the capture
	// does, until the removal ends or ctx does; a wait that ctx ends fails
	// the commit and abandons its attempt. The guards are taken after the
	// put, in identity order, holding the ones already taken while waiting
	// on the next, so a truncate or delete of an earlier file of the block
	// stalls behind that wait until ctx ends, the pass keeping its later
	// blocks and its segment pins meanwhile and losing the uploaded block.
	// The guards are held for the whole Store.Commit too, whose ref
	// replacement grows with the block's chunks. Take the guards without
	// waiting, and answer the file Retry, if removals are seen to stall
	// passes or writes to wait on commits.
	//
	// decision: the store's commit refuses a block under destroyed material,
	// reading the key records its encodings name and those of the blocks its
	// refs adopt or keep (RFC 8 §10.4), and the refusal fails the commit, so
	// the attempt is abandoned, its extents stay Dirty for a pass under
	// current material and its files Retry, as an over-K or intent-missing
	// commit's are. Retry counts toward each file's failures, though no fault
	// of the file's caused the refusal: the work queue has no outcome that
	// backs a key off without counting it, the pass cannot post its own key,
	// and the refusal's error is the store's, which this package does not
	// import. Answer it without a count once the error is reachable here and
	// the queue or the pass can offer the key again uncounted. The mark does
	// not yet check the materials the result names: nothing evicts what a
	// pass reported until it does, so no read depends on a block whose
	// material a destroy reported after the commit.
	began := d.Clock.Now()
	cctx, release := bounded(ctx, d.Clock, metadataDeadline, stateCommit)
	defer release()
	observed := false
	defer func() {
		if !observed { // a guard that failed or passed its deadline
			a.tally.observe(stateCommit, d.Clock.Now().Sub(began))
		}
	}()
	unlock, err := p.Guard(cctx, ids)
	if err != nil {
		a.tally.retry(stateCommit)
		return fmt.Errorf("offload: the guards of block %x's files: %w", name, past(cctx, err))
	}
	res, err := d.Store.Commit(cctx, bc)
	unlock()
	a.tally.observe(stateCommit, d.Clock.Now().Sub(began))
	observed = true
	if err != nil {
		a.tally.retry(stateCommit)
		if errors.Is(err, entity.ErrNoIntent) {
			a.tally.IntentMissing++
		}
		return fmt.Errorf("offload: commit block %x: %w", name, past(cctx, err))
	}
	began = d.Clock.Now()
	defer func() { a.tally.observe(stateMark, d.Clock.Now().Sub(began)) }()
	for _, fc := range bc.Files {
		done := res.Files[fc.File]
		if len(done) == 0 {
			continue
		}
		xs := make([]journal.Extent, len(done))
		for i, e := range done {
			xs[i] = journal.Extent{Off: e.Offset, Len: e.Length}
		}
		if err := a.report(journal.NewFileID(fc.File), xs); err != nil {
			a.tally.retry(stateMark)
			a.failed.set(fc.File, fmt.Errorf("offload: report file %s's extents of block %x: %w", fc.File, name, err))
			continue
		}
		a.reported[fc.File] = append(a.reported[fc.File], done...)
	}
	return nil
}

// stored is what a stored put's commit records of its block: its encoded
// size, the place of each chunk's body in it, and its census as the block
// record keeps it (RFC 6 §2.3). A put whose chunks are not carried, one for
// one in block order, is refused, so no ref names a chunk its block lacks.
func stored(put Put, carried []carver.ChunkInfo) (size int64, chunks []entity.ChunkAt, encs []entity.Encoding, err error) {
	ranges, census := put.Stored()
	if len(ranges) != len(carried) {
		return 0, nil, nil, fmt.Errorf("offload: a stored put answers %d chunks, want the %d carried", len(ranges), len(carried))
	}
	chunks = make([]entity.ChunkAt, len(ranges))
	for i, r := range ranges {
		if r.Hash != carried[i].Hash {
			return 0, nil, nil, fmt.Errorf("offload: a stored put's chunk %d is %s, want the carried %s", i, entity.ChunkHash(r.Hash), carried[i].Hash)
		}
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
// one rebuilt from the file's record, and so does a ref over neighbours
// alone, since no snapshot cut exists to rebuild it from and every stamp is
// the zero cut until one does, so the two agree.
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
	// The first that ends past off.
	i := sort.Search(len(xs), func(i int) bool { e := ext(xs[i]); return e.Off+e.Len > off })
	k := i
	for k < len(xs) && ext(xs[k]).Off < end {
		k++
	}
	return xs[i:k]
}

// abandonTimeout bounds an abandon past its pass's context.
const abandonTimeout = 10 * time.Second

// abandon gives up block name's attempt for cause: its put intent, if it was
// recorded, is abandoned at once through the store (RFC 8 §6.3 O4), so its
// object, if any landed, is deleted without waiting for the shard's epoch. A
// commit that landed with its reply lost consumed the intent, so the abandon
// finds none and leaves the block and its refs as they are. It runs past
// ctx's end, since an attempt that ctx's deadline failed is abandoned too,
// bounded by abandonTimeout of its own: an abandon cut there leaves the
// intent for the shard's epoch to supersede, as a crash does.
//
// ponytail: a put the syncer refused at admission never ran, yet its block
// costs an intent and an abandon, a retired record the deleter visits for an
// object that never existed. Skip the intent until the put starts if
// throttled passes are seen to load the store.
func abandon(ctx context.Context, d Deps, p Pass, t *PipelineStats, name entity.BlockName, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abandonTimeout)
	defer cancel()
	t.AttemptsAbandoned++
	if err := d.Store.Abandon(ctx, p.Namespace, []entity.BlockName{name}); err != nil {
		return errors.Join(cause, fmt.Errorf("offload: abandon block %x's put intent: %w", name, err))
	}
	t.IntentsAbandoned++
	return cause
}
