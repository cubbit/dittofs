package engine

import (
	"bytes"
	"context"
	"math"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// offerGuard takes the guards of files for an offload pass, in file-identity
// order, so two passes over the same files in any order never wait on each
// other in a cycle (RFC 8 §6.4). Each is the file's one guard, so it waits
// out a removal holding it and a removal waits it out; unlike a removal's, it
// leaves the file to the group commit, which the pass's capture commits
// through. It answers the release of every guard taken, or ctx's error with
// none held.
func (e *Engine) offerGuard(ctx context.Context, files []entity.FileID) (unlock func(), err error) {
	files = slices.Clone(files)
	slices.SortFunc(files, func(a, b entity.FileID) int { return bytes.Compare(a[:], b[:]) })
	files = slices.Compact(files)
	taken := make([]entity.FileID, 0, len(files))
	unlock = func() {
		for _, f := range taken {
			fe := e.files.lockFor(f)
			fe.unguard()
			e.files.unlock(f, fe)
		}
	}
	for _, f := range files {
		fe := e.files.lockFor(f)
		for fe.guardDone != nil {
			if fe, err = e.awaitGuard(ctx, f, fe); err != nil {
				unlock()
				return nil, err
			}
		}
		fe.guardDone = make(chan struct{})
		e.files.unlock(f, fe)
		taken = append(taken, f)
	}
	return unlock, nil
}

// offerCapture is an offload pass's capture over share b's files: it takes
// their guards, then commits each file's pending existence through the group
// commit, which syncs it first, and answers each file's Through, the version
// that commit covered, in files' order. A write staged after it answers is
// above its file's Through, so the offer leaves it for a later pass. On an
// error it releases the guards.
func (e *Engine) offerCapture(ctx context.Context, b *binding, files []entity.FileID) (throughs []journal.Capture, unlock func(), err error) {
	unlock, err = e.offerGuard(ctx, files)
	if err != nil {
		return nil, nil, err
	}
	throughs = make([]journal.Capture, len(files))
	for i, f := range files {
		through, err := e.stagedThrough(ctx, b, f)
		if err == nil {
			err = e.commitThrough(ctx, b, f, through)
		}
		if err != nil {
			unlock()
			return nil, nil, err
		}
		throughs[i] = journal.Capture{ID: fileID(f), Through: through}
	}
	return throughs, unlock, nil
}

// stagedThrough is the newest version any write of f staged so far can hold: the
// one below the journal's next, read once the writes admitted to f have
// reached the journal and none is admitted, so every later write of f is
// above it. The caller holds f's guard, which keeps every other operation of
// f out.
func (e *Engine) stagedThrough(ctx context.Context, b *binding, f entity.FileID) (journal.Version, error) {
	fe := e.files.lockFor(f)
	defer e.files.unlock(f, fe)
	defer fe.endStaging()
	if err := fe.stageAfterWrites(ctx); err != nil {
		return journal.Version{}, err
	}
	return before(b.j.NextVersion()), nil
}

// before is the version just below v; the zero version for the zero one,
// which no write holds.
func before(v journal.Version) journal.Version {
	switch {
	case v.Counter > 0:
		v.Counter--
	case v.Epoch > 0:
		v.Epoch, v.Counter = v.Epoch-1, math.MaxUint64
	}
	return v
}
