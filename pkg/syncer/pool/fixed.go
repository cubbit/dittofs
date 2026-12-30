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

// The detach bound: a caller of a fetch that has not taken the next chunk
// within it, while another caller of the fetch waits, is detached (RFC 3
// §4.3, §2.10).
const detachBound = 5 * time.Second

// detachedMultiple is the detached-buffer cap, the chunk buffers detached
// callers may hold in a half, in multiples of the pool (RFC 3 §2.2, §2.10).
const detachedMultiple = 1

// The verification re-gets of one fetch transfer: a chunk that fails
// verification is got again once, within the retry bound, before the fetch
// reports it (RFC 3 §2.4).
const maxVerifyRegets = 1

// The retry backoff: full jitter in [0, min(backoffCap, backoffBase × 2^attempt)].
const (
	backoffBase = 100 * time.Millisecond
	backoffCap  = 5 * time.Second

	// backoffMaxShift is the shift that reaches the cap: 100 ms << 6 = 6.4 s > 5 s.
	backoffMaxShift = 6
)

// The per-store and per-flow cap: three quarters of the pool, rounded down, at
// least one worker and, with a pool of more than one, at most the pool less
// one (RFC 3 §2.10). The cap binds only while another store, or another flow
// on the store, has work waiting in the class being served.
const (
	capNum = 3
	capDen = 4
)

// workerCap is the cap of a half of pool workers.
func workerCap(pool int) int {
	c := pool * capNum / capDen
	if pool > 1 {
		c = min(c, pool-1)
	}
	return max(c, 1)
}

// queueMultiple is a flow's queue length per class, and waiterMultiple the
// half's waiter bound, each in multiples of the pool (RFC 3 §2.10).
const (
	queueMultiple  = 4
	waiterMultiple = 8
)

// defaultRate is a store's per-worker rate in each direction before its first
// transfer is folded into its estimate: 20 MiB/s, a 4 MiB block in about
// 200 ms (RFC 3 §2.10's quantum).
//
// decision: a guess, not a measurement. It seeds the estimate's means as the
// bytes this rate moves in seedWindow, whatever the block size, so the first
// folded transfer moves them by one eighth like any other rather than
// replacing them. One failed first transfer, a byte then a 30 s hang, leaves
// (7/8 × R × 1 s) / (7/8 × 1 s + 30 s / 8), about R / 5.3, at any
// configuration, not 1 B/s. A store whose first transfers are charged far off
// is the evidence to seed it from the link instead. Its cost is warm-up: at a
// 1 MiB block the seed weighs about 20 blocks, so about 22 transfers pass
// before real data outweighs it, and a store moving about 100 MiB/s reaches
// half its true rate only after about 31 folds. The correction at each end
// repays every charge, so only fairness between rounds is skewed meanwhile.
const defaultRate = 20 << 20

// seedWindow is the worker-time the estimate's seeded means stand for.
const seedWindow = time.Second

// The retry budget: a bucket per store and direction holding the half's pool
// size in tokens, counted in tenths, a quarter of it a reserve only
// demand retries may spend; an error retry takes one token and a transfer that
// succeeds without an error retry returns a tenth of one (RFC 3 §2.4, §2.10).
const (
	tokenTenths  = 10 // tenths in one token
	refundTenths = 1  // the 0.1 a clean success returns
	reserveDen   = 4  // the reserve is capacity / reserveDen
)

// The slow-tail retry: a first byte later than the tailPercentile-th
// percentile of the store's first-byte times in that direction over
// tailWindow is retried, at most the larger of one and tailSharePercent of the
// transfers dispatched over the same window (RFC 3 §2.4, §2.10).
const (
	tailWindow       = 60 * time.Second
	tailPercentile   = 90
	tailSharePercent = 5

	// tailSlots is the window in seconds.
	tailSlots = int(tailWindow / time.Second)

	// tailSamplesPerWorker bounds each of tail's rings, per worker of the
	// half's pool: samplesPerSecond a second over the window.
	samplesPerSecond     = 5
	tailSamplesPerWorker = tailSlots * samplesPerSecond
)

// percent is the unit a percentage is a share of.
const percent = 100

// The throughput floor: floorRate over floorWindow, judged on the store's
// aggregate per direction; a transfer moving no byte over the window has
// stalled, and one under 1/trickleDen of its store's mean per-transfer rate
// trickles (RFC 3 §2.4, §2.10).
const (
	floorRate   = 64 << 10 // bytes a second
	floorWindow = 30 * time.Second

	// floorSlot is one slot of the window, the watchdog's step; floorSlots
	// is the window in slots, and floorBytes the bytes the floor moves over it.
	floorSlot  = time.Second
	floorSlots = int(floorWindow / floorSlot)
	floorBytes = floorRate * int64(floorSlots)

	trickleDen = 4
)

// firstByteBound is the first-byte bound, per direction: for a put from its
// try's start to the first body byte accepted, and again from the last body
// byte sent to the acknowledgement (RFC 3 §2.4, §2.10).
const firstByteBound = 10 * time.Second

// Store health: each store and direction is probed every probeInterval; one
// that turns unhealthy is re-admitted no sooner than probeInterval ×
// 2^(n−1), at most readmitCap, after it turned, n rising on a turn within
// retripWindow of its last re-admission or with ErrDenied; and it also turns
// unhealthy once every counting transfer over failureWindow failed (RFC 3
// §2.8, §2.10).
const (
	probeInterval = 5 * time.Second
	readmitCap    = 15 * time.Minute
	retripWindow  = 60 * time.Second
	failureWindow = 30 * time.Second
)
