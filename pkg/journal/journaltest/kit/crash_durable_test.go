package kit

import "testing"

// A write a reordered crash keeps is written into the file image and its
// undo log cleared, so a later crash must not lose it.
func TestReorderedSurvivorsAreDurable(t *testing.T) {
	for seed := range uint64(16) {
		s := newSeam(t)
		f := create(t, s, "seg")
		write(t, f, "aaaa", 0)
		syncFile(t, f)
		write(t, f, "bbbb", 4)

		crash(t, s, Reordered(seed))
		first := onDisk(t, s, "seg")
		crash(t, s)
		if second := onDisk(t, s, "seg"); first != second {
			t.Fatalf("seed %d: after the reordered crash %q, after the next crash %q", seed, first, second)
		}
	}
}

// A torn write a crash keeps is in the file image too, cut to its first
// bytes, so a later crash keeps it as well.
func TestTornSurvivorsAreDurable(t *testing.T) {
	for _, n := range []int{0, 1, 2, 4} {
		s := newSeam(t)
		f := create(t, s, "seg")
		write(t, f, "aaaa", 0)
		syncFile(t, f)
		write(t, f, "bbbb", 4)

		crash(t, s, Torn(n))
		first := onDisk(t, s, "seg")
		crash(t, s)
		if second := onDisk(t, s, "seg"); first != second {
			t.Fatalf("torn %d: after the torn crash %q, after the next crash %q", n, first, second)
		}
	}
}
