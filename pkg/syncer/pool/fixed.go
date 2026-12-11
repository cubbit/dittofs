package pool

import "time"

// The fixed values of RFC 3 §2.10 the syncer reads. None is a setting.
//
// decision: each value was chosen from round-trip arithmetic for a 4 MiB
// block on a working link, not measured on a service (RFC 3 §2.10). A store
// or link a value is wrong for is a bug to fix here, not a knob for an
// operator; RFC 3 §2.10 names the measurements that would move each one.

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

	// backoffMaxShift is the shift that reaches the cap: 100 ms << 6 = 6.4 s > 5 s.
	backoffMaxShift = 6
)
