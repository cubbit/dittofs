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
// flows opened and closed, stores added and removed), applies it to the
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

// The FuzzSched seeds this fix committed reach the credit rules they were
// found on: each replays to a park that owes a flow its release round, or a
// turn that takes no second quantum in a round already credited.
func TestFuzzSeedsReachTheCreditRules(t *testing.T) {
	for _, name := range []string{"4745059b13ec87c3", "5db4edc6ccf48be6"} {
		raw, err := os.ReadFile(filepath.Join("testdata", "fuzz", "FuzzSched", name))
		if err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}

		// A corpus file is a header line, then []byte("...") quoted as Go.
		line := strings.TrimSpace(strings.SplitN(string(raw), "\n", 2)[1])
		data, err := strconv.Unquote(strings.TrimSuffix(strings.TrimPrefix(line, "[]byte("), ")"))
		if err != nil {
			t.Fatalf("seed %s: decoding %q: %v", name, line, err)
		}

		src := &byteSource{b: []byte(data)}
		r := newRun(src)
		if err := r.steps(fuzzSteps, src.done); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}

		if r.m.owes == 0 && r.m.paidSkips == 0 {
			t.Errorf("seed %s: no park owed a round and no turn skipped a second quantum; want one of the two", name)
		}
	}
}
