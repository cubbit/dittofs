package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// Commit makes [off, off+n) of file f of share s stable, n 0 the whole file,
// and answers the verifier and the file's loss sequence, both sampled after
// its sync and its waits. It syncs the file in the journal; when a pending
// write in the extent at or below the version the sync covers overwrites
// committed content, it also waits for the group commit to commit that
// write's existence; and when the extent covers committed content, it waits
// for recorded sync marks to cover the marks its sync returned. Under a store
// that commits nothing either wait answers ErrDelay at the caller's deadline,
// never success. While the self-fence holds it answers ErrDelay with
// DelayCommit at once, or a read-only journal's refusal ahead of it.
func (e *Engine) Commit(ctx context.Context, s entity.ShareID, f entity.FileID, off, n int64) (vfserr.Verifier, uint64, error) {
	if off < 0 || n < 0 || n > math.MaxInt64-off {
		return vfserr.Verifier{}, 0, vfserr.ErrInvalid
	}

	b, err := e.enter(s)
	if err != nil {
		return vfserr.Verifier{}, 0, err
	}
	defer b.gate.leave()
	if err := e.fenceGate(b); err != nil {
		return vfserr.Verifier{}, 0, err
	}
	e.stabilityPoints.Add(1)
	// decision: the journal's Sync returns no version, so the version a sync
	// covers is the highest pending in f's entry just before it: every
	// operation at or below it was staged before the sync, and one staged
	// during the sync is the next stability point's. Withdraw this once the
	// journal's Sync returns the version it reached.
	through, runs := e.pendingIn(f, off, n)
	var (
		over    bool // a pending write in the extent overwrites committed content
		readErr error
		read    chan struct{} // closed once the read of what runs overwrite returns
	)
	// decision: the read of what runs overwrite starts beside the sync, so a
	// stable write waits for the longer of the two, not their sum. Begun
	// before the sync, it can miss a commit landing during it: write A
	// appends, write B overwrites it, both pending and in runs; the read sees
	// nothing committed and answers false, then a batch commits A, and B
	// overwrites committed content with no commit waited for. So a false
	// answer holds only when, after the sync, nothing commits f's operations
	// (no batch or removal in flight on f) and no committed operation left
	// any entry since the read began; otherwise the read runs again, as it
	// did before the overlap. A commit that began then has either settled,
	// moving the counter, or is still in flight; one that begins later is
	// the next stability point's window, as it was before. A true answer is
	// kept: overstated, it costs a wait, never durability. The counter is
	// every file's, so steady commits elsewhere make a stable append read
	// twice, the sequential cost.
	gen := e.files.removals.Load()
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if len(runs) > 0 {
		read = make(chan struct{})
		go func() {
			defer close(read)
			over, readErr = e.overwrites(rctx, b, s, f, runs)
		}()
	}
	sctx, end := e.d.Tracer(ctx, "engine.sync")
	marks, err := e.syncMarks(sctx, b, fileID(f))
	end(err)
	if err != nil {
		cancel()
		if read != nil {
			<-read
		}
		return vfserr.Verifier{}, 0, e.journalErr(err)
	}
	if read != nil {
		<-read
		// decision: appends and hole fills are never waited for: a crash
		// before their existence commits leaves them to recovery, which
		// commits them from the journal before the file is served. Only an
		// overwrite of committed content, which recovery cannot tell from
		// the content under it, waits for its commit.
		//
		// ponytail: a stable write's Commit reads the store to learn
		// whether it overwrites committed content: one read, a second when
		// a commit landed during the sync, and one for the marks wait when
		// its pending writes overwrite nothing but the extent may still
		// cover committed content. Keep the committed
		// size and holes in the entry if those reads show in a profile.
		if readErr != nil {
			return vfserr.Verifier{}, 0, readErr
		}
		// committing is asked first: a settle moves the counter before it
		// clears the in-flight mark, so a commit settling between the two
		// checks is seen by one of them.
		if !over && (e.committing(f) || e.files.removals.Load() != gen) {
			if over, err = e.overwrites(ctx, b, s, f, runs); err != nil {
				return vfserr.Verifier{}, 0, err
			}
		}
		if over {
			if err := e.commitThrough(ctx, b, f, through); err != nil {
				return vfserr.Verifier{}, 0, e.waitErr(b, f, err)
			}
		}
	}
	if err := e.marksWait(ctx, b, s, f, off, n, marks, over, false); err != nil {
		return vfserr.Verifier{}, 0, err
	}
	return e.verifier(b), e.LossSeq(s, f), nil
}

// committing reports whether a group commit batch or a removal is
// committing f's operations now: from before its store call until its
// settle has taken them out of f's entry.
func (e *Engine) committing(f entity.FileID) bool {
	fe := e.files.lockOf(f)
	if fe == nil {
		return false
	}
	defer e.files.unlock(f, fe)
	return fe.inBatch || fe.guardDone != nil
}

// CommitExistence commits file f's pending existence now, its size, times and
// charge included, joining the group commit, which calls each committed
// write's Done: what an owner or group change runs first, so an append staged
// before the change charges the old owner. A deadline ends it with ErrDelay
// and the file's cause, never the context's error; a share with no binding
// answers a Delay with DelayFrozen. While the self-fence holds it answers as
// Commit does, at once, rather than wait out its deadline on a store that
// commits nothing; so does a read-only journal when f holds pending
// operations: ErrReadOnly for EROFS, else ErrDelay with DelayJournal.
func (e *Engine) CommitExistence(ctx context.Context, s entity.ShareID, f entity.FileID) error {
	b, err := e.bindingOf(s)
	if err != nil {
		return err
	}
	if err := e.fenceGate(b); err != nil {
		return err
	}
	if err := e.commitNow(ctx, b, f); err != nil {
		return e.waitErr(b, f, err)
	}
	return nil
}

// overwrites reports whether xs, extents of file f of share s, cover
// committed content. A read the caller's deadline ends answers ErrDelay, as
// the waits it guards do, never the context's error.
func (e *Engine) overwrites(ctx context.Context, b *binding, s entity.ShareID, f entity.FileID, xs []entity.Extent) (bool, error) {
	over, err := e.d.Existence.Overwrites(ctx, s, f, xs)
	switch {
	case err == nil:
		return over, nil
	case errors.Is(err, context.DeadlineExceeded):
		return false, e.waitErr(b, f, err)
	}
	return false, e.storeErr(err)
}

// marksWait returns once recorded sync marks cover marks, those f's sync
// returned, or at once when [off, off+n), n 0 the whole file, covers no
// committed content, which over, a pending write in it overwriting committed
// content, already shows it does: the journal's proof of a synced record is in-process,
// and only a recorded mark carries it to disk. A write the lazy commit
// already committed, or whose group commit's marks failed, is covered by
// nothing else. It asks the group commit for marks read after the sync; when
// those still cover none, the record's segment ended meanwhile and its copy
// lies in another, so it syncs f again for the copy's mark.
func (e *Engine) marksWait(ctx context.Context, b *binding, s entity.ShareID, f entity.FileID, off, n int64, marks []entity.SyncMark, over, failFast bool) error {
	g := b.gc
	checked := over
	for {
		g.mu.Lock()
		read, ok := g.marks.reads, covered(marks, g.marks.recorded)
		g.mu.Unlock()
		if ok {
			return nil
		}
		if !checked {
			x := entity.Extent{Offset: off, Length: n}
			if n == 0 {
				x.Length = entity.EndOfFile - off
			}
			over, err := e.overwrites(ctx, b, s, f, []entity.Extent{x})
			if err != nil {
				return err
			}
			if !over {
				return nil
			}
			checked = true
		}
		if err := g.awaitMarks(ctx, read, failFast); err != nil {
			return e.waitErr(b, f, err)
		}
		g.mu.Lock()
		ok = covered(marks, g.marks.recorded)
		g.mu.Unlock()
		if !ok {
			var err error
			if marks, err = e.syncMarks(ctx, b, fileID(f)); err != nil {
				return e.journalErr(err)
			}
		}
	}
}

// covered reports that each returned mark has a recorded one covering it.
func covered(returned, recorded []entity.SyncMark) bool {
	for _, r := range returned {
		if !slices.ContainsFunc(recorded, func(m entity.SyncMark) bool { return m.Covers(r) }) {
			return false
		}
	}
	return true
}

// pendingIn is the highest version pending in f's entry, and the extents of
// its pending writes in [off, off+n), n 0 the whole file, at or below it.
func (e *Engine) pendingIn(f entity.FileID, off, n int64) (journal.Version, []entity.Extent) {
	fe := e.files.lockOf(f)
	if fe == nil {
		return journal.Version{}, nil
	}
	defer e.files.unlock(f, fe)
	if len(fe.ops) == 0 { // alive for an admitted write or a registration only
		return journal.Version{}, nil
	}
	through := fe.ops[len(fe.ops)-1].version
	var runs []entity.Extent
	for _, op := range fe.ops {
		if op.kind != opWrite || op.dropped {
			continue
		}
		x := entity.Extent{Offset: op.extent.Off, Length: op.extent.Len}
		if n > 0 {
			if x = x.Intersect(entity.Extent{Offset: off, Length: n}); x.IsEmpty() {
				continue
			}
		}
		runs = append(runs, x)
	}
	return through, runs
}

// waitErr is the answer for a wait on the group commit that the caller's
// context ended: its deadline is what f's failing commit answers, no space
// for a store refused for a full device, else ErrDelay with DelayConflict
// for a conflict or DelayCommit; a cancel is the context's own error.
//
// ponytail: a store refused for space is answered no space only at the
// wait's deadline, as the wait does not watch the file's failure. End the
// wait at the refusal when a client is seen to time out before its
// deadline's answer.
func (e *Engine) waitErr(b *binding, f entity.FileID, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return e.failAnswer(b, f)
	}
	return err
}

// instanceID is the process instance, drawn at random when the engine is
// built, so an engine built again in the same process answers other
// verifiers.
func instanceID() [16]byte {
	var id [16]byte
	_, _ = rand.Read(id[:]) // crypto/rand.Read never returns an error
	return id
}

// primary is what a binding knows of the node serving its share's shard: the
// node and its epoch. The shard's incarnation, raised each time this node or a
// journal begins serving the shard, is the binding's own, as its attach wrote
// it.
type primary struct {
	node      entity.NodeID
	nodeEpoch uint64
}

// verifier is the write verifier of a file of share b, sampled now.
//
// decision: the verifier is the first 8 bytes of a SHA-256 over the node, the
// node epoch, the process instance, the shard's incarnation and the loss
// generation of the share's journal, in that order, each at a fixed width, so
// no two inputs cancel and no input is left out: it changes exactly when one of
// them does, never with the clock. Revisit if the verifier must be decoded back
// into its inputs.
func (e *Engine) verifier(b *binding) vfserr.Verifier {
	var in [16 + 8 + 16 + 8 + 8]byte
	copy(in[0:16], b.primary.node[:])
	binary.BigEndian.PutUint64(in[16:24], b.primary.nodeEpoch)
	copy(in[24:40], e.instance[:])
	binary.BigEndian.PutUint64(in[40:48], b.incarnation)
	binary.BigEndian.PutUint64(in[48:56], b.j.LossGeneration())
	sum := sha256.Sum256(in[:])
	var v vfserr.Verifier
	copy(v[:], sum[:])
	return v
}
