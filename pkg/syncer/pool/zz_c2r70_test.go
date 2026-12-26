package pool_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"math/rand/v2"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
)

// c2Step is what one get does: yield n chunks, then fail with err, or end
// whole when err is nil. before: a whole get fails ahead of its index.
type c2Step struct {
	n      int
	err    error
	before bool
}

type c2Script struct {
	syncer.Store
	steps []c2Step
	at    int
	left  [32]byte
}

var errC2Local = errors.New("c2: a local failure")

func (s *c2Script) Get(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census, m remote.Meter) iter.Seq2[remote.Chunk, error] {
	st := c2Step{n: 1 << 30}
	if s.at < len(s.steps) {
		st = s.steps[s.at]
	}
	s.at++
	return func(yield func(remote.Chunk, error) bool) {
		if len(want) == 0 && st.before && st.err != nil {
			yield(remote.Chunk{}, st.err)
			return
		}
		n := 0
		for ch, err := range s.Store.Get(ctx, name, want, census, m) {
			if err != nil {
				yield(ch, err)
				return
			}
			if n == st.n && st.err != nil {
				yield(remote.Chunk{Hash: ch.Hash}, st.err)
				return
			}
			n++
			if !yield(ch, nil) {
				return
			}
		}
		if st.err != nil {
			yield(remote.Chunk{}, st.err)
		}
	}
}

type c2Want struct {
	asked [][]remote.ChunkRange
	got   []remote.Chunk
	err   error
	hash  [32]byte
	r     syncer.Retries
}

// c2Model is RFC 3 §2.4 from its text: a fetch retry asks only for what was
// not delivered, a failed verification is re-got once, at most four attempts
// not counting throttled ones, at most eight throttled.
func c2Model(whole bool, want []remote.ChunkRange, cs []remote.Chunk, steps []c2Step) (w c2Want) {
	handed, tried, throttled, reget, indexed := 0, 0, 0, 0, false
	for i := 0; ; i++ {
		st := c2Step{n: 1 << 30}
		if i < len(steps) {
			st = steps[i]
		}
		askWhole := whole && !indexed
		if askWhole {
			w.asked = append(w.asked, nil)
		} else {
			w.asked = append(w.asked, want[handed:])
		}
		var hash [32]byte
		if !(askWhole && st.before && st.err != nil) {
			indexed = true
			n := min(st.n, len(want)-handed)
			w.got = append(w.got, cs[handed:handed+n]...)
			handed += n
			if handed < len(want) {
				hash = cs[handed].Hash
			}
		}
		if st.err == nil {
			w.err, w.hash = nil, [32]byte{} // an earlier try's error was retried away
			return w
		}
		w.err, w.hash = st.err, [32]byte{}
		if handed == len(want) && indexed {
			return w
		}
		switch {
		case errors.Is(st.err, remote.ErrThrottled):
			if throttled++; throttled == 8 {
				return w
			}
			w.r.Throttled++
		case errors.Is(st.err, remote.ErrTransient):
			if tried++; tried == 4 {
				return w
			}
			w.r.Transient++
		case errors.Is(st.err, remote.ErrCorrupt) && !errors.Is(st.err, remote.ErrMalformed):
			w.hash = hash
			if reget++; reget == 2 {
				return w
			}
			if tried++; tried == 4 {
				return w
			}
			w.r.Verify++
		default:
			w.hash = hash
			return w
		}
	}
}

func TestC2ResumeModel(t *testing.T) {
	kinds := []error{remote.ErrTransient, remote.ErrTransient, remote.ErrThrottled, remote.ErrThrottled, remote.ErrThrottled, remote.ErrCorrupt, remote.ErrCorrupt, remote.ErrMalformed, remote.ErrNotFound, errC2Local}
	seen := map[string]int{}
	for seed := range uint64(1500) {
		r := rand.New(rand.NewPCG(seed, 7))
		synctest.Test(t, func(t *testing.T) {
			e := newEnv(t, 1, 16, smallMax)
			block := chunksOfSize(int(seed%200)+1, 1+r.IntN(12), 300+r.IntN(500))
			name, ranges, census := e.putStored(t, block)
			whole := r.IntN(2) == 0
			want, cs := ranges, block
			ask := []remote.ChunkRange(nil)
			if !whole {
				want, cs = nil, nil
				for range 1 + r.IntN(14) { // any order, repeats and gaps
					i := r.IntN(len(ranges))
					want, cs = append(want, ranges[i]), append(cs, block[i])
				}
				ask = want
			}
			var steps []c2Step
			for range r.IntN(14) {
				err := kinds[r.IntN(len(kinds))]
				steps = append(steps, c2Step{n: r.IntN(4), err: fmt.Errorf("c2 step %d: %w", len(steps), err), before: r.IntN(4) == 0})
			}
			script := &c2Script{Store: e.codec, steps: steps}
			rec := &wantsRecorder{Store: script}
			id := registerStore(t, e.s, "c2", rec)
			f := openFlow(t, e.s, id)
			exp := c2Model(whole, want, cs, steps)
			var got []remote.Chunk
			var errs []error
			var hash [32]byte
			for c, err := range f.Fetch(t.Context(), name, ask, census) {
				if err != nil {
					errs, hash = append(errs, err), c.Hash
					continue
				}
				got = append(got, remote.Chunk{Hash: c.Hash, Bytes: bytes.Clone(c.Bytes)})
			}
			desc := fmt.Sprintf("seed %d whole %v want %d steps %v", seed, whole, len(want), steps)
			if !sameChunks(got, exp.got) {
				t.Errorf("%s: %d chunks %x, want %d %x", desc, len(got), hashes(got), len(exp.got), hashes(exp.got))
			}
			if asked := rec.asked(); !askedAre(asked, exp.asked) {
				t.Errorf("%s: asked %v, want %v", desc, asked, exp.asked)
			}
			switch {
			case exp.err == nil && len(errs) != 0:
				t.Errorf("%s: errors %v, want none", desc, errs)
			case exp.err != nil && (len(errs) != 1 || !errors.Is(errs[0], exp.err)):
				t.Errorf("%s: errors %v, want one %v", desc, errs, exp.err)
			case exp.err != nil && hash != exp.hash:
				t.Errorf("%s: error %v with hash %x, want %x", desc, errs[0], hash, exp.hash)
			}
			st := storeStats(t, e.s, id, pool.FetchHalf)
			if st.Retries != exp.r {
				t.Errorf("%s: retries %+v, want %+v", desc, st.Retries, exp.r)
			}
			k := "ok"
			if exp.err != nil {
				k = errors.Unwrap(exp.err).Error()
			}
			seen[fmt.Sprintf("%s after %d gets", k, min(len(exp.asked), 6))]++
		})
	}
	ks := make([]string, 0, len(seen))
	for k, n := range seen {
		ks = append(ks, fmt.Sprintf("%s: %d", k, n))
	}
	slices.Sort(ks)
	t.Logf("INFO %v", ks)
}

// A get of two runs, throttled between them: the retry asks for the second
// run alone.
func TestC2ThrottledBetweenRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, 1, 1, smallMax)
		cs := chunksOfSize(3, 6, 700)
		name, ranges, census := e.putStored(t, cs)
		script := &c2Script{Store: e.codec, steps: []c2Step{{n: 2, err: remote.ErrThrottled}}}
		rec := &wantsRecorder{Store: script}
		f := openFlow(t, e.s, registerStore(t, e.s, "c2", rec))
		want := []remote.ChunkRange{ranges[0], ranges[1], ranges[4], ranges[5]}
		got, errs := drain(f.Fetch(t.Context(), name, want, census))
		if len(errs) != 0 || !sameChunks(got, []remote.Chunk{cs[0], cs[1], cs[4], cs[5]}) {
			t.Errorf("got %x, %v", hashes(got), errs)
		}
		if asked := rec.asked(); !askedAre(asked, [][]remote.ChunkRange{want, want[2:]}) {
			t.Errorf("asked %v", asked)
		}
	})
}

// c2Lends lends its index for the call only, as remote.Meter.Index says: it
// overwrites the slice once the meter returned.
type c2Lends struct{ syncer.Store }

func (s c2Lends) Get(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census, m remote.Meter) iter.Seq2[remote.Chunk, error] {
	if index := m.Index; index != nil {
		m.Index = func(rs []remote.ChunkRange) {
			lent := slices.Clone(rs)
			index(lent)
			clear(lent)
		}
	}
	return s.Store.Get(ctx, name, want, census, m)
}

// A whole-block get cut after its first chunk resumes from the index though
// the store reuses the slice it reported it in.
func TestC2IndexIsLent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, 1, 1, smallMax)
		cs := chunksOfSize(4, 4, 700)
		name, _, census := e.putStored(t, cs)
		f := openFlow(t, e.s, registerStore(t, e.s, "c2", &c2Script{Store: c2Lends{e.codec}, steps: []c2Step{{n: 1, err: remote.ErrTransient}}}))
		if got, errs := drain(f.Fetch(t.Context(), name, nil, census)); len(errs) != 0 || !sameChunks(got, cs) {
			t.Errorf("got %x, %v; want %x", hashes(got), errs, hashes(cs))
		}
	})
}

// How long a re-get and an error retry wait, on the bubble's clock.
func TestC2WaitBeforeARetry(t *testing.T) {
	for _, err := range []error{remote.ErrCorrupt, remote.ErrTransient} {
		synctest.Test(t, func(t *testing.T) {
			e := newEnv(t, 1, 1, smallMax)
			cs := chunksOfSize(5, 4, 700)
			name, ranges, census := e.putStored(t, cs)
			f := openFlow(t, e.s, registerStore(t, e.s, "c2", &c2Script{Store: e.codec, steps: []c2Step{{n: 1, err: err}}}))
			start := time.Now()
			_, errs := drain(f.Fetch(t.Context(), name, ranges, census))
			t.Logf("INFO %v after chunk 0: %d errors, the retry waited %v", err, len(errs), time.Since(start))
		})
	}
}
