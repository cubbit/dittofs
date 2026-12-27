package pool_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
	"github.com/cubbit/dittofs/pkg/transform"
	_ "github.com/cubbit/dittofs/pkg/transform/encrypt/aesgcm" // registers aes-gcm
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// putStored puts a block of cs through the suite's put and returns its name,
// its chunks' ranges in the block and its census.
func (e *env) putStored(t *testing.T, cs []remote.Chunk) (remote.Name, []remote.ChunkRange, remote.Census) {
	t.Helper()
	p := e.suitePut(chunksOf(cs))
	if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
		t.Fatalf("put through the codec = %v, want nil", err)
	}
	return p.Name, p.Stored(), p.Census()
}

// recorded registers e's codec under a wantsRecorder as a store of its own,
// and returns the recorder, a flow open on it and its id.
func (e *env) recorded(t *testing.T) (*wantsRecorder, syncer.Flow, syncer.StoreID) {
	t.Helper()
	rec := &wantsRecorder{Store: e.codec}
	id := registerStore(t, e.s, "recorded", rec)
	return rec, openFlow(t, e.s, id), id
}

// askedAre reports whether the wants the store was asked for are want, in
// order; an empty want is the whole block.
func askedAre(got, want [][]remote.ChunkRange) bool {
	return slices.EqualFunc(got, want, slices.Equal[[]remote.ChunkRange])
}

// RFC 3 §7.2, "§2.4 fetch resume": a get of six chunks cut after its third
// retries asking for the last three only, and yields every chunk once; a
// whole-block get does the same from the index it reported, skipping the
// header. A retry from the first chunk would ask for all six again and yield
// the first three twice.
func TestFetchRetryResumesPastWhatItHanded(t *testing.T) {
	prof.Watch(t, prof.Options{})
	const (
		chunks, cutAfter = 6, 3
		chunk            = 1000 // under the env's chunk cap
	)
	for _, whole := range []bool{false, true} {
		what := "a ranged get"
		if whole {
			what = "a whole-block get"
		}
		t.Run(what, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, 1, 1, smallMax)
				cs := chunksOfSize(1, chunks, chunk)
				name, ranges, census := e.putStored(t, cs)
				rec, f, id := e.recorded(t)
				// The cut counts the body's bytes: a ranged get's body
				// starts at chunk 0, a whole block's at its header.
				want, from := ranges, ranges[0].Range.Off
				if whole {
					want, from = nil, 0
				}
				undo, _ := e.faults(t).Cut(remote.DirGet, ranges[cutAfter].Range.Off-from, 1)
				defer undo()
				got, errs := drain(f.Fetch(t.Context(), name, want, census))
				if len(errs) != 0 {
					t.Errorf("%s cut after chunk %d yielded errors %v, want none", what, cutAfter-1, errs)
				}
				if !sameChunks(got, cs) {
					t.Errorf("%s cut after chunk %d yielded chunks %x, want each of %x once", what, cutAfter-1, hashes(got), hashes(cs))
				}
				if asked, wantAsked := rec.asked(), [][]remote.ChunkRange{want, ranges[cutAfter:]}; !askedAre(asked, wantAsked) {
					t.Errorf("%s cut after chunk %d asked the store for %v, want %v: the retry asks for the chunks not yet yielded", what, cutAfter-1, asked, wantAsked)
				}
				if st := storeStats(t, e.s, id, pool.FetchHalf); st.Retries.Transient != 1 || st.Transfers.OK != 1 {
					t.Errorf("retries %+v, transfers %+v, want 1 transient retry and 1 ok", st.Retries, st.Transfers)
				}
			})
		})
	}
}

// A whole-block get cut inside its header, before its index was read, gets
// the whole block again; one cut once its header was read, before chunk 0,
// asks for every chunk by its range, skipping the header. Each yields every
// chunk once.
func TestFetchCutAroundItsHeader(t *testing.T) {
	prof.Watch(t, prof.Options{})
	for _, tc := range []struct {
		what  string
		cut   func(header int64) int64
		retry func(ranges []remote.ChunkRange) []remote.ChunkRange
	}{
		{"inside its header", func(h int64) int64 { return h / 2 }, func([]remote.ChunkRange) []remote.ChunkRange { return nil }},
		{"at its header's end", func(h int64) int64 { return h }, func(r []remote.ChunkRange) []remote.ChunkRange { return r }},
	} {
		t.Run(tc.what, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, 1, 1, smallMax)
				cs := blockChunks(1)
				name, ranges, census := e.putStored(t, cs)
				rec, f, _ := e.recorded(t)
				// The header ends where chunk 0's body starts.
				undo, _ := e.faults(t).Cut(remote.DirGet, tc.cut(ranges[0].Range.Off), 1)
				defer undo()
				got, errs := drain(f.Fetch(t.Context(), name, nil, census))
				if len(errs) != 0 || !sameChunks(got, cs) {
					t.Errorf("a get cut %s yielded chunks %x and errors %v, want each of %x once and no error", tc.what, hashes(got), errs, hashes(cs))
				}
				if asked, want := rec.asked(), [][]remote.ChunkRange{nil, tc.retry(ranges)}; !askedAre(asked, want) {
					t.Errorf("a get cut %s asked the store for %v, want %v", tc.what, asked, want)
				}
			})
		})
	}
}

// A whole-block get that handed every chunk and then fails, here on a byte
// stored past the block's last body, reports the error once and asks for
// nothing more: a retry would have nothing left to ask for, and asking for
// the whole block would yield every chunk twice.
func TestFetchFailingAfterItsLastChunkIsNotRetried(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, 1, 1, smallMax)
		cs := blockChunks(1)
		name, _, census := e.putStored(t, cs)
		rc, _, err := e.mem.Get(t.Context(), name, remote.Range{})
		if err != nil {
			t.Fatalf("Get of the stored block = %v, want nil", err)
		}
		block, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("reading the stored block = %v, want nil", err)
		}
		long := append(block, 0)
		if err := e.mem.Put(t.Context(), name, bytes.NewReader(long), int64(len(long)), nil); err != nil {
			t.Fatalf("Put of the block with a byte past its last body = %v, want nil", err)
		}
		rec, f, id := e.recorded(t)
		got, errs := drain(f.Fetch(t.Context(), name, nil, census))
		if !sameChunks(got, cs) {
			t.Errorf("Fetch yielded chunks %x, want each of %x once", hashes(got), hashes(cs))
		}
		if len(errs) != 1 || !errors.Is(errs[0], remote.ErrCorrupt) {
			t.Errorf("Fetch yielded errors %v, want one wrapping remote.ErrCorrupt", errs)
		}
		if asked := rec.asked(); len(asked) != 1 {
			t.Errorf("Fetch asked the store for %v, want the whole block once", asked)
		}
		if st := storeStats(t, e.s, id, pool.FetchHalf); st.Retries != (syncer.Retries{}) {
			t.Errorf("retries = %+v, want none", st.Retries)
		}
	})
}

// cutNaming is a fault: each get yields the first chunk it was asked for,
// then fails with remote.ErrTransient and the next chunk's hash, as a store
// naming the chunk it was reading when the connection dropped.
type cutNaming struct{ syncer.Store }

func (c cutNaming) Get(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census, m remote.Meter) iter.Seq2[remote.Chunk, error] {
	return func(yield func(remote.Chunk, error) bool) {
		first := true
		for ch, err := range c.Store.Get(ctx, name, want, census, m) {
			if err == nil && !first {
				err = fmt.Errorf("connection dropped: %w", remote.ErrTransient)
			}
			if err != nil {
				yield(remote.Chunk{Hash: ch.Hash}, err)
				return
			}
			first = false
			if !yield(ch, nil) {
				return
			}
		}
	}
}

// A get whose every try yields a chunk, then fails transient naming the next
// chunk, yields each chunk once until the store's budget has no token left,
// then the error once with no chunk's hash, though its last try yielded: an
// error retried for the store's sake is the transfer's, not the chunk it fell
// on.
func TestFetchTransientAfterYieldingComesWithNoChunksHash(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, 1, 1, smallMax)
		cs := blockChunks(1)
		name, ranges, census := e.putStored(t, cs)
		id := registerStore(t, e.s, "cut", cutNaming{e.codec})
		f := openFlow(t, e.s, id)
		var got []remote.Chunk
		var errs []error
		var at [][32]byte
		for c, err := range f.Fetch(t.Context(), name, ranges, census) {
			if err != nil {
				errs, at = append(errs, err), append(at, c.Hash)
				continue
			}
			got = append(got, remote.Chunk{Hash: c.Hash, Bytes: bytes.Clone(c.Bytes)})
		}
		if len(errs) != 1 || !errors.Is(errs[0], remote.ErrTransient) {
			t.Fatalf("Fetch failing after a chunk on every try yielded errors %v, want one wrapping remote.ErrTransient", errs)
		}
		if at[0] != ([32]byte{}) {
			t.Errorf("the retried-out error came with hash %x, want none: it is the transfer's, not a chunk's", at[0])
		}
		// The pool of one worker holds one budget token: one retry, then the
		// budget ends the transfer after the retry yielded its chunk.
		if !sameChunks(got, cs[:2]) {
			t.Errorf("Fetch yielded chunks %x, want the first two once each, one per try, %x", hashes(got), hashes(cs[:2]))
		}
		if st := storeStats(t, e.s, id, pool.FetchHalf); st.Retries.Transient != 1 {
			t.Errorf("transient retries = %d, want 1, the budget's one token", st.Retries.Transient)
		}
	})
}

// A get the store throttles after it yielded a chunk is requeued and resumes:
// chunks 0, 2 and 3 are asked for, the request for 2 and 3 is throttled once,
// and the next try asks for those two only, so each chunk is yielded once.
func TestFetchThrottledAfterAChunkResumes(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, 1, 1, smallMax)
		cs := blockChunks(1)
		name, ranges, census := e.putStored(t, cs)
		rec, f, id := e.recorded(t)
		// Chunk 0 is not next to chunk 2, so each gets a request of its own.
		want := []remote.ChunkRange{ranges[0], ranges[2], ranges[3]}
		defer e.w.Inject(memory.Rule{Op: "get", From: 2, Count: 1}, memory.Fail(remote.ErrThrottled))()
		got, errs := drain(f.Fetch(t.Context(), name, want, census))
		if wantChunks := []remote.Chunk{cs[0], cs[2], cs[3]}; len(errs) != 0 || !sameChunks(got, wantChunks) {
			t.Errorf("Fetch throttled after a chunk yielded chunks %x and errors %v, want each of %x once and no error", hashes(got), errs, hashes(wantChunks))
		}
		if asked, wantAsked := rec.asked(), [][]remote.ChunkRange{want, want[1:]}; !askedAre(asked, wantAsked) {
			t.Errorf("Fetch throttled after a chunk asked the store for %v, want %v", asked, wantAsked)
		}
		if st := storeStats(t, e.s, id, pool.FetchHalf); st.Retries != (syncer.Retries{Throttled: 1}) {
			t.Errorf("retries = %+v, want one throttled retry alone", st.Retries)
		}
	})
}

// lentIndex is a fault: its whole-block get clears the index it hands to
// Meter.Index once that call returns, as a codec reusing the slice may, since
// Meter.Index lends it only for the call.
type lentIndex struct{ syncer.Store }

func (l lentIndex) Get(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census, m remote.Meter) iter.Seq2[remote.Chunk, error] {
	if keep := m.Index; keep != nil {
		m.Index = func(rs []remote.ChunkRange) {
			keep(rs)
			clear(rs)
		}
	}
	return l.Store.Get(ctx, name, want, census, m)
}

// A whole-block get cut after its first chunk resumes from its own copy of
// the index: a store that reuses the slice it lent leaves the resume asking
// for the chunks it named.
func TestFetchResumesFromItsOwnCopyOfTheIndex(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, 1, 1, smallMax)
		cs := blockChunks(1)
		name, ranges, census := e.putStored(t, cs)
		rec := &wantsRecorder{Store: lentIndex{e.codec}}
		f := openFlow(t, e.s, registerStore(t, e.s, "lent", rec))
		undo, _ := e.faults(t).Cut(remote.DirGet, ranges[1].Range.Off, 1)
		defer undo()
		got, errs := drain(f.Fetch(t.Context(), name, nil, census))
		if len(errs) != 0 || !sameChunks(got, cs) {
			t.Errorf("Fetch over a store reusing its lent index yielded chunks %x and errors %v, want each of %x once and no error", hashes(got), errs, hashes(cs))
		}
		if asked, want := rec.asked(), [][]remote.ChunkRange{nil, ranges[1:]}; !askedAre(asked, want) {
			t.Errorf("Fetch asked the store for %v, want %v: the resume asks by its own copy of the index", asked, want)
		}
	})
}

// timedGets passes each get through to its store and records when it came,
// since when a re-get reaches the store is the requirement.
type timedGets struct {
	syncer.Store
	mu sync.Mutex
	at []time.Time
}

func (g *timedGets) Get(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census, m remote.Meter) iter.Seq2[remote.Chunk, error] {
	g.mu.Lock()
	g.at = append(g.at, time.Now())
	g.mu.Unlock()
	return g.Store.Get(ctx, name, want, census, m)
}

// A chunk that failed verification is re-got at once, with no backoff
// (RFC 3 §2.4): on a store whose gets take no time, the re-get reaches it at
// the same instant as the first get.
func TestFetchReGetWaitsNoBackoff(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const bad = 2 // the chunk flipped
		e := newEnv(t, 1, 1, smallMax)
		cs := blockChunks(1)
		name, ranges, census := e.putStored(t, cs)
		g := &timedGets{Store: e.codec}
		id := registerStore(t, e.s, "timed", g)
		f := openFlow(t, e.s, id)
		undo, _ := e.faults(t).Flip(ranges[bad].Range.Off+ranges[bad].Range.Len-1, 1)
		defer undo()
		if wait := pool.VerifyBackoff(id, name, 1); wait <= 0 {
			t.Fatalf("the backoff a re-get would draw = %v, want above zero for the check to tell a wait from none", wait)
		}
		if got, errs := drain(f.Fetch(t.Context(), name, nil, census)); len(errs) != 0 || !sameChunks(got, cs) {
			t.Fatalf("Fetch with chunk %d flipped once yielded chunks %x and errors %v, want each of %x once", bad, hashes(got), errs, hashes(cs))
		}
		g.mu.Lock()
		at := slices.Clone(g.at)
		g.mu.Unlock()
		if len(at) != 2 || !at[1].Equal(at[0]) {
			t.Errorf("gets reached the store at %v, want two at one instant: the re-get waits no backoff", at)
		}
	})
}

// unindexed is a fault: its whole-block get never reports the block's index
// to the meter, breaking remote.Meter.Index's contract.
type unindexed struct{ syncer.Store }

func (u unindexed) Get(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census, m remote.Meter) iter.Seq2[remote.Chunk, error] {
	m.Index = nil
	return u.Store.Get(ctx, name, want, census, m)
}

// A whole-block get that handed chunks without reporting its index is not
// retried: with nothing to resume from, a retry would ask for the whole block
// and hand those chunks again. It reports its cut once, after them.
func TestFetchUnindexedAfterAChunkIsNotRetried(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		const cutAfter = 3
		e := newEnv(t, 1, 1, smallMax)
		cs := blockChunks(1)
		name, ranges, census := e.putStored(t, cs)
		rec := &wantsRecorder{Store: unindexed{e.codec}}
		f := openFlow(t, e.s, registerStore(t, e.s, "unindexed", rec))
		undo, _ := e.faults(t).Cut(remote.DirGet, ranges[cutAfter].Range.Off, 1)
		defer undo()
		got, errs := drain(f.Fetch(t.Context(), name, nil, census))
		if !sameChunks(got, cs[:cutAfter]) {
			t.Errorf("Fetch yielded chunks %x, want the first %d once, %x", hashes(got), cutAfter, hashes(cs[:cutAfter]))
		}
		if len(errs) != 1 || !errors.Is(errs[0], remote.ErrTransient) {
			t.Errorf("Fetch yielded errors %v, want one wrapping remote.ErrTransient", errs)
		}
		if asked := rec.asked(); !askedAre(asked, [][]remote.ChunkRange{nil}) {
			t.Errorf("Fetch asked the store for %v, want the whole block once", asked)
		}
	})
}

// RFC 3 §7.2, "§2.4 verification re-get", the fetch's half: a byte of chunk 2
// flipped on one get has chunk 2 got once more, from its range on, yielded
// verified, counted as a verify retry, uncounted toward health and taking no
// budget token; flipped on every get, chunk 2's range is got twice and the
// fetch reports remote.ErrCorrupt once, after chunks 0 and 1. The same holds
// when the chain encrypts, where the flip fails the body's authentication. A
// re-get that took a token, or retried a second time, fails it.
func TestFetchReGetsAChunkThatFailedVerificationOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})
	const bad = 2 // the chunk flipped
	for _, chain := range []struct {
		name string
		cfg  []transform.Config
	}{
		{"plain", nil},
		{"encrypted", []transform.Config{{Name: "aes-gcm"}}},
	} {
		for _, every := range []bool{false, true} {
			what := chain.name + ", flipped once"
			if every {
				what = chain.name + ", flipped on every get"
			}
			t.Run(what, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					k := keystest.NewMemory()
					k.Give(codecNS, keys.KindDataKey, "data-key-1", bytes.Repeat([]byte{9}, dataKeyLen))
					e := newCodecChain(t, smallMax, remote.ChecksumNone, chain.cfg, k)
					startEnv(t, e, 1, 1, slog.New(slog.DiscardHandler))
					o := &outcomes{}
					pool.SetOutcomeHook(e.s, pool.FetchHalf, o.hook)
					cs := blockChunks(1)
					name, ranges, census := e.putStored(t, cs)
					rec, f, id := e.recorded(t)
					times := 1
					if every {
						times = 0
					}
					undo, _ := e.faults(t).Flip(ranges[bad].Range.Off+ranges[bad].Range.Len-1, times)
					defer undo()
					budget := pool.BudgetTenths(e.s, pool.FetchHalf, id)

					got, errs := drain(f.Fetch(t.Context(), name, nil, census))

					reget := pool.Outcome{Dir: remote.DirGet} // failed, uncounted
					wantOutcomes := []pool.Outcome{reget, {Dir: remote.DirGet, OK: true}}
					if every {
						if len(errs) != 1 || !errors.Is(errs[0], remote.ErrCorrupt) {
							t.Errorf("Fetch yielded errors %v, want one wrapping remote.ErrCorrupt", errs)
						}
						if !sameChunks(got, cs[:bad]) {
							t.Errorf("Fetch yielded chunks %x, want those before chunk %d, %x", hashes(got), bad, hashes(cs[:bad]))
						}
						wantOutcomes = []pool.Outcome{reget, reget}
						// A get stores nothing, so one that moved bytes before it
						// failed is failed, never unknown.
						if st := storeStats(t, e.s, id, pool.FetchHalf); st.Transfers != (syncer.Outcomes{Failed: 1}) {
							t.Errorf("transfers = %+v, want 1 failed and none unknown", st.Transfers)
						}
					} else {
						if len(errs) != 0 || !sameChunks(got, cs) {
							t.Errorf("Fetch yielded chunks %x and errors %v, want each of %x once and no error", hashes(got), errs, hashes(cs))
						}
					}
					if asked, want := rec.asked(), [][]remote.ChunkRange{nil, ranges[bad:]}; !askedAre(asked, want) {
						t.Errorf("Fetch asked the store for %v, want %v: the whole block, then chunk %d's range and the rest once", asked, want, bad)
					}
					if st := storeStats(t, e.s, id, pool.FetchHalf); st.Retries != (syncer.Retries{Verify: 1}) {
						t.Errorf("retries = %+v, want one verify retry alone", st.Retries)
					}
					if got := pool.BudgetTenths(e.s, pool.FetchHalf, id); got != budget {
						t.Errorf("budget = %d tenths, want %d: a re-get takes no token", got, budget)
					}
					if got := o.list(); !slices.Equal(got, wantOutcomes) {
						t.Errorf("outcomes = %+v, want %+v: a failed verification counts nothing toward health", got, wantOutcomes)
					}
				})
			})
		}
	}
}

// A whole-block get whose header has a byte flipped once is refused before
// any chunk, as remote.ErrCorrupt, and is re-got like a chunk: the whole
// block once more, every chunk yielded once, one verify retry.
func TestFetchReGetsAHeaderThatFailedVerificationOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, 1, 1, smallMax)
		cs := blockChunks(1)
		name, ranges, census := e.putStored(t, cs)
		rec, f, id := e.recorded(t)
		// The header ends where chunk 0's body starts.
		undo, _ := e.faults(t).Flip(ranges[0].Range.Off/2, 1)
		defer undo()
		got, errs := drain(f.Fetch(t.Context(), name, nil, census))
		if len(errs) != 0 || !sameChunks(got, cs) {
			t.Errorf("a get with its header flipped once yielded chunks %x and errors %v, want each of %x once and no error", hashes(got), errs, hashes(cs))
		}
		if asked, want := rec.asked(), [][]remote.ChunkRange{nil, nil}; !askedAre(asked, want) {
			t.Errorf("a get with its header flipped once asked the store for %v, want the whole block twice", asked)
		}
		if st := storeStats(t, e.s, id, pool.FetchHalf); st.Retries != (syncer.Retries{Verify: 1}) {
			t.Errorf("retries = %+v, want one verify retry alone", st.Retries)
		}
	})
}

// A recorded range the store refuses as past the block's end, which the
// codec reports as remote.ErrMalformed, is reported at once: one get, no
// re-get and no retry.
func TestFetchPastTheEndIsReportedAtOnce(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, 1, 1, smallMax)
		name, ranges, census := e.putStored(t, blockChunks(1))
		rec, f, id := e.recorded(t)
		last := ranges[len(ranges)-1]
		past := []remote.ChunkRange{{Hash: last.Hash, Range: remote.Range{Off: last.Range.Off + last.Range.Len, Len: last.Range.Len}}}
		_, errs := drain(f.Fetch(t.Context(), name, past, census))
		if len(errs) != 1 || !errors.Is(errs[0], remote.ErrMalformed) {
			t.Errorf("Fetch past the block's end yielded errors %v, want one wrapping remote.ErrMalformed", errs)
		}
		if n := len(rec.asked()); n != 1 {
			t.Errorf("gets of the range past the end = %d, want 1: no re-get", n)
		}
		if st := storeStats(t, e.s, id, pool.FetchHalf); st.Retries != (syncer.Retries{}) {
			t.Errorf("retries = %+v, want none", st.Retries)
		}
	})
}

// RFC 3 §7.2, "§2.4 wire bytes", the fetch's half: syncer_bytes_total counts
// the encoded bytes the store sent for a compressible block, never its
// decoded ones, and a get whose encoded bytes trickle below the floor trips
// it, though its chunks decode to far more than the floor over the interval;
// its retry resumes past the chunks yielded and trips too, and with the
// pool's one token spent the floor is reported. Counting decoded bytes, it
// would never trip.
func TestFetchWireBytes(t *testing.T) {
	prof.Watch(t, prof.Options{})
	const chunk = envMax // 1 MiB decoded
	lz4 := transform.Config{Name: "lz4"}
	t.Run("bytes are the encoded ones", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const chunks = 4
			e := newEnvOver(t, 1, 1, envMax, remote.ChecksumNone, lz4)
			e.register(t)
			p := blockOf(e.suite(t), 1, chunks, chunk)
			if err := p.Attempt(t.Context(), remote.Meter{}); err != nil {
				t.Fatalf("put through the codec = %v, want nil", err)
			}
			sent := uint64(e.mem.Load().Bytes) // a whole-block get sends the block
			if _, errs := drain(e.f.Fetch(t.Context(), p.Name, nil, p.Census())); len(errs) != 0 {
				t.Fatalf("Fetch yielded errors %v, want none", errs)
			}
			if got := e.storeStats(t).Bytes; got != sent {
				t.Errorf("bytes = %d, want the %d encoded bytes the store sent", got, sent)
			}
			if sent >= chunks*chunk {
				t.Fatalf("the stored block is %d bytes, want it compressed below its %d decoded", sent, chunks*chunk)
			}
		})
	})
	t.Run("wire bytes below the floor fail on it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// The block's wire bytes are spread over spread, a chunk every
			// 5.5 s, inside the first-byte bound, so its decoded bytes move
			// well above the floor while its wire bytes trickle, and each try
			// runs past the floor's window.
			const (
				chunks = 16
				spread = 88 * time.Second
			)
			e := newEnvOver(t, 1, 1, envMax, remote.ChecksumNone, lz4)
			rec, f, id := e.recorded(t)
			cs := chunksOfSize(1, chunks, chunk)
			name, ranges, census := e.putStored(t, cs)
			wire := e.mem.Load().Bytes
			if rate := int64(chunks*chunk) * int64(time.Second) / int64(spread); rate <= pool.FloorRate {
				t.Fatalf("decoded rate %d B/s, want it above the floor's %d", rate, pool.FloorRate)
			}
			if wire >= pool.FloorRate*int64(pool.FloorSlots) {
				t.Fatalf("wire bytes %d, want them below what the floor moves over its window", wire)
			}
			defer e.w.Inject(memory.Rule{Op: "get", Name: name}, memory.Link(e.clock, 0, spread/time.Duration(wire)))()

			got, errs := drain(f.Fetch(t.Context(), name, nil, census))

			if len(errs) != 1 || !errors.Is(errs[0], remote.ErrTransient) || !strings.Contains(errs[0].Error(), "below the throughput floor") {
				t.Fatalf("Fetch of wire bytes below the floor yielded %d chunks and %v, want a floor trip wrapping remote.ErrTransient", len(got), errs)
			}
			if len(got) == 0 || len(got) >= chunks || !sameChunks(got, cs[:len(got)]) {
				t.Errorf("Fetch yielded chunks %x, want a strict prefix of the block's, each once", hashes(got))
			}
			// The resumed try's first byte is a chunk's body, later than the
			// first try's header byte, so the slow-tail rule cuts it once,
			// before its first byte, and its retry asks for the same chunks.
			asked := rec.asked()
			if len(asked) != 3 || asked[0] != nil || !slices.Equal(asked[1], asked[2]) || !slices.Equal(asked[1], ranges[len(ranges)-len(asked[1]):]) {
				t.Fatalf("Fetch asked the store for %v, want the whole block, then twice the chunks after those its first try yielded", asked)
			}
			if resumed := chunks - len(asked[1]); resumed < 1 || resumed >= len(got) {
				t.Errorf("the retry resumed at chunk %d, want past the first try's chunks and before the %d yielded", resumed, len(got))
			}
			if st := storeStats(t, e.s, id, pool.FetchHalf); st.Retries != (syncer.Retries{Floor: 1, SlowTail: 1}) {
				t.Errorf("retries = %+v, want one floor retry before the pool's one token ran out, and the resumed try's slow tail", st.Retries)
			}
		})
	})
}

// A joined caller of an encrypted block's ranged fetch is yielded every chunk
// after the starter left in the retry's backoff and cleared its census: the
// flight reads its own copy (a flight that reads the starter's census decodes
// the retry's bodies against none, and fails them as corrupt).
func TestStarterClearingItsCensusBreaksNoJoinersRetry(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		k := keystest.NewMemory()
		k.Give(codecNS, keys.KindDataKey, "data-key-1", bytes.Repeat([]byte{9}, dataKeyLen))
		e := newCodecChain(t, smallMax, remote.ChecksumNone, []transform.Config{{Name: "aes-gcm"}}, k)
		startEnv(t, e, 1, 1, slog.New(slog.DiscardHandler))
		cs := blockChunks(1)
		name, ranges, census := e.putStored(t, cs)
		_, f, _ := e.recorded(t)
		undo, _ := e.faults(t).Fail(remote.DirGet, remote.ErrTransient, 1)
		defer undo()
		mine := slices.Clone(census)
		ctx, cancel := context.WithCancel(t.Context())
		starter := fetchAsync(f.Fetch(ctx, name, ranges, mine))
		synctest.Wait() // its first try failed, its backoff running
		joiner := fetchAsync(f.Fetch(t.Context(), name, ranges, census))
		synctest.Wait()
		cancel()
		<-starter
		clear(mine)
		if res := <-joiner; len(res.errs) != 0 || !sameChunks(res.cs, cs) {
			t.Errorf("the joiner was yielded %x and %v once the starter cleared its census, want every chunk and no error", hashes(res.cs), res.errs)
		}
	})
}
