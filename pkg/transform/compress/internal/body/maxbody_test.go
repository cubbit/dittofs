package body

import "testing"

// MaxBody is the longest body Applies accepts, at every n up to 4 KiB and at
// a few larger ones, and no body applies to an empty chunk. Catches a
// destination one byte too short, which declines a body that would apply, or
// one too long, which writes one that does not.
func TestMaxBody(t *testing.T) {
	if m := MaxBody(0); m != 0 || Applies(0, m) {
		t.Errorf("MaxBody(0) = %d and Applies(0, %d) = %v, want 0 and false", m, m, Applies(0, m))
	}

	ns := []int{1 << 16, 1<<20 - 1, 1 << 20, 16 << 20}
	for n := 1; n <= 4096; n++ {
		ns = append(ns, n)
	}

	for _, n := range ns {
		if m := MaxBody(n); !Applies(n, m) || Applies(n, m+1) {
			t.Errorf("MaxBody(%d) = %d, but Applies(%d, %d) = %v and Applies(%d, %d) = %v, want true and false",
				n, m, n, m, Applies(n, m), n, m+1, Applies(n, m+1))
		}
	}
}
