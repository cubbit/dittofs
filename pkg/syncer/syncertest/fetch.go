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
		row{name: "§2.4 verification re-get: flipped once", needs: []string{"Flip"}, body: func(t *testing.T, e Env) { reGet(t, e, 1) }},
		row{name: "§2.4 verification re-get: flipped on every get", needs: []string{"Flip"}, body: func(t *testing.T, e Env) { reGet(t, e, 0) }},
		row{name: "§2.4 verification re-get: an encrypted body flipped once", mode: encryptMode, needs: []string{"Flip"}, body: func(t *testing.T, e Env) { reGet(t, e, 1) }},
		row{name: "§2.4 verification re-get: an encrypted body flipped on every get", mode: encryptMode, needs: []string{"Flip"}, body: func(t *testing.T, e Env) { reGet(t, e, 0) }},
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
// bytes copied, and the errors.
func drain(seq iter.Seq2[remote.Chunk, error]) ([]remote.Chunk, []error) {
	var (
		cs   []remote.Chunk
		errs []error
	)

	for c, err := range seq {
		if err != nil {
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

// lastByte is the block offset of r's last byte, where a flip corrupts the
// chunk's encoded bytes, its authentication tag when the chain encrypts.
func lastByte(r remote.ChunkRange) int64 { return r.Range.Off + r.Range.Len - 1 }

// A chunk whose bytes are corrupted on every get is never yielded: the
// fetch yields the chunks before it and then one error wrapping
// remote.ErrCorrupt (RFC 3 §4.1, §7.1). A fetch that yielded a chunk before
// the codec's check fails it.
func verification(t *testing.T, e Env) {
	_, f := openFlow(t, e)
	cs := chunks(e, "verification", fetchChunks)
	p := stored(t, e, cs)

	undo, ok := e.Faults.Flip(lastByte(p.Stored()[bad]), 0)
	given(t, ok, "a flip on every get")
	defer undo()

	got, errs := drain(f.Fetch(t.Context(), p.Name, nil, p.Census()))
	if !sameChunks(got, cs[:bad]) {
		t.Errorf("Fetch of a block whose chunk %d is corrupt yielded %d chunks, want the %d before it alone", bad, len(got), bad)
	}

	if len(errs) != 1 || !errors.Is(errs[0], remote.ErrCorrupt) {
		t.Errorf("Fetch of a block whose chunk %d is corrupt yielded errors %v, want one wrapping remote.ErrCorrupt", bad, errs)
	}
}

// A chunk that fails verification is got once more, at its own range and
// the rest's: flipped on the first get alone (times 1), every chunk is
// yielded once, verified, with no error; flipped on every get (times 0),
// remote.ErrCorrupt is reported after exactly two gets of its range. Either
// way the store's Stats count one verify retry. A fetch that never re-gets,
// or re-gets twice, fails it (RFC 3 §2.4, §7.1).
//
// decision: the row does not check that the re-get takes no budget token,
// which the syncer's Stats do not show; the pool's own resume tests read
// the bucket.
func reGet(t *testing.T, e Env, times int) {
	g := &gets{Store: e.Store}
	e.Store = g
	id, f := openFlow(t, e)
	cs := chunks(e, "re-get", fetchChunks)
	p := stored(t, e, cs)
	ranges := p.Stored()

	undo, ok := e.Faults.Flip(lastByte(ranges[bad]), times)
	given(t, ok, "a flip of a get")
	defer undo()

	got, errs := drain(f.Fetch(t.Context(), p.Name, nil, p.Census()))

	want, wantErr := cs, error(nil)
	if times == 0 {
		want, wantErr = cs[:bad], remote.ErrCorrupt
	}

	if !sameChunks(got, want) {
		t.Errorf("Fetch yielded %d chunks, want %d, each verified and once", len(got), len(want))
	}

	switch {
	case wantErr == nil && len(errs) != 0:
		t.Errorf("Fetch yielded errors %v, want none", errs)
	case wantErr != nil && (len(errs) != 1 || !errors.Is(errs[0], wantErr)):
		t.Errorf("Fetch yielded errors %v, want one wrapping %v", errs, wantErr)
	}

	if asked, want := g.asked(), [][]remote.ChunkRange{nil, ranges[bad:]}; !slices.EqualFunc(asked, want, slices.Equal) {
		t.Errorf("Fetch asked the store for %v, want %v: the whole block, then chunk %d's range and the rest once", asked, want, bad)
	}

	if st := storeStats(t, e.Syncer.Stats().Fetch, id); st.Retries != (syncer.Retries{Verify: 1}) {
		t.Errorf("fetch retries = %+v, want one verify retry alone", st.Retries)
	}
}

// A recorded range the store refuses as past the block's end, which the
// codec reports as remote.ErrMalformed, is reported at once with one get:
// the refusal is given once, so a re-get would succeed and hide it (RFC 3
// §2.4, §7.1).
func pastTheEnd(t *testing.T, e Env) {
	g := &gets{Store: e.Store}
	e.Store = g
	_, f := openFlow(t, e)
	p := stored(t, e, chunks(e, "past the end", fetchChunks))
	want := p.Stored()[bad : bad+1]

	undo, ok := e.Faults.Fail(remote.DirGet, remote.ErrInvalid, 1)
	given(t, ok, "a get refused with remote.ErrInvalid")
	defer undo()

	got, errs := drain(f.Fetch(t.Context(), p.Name, want, p.Census()))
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
// buffer changes the bytes the caller holds.
func yieldAtOnce(t *testing.T, e Env) {
	id, f := openFlow(t, e)
	cs := chunks(e, "yield at once", fetchChunks)
	p := stored(t, e, cs)

	release, ok := e.Faults.Hold(remote.DirGet, p.Stored()[1].Range.Off, 1)
	given(t, ok, "a get held at a body byte")

	var (
		held  remote.Chunk // chunk 0 as yielded, borrowed until the next iteration
		first = make(chan struct{})
		next  = make(chan struct{})
		done  = make(chan struct{})
		got   []remote.Chunk
		errs  []error
	)

	go func() {
		defer close(done)

		for c, err := range f.Fetch(t.Context(), p.Name, nil, p.Census()) {
			if err != nil {
				errs = append(errs, err)
				continue
			}

			if len(got) == 0 {
				held = c
				close(first)
				<-next
			}

			got = append(got, remote.Chunk{Hash: c.Hash, Bytes: slices.Clone(c.Bytes)})
		}
	}()

	// Chunk 0's bytes take what time the store takes to send them, so the
	// row waits for its yield. A fetch that read chunk 1 first would sit
	// under the hold until one of the syncer's bounds cut the get, and yield
	// chunk 0 only from a retry.
	e.Wait(first)

	if st := storeStats(t, e.Syncer.Stats().Fetch, id); st.Retries != (syncer.Retries{}) {
		t.Errorf("chunk 0 was yielded after fetch retries %+v, want it yielded by the first get, held at chunk 1's first body byte", st.Retries)
	}

	before := slices.Clone(held.Bytes)

	release()
	e.Settle()

	if held.Hash != cs[0].Hash || !bytes.Equal(held.Bytes, before) || !bytes.Equal(before, cs[0].Bytes) {
		t.Errorf("chunk 0's bytes changed while its caller held it, or were never chunk 0's")
	}

	close(next)
	e.Wait(done)

	if !sameChunks(got, cs) || len(errs) != 0 {
		t.Errorf("Fetch yielded %d chunks and errors %v, want each of the %d once and no error", len(got), errs, len(cs))
	}
}
