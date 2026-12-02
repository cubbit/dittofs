package nfs

import (
	"testing"
	"time"
)

// The host clock's elapsed read counts from its origin, the one every clock
// shares, a zero one included: it is the reading the lease limiter charges on,
// and a reading that sat still would renew each client's lease once and never
// again. No wall wait proves it: the read lies between two reads of the time
// since the origin, under an hour for an origin set when the process started.
func TestHostClockElapsedCountsFromItsOrigin(t *testing.T) {
	before := time.Since(hostOrigin)
	got := hostClock{}.Elapsed()
	after := time.Since(hostOrigin)

	if got < before || got > after || after > time.Hour {
		t.Fatalf(
			"Elapsed is %v, want it from %v to %v, the time since the origin, and under an hour",
			got, before, after,
		)
	}
}
