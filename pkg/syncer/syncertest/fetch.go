package syncertest

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"slices"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
)

// The fetch rows of RFC 3 §7.1: a chunk that fails verification never
// reaches the caller, it is got once more before it is reported corrupt, a
// past-the-end refusal is reported at once, and each chunk is yielded as soon
// as it is verified, its bytes unchanged until the caller's next iteration.
func init() {
	rows = append(rows,
		row{name: "§4.1 verification", needs: []string{"Flip"}, body: verification},
		row{name: "§2.4 verification re-get: flipped once", needs: []string{"Flip"}, body: func(t *testing.T, e Env) { reGet(t, e, 1, false) }},
		row{name: "§2.4 verification re-get: flipped on every get", needs: []string{"Flip"}, body: func(t *testing.T, e Env) { reGet(t, e, 0, false) }},
		row{name: "§2.4 verification re-get: a ranged fetch flipped once", needs: []string{"Flip"}, body: func(t *testing.T, e Env) { reGet(t, e, 1, true) }},
		row{name: "§2.4 verification re-get: a ranged fetch flipped on every get", needs: []string{"Flip"}, body: func(t *testing.T, e Env) { reGet(t, e, 0, true) }},
		row{name: "§2.4 verification re-get: an encrypted body flipped once", mode: encryptMode, needs: []string{"Flip"}, body: func(t *testing.T, e Env) { reGet(t, e, 1, false) }},
		row{name: "§2.4 verification re-get: an encrypted body flipped on every get", mode: encryptMode, needs: []string{"Flip"}, body: func(t *testing.T, e Env) { reGet(t, e, 0, false) }},
		row{name: "§2.4 verification re-get: a past-the-end refusal", needs: []string{"Fail"}, body: pastTheEnd},
		row{name: "§4.2 yield at once", needs: []string{"Hold"}, body: yieldAtOnce},
	)
}

// encryptMode is a chain that encrypts, so a flipped byte fails the body's
// authentication rather than the chunk's hash.
var encryptMode = Mode{Encrypt: true}

// The fetch rows' block: fetchChunks chunks, of which chunk bad is the one a
// row corrupts, with chunks before it to be yielded first and one after.
const (
	fetchChunks = 4
	bad         = 2
)

// gets wraps a syncer.Store to record the chunk ranges each Get asks for,
// passing every call through: the gets reaching the store are what the
// re-get rows check.
type gets struct {
	syncer.Store

	mu    sync.Mutex
	wants [][]remote.ChunkRange
}

func (g *gets) Get(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census, m remote.Meter) iter.Seq2[remote.Chunk, error] {
	g.mu.Lock()
	g.wants = append(g.wants, slices.Clone(want))
	g.mu.Unlock()

	return g.Store.Get(ctx, name, want, census, m)
}

func (g *gets) asked() [][]remote.ChunkRange {
	g.mu.Lock()
	defer g.mu.Unlock()

	return slices.Clone(g.wants)
}

// stored puts a block of cs through e.NewPut and returns its put, failing t
// unless it stored every chunk.
func stored(t *testing.T, e Env, cs []remote.Chunk) Put {
	t.Helper()

	p := e.NewPut(seqOf(cs))
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("the put of the block = %v, want nil", err)
	}

	if n := len(p.Stored()); n != len(cs) {
		t.Fatalf("the put stored %d chunk ranges, want %d", n, len(cs))
	}

	return p
}

// drain ranges over seq to its end and returns the chunks it yielded, their
// bytes copied, and the errors. An error yielded with bytes fails t: no byte
// of a chunk the codec refused reaches a caller (RFC 3 §4.1).
func drain(t *testing.T, seq iter.Seq2[remote.Chunk, error]) ([]remote.Chunk, []error) {
	t.Helper()

	var (
		cs   []remote.Chunk
		errs []error
	)

	for c, err := range seq {
		if err != nil {
			if len(c.Bytes) != 0 {
				t.Errorf("Fetch yielded error %v with %d bytes of chunk %x, want none", err, len(c.Bytes), c.Hash)
			}

			errs = append(errs, err)

			continue
		}

		cs = append(cs, remote.Chunk{Hash: c.Hash, Bytes: slices.Clone(c.Bytes)})
	}

	return cs, errs
}

// sameChunks reports whether got are want, hash and bytes, in order.
func sameChunks(got, want []remote.Chunk) bool {
	return slices.EqualFunc(got, want, func(a, b remote.Chunk) bool {
		return a.Hash == b.Hash && bytes.Equal(a.Bytes, b.Bytes)
	})
}

// hashes is each of cs's hashes, in order, for a failure's message.
func hashes(cs []remote.Chunk) [][32]byte {
	hs := make([][32]byte, len(cs))
	for i, c := range cs {
		hs[i] = c.Hash
	}

	return hs
}

// verifyFailed reports whether errs is one error, the codec's refusal of a
// chunk that failed verification: remote.ErrCorrupt, and not the
// remote.ErrMalformed that wraps it.
func verifyFailed(errs []error) bool {
	return len(errs) == 1 && errors.Is(errs[0], remote.ErrCorrupt) && !errors.Is(errs[0], remote.ErrMalformed)
}

// lastByte is the block offset of r's last byte, where a flip corrupts the
// chunk's encoded bytes, its authentication tag when the chain encrypts.
func lastByte(r remote.ChunkRange) int64 { return r.Range.Off + r.Range.Len - 1 }

// A chunk whose bytes are corrupted on every get is never yielded: the
// fetch yields the chunks before it and then one error wrapping
// remote.ErrCorrupt (RFC 3 §4.1, §7.1). A fetch that yielded a chunk before
// the codec's check fails it. The re-get row flipped on every get checks the
// same and more; this row keeps §7.1's rows one to one with the suite's.
func verification(t *testing.T, e Env) {
	_, f := openFlow(t, e)
	cs := chunks(e, "verification", fetchChunks)
	p := stored(t, e, cs)

	undo, ok := e.Faults.Flip(lastByte(p.Stored()[bad]), 0)
	given(t, ok, "a flip on every get")
	defer undo()

	got, errs := drain(t, f.Fetch(t.Context(), p.Name, nil, p.Census()))
	if !sameChunks(got, cs[:bad]) {
		t.Errorf("Fetch of a block whose chunk %d is corrupt yielded chunks %x, want the %d before it alone, %x", bad, hashes(got), bad, hashes(cs[:bad]))
	}

	if !verifyFailed(errs) {
		t.Errorf("Fetch of a block whose chunk %d is corrupt yielded errors %v, want one wrapping remote.ErrCorrupt and not remote.ErrMalformed", bad, errs)
	}
}

// A chunk that fails verification is got once more, at its own range and
// the rest's: flipped on the first get alone (times 1), every chunk is
// yielded once, verified, with no error; flipped on every get (times 0),
// remote.ErrCorrupt is reported after exactly two gets of its range. Either
// way the store's Stats count one verify retry. The fetch asks for the whole
// block, or, ranged, for every chunk's range, whose get carries no service
// checksum. A fetch that never re-gets, re-gets twice, or re-gets from its
// first range, yielding the chunks before the bad one again, fails it (RFC 3
// §2.4, §7.1).
//
// decision: the row does not check that the re-get takes no budget token,
// which the syncer's Stats do not show; the pool's own resume tests read
// the bucket.
func reGet(t *testing.T, e Env, times int, ranged bool) {
	g := &gets{Store: e.Store}
	e.Store = g
	id, f := openFlow(t, e)
	cs := chunks(e, "re-get", fetchChunks)
	p := stored(t, e, cs)
	ranges := p.Stored()

	undo, ok := e.Faults.Flip(lastByte(ranges[bad]), times)
	given(t, ok, "a flip of a get")
	defer undo()

	var ask []remote.ChunkRange // nil asks for the whole block
	if ranged {
		ask = ranges
	}

	got, errs := drain(t, f.Fetch(t.Context(), p.Name, ask, p.Census()))

	want := cs
	if times == 0 {
		want = cs[:bad]

		if !verifyFailed(errs) {
			t.Errorf("Fetch yielded errors %v, want one wrapping remote.ErrCorrupt and not remote.ErrMalformed", errs)
		}
	} else if len(errs) != 0 {
		t.Errorf("Fetch yielded errors %v, want none", errs)
	}

	if !sameChunks(got, want) {
		t.Errorf("Fetch yielded chunks %x, want %x, each verified and once", hashes(got), hashes(want))
	}

	if asked, want := g.asked(), [][]remote.ChunkRange{ask, ranges[bad:]}; !slices.EqualFunc(asked, want, slices.Equal) {
		t.Errorf("Fetch asked the store for %v, want %v: what it was asked for, then chunk %d's range and the rest once", asked, want, bad)
	}

	if st := storeStats(t, e.Syncer.Stats().Fetch, id); st.Retries != (syncer.Retries{Verify: 1}) {
		t.Errorf("fetch retries = %+v, want one verify retry alone", st.Retries)
	}
}

// A get of a recorded range refused once with remote.ErrInvalid, as a store
// refuses a range past the block's end, which the codec reports as
// remote.ErrMalformed, is reported at once with one get: the refusal is given
// once, so a re-get would succeed and hide it (RFC 3 §2.4, §7.1).
func pastTheEnd(t *testing.T, e Env) {
	g := &gets{Store: e.Store}
	e.Store = g
	_, f := openFlow(t, e)
	p := stored(t, e, chunks(e, "past the end", fetchChunks))
	want := p.Stored()[bad : bad+1]

	undo, ok := e.Faults.Fail(remote.DirGet, remote.ErrInvalid, 1)
	given(t, ok, "a get refused with remote.ErrInvalid")
	defer undo()

	got, errs := drain(t, f.Fetch(t.Context(), p.Name, want, p.Census()))
	if len(got) != 0 || len(errs) != 1 || !errors.Is(errs[0], remote.ErrMalformed) {
		t.Errorf("Fetch of a range refused as past the end yielded %d chunks and errors %v, want no chunk and one error wrapping remote.ErrMalformed", len(got), errs)
	}

	if n := len(g.asked()); n != 1 {
		t.Errorf("gets of the range refused as past the end = %d, want 1: no re-get", n)
	}
}

// A chunk is yielded as soon as it is verified, before the next is read from
// the store: with the get held at chunk 1's first body byte, chunk 0 is
// yielded, and its bytes stay unchanged while the caller holds it, the get
// released and run as far as it can, until the caller's next iteration
// (RFC 3 §4.2, §7.1). A fetch that reads chunk 1 before yielding chunk 0
// never yields it under the hold; one that decodes chunk 1 into chunk 0's
// buffer changes the bytes the caller holds. The row relies on a fetch of
// the whole block being one get from the block's offset 0, so that chunk 1's
// block offset is that get's body byte.
//
// decision: the bytes are checked once the syncer has settled, which moves
// no time, so under an opener whose get takes time chunk 1 may not have
// been read when they are; the check is as strong as the opener's untimed
// get, the in-memory opener's. A Faults field the row could wait on for the
// get's reach past chunk 1 would overturn it: wait on that in place of the
// settling.
func yieldAtOnce(t *testing.T, e Env) {
	id, f := openFlow(t, e)
	cs := chunks(e, "yield at once", fetchChunks)
	p := stored(t, e, cs)

	release, ok := e.Faults.Hold(remote.DirGet, p.Stored()[1].Range.Off, 1)
	given(t, ok, "a get held at a body byte")

	var (
		held    remote.Chunk // chunk 0 as yielded, borrowed until the next iteration
		yielded bool         // set before first closes once chunk 0 is held
		first   = make(chan struct{})
		next    = make(chan struct{})
		done    = make(chan struct{})
		got     []remote.Chunk
		errs    []error
	)

	go func() {
		defer close(done)
		// A stream that ends before chunk 0 ends the row's wait too.
		defer func() {
			if !yielded {
				close(first)
			}
		}()

		for c, err := range f.Fetch(t.Context(), p.Name, nil, p.Census()) {
			if err != nil {
				errs = append(errs, err)
				continue
			}

			if len(got) == 0 {
				held, yielded = c, true
				close(first)

				// The row's context ends before its cleanups close the
				// syncer, so a row that stops early lets this call end.
				select {
				case <-next:
				case <-t.Context().Done():
				}
			}

			got = append(got, remote.Chunk{Hash: c.Hash, Bytes: slices.Clone(c.Bytes)})
		}
	}()

	// Chunk 0's bytes take what time the store takes to send them, so the
	// row waits for its yield. A fetch that read chunk 1 first would sit
	// under the hold until one of the syncer's bounds cut the get, and yield
	// chunk 0 only from a retry.
	e.Wait(first)

	if !yielded {
		release()
		e.Wait(done)
		t.Fatalf("Fetch ended with errors %v before yielding chunk 0, want chunk 0 yielded while the get was held", errs)
	}

	if st := storeStats(t, e.Syncer.Stats().Fetch, id); st.Retries != (syncer.Retries{}) {
		t.Errorf("chunk 0 was yielded after fetch retries %+v, want it yielded by the first get, held at chunk 1's first body byte", st.Retries)
	}

	release()
	e.Settle()

	if held.Hash != cs[0].Hash {
		t.Errorf("the first chunk yielded has hash %x, want chunk 0's %x", held.Hash, cs[0].Hash)
	} else if i := firstDiff(held.Bytes, cs[0].Bytes); i >= 0 {
		t.Errorf("chunk 0's %d bytes, after the hold, differ from the %d put at byte %d, want them unchanged until the caller's next iteration", len(held.Bytes), len(cs[0].Bytes), i)
	}

	close(next)
	e.Wait(done)

	if !sameChunks(got, cs) || len(errs) != 0 {
		t.Errorf("Fetch yielded chunks %x and errors %v, want each of %x once and no error", hashes(got), errs, hashes(cs))
	}
}

// firstDiff is the first index at which a and b differ, the shorter's length
// when one is a prefix of the other, or -1 when they are equal.
func firstDiff(a, b []byte) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}

	if len(a) != len(b) {
		return min(len(a), len(b))
	}

	return -1
}
