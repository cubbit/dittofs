package sched_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fuzzSteps bounds one input's run, as the property test bounds a sequence.
const fuzzSteps = 1000

// FuzzSched decodes a byte string into a run, its configuration, stores and
// steps (arrivals, classes, sizes, cancellations, ends with their held time,
// flows opened and closed, stores added and removed, throttling replies and
// recoveries, requeues and releases), applies it to the
// scheduler and to the reference model, and fails on the first step where
// they disagree or an invariant breaks.
func FuzzSched(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0x7, 0x3, 0x0, 0x0, 0x1, 0x2, 0x2, 0x13, 0x14, 0x12, 0x46})

	f.Fuzz(func(t *testing.T, data []byte) {
		src := &byteSource{b: data}
		if err := newRun(src).steps(fuzzSteps, src.done); err != nil {
			t.Fatal(err)
		}
	})
}

// The FuzzSched seeds this fix committed reach the rule each was found on:
// 4745059b13ec87c3 a park that owes a flow its release round, 5db4edc6ccf48be6
// a release at a flow's cap, which keeps no head's charge, cb6940b73d4a8173
// a cap release of a flow cumulative exempts, and 38aef34ef10dc96b a head
// removed from a parked flow.
func TestFuzzSeedsReachTheCreditRules(t *testing.T) {
	for _, tc := range []struct {
		name, rule string
		reached    func(r *run) int
	}{
		{"4745059b13ec87c3", "an owed park", func(r *run) int { return r.m.owes }},
		{"5db4edc6ccf48be6", "a release at a cap", func(r *run) int { return r.m.capReleases }},
		{"cb6940b73d4a8173", "an exempt release at a cap", func(r *run) int { return r.m.capExempt }},
		{"38aef34ef10dc96b", "a parked flow's head removed", func(r *run) int { return r.m.parkedHeads }},
	} {
		raw, err := os.ReadFile(filepath.Join("testdata", "fuzz", "FuzzSched", tc.name))
		if err != nil {
			t.Fatalf("seed %s: %v", tc.name, err)
		}

		// A corpus file is a header line, then []byte("...") quoted as Go.
		line := strings.TrimSpace(strings.SplitN(string(raw), "\n", 2)[1])
		data, err := strconv.Unquote(strings.TrimSuffix(strings.TrimPrefix(line, "[]byte("), ")"))
		if err != nil {
			t.Fatalf("seed %s: decoding %q: %v", tc.name, line, err)
		}

		src := &byteSource{b: []byte(data)}
		r := newRun(src)
		if err := r.steps(fuzzSteps, src.done); err != nil {
			t.Fatalf("seed %s: %v", tc.name, err)
		}

		if tc.reached(r) == 0 {
			t.Errorf("seed %s reaches %s 0 times, want at least once", tc.name, tc.rule)
		}
	}
}
