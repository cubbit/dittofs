package sched_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/syncer/pool/internal/sched"
)

// Two inputs FuzzSched minimised to failures while the model was built,
// replayed as recorded steps so they do not depend on how a byte string is
// decoded into steps.

func TestFuzzCrasherShortRun(t *testing.T) {
	cfg := sched.Config{Pool: 8, Cap: 6, QueueLen: 32, Waiters: 64, MaxBlock: 77873}
	ops := []op{
		{opAddStore, 65536, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opAddFlow, 1, 0, 0},
		{opNext, 0, 0, 0},
		{opAdd, 1, 0, 77874},
		{opNext, 0, 0, 0},
		{opAddFlow, 1, 0, 0},
		{opNext, 0, 0, 0},
		{opAdd, 1, 0, 77874},
		{opAdd, 1, 0, 77874},
		{opNext, 0, 0, 0},
		{opAdd, 2, 0, 77874},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
	}

	if r := replay(cfg, ops); r.err != nil {
		t.Fatal(r.err)
	}
}

func TestFuzzCrasherSmallQueues(t *testing.T) {
	cfg := sched.Config{Pool: 7, Cap: 5, QueueLen: 3, Waiters: 8, MaxBlock: 2840625}
	ops := []op{
		{opAddStore, 268435456, 0, 0},
		{opAddStore, 65536, 0, 0},
		{opAddFlow, 1, 0, 0},
		{opAdd, 1, 0, 2840626},
		{opNext, 0, 0, 0},
		{opAdd, 1, 0, 2840626},
		{opAdd, 1, 0, 2840626},
		{opAddFlow, 1, 0, 0},
		{opAdd, 1, 0, 2840626},
		{opNext, 0, 0, 0},
		{opAddFlow, 1, 0, 0},
		{opAddFlow, 1, 0, 0},
		{opAddFlow, 1, 0, 0},
		{opAdd, 4, 1, 2840626},
		{opAdd, 5, 1, 2840626},
		{opNext, 0, 0, 0},
		{opDone, 0, 0, 0},
		{opAddStore, 65536, 0, 0},
		{opAddFlow, 1, 0, 0},
		{opAdd, 4, 0, 0},
		{opAdd, 1, 0, 2840626},
		{opAdd, 1, 0, 2840626},
		{opCloseFlow, 6, 0, 0},
		{opNext, 0, 0, 0},
		{opAdd, 4, 1, 2840626},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opAdd, 4, 0, 2840626},
		{opSetRate, 1, 65536, 0},
		{opNext, 0, 0, 0},
		{opAdd, 4, 0, 2840626},
		{opDone, 1, 0, 0},
		{opNext, 0, 0, 0},
		{opCloseFlow, 5, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opCloseFlow, 1, 0, 0},
		{opNext, 0, 0, 0},
		{opDone, 10, 0, 0},
		{opNext, 0, 0, 0},
		{opCloseFlow, 2, 0, 0},
		{opNext, 0, 0, 0},
		{opAddFlow, 2, 0, 0},
		{opNext, 0, 0, 0},
		{opRemoveStore, 3, 0, 0},
		{opAdd, 3, 0, 2840626},
		{opAddFlow, 1, 0, 0},
		{opRemove, 9, 0, 0},
		{opAdd, 4, 1, 2840626},
		{opAdd, 7, 1, 2840626},
		{opDone, 4, 31580248, 0},
		{opDone, 6, 0, 0},
		{opSetRate, 1, 134217728, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
		{opNext, 0, 0, 0},
	}

	if r := replay(cfg, ops); r.err != nil {
		t.Fatal(r.err)
	}
}

// corpusInput reads the byte string of one file of FuzzSched's corpus.
func corpusInput(t *testing.T, path string) []byte {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	lines := strings.SplitN(string(raw), "\n", 3)
	if len(lines) < 2 {
		t.Fatalf("%s: %d lines, want a header and a value", path, len(lines))
	}

	q, err := strconv.Unquote(strings.TrimSuffix(strings.TrimPrefix(lines[1], "[]byte("), ")"))
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}

	return []byte(q)
}

// seedsReach runs each seed of FuzzSched's corpus matching glob, with the
// join steps drawn when joins, fails unless each draws every step of kinds,
// and returns the runs by path.
func seedsReach(t *testing.T, glob string, joins bool, kinds ...opKind) map[string]*run {
	t.Helper()

	paths, err := filepath.Glob(filepath.Join("testdata", "fuzz", "FuzzSched", glob))
	if err != nil || len(paths) == 0 {
		t.Fatalf("seeds %s: %v, %v; want some", glob, paths, err)
	}

	runs := map[string]*run{}

	for _, p := range paths {
		src := &byteSource{b: corpusInput(t, p)}
		r := newRun(src)
		r.joins = joins
		if err := r.steps(fuzzSteps, src.done); err != nil {
			t.Fatalf("%s: %v", p, err)
		}

		n := map[opKind]int{}
		for _, o := range r.ops {
			n[o.kind]++
		}

		for _, k := range kinds {
			if n[k] == 0 {
				t.Errorf("%s: no %s step, want at least one", p, opNames[k])
			}
		}

		runs[p] = r
	}

	return runs
}

// Each throttle seed of FuzzSched's corpus decodes to a run that throttles,
// requeues and releases, so the corpus reaches the steps it was added for
// however the decoding changes.
func TestThrottleSeedsReachTheirSteps(t *testing.T) {
	seedsReach(t, "seed-throttle-*", false, opThrottle, opRequeue, opRelease)
}

// A flow on its ring in debt, kept there because it still covers its 0-byte
// head, has a full-size entry released to its head: it is judged again and
// parks, in every class. Left on its ring it sits more than a quantum in debt,
// which the model's S22 placement check catches.
func TestReleaseRejudgesFlowInDebt(t *testing.T) {
	for _, c := range []sched.Class{sched.Demand, sched.Background, sched.Speculation} {
		const size = 3000000
		cfg := sched.Config{Pool: 8, Cap: 6, QueueLen: 32, Waiters: 64, MaxBlock: size}
		ops := []op{
			{opAddStore, 1 << 20, 0, 0},
			{opAddFlow, 1, 0, 0},
			{opAdd, 1, int64(c), size},
			{opAdd, 1, int64(c), 0},
			{opAdd, 1, int64(c), size},
			{opNext, 0, 0, 0},
			{opNext, 0, 0, 0},
			{opNext, 0, 0, 0},
			{opRequeue, 2, 0, 0},
			{opRequeue, 1, 0, 0},
			{opRelease, 1, 0, 0},
		}

		r := replay(cfg, ops)
		if r.err == nil {
			x := r.entry(0)
			r.doDone(x, 2*x.charge)
			r.check()
			r.doRelease(r.ents[2])
			r.check()
		}

		if r.err != nil {
			t.Errorf("%s: %v", className(c), r.err)
		}
	}
}

// Each join seed of FuzzSched's corpus decodes, with the join steps drawn, to
// a run that joins past its flow's cap, leaves, re-homes and promotes, so the
// corpus reaches the steps it was added for however the decoding changes.
func TestJoinSeedsReachTheirSteps(t *testing.T) {
	converted, unconverted := 0, 0

	for p, r := range seedsReach(t, "seed-join-*", true, opJoin, opLeave, opRehome, opPromote) {
		if r.m.capJoins == 0 {
			t.Errorf("%s: no join met its flow's cap, want at least one", p)
		}

		converted, unconverted = converted+r.m.convertedRequeues, unconverted+r.m.unconvertedRequeues
	}

	if converted == 0 || unconverted == 0 {
		t.Errorf("join seeds requeue %d converted entries and %d joined after dispatch, want some of each", converted, unconverted)
	}
}
