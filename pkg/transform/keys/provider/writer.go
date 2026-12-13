package provider

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

const (
	// putBackoffMin and putBackoffMax bound the wait between two tries of a
	// keys object's put or read, doubling from the first to the second, RFC
	// 9 §7.5's recheck period.
	putBackoffMin = time.Second
	putBackoffMax = 5 * time.Minute
	// defaultWriteRetries is how many failed bucket steps a write waits out
	// when Deps.WriteRetries is 0: about 25 minutes of backoff.
	defaultWriteRetries = 12
)

var (
	// errAgain ends one pass of a write that another writer overtook: the
	// write starts again from its first step.
	errAgain = errors.New("provider: the key lock moved")
	// errPeek ends the transaction that only reads the key lock.
	errPeek = errors.New("provider: key lock read")
	// errCurrent ends the claim of a write with no change whose bucket
	// already holds the key lock's sequence: there is nothing to put.
	errCurrent = errors.New("provider: the keys object is current")
	// errWriteRetries ends a write or a clear whose bucket kept failing a
	// step through every retry Deps.WriteRetries allows; nothing of a write
	// committed, and a clear's claim and put may have landed.
	errWriteRetries = errors.New("provider: the keys object ran out of retries")
	// errKeysObjectAhead refuses a write whose bucket holds a version under
	// the current export key more than maxAhead above the key lock, unless
	// the write installs an export key of a higher generation.
	errKeysObjectAhead = errors.New("provider: the keys object is further ahead of the key lock than lost commits leave it")
	// ErrKeysObjectNotAhead refuses ClearAheadKeysObject on a namespace whose
	// keys object is not the one a write refuses with errKeysObjectAhead.
	ErrKeysObjectNotAhead = errors.New("provider: the keys object is not further ahead of the key lock than lost commits leave it")
	// ErrNoKeysObject is Deps.KeysObjects' answer for a namespace whose keys
	// object has no place, such as one with no namespace record. A master-key
	// re-wrap writes such a namespace's records alone (recordsOnly), a repair
	// drops it, and every other write fails with it.
	ErrNoKeysObject = errors.New("provider: the namespace's keys object has no place")
)

// maxAhead is how far above the key lock a write takes the sequence of the
// version the bucket holds: one per claim whose commit was lost after its
// put landed.
const maxAhead = 16

// writers holds one lock per namespace, so a provider runs one write of a
// namespace's key records at a time, and a namespace whose bucket refuses
// its puts holds no other namespace's writer. The key lock orders writers of
// different providers.
//
// ponytail: never drops a namespace's lock, about 100 bytes per namespace
// ever written, as the cache never drops its records. Drop it with the
// cache's entry when the cache gains eviction.
type writers struct {
	mu   sync.Mutex
	held map[entity.NamespaceID]chan struct{}
}

// lock takes ns's lock, or returns ctx's error once it ends first.
func (w *writers) lock(ctx context.Context, ns entity.NamespaceID) (unlock func(), err error) {
	// A select with both cases ready picks either, so an ended ctx is
	// checked first; a ctx ending after the check can still take the lock,
	// and the first step under it ends the write at once.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w.mu.Lock()
	ch := w.held[ns]
	if ch == nil {
		ch = make(chan struct{}, 1)
		w.held[ns] = ch
	}
	w.mu.Unlock()

	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// realAfter is Deps.After over the real clock.
func realAfter(d time.Duration) <-chan struct{} {
	ch := make(chan struct{})
	time.AfterFunc(d, func() { close(ch) })
	return ch
}

// write changes ns's key records through its keys object (RFC 5 Appendix
// B.2): every record it writes is in the namespace's keys object, at a
// sequence one above the last the key lock recorded and under the keys MAC of
// its current export key, before it commits, so no record becomes current
// before the bucket holds it. change computes the rows to write from ns's
// committed rows, each replacing the record of its kind and ID; it may run
// more than once, against the rows then committed, and must have no other
// effect. No rows means no change: write then only repairs a bucket behind
// the key lock, and returns at once when the bucket holds the lock's sequence.
//
// Each pass reads the object's sequence, claims the next one in the key
// lock, puts the whole object at it, reads back its own bytes and commits the
// change only while the lock still holds the claim; a pass that finds the
// bucket behind the lock first puts the committed records again, at the next
// sequence. A bucket ahead of the lock by at most maxAhead is a lost commit's
// put, and its sequence is taken as the lock's; one further ahead is refused
// with errKeysObjectAhead, logged at Error, naming the namespace and putting
// nothing. A change installing an export key of a higher generation claims
// above the lock as any writer does, puts its object at sequence 1, its
// generation's first (RFC 5 Appendix B.1), whatever the bucket holds under
// the old key, and records 1 in the lock at its commit, so it writes over a
// version planted ahead. A put or
// read that fails is tried again, waiting from 1 s up to 5 minutes between
// tries, until it succeeds, ctx ends or Deps.WriteRetries tries are spent,
// when the write ends, logged at Error, and frees its lock; a pass another
// writer overtook starts again. A bucket error that cannot clear by itself or
// by an operator, ErrInvalid among them, ends the write at once. A failure
// anywhere before the commit leaves the change uncommitted, and the next writer
// repairs the bucket, with one gap: after a crash between a put and its
// commit, the bucket sits at the lock's own sequence holding rows never
// committed, and a write with no change returns at once, leaving them; the
// next write with a change puts over them.
func (p *Provider) write(ctx context.Context, ns entity.NamespaceID, change func(rows []Row) ([]Row, error)) error {
	return p.run(ctx, ns, change, nil, false)
}

// rewrite is write for a master-key re-wrap, the one write that takes a
// namespace whose keys object has no place, ErrNoKeysObject from
// Deps.KeysObjects, as records only: see recordsOnly.
func (p *Provider) rewrite(ctx context.Context, ns entity.NamespaceID, change func(rows []Row) ([]Row, error)) error {
	return p.run(ctx, ns, change, nil, true)
}

// ClearAheadKeysObject puts ns's committed key records over a keys object a
// write refuses with errKeysObjectAhead: one that authenticates under the
// current export key more than maxAhead above the key lock. It puts them, as
// write repairs a bucket behind the lock, under the current export key at the
// lock's next sequence, which it claims, so the next write goes on from there.
// It logs the clear at Warn. Any other state is refused with
// ErrKeysObjectNotAhead, putting nothing: no export key, an object that does
// not authenticate under the current key, one at or behind the lock or within
// maxAhead of it, which a write takes as it is. A destroyed current export key
// is ErrMaterialDestroyed instead. A bucket that keeps failing holds the
// namespace's writer lock through the write's retries, as write's does. A
// clear that landed but whose read-back failed, and whose claim another
// writer then moved, answers ErrKeysObjectNotAhead: true of the new state.
// So does a second clear after one whose put failed after its claim: the
// claim moved the lock one up and left the object, so an object maxAhead+1
// ahead is now within maxAhead, which the next write adopts and goes on from.
//
// decision: reachable only from Go until the provider is wired into the node,
// where the management API is to reach it. It keeps the export key the
// planted version was made under, so whoever holds that key can plant again;
// rotating the export key is the recovery that also revokes it. Withdraw the
// keep once a management-API clear is wired: that clear should rotate the
// export key too, or refuse while the key that made the planted version is
// still current.
func (p *Provider) ClearAheadKeysObject(ctx context.Context, ns entity.NamespaceID) error {
	if err := p.refuseClosed(); err != nil {
		return err
	}
	return p.run(ctx, ns, func([]Row) ([]Row, error) { return nil, nil }, &clearing{}, false)
}

// clearing is one ClearAheadKeysObject call's put: the claim it made and the
// bytes it put, so a pass started again after its read-back failed knows the
// clear already landed.
type clearing struct {
	claim, objSeq, lockSeq uint64 // its claim, the object it cleared and the lock it found
	body                   []byte
}

// run is write, or ClearAheadKeysObject when clr is set and change has no rows.
func (p *Provider) run(ctx context.Context, ns entity.NamespaceID, change func(rows []Row) ([]Row, error), clr *clearing, recordsOK bool) error {
	op := "write the keys"
	if clr != nil {
		op = "clear the keys object"
	}
	// A closed provider starts no write, nor one that waited out Close for
	// the namespace's writer lock.
	if err := p.refuseClosed(); err != nil {
		return fmt.Errorf("provider: %s of namespace %s: %w", op, ns, err)
	}
	unlock, err := p.writers.lock(ctx, ns)
	if err != nil {
		return fmt.Errorf("provider: %s of namespace %s: %w", op, ns, err)
	}
	defer unlock()
	if err := p.refuseClosed(); err != nil {
		return fmt.Errorf("provider: %s of namespace %s: %w", op, ns, err)
	}

	store, err := p.objects(ctx, ns)
	switch {
	case errors.Is(err, ErrNoKeysObject) && recordsOK:
		return p.recordsOnly(ctx, ns, change)
	case err != nil:
		return fmt.Errorf("provider: %s of namespace %s: the remote store: %w", op, ns, err)
	case store == nil:
		return fmt.Errorf("provider: %s of namespace %s: Deps.KeysObjects answered no store and no error, a wiring error: %w", op, ns, keys.ErrMaterialUnavailable)
	}

	wait := &backoff{d: putBackoffMin, clear: clr != nil}
	held := make(map[heldKey][]byte) // export keys unwrapped, by row ID and record
	defer func() {
		for _, k := range held {
			clear(k)
		}
	}()
	for {
		if err := p.pass(ctx, ns, store, change, clr, held, wait); !errors.Is(err, errAgain) {
			return err
		}
	}
}

// recordsOnly is a master-key re-wrap of a namespace whose keys object has no
// place: change's rows commit to the key records alone, the key lock's
// sequence left as it is, and no bucket is read or written, so the records
// leave a retired master key with no copy put anywhere. Only a re-wrap takes
// this path, which keeps every record's ID and kind, so no export key of a new
// generation is written here and the kept sequence never meets one; why a
// caller answers ErrNoKeysObject is its own decision.
func (p *Provider) recordsOnly(ctx context.Context, ns entity.NamespaceID, change func([]Row) ([]Row, error)) error {
	for {
		rows, err := p.loadRecords(ctx, ns)
		if err != nil {
			return err
		}
		out, err := change(rows)
		if err != nil {
			return err
		}
		if _, err := apply(ns, rows, out); err != nil {
			return err
		}
		if len(out) == 0 {
			return nil
		}
		err = p.commit(ctx, ns, func(seq uint64, now []Row) (uint64, []Row, error) {
			if !sameRows(now, rows) {
				return 0, nil, errAgain
			}
			return seq, out, nil
		})
		if !errors.Is(err, errAgain) {
			if err != nil {
				return fmt.Errorf("provider: write the keys of namespace %s: %w", ns, err)
			}
			return nil
		}
	}
}

// heldKey names an export key write has unwrapped: its row's ID and record.
type heldKey struct{ id, record string }

// pass is one pass of write: nil once change has committed or had nothing to
// write, errAgain when write is to start again: a writer overtook it, or the
// bucket failed and was waited out. held keeps the export keys write has
// unwrapped, so a pass restarted unwraps none again; wait is the delay before
// the bucket's next try. clr makes the pass ClearAheadKeysObject's.
func (p *Provider) pass(ctx context.Context, ns entity.NamespaceID, store ControlStore, change func([]Row) ([]Row, error), clr *clearing, held map[heldKey][]byte, wait *backoff) error {
	// A pass started again after Close loads and unwraps nothing.
	if err := p.refuseClosed(); err != nil {
		return fmt.Errorf("provider: write the keys of namespace %s: %w", ns, err)
	}
	clearAhead := clr != nil
	// A clear whose put landed but whose read-back failed starts again here:
	// while the lock still holds its claim and the bucket its bytes, the
	// clear succeeded, and is not refused as a bucket no longer ahead. A
	// claim of 0 means no put has returned success yet, though a claim may have
	// committed: the claim refuses a lock at MaxUint64, so no claim wraps to 0.
	if clearAhead && clr.claim != 0 {
		done, err := p.clearLanded(ctx, ns, store, clr, wait)
		if err != nil {
			return err
		}
		if done {
			p.logCleared(ctx, ns, clr)
			return nil
		}
	}
	rows, err := p.loadRecords(ctx, ns)
	if err != nil {
		return err
	}
	out, err := change(rows)
	if err != nil {
		return err
	}
	merged, err := apply(ns, rows, out)
	if err != nil {
		return err
	}

	// The object in the bucket is authenticated under the committed export
	// key, and the change's object written under the export key current once
	// it commits. A namespace with no export key yet has no object to read.
	cur, err := currentExport(ns, rows)
	if err != nil && !errors.Is(err, keys.ErrUnknownMaterial) {
		return err
	}
	hasCur := err == nil
	if clearAhead && !hasCur {
		return fmt.Errorf("%w: namespace %s has no export key", ErrKeysObjectNotAhead, ns)
	}
	if len(out) == 0 && !hasCur {
		return nil // no change, and no object to repair
	}
	next, err := currentExport(ns, merged)
	if err != nil {
		return err
	}
	exportKey := func(row Row) ([]byte, error) {
		h := heldKey{row.ID, string(row.Record)}
		if k := held[h]; k != nil {
			return k, nil
		}
		k, err := p.exportKey(ctx, ns, row)
		if err == nil {
			held[h] = k
		}
		return k, err
	}
	nextKey, err := exportKey(next)
	if err != nil {
		return err
	}
	// A change installing an export key of a higher generation starts that
	// generation: its object's first version is sequence 1 (RFC 5 Appendix
	// B.1), whatever the bucket holds under the old key, so a rotation writes
	// over a version ahead. The key lock still takes the next claim above it,
	// so every writer's claim is its own, and records 1 only at the commit.
	newGen := hasCur && laterGeneration(next.ID, cur.ID)

	var f uint64 // the sequence of the object the bucket holds
	var curKey []byte
	if hasCur {
		if curKey, err = exportKey(cur); err != nil {
			return err
		}
		if f, err = p.readSeq(ctx, ns, store, rows, cur, curKey); err != nil {
			if !retried(err) {
				return err
			}
			return p.again(ctx, ns, wait, err)
		}
	}

	// Each round claims the next sequence and puts at it; a round that
	// repaired a bucket behind the lock leaves the bucket at its claim and
	// goes on to the change's own round.
	for {
		// A round refuses before its claim once Close has run, so it puts no
		// object the records will not commit.
		if err := p.refuseClosed(); err != nil {
			return fmt.Errorf("provider: write the keys of namespace %s: %w", ns, err)
		}
		var claim, lockSeq, objSeq uint64
		var repair, adopted bool
		var body []byte
		err = p.records.Update(ctx, ns, func(seq uint64, now []Row) (uint64, []Row, error) {
			if !sameRows(now, rows) {
				return 0, nil, errAgain
			}
			r := seq
			lockSeq, adopted = seq, false
			switch {
			case clearAhead:
				if f <= r || f-r <= maxAhead {
					return 0, nil, fmt.Errorf("%w: namespace %s, object at %d, key lock at %d", ErrKeysObjectNotAhead, ns, f, r)
				}
				// The lock stays: the repair below claims the sequence above it.
			case newGen:
				// The old generation's sequence bounds nothing in the new.
			case f > r && f-r <= maxAhead:
				// decision: a bucket ahead of the key lock is a claim whose
				// commit was lost after its put landed, the one way it gets
				// ahead while only this installation writes the object, so
				// its sequence is taken as the lock's. Each lost commit
				// moves the bucket one ahead, so only a bucket at most
				// maxAhead ahead is taken; one further ahead came by another
				// way and is refused, or a single version near the last
				// sequence would end every key write of the namespace. A
				// namespace whose writers crash more than maxAhead times
				// between a put and its commit is refused for good too,
				// until a rotation of its export key starts a new generation
				// or ClearAheadKeysObject clears the object.
				// Refuse here too once a recovery import or a move can put
				// another installation's versions in the bucket.
				r, adopted = f, true
			case f > r:
				return 0, nil, fmt.Errorf("%w: namespace %s, object at %d, key lock at %d", errKeysObjectAhead, ns, f, r)
			}
			// A namespace with no export key committed has no version to
			// repair, and a new generation's object supersedes any: the
			// change's object, written whole, goes over whatever is there.
			repair = (f < r || clearAhead) && hasCur && !newGen
			if !repair && len(out) == 0 {
				return 0, nil, errCurrent
			}
			// An object adopted at the last sequence lands here too, and
			// wedges the namespace's key writes as the lock at it does; so
			// does a lock there, which 2^64 claims would take to reach.
			if r == math.MaxUint64 {
				return 0, nil, fmt.Errorf("provider: the keys object of namespace %s is at the last sequence, %d", ns, r)
			}
			claim = r + 1
			objSeq = claim
			if newGen {
				objSeq = 1
			}
			// Encoded here, so an object past its bound is refused before the
			// claim commits, changing nothing.
			o := keysObject{ns: ns, seq: objSeq, exportKeyID: []byte(next.ID), rows: merged}
			key := nextKey
			if repair {
				o.exportKeyID, o.rows, key = []byte(cur.ID), rows, curKey
			}
			var err error
			body, err = encodeKeysObject(o, key)
			return claim, nil, err
		})
		if errors.Is(err, errCurrent) {
			return nil
		}
		if errors.Is(err, errKeysObjectAhead) {
			// Every key write of ns fails here until a rotation to a higher
			// export-key generation writes over the object, or
			// ClearAheadKeysObject clears it, so the operator is told why.
			p.log.ErrorContext(ctx, "keys object is further ahead of the key lock than lost commits leave it; key writes are refused until the export key rotates or the keys object is cleared", "namespace", ns.String(), "object_seq", f, "lock_seq", lockSeq)
		}
		if err != nil {
			if !errors.Is(err, errAgain) {
				err = fmt.Errorf("provider: claim the keys object of namespace %s: %w", ns, err)
			}
			return err
		}
		// Logged once the claim commits: Update's fn may run more than once.
		if adopted {
			p.log.WarnContext(ctx, "keys object is ahead of the key lock; its sequence is adopted", "namespace", ns.String(), "object_seq", f, "lock_seq", lockSeq)
		}
		if newGen && f > lockSeq {
			p.log.WarnContext(ctx, "keys object under the old export key is ahead of the key lock; the new generation writes over it", "namespace", ns.String(), "object_seq", f, "lock_seq", lockSeq)
		}
		for {
			err := store.PutControl(ctx, remote.RoleKeys, body)
			if err == nil {
				break
			}
			err = fmt.Errorf("provider: put the keys object of namespace %s: %w", ns, err)
			if !retried(err) {
				if clearAhead {
					// The claim committed: the lock is one up, so the object
					// is one nearer the lock. A put that failed transiently
					// or was cancelled may still have landed.
					p.log.WarnContext(ctx, "keys object clear failed its put after its claim; the key lock moved up one and the object may be unchanged", "namespace", ns.String(), "object_seq", f, "lock_seq", lockSeq, "claim", claim, "err", err)
				}
				return err
			}
			if err := p.wait(ctx, ns, wait, err); err != nil {
				return err
			}
			// A put retried after another writer moved the lock would roll
			// the bucket back; one that lands between this check and its
			// put still can, and the next writer repairs it.
			if err := p.stillClaimed(ctx, ns, claim, rows, wait); err != nil {
				return err
			}
		}
		// The backoff is not reset here: a read-back that keeps failing
		// grows it as a put that keeps failing does. The waits it inherits,
		// already doubled, hold the namespace's writer lock the longer.
		if clearAhead {
			clr.claim, clr.body, clr.objSeq, clr.lockSeq = claim, body, f, lockSeq
		}
		if p.afterPut != nil {
			p.afterPut()
		}

		// Only the put's own bytes show it landed: another writer holding the
		// same claim, after a claim's commit was lost, puts the same sequence.
		got, _, err := store.GetControl(ctx, remote.RoleKeys)
		if err != nil {
			err = fmt.Errorf("provider: read back the keys object of namespace %s: %w", ns, err)
			if !retried(err) && !errors.Is(err, remote.ErrNotFound) {
				return err
			}
		}
		if err != nil || !bytes.Equal(got, body) {
			if lerr := p.stillClaimed(ctx, ns, claim, rows, wait); lerr != nil {
				return lerr
			}
			if err == nil {
				err = fmt.Errorf("provider: the keys object of namespace %s reads back other bytes than its put at sequence %d", ns, objSeq)
			}
			return p.again(ctx, ns, wait, err)
		}
		if clearAhead {
			p.logCleared(ctx, ns, clr)
			return nil
		}
		if repair {
			f = claim
			continue
		}
		if p.beforeCommit != nil {
			p.beforeCommit()
		}

		// A new generation's lock goes to its object's sequence, 1, only
		// here, once the claim above every other writer's has held to the end.
		err = p.commit(ctx, ns, func(seq uint64, now []Row) (uint64, []Row, error) {
			if seq != claim || !sameRows(now, rows) {
				return 0, nil, errAgain
			}
			return objSeq, out, nil
		})
		if err != nil && !errors.Is(err, errAgain) {
			return fmt.Errorf("provider: write the keys of namespace %s: %w", ns, err)
		}
		return err
	}
}

// clearLanded reports whether clr's put, a clear's, still stands: ns's key
// lock holds its claim and the bucket its bytes. Byte equality covers
// stillClaimed's rows check too: the bytes pin the sequence, the records and
// the keys MAC together. A failed read of the lock, or a retryable failure of
// the bucket, is waited out and answers errAgain, as stillClaimed does, so a
// clear whose put landed is not given up on one failed read.
func (p *Provider) clearLanded(ctx context.Context, ns entity.NamespaceID, store ControlStore, clr *clearing, wait *backoff) (bool, error) {
	seq, err := p.recordedSeq(ctx, ns)
	if err != nil {
		return false, p.again(ctx, ns, wait, fmt.Errorf("provider: read the key lock of namespace %s: %w", ns, err))
	}
	if seq != clr.claim {
		return false, nil
	}
	got, _, err := store.GetControl(ctx, remote.RoleKeys)
	if err != nil {
		err = fmt.Errorf("provider: read back the keys object of namespace %s: %w", ns, err)
		if !retried(err) && !errors.Is(err, remote.ErrNotFound) {
			return false, err
		}
		return false, p.again(ctx, ns, wait, err)
	}
	return bytes.Equal(got, clr.body), nil
}

// logCleared logs clr, a clear that landed, at Warn. The export key the
// cleared object was made under stays current until a rotation.
func (p *Provider) logCleared(ctx context.Context, ns entity.NamespaceID, clr *clearing) {
	p.log.WarnContext(ctx, "keys object further ahead of the key lock than lost commits leave it is cleared; the committed key records are put at the lock's next sequence; the export key it was made under stays current until a rotation", "namespace", ns.String(), "object_seq", clr.objSeq, "lock_seq", clr.lockSeq, "claim", clr.claim)
}

// stillClaimed is nil while ns's key lock holds claim and its records are
// still rows, those the claim was made over, and errAgain once another writer
// has moved either, or once a failed read was waited out as wait does, so a
// claim already committed is not given up on one failed read. The rows are
// checked too since a rotation's commit sets the lock back to 1, so the lock
// can climb back to a stale claim after a newer generation committed.
func (p *Provider) stillClaimed(ctx context.Context, ns entity.NamespaceID, claim uint64, rows []Row, wait *backoff) error {
	var held bool
	err := p.records.Update(ctx, ns, func(seq uint64, now []Row) (uint64, []Row, error) {
		held = seq == claim && sameRows(now, rows)
		return 0, nil, errPeek
	})
	if err != nil && !errors.Is(err, errPeek) {
		return p.again(ctx, ns, wait, fmt.Errorf("provider: read the key lock of namespace %s: %w", ns, err))
	}
	if !held {
		return errAgain
	}
	return nil
}

// readSeq is the sequence of ns's keys object in store, authenticated under
// exportKey, the key of the export-key row by, one of rows: 0 when there is
// none, and 0 too, logged, when it does not decode or its keys MAC does not
// verify, so a version that cannot be authenticated is written over and no
// sequence a writer cannot authenticate is adopted. An object naming another
// export-key row of rows, a put under an export key since replaced, is logged
// at Warn; any other at Error. The level trusts the export-key ID the object
// names, which its failed MAC leaves unchecked, so a corrupt or forged version
// naming another held row is logged at Warn too; either way it is written over.
//
// decision: a version that fails authentication is written over rather than
// refused, so a corrupt or planted object the store serves cannot wedge the
// namespace's key writes, and its sequence is never adopted, so it cannot
// steer one either. An object the store refuses to serve is not covered: one
// past the store's control-object bound fails GetControl as ErrInvalid, which
// is not retried, so every key write of the namespace fails until an operator
// removes it.
// The cost is that tampering is only logged. Refuse instead if the bucket can
// ever hold a version this installation must keep, as an import would.
func (p *Provider) readSeq(ctx context.Context, ns entity.NamespaceID, store ControlStore, rows []Row, by Row, exportKey []byte) (uint64, error) {
	b, _, err := store.GetControl(ctx, remote.RoleKeys)
	if errors.Is(err, remote.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("provider: read the keys object of namespace %s: %w", ns, err)
	}
	o, err := decodeKeysObject(b, ns, []byte(by.ID), exportKey)
	if err != nil {
		level := slog.LevelError
		attrs := []any{"namespace", ns.String(), "err", err}
		if po, _, perr := parseKeysObject(b, ns); perr == nil {
			// What the object claims, unauthenticated, for whoever investigates.
			// The ID is unauthenticated and of any length, so its hex is cut.
			id := po.exportKeyID[:min(len(po.exportKeyID), maxLoggedKeyID)]
			attrs = append(attrs, "claimed_seq", po.seq, "claimed_export_key", fmt.Sprintf("%x", id), "claimed_export_key_len", len(po.exportKeyID))
			if string(po.exportKeyID) != by.ID && slices.ContainsFunc(rows, func(r Row) bool {
				return r.Kind == kindExportKey && r.ID == string(po.exportKeyID)
			}) {
				level = slog.LevelWarn
			}
		}
		p.log.Log(ctx, level, "keys object cannot be authenticated under the current export key; it is written again", attrs...)
		return 0, nil
	}
	return o.seq, nil
}

// maxLoggedKeyID caps the bytes of an unauthenticated export-key ID a log
// line carries.
const maxLoggedKeyID = 64

// recordedSeq is the sequence ns's key lock records.
func (p *Provider) recordedSeq(ctx context.Context, ns entity.NamespaceID) (uint64, error) {
	var seq uint64
	err := p.records.Update(ctx, ns, func(s uint64, _ []Row) (uint64, []Row, error) {
		seq = s
		return 0, nil, errPeek
	})
	if errors.Is(err, errPeek) {
		return seq, nil
	}
	return 0, err
}

// exportKey unwraps the export key of row, one of ns's rows; the caller
// clears it.
func (p *Provider) exportKey(ctx context.Context, ns entity.NamespaceID, row Row) ([]byte, error) {
	// An export key is always wrapped, so open never asks for the set that
	// decides a clear record.
	key, _, err := p.open(ctx, ns, nil, row)
	if err != nil {
		// A caller that gave up says nothing of the key, and a material
		// error already names its class.
		if ctx.Err() == nil && !errors.Is(err, keys.ErrMaterialUnavailable) && !errors.Is(err, keys.ErrMaterialDestroyed) {
			err = fmt.Errorf("%w: %w", keys.ErrMaterialUnavailable, err)
		}
		return nil, fmt.Errorf("provider: export key %x of namespace %s: %w", row.ID, ns, err)
	}
	return key, nil
}

// laterGeneration reports whether export-key ID next names a higher
// generation than cur: an ID begins with its generation, 8 bytes big-endian.
// An ID too short to hold one starts nothing.
func laterGeneration(next, cur string) bool {
	if len(next) < 8 || len(cur) < 8 {
		return false
	}
	return binary.BigEndian.Uint64([]byte(next[:8])) > binary.BigEndian.Uint64([]byte(cur[:8]))
}

// currentExport is the current export-key row of rows, the records of ns:
// ErrUnknownMaterial when there is none, ErrMaterialDestroyed when the last
// one is destroyed, so no version under it could be authenticated, and
// ErrMaterialUnavailable for a record in an unnamed state or two current.
func currentExport(ns entity.NamespaceID, rows []Row) (Row, error) {
	e, err := currentOf(ns, newSet(rows, nil), kindExportKey)
	if err != nil {
		return Row{}, err
	}
	return e.row, nil
}

// apply is rows with each of out written over the row of its kind and ID, or
// added. A destroyed record is never rewritten but as destroyed: it stays
// lost (RFC 5 Appendix B.2). A row of out in a state no read serves for its
// kind is refused.
func apply(ns entity.NamespaceID, rows, out []Row) ([]Row, error) {
	merged := slices.Clone(rows)
	for _, o := range out {
		// A row no read serves would wedge its kind's calls once committed.
		if !servable(o.Kind, o.State) {
			return nil, fmt.Errorf("provider: a change writes %s %x of namespace %s in state %q, which no read serves: %w", o.Kind, o.ID, ns, o.State, keys.ErrMaterialUnavailable)
		}
		i := slices.IndexFunc(merged, func(r Row) bool { return r.Kind == o.Kind && r.ID == o.ID })
		if i < 0 {
			merged = append(merged, o)
			continue
		}
		if merged[i].State == stateDestroyed && o.State != stateDestroyed {
			return nil, fmt.Errorf("provider: %s %x of namespace %s is destroyed: %w", o.Kind, o.ID, ns, keys.ErrMaterialDestroyed)
		}
		merged[i] = o
	}
	return merged, nil
}

// sameRows reports whether a and b hold the same records, in any order.
func sameRows(a, b []Row) bool {
	a, b = slices.SortedFunc(slices.Values(a), compareRows), slices.SortedFunc(slices.Values(b), compareRows)
	return slices.EqualFunc(a, b, func(x, y Row) bool {
		return x.Kind == y.Kind && x.ID == y.ID && x.State == y.State && bytes.Equal(x.Record, y.Record)
	})
}

// retried reports whether a bucket error can clear by itself or by an
// operator, a transient fault, a throttle, a denial or a corruption in
// transit (RFC 4 §4.8), so the writer waits and tries again. Any other, an
// invalid request or a local failure, ends the write.
func retried(err error) bool {
	return errors.Is(err, remote.ErrTransient) || errors.Is(err, remote.ErrDenied) ||
		errors.Is(err, remote.ErrCorrupt) && !errors.Is(err, remote.ErrMalformed)
}

// backoff is one write's wait before its bucket's next try, how many tries
// it has waited out, and whether the write is a clear, for its messages.
type backoff struct {
	d     time.Duration
	tries int
	clear bool
}

// again waits out b, as wait does, and returns errAgain, so the write starts
// again, or the error wait returns.
func (p *Provider) again(ctx context.Context, ns entity.NamespaceID, b *backoff, cause error) error {
	if err := p.wait(ctx, ns, b, cause); err != nil {
		return err
	}
	return errAgain
}

// wait waits out b.d on p's clock after ns's bucket failed with cause, then
// doubles it up to putBackoffMax. It returns an error naming cause once ctx
// ends first, and errWriteRetries, logged at Error, once the write or clear
// has waited out p.writeRetries tries: it then ends and releases the
// namespace's writer lock rather than hold it for as long as ctx lasts. A
// clear's messages say its claim and put may have landed.
func (p *Provider) wait(ctx context.Context, ns entity.NamespaceID, b *backoff, cause error) error {
	op, gaveUp := "write", "keys object write gave up after its retries; the namespace's key records are unchanged"
	if b.clear {
		// A clear's claim may have moved the key lock and its put landed.
		op, gaveUp = "clear", "keys object clear gave up after its retries; its claim and put may have landed"
	}
	if b.tries >= p.writeRetries {
		p.log.ErrorContext(ctx, gaveUp, "namespace", ns.String(), "tries", b.tries, "err", cause)
		return fmt.Errorf("provider: %s the keys object of namespace %s: %w after %d tries: %w", op, ns, errWriteRetries, b.tries, cause)
	}
	p.log.WarnContext(ctx, "keys object "+op+" failed a step; trying again", "namespace", ns.String(), "after", b.d, "err", cause)
	select {
	case <-p.after(b.d):
	case <-ctx.Done():
		return fmt.Errorf("provider: %s the keys object of namespace %s: %w, after %w", op, ns, ctx.Err(), cause)
	}
	b.tries++
	b.d = min(b.d*2, putBackoffMax)
	return nil
}
