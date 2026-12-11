package pool

import "time"

// The fixed values of RFC 3 §2.10 the syncer reads. None is a setting: each
// stands under that section's decision note, which names the measurement that
// would move it.

// The retry bound: four attempts per transfer, the first and three retries,
// and apart from them up to eight attempts ended by throttling, the eighth
// reported (RFC 3 §2.4).
const (
	maxErrorAttempts     = 4
	maxThrottledAttempts = 8
)

// The retry backoff: full jitter in [0, min(backoffCap, backoffBase × 2^attempt)].
const (
	backoffBase = 100 * time.Millisecond
	backoffCap  = 5 * time.Second
)
