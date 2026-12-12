package sched_test

import "testing"

// fuzzSteps bounds one input's run, as the property test bounds a sequence.
const fuzzSteps = 1000

// FuzzSched decodes a byte string into a run, its configuration, stores and
// steps (arrivals, classes, sizes, cancellations, ends with their held time,
// flows opened and closed, stores added and removed), applies it to the
// scheduler and to the reference model, and fails on the first step where
// they disagree or an invariant breaks.
func FuzzSched(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0, 7, 0, 3, 0, 1, 0, 2, 0, 10, 0, 40, 0, 20, 0, 60, 0, 70})

	f.Fuzz(func(t *testing.T, data []byte) {
		src := &byteSource{b: data}
		if err := newRun(src).steps(fuzzSteps, src.done); err != nil {
			t.Fatal(err)
		}
	})
}
