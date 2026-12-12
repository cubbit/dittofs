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
	f.Add([]byte{0x7, 0x3, 0x0, 0x0, 0x1, 0x2, 0x2, 0x13, 0x14, 0x12, 0x46})

	f.Fuzz(func(t *testing.T, data []byte) {
		src := &byteSource{b: data}
		if err := newRun(src).steps(fuzzSteps, src.done); err != nil {
			t.Fatal(err)
		}
	})
}
