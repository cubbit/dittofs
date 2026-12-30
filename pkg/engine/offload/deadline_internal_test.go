package offload

import (
	"testing"
	"time"
)

// RFC 8 §6.3 O1, RFC 3 §2.4: a put is bounded by the maximum age, its wait in
// the syncer's queue, plus its bytes at 64 KiB/s. A bound that dropped either
// term, or took another rate, fails a row.
func TestPutDeadlineIsTheMaximumAgePlusTheFloorTime(t *testing.T) {
	const kibi = 1 << 10
	for _, r := range []struct {
		maxAge time.Duration
		size   int64
		want   time.Duration
	}{
		{time.Minute, 0, time.Minute},
		{time.Minute, 64 * kibi, time.Minute + time.Second},
		{0, 640 * kibi, 10 * time.Second},
		{5 * time.Minute, 4 << 20, 5*time.Minute + 64*time.Second},
	} {
		if got := putDeadline(r.maxAge, r.size); got != r.want {
			t.Errorf("putDeadline(%v, %d) = %v, want %v", r.maxAge, r.size, got, r.want)
		}
	}
}
