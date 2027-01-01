package engine

import (
	"bytes"
	"context"
	"math"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// offerGuard takes the guards of files, which are sorted and distinct, for an
// offload pass, in that order, so two passes over the same files never wait
// on each other in a cycle (RFC 8 §6.4). Each is the file's one guard, so it
// waits out a removal holding it and a removal waits it out; unlike a
// removal's, it leaves the file to the group commit, which the pass's capture
// commits through. It answers the release of every guard taken, or awaitGuard's
// error with none held, a wait ending with ctx or once a share of in is
// unbound. The release lets go only of a guard still the one it took, so a
// guard a share's drop released, and someone took again since, is left to its
// new holder.
func (e *Engine) offerGuard(
	ctx context.Context,
	files []entity.FileID,
	in ...*binding,
) (unlock func(), err error) {
	taken := make([]chan struct{}, 0, len(files))
	unlock = func() {
		for i, ch := range taken {
			if fe := e.files.lockOf(files[i]); fe != nil {
				if fe.guardDone == ch {
					fe.unguard()
				}
				e.files.unlock(files[i], fe)
			}
		}
	}
	for _, f := range files {
		fe := e.files.lockFor(f)
		for fe.guardDone != nil {
			if fe, err = e.awaitGuard(ctx, f, fe, in...); err != nil {
				unlock()
				return nil, err
			}
		}
		fe.guardDone = make(chan struct{})
		taken = append(taken, fe.guardDone)
		e.files.unlock(f, fe)
	}
	return unlock, nil
}

// offerCapture is an offload pass's capture over share b's files: it takes
// their guards, then commits each file's pending existence through the group
// commit, which syncs it first, and answers each file's Through, the version
// that commit covered, once per file, in file-identity order, leaving out a
// file a start held out of service. A write staged after it answers is above
// its file's Through, so the offer leaves it for a later pass. On an error it
// releases the guards. Every file is share b's: it does not check.
//
// decision: only tests reach it until the binding's offload source hands it
// to offload.Run; nothing else holds its signature until then.
//
// decision: it waits on a busy guard while holding the guards it took, and
// retries a failing existence commit, both until ctx ends, so the caller's
// deadline bounds how long a removal of the pass's files waits; an unbind of
// the share ends the wait for a guard before that. A fence that starts once it
// has taken its guards is waited out the same way: its commit retries until ctx
// ends. The pipeline's capture sets that deadline, its metadata deadline. Take
// each guard without waiting, and answer a busy file Retry, if removals are
// seen to queue behind passes.
//
// decision: the share's gate covers the capture only. The offer that follows
// runs on the share's handle, whose Close waits out every call in flight, so
// a share's drop waits for the offer's callback. Hold the gate until the pass
// ends instead, if the callback comes to put under it.
func (e *Engine) offerCapture(ctx context.Context, b *binding, files []entity.FileID) (throughs []journal.Capture, unlock func(), err error) {
	// The capture is the share's work, as a commit is: an unbind waits for
	// the capture and a share being removed refuses it. A self-fenced node commits
	// nothing, so it refuses before it takes a guard.
	if !b.gate.enter() {
		return nil, nil, errRemoved
	}
	defer b.gate.leave()
	if err := e.fenceGate(b); err != nil {
		return nil, nil, err
	}
	files = identityOrder(files)

	unlock, err = e.offerGuard(ctx, files, b)
	if err != nil {
		return nil, nil, err
	}
	throughs = make([]journal.Capture, 0, len(files))
	for _, f := range files {
		// A file a start held out of service never commits, and its unread
		// record may be a removal's marker the offer cannot see: it is left
		// out of the offer, so the pass answers it Retry.
		if e.unapplied.has(unappliedKey{share: b.share.ID, file: f}) {
			continue
		}
		through, err := e.stagedThrough(ctx, b, f)
		if err == nil {
			err = e.commitThrough(ctx, b, f, through)
		}
		if err != nil {
			unlock()
			return nil, nil, err
		}
		throughs = append(throughs, journal.Capture{ID: fileID(f), Through: through})
	}
	return throughs, unlock, nil
}

// identityOrder is files sorted by identity, each once.
func identityOrder(files []entity.FileID) []entity.FileID {
	files = slices.Clone(files)
	slices.SortFunc(files, func(a, b entity.FileID) int { return bytes.Compare(a[:], b[:]) })
	return slices.Compact(files)
}

// stagedThrough is the newest version any write of f staged so far can hold:
// the one below the journal's next, read once the writes admitted to f have
// reached the journal and none is admitted, so every later write of f is
// above it: f's lock keeps a new write from being admitted until it returns.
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
