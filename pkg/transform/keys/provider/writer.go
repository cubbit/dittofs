package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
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
)

var (
	// errAgain ends one pass of a write that another writer overtook: the
	// write starts again from its first step.
	errAgain = errors.New("provider: the key lock moved")
	// errPeek ends the transaction that only reads the key lock.
	errPeek = errors.New("provider: key lock read")
)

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
// effect; no rows means nothing to write, and write returns at once.
//
// Each pass reads the object's sequence, claims the next one in the key
// lock, puts the whole object at it, reads it back and commits the change
// only while the lock still holds the claim; a pass that finds the bucket
// behind the lock first puts the committed records again, at the next
// sequence. A put or read that fails is tried again, waiting from 1 s up to
// 5 minutes between tries, until it succeeds or ctx ends, and a pass another
// writer overtook starts again. A failure anywhere before the commit leaves
// the change uncommitted, and the next writer repairs the bucket.
func (p *Provider) write(ctx context.Context, ns entity.NamespaceID, change func(rows []Row) ([]Row, error)) error {
	unlock, err := p.writers.lock(ctx, ns)
	if err != nil {
		return fmt.Errorf("provider: write the keys of namespace %s: %w", ns, err)
	}
	defer unlock()

	store, err := p.objects(ctx, ns)
	if err != nil {
		return fmt.Errorf("provider: the remote store of namespace %s: %w", ns, err)
	}

	b := backoff{d: putBackoffMin}
	for {
		done, err := p.pass(ctx, ns, store, change, &b)
		switch {
		case errors.Is(err, errAgain):
		case err != nil:
			return err
		case done:
			return nil
		}
	}
}

// pass is one pass of write: it reports done once change has committed or
// had nothing to write, and errAgain when a writer overtook it or the bucket
// failed and was waited out, so write starts again. A pass that repairs a
// bucket behind the lock reports neither, and write runs another.
func (p *Provider) pass(ctx context.Context, ns entity.NamespaceID, store ControlStore, change func([]Row) ([]Row, error), b *backoff) (bool, error) {
	rows, err := p.records.Load(ctx, ns)
	if err != nil {
		return false, fmt.Errorf("provider: load the key records of namespace %s: %w", ns, err)
	}
	out, err := change(rows)
	if err != nil || len(out) == 0 {
		return true, err
	}
	merged, err := apply(ns, rows, out)
	if err != nil {
		return false, err
	}

	// The object read back is authenticated under the committed export key,
	// and the next one written under the export key current once the change
	// commits. A namespace with no export key yet has no object to read.
	cur, err := currentExport(ns, rows)
	if err != nil && !errors.Is(err, keys.ErrUnknownMaterial) {
		return false, err
	}
	hasCur := err == nil
	next, err := currentExport(ns, merged)
	if err != nil {
		return false, err
	}
	nextKey, err := p.exportKey(ctx, ns, next)
	if err != nil {
		return false, err
	}
	defer clear(nextKey)

	var f uint64 // the sequence of the object the bucket holds
	var curKey []byte
	if hasCur {
		if curKey, err = p.exportKey(ctx, ns, cur); err != nil {
			return false, err
		}
		defer clear(curKey)
		if f, err = p.readSeq(ctx, ns, store, cur, curKey); err != nil {
			return false, b.again(ctx, p, ns, err)
		}
	}

	var claim uint64
	var body []byte
	var repair bool
	err = p.records.Update(ctx, ns, func(seq uint64, now []Row) (uint64, []Row, error) {
		if !sameRows(now, rows) {
			return 0, nil, errAgain
		}
		r := seq
		if f > r {
			// decision: a bucket ahead of the key lock is a claim whose
			// commit was lost after its put landed, the one way it gets
			// ahead while only this installation writes the object, so its
			// sequence is taken as the lock's. Refuse here instead once a
			// recovery import or a move can put another installation's
			// versions in the bucket.
			r = f
		}
		// A namespace with no export key committed has no version to repair:
		// the change's object, written whole, supersedes whatever is there.
		repair = f < r && hasCur
		if r == math.MaxUint64 {
			return 0, nil, fmt.Errorf("provider: the keys object of namespace %s is at the last sequence, %d", ns, r)
		}
		claim = r + 1
		o := keysObject{ns: ns, seq: claim, exportKeyID: []byte(next.ID), rows: merged}
		key := nextKey
		if repair {
			o.exportKeyID, o.rows, key = []byte(cur.ID), rows, curKey
		}
		var err error
		body, err = encodeKeysObject(o, key)
		return claim, nil, err
	})
	if err != nil {
		if !errors.Is(err, errAgain) {
			err = fmt.Errorf("provider: claim the keys object of namespace %s: %w", ns, err)
		}
		return false, err
	}

	for {
		err := store.PutControl(ctx, remote.RoleKeys, body)
		if err == nil {
			break
		}
		if err := b.wait(ctx, p, ns, err); err != nil {
			return false, err
		}
		// A put retried over a newer writer's would roll the bucket back.
		if seq, err := p.recordedSeq(ctx, ns); err != nil || seq != claim {
			if err != nil {
				return false, fmt.Errorf("provider: read the key lock of namespace %s: %w", ns, err)
			}
			return false, errAgain
		}
	}
	if p.afterPut != nil {
		p.afterPut()
	}

	readBy, readKey := next, nextKey
	if repair {
		readBy, readKey = cur, curKey
	}
	got, err := p.readSeq(ctx, ns, store, readBy, readKey)
	switch {
	case err != nil:
		return false, b.again(ctx, p, ns, err)
	case got > claim:
		return false, errAgain
	case got < claim:
		return false, b.again(ctx, p, ns, fmt.Errorf("provider: the keys object of namespace %s reads back at sequence %d, not %d", ns, got, claim))
	case repair:
		return false, nil
	}

	err = p.commit(ctx, ns, func(seq uint64, now []Row) (uint64, []Row, error) {
		if seq != claim || !sameRows(now, rows) {
			return 0, nil, errAgain
		}
		return seq, out, nil
	})
	if err != nil && !errors.Is(err, errAgain) {
		return false, fmt.Errorf("provider: write the keys of namespace %s: %w", ns, err)
	}
	return err == nil, err
}

// readSeq is the sequence of ns's keys object in store, authenticated under
// exportKey, the key of the export-key row by: 0 when there is none, and 0
// too, logged, when it does not decode or its keys MAC does not verify, so a
// version that cannot be authenticated is written over and no sequence a
// writer cannot authenticate is adopted.
func (p *Provider) readSeq(ctx context.Context, ns entity.NamespaceID, store ControlStore, by Row, exportKey []byte) (uint64, error) {
	b, _, err := store.GetControl(ctx, remote.RoleKeys)
	if errors.Is(err, remote.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("provider: read the keys object of namespace %s: %w", ns, err)
	}
	o, err := decodeKeysObject(b, ns, []byte(by.ID), exportKey)
	if err != nil {
		p.log.Error("keys object cannot be authenticated; it is written again", "namespace", ns.String(), "err", err)
		return 0, nil
	}
	return o.seq, nil
}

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
		return nil, fmt.Errorf("provider: export key %x of namespace %s: %w: %w", row.ID, ns, keys.ErrMaterialUnavailable, err)
	}
	return key, nil
}

// currentExport is the current export-key row of rows, the records of ns:
// ErrUnknownMaterial when there is none, and ErrMaterialDestroyed when the
// last one is destroyed, so no version under it could be authenticated.
func currentExport(ns entity.NamespaceID, rows []Row) (Row, error) {
	e, err := currentOf(ns, newSet(rows, nil), kindExportKey)
	if err != nil {
		return Row{}, err
	}
	return e.row, nil
}

// apply is rows with each of out written over the row of its kind and ID, or
// added. A destroyed record is never rewritten but as destroyed: it stays
// lost (RFC 5 Appendix B.2).
func apply(ns entity.NamespaceID, rows, out []Row) ([]Row, error) {
	merged := slices.Clone(rows)
	for _, o := range out {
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
	key := func(r Row) string { return r.Kind + "\x00" + r.ID }
	cmp := func(x, y Row) int { return strings.Compare(key(x), key(y)) }
	a, b = slices.SortedFunc(slices.Values(a), cmp), slices.SortedFunc(slices.Values(b), cmp)
	return slices.EqualFunc(a, b, func(x, y Row) bool {
		return x.Kind == y.Kind && x.ID == y.ID && x.State == y.State && bytes.Equal(x.Record, y.Record)
	})
}

// backoff is the wait before a write's next try of its bucket, doubling up
// to putBackoffMax.
type backoff struct{ d time.Duration }

// again waits out b's delay and returns errAgain, so the write starts again,
// or the error wait returns.
func (b *backoff) again(ctx context.Context, p *Provider, ns entity.NamespaceID, cause error) error {
	if err := b.wait(ctx, p, ns, cause); err != nil {
		return err
	}
	return errAgain
}

// wait waits out b's delay on p's clock after the bucket failed with cause,
// or returns an error naming cause once ctx ends first.
func (b *backoff) wait(ctx context.Context, p *Provider, ns entity.NamespaceID, cause error) error {
	p.log.Warn("keys object not written; trying again", "namespace", ns.String(), "after", b.d, "err", cause)
	select {
	case <-p.after(b.d):
	case <-ctx.Done():
		return fmt.Errorf("provider: write the keys object of namespace %s: %w, after %w", ns, ctx.Err(), cause)
	}
	b.d = min(2*b.d, putBackoffMax)
	return nil
}
