package pool

import (
	"encoding/binary"
	"errors"
	"hash/fnv"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
)

// retryKind is how an ended try may be retried.
type retryKind uint8

const (
	noRetry        retryKind = iota // the call fails with the try's error
	errorRetry                      // retried within the four-attempt bound, taking a budget token
	throttledRetry                  // retried after backoff within the eight-throttled bound, taking no token
	slowTailRetry                   // retried once, counted as an error attempt, taking no token
	verifyRetry                     // a fetch's re-get of a chunk that failed verification: once, counted as an error attempt, taking no token
)

// verdict is what one ended try says: how it may be retried, whether it counts
// toward its direction's health (RFC 3 §2.8), and the cause health keeps.
type verdict struct {
	retry  retryKind
	counts bool
	cause  error // a *remote.DeniedError, remote.ErrDenied for a denial without one, remote.ErrTransient or remote.ErrCorrupt; nil when uncounted
}

// classify reads a try's error as RFC 3 §1.3's table does, over RFC 4's error
// set. ErrThrottled is matched before ErrTransient, which it wraps, and
// ErrMalformed before ErrCorrupt. A get's ErrCorrupt is a verification
// re-get, uncounted toward health: a byte flipped in transit says nothing
// about the store (RFC 3 §2.4). A whole-block get's header or name refusal
// is ErrCorrupt too, and is re-got like a chunk: a flipped header byte fails
// it the same way. Any other error, a local failure or a
// transform's material error, is neither retried nor counted, and the caller
// returns it as it is. So is a context's ending, which is right only for the
// caller's ctx: a try the syncer ends itself, at the first-byte bound, the
// floor or a slow tail, also returns ctx.Err(), and the caller gives that try
// the verdict of the rule that ended it rather than classifying its error.
func classify(err error, d remote.Direction) verdict {
	switch {
	case errors.Is(err, remote.ErrThrottled):
		return verdict{retry: throttledRetry}
	case errors.Is(err, remote.ErrTransient):
		return verdict{retry: errorRetry, counts: true, cause: remote.ErrTransient}
	case errors.Is(err, remote.ErrDenied):
		var de *remote.DeniedError
		if errors.As(err, &de) {
			return verdict{counts: true, cause: de}
		}
		return verdict{counts: true, cause: remote.ErrDenied}
	// decision: ErrMalformed fails the call at once in either direction. It
	// names a recorded range past a stored block's end, which neither a re-get
	// nor a re-put cures, so it is not the put's in-transit ErrCorrupt and says
	// nothing about the path to the store. Only the codec's reads raise it;
	// revisit if a put ever reports it.
	case errors.Is(err, remote.ErrMalformed):
		return verdict{}
	case errors.Is(err, remote.ErrCorrupt) && d == remote.DirPut:
		return verdict{retry: errorRetry, counts: true, cause: remote.ErrCorrupt}
	case errors.Is(err, remote.ErrCorrupt):
		return verdict{retry: verifyRetry}
	}

	return verdict{}
}

// tries counts a transfer's ended attempts by kind: those ended by an error,
// a slow tail or a failed verification, and those ended by throttling, each
// under its own bound, whether the transfer's one slow-tail retry was taken,
// and its verification re-gets (RFC 3 §2.4).
type tries struct {
	errors, throttled, verify int
	slowTail                  bool
}

// slowTailAllowed reports, changing nothing, whether a slow try may be ended
// and retried: the transfer has taken no slow-tail retry and has an error
// attempt left. The slow-tail rule asks it before it cancels a try; when it
// is false the caller keeps waiting on the try, under the floor and the
// first-byte bound, and does not end the transfer.
func (t tries) slowTailAllowed() bool {
	return !t.slowTail && t.errors+1 < maxErrorAttempts
}

// next records an attempt ended with retry kind k and reports whether another
// attempt may follow: the second to fourth after error, slow-tail and
// verification endings, and the second to eighth after throttled ones,
// counted apart; a slow tail is retried at most once per transfer, and a
// failed verification maxVerifyRegets times (RFC 3 §2.4). A slow tail is
// recorded only after slowTailAllowed said yes, so its refusal here never
// ends a transfer.
func (t *tries) next(k retryKind) bool {
	switch k {
	case verifyRetry:
		if t.verify == maxVerifyRegets {
			return false
		}
		t.verify++
		t.errors++
		return t.errors < maxErrorAttempts
	case slowTailRetry:
		if t.slowTail {
			return false
		}
		t.slowTail = true
		fallthrough
	case errorRetry:
		t.errors++
		return t.errors < maxErrorAttempts
	case throttledRetry:
		t.throttled++
		return t.throttled < maxThrottledAttempts
	}

	return false
}

// backoff is the wait before an error, throttled or slow-tail retry: a
// full-jitter draw in [0, min(5 s, 100 ms × 2^attempt)], attempt counting from
// one the error attempts for an error or slow-tail retry, which share them,
// and the throttled attempts for a throttled one; an attempt below zero is
// read as zero. A verification re-get waits none.
//
// decision: the draw is FNV-1a 64 over the store, the block name, the retry
// kind and the attempt, with no random source, so the same inputs wait the
// same time on every run. The block name spreads transfers of one store that
// failed together; two concurrent gets of one block on one store share their
// delays until the fetch single flight joins concurrent gets.
func backoff(store syncer.StoreID, name remote.Name, k retryKind, attempt int) time.Duration {
	attempt = max(attempt, 0)
	ceiling := min(backoffCap, backoffBase<<min(attempt, backoffMaxShift))

	var b [8]byte
	h := fnv.New64a()
	_, _ = h.Write(binary.LittleEndian.AppendUint64(b[:0], uint64(store)))
	_, _ = h.Write(name[:])
	_, _ = h.Write([]byte{byte(k)})
	_, _ = h.Write(binary.AppendVarint(b[:0], int64(attempt)))

	// The draw keeps 62 bits, so it and the ceiling are both non-negative int64s.
	return time.Duration(int64(h.Sum64()>>2) % int64(ceiling+1))
}
