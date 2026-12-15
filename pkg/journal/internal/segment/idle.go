package segment

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// SealAdmission asks the headroom for one idle seal's marker and footer.
// drawn records the admitted draw against the segment the seal closed, and
// refund returns it when the seal wrote nothing. A non-nil error refuses
// the seal: the sealer skips the stream for this pass. A nil admission
// seals without accounting, the behaviour of a journal with no headroom.
type SealAdmission func() (drawn func(core.SegmentID), refund func(), err error)

// IdleSealer is the worker that seals early the active segment of any stream
// that has taken no append for core.IdleSealAge while holding more than its
// threshold beyond its last catalogued point (RFC 28 §3.1) — the rule that
// bounds the tail scan every open of an active segment pays. One per journal:
// it walks the journal's own streams on the clock it was handed, so a stream
// idles only by that clock's time, and a stream that never sees one is never
// sealed by it.
type IdleSealer struct {
	streams   *Streams
	clock     core.Clock
	threshold int64
	admit     func() error  // the read-only check; nil means writable (R89)
	seal      SealAdmission // the headroom's admission of the seal; nil accounts nothing
	// unread names the segments still holding a record no read returned,
	// which an idle seal must never seal — the seal marker would prove a
	// record synced that no read did (RFC 28 section 3.3's tail rule).
	// Nil seals as the sealer always did, the behaviour of a caller that
	// holds no unread records.
	unread func(core.SegmentID) bool
	log    *slog.Logger

	// decision: mu is a leaf lock over the worker's lifecycle flags alone,
	// none of the six domains RFC 1 §8.2 names. It guards started and
	// stopped, is never held across I/O or a stream call, and the stream
	// state the worker reads stays under each stream's own append domain.
	// Withdrawn the day the worker grows state another goroutine shares.
	mu      sync.Mutex // guards started, stopped, waiting, passCh, idleCh
	started bool
	stopped bool
	// waiting reports that the worker is blocked on its timer. idleCh is
	// closed and replaced when waiting or stopped changes, and passCh is
	// closed and replaced when a pass completes: together they let a test
	// wait for the pass an advance of the clock releases. Only the
	// conformance fixture reads them; the journal's own path does not.
	waiting bool
	idleCh  chan struct{}
	passCh  chan struct{}

	done chan struct{}
	stop sync.Once
	wg   sync.WaitGroup
}

// NewIdleSealer returns the idle sealer over streams, aging them on clock,
// sealing early the active segment of a stream that has taken no append for
// core.IdleSealAge while holding more than threshold beyond its last
// catalogued point. Neither bound is measured; both are constants of the
// implementation (RFC 28 §3.1), and the decision comment at the pass that
// uses them — pass is the one place both bounds meet — names what would
// overturn them.
//
// A nil streams or clock, or a negative threshold, is a caller bug and
// panics. A nil admit means the journal is writable; a nil seal accounts
// nothing; a nil log discards. The constructor installs the clock on every
// stream, so the idle stamp is live from construction: a stream that idled
// before the sealer existed counts as just active from the moment it starts
// being watched, never as stale. It does not start the goroutine — Start
// does, and Stop joins it.
func NewIdleSealer(streams *Streams, clock core.Clock, threshold int64, admit func() error, seal SealAdmission, unread func(core.SegmentID) bool, log *slog.Logger) *IdleSealer {
	if streams == nil {
		panic("segment: an idle sealer needs its streams")
	}
	if clock == nil {
		panic("segment: an idle sealer needs its clock")
	}
	if threshold < 0 {
		panic(fmt.Sprintf("segment: the idle-seal threshold %d is below 0, so no active segment could ever pass it", threshold))
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	for i := range streams.Len() {
		streams.Stream(i).watchIdle(clock)
	}
	return &IdleSealer{
		streams:   streams,
		clock:     clock,
		threshold: threshold,
		unread:    unread,
		admit:     admit,
		seal:      seal,
		log:       log,
		idleCh:    make(chan struct{}),
		passCh:    make(chan struct{}),
		done:      make(chan struct{}),
	}
}

// Start launches the worker. It is idempotent, and a no-op after Stop: a
// stopped sealer is joined for good, the segments it touched closing after
// it under the caller that stopped it (RFC 1 §8.7).
func (w *IdleSealer) Start() {
	w.mu.Lock()
	if w.started || w.stopped {
		w.mu.Unlock()
		return
	}
	// The worker is registered under mu, so a Stop racing Start cannot set
	// stopped, close done and return from its Wait before the worker it must
	// join exists. The goroutine starts under mu too: no lock of this domain
	// is held across anything but this bookkeeping — the pass it runs takes
	// the streams' own locks alone.
	w.started = true
	w.wg.Add(1)
	go w.run()
	w.mu.Unlock()
}

// Stop stops the worker and joins it: a seal in flight finishes before Stop
// returns (R70 — the caller stops the idle seal before the segments it
// touches are closed). A pass already running when Stop closes done is
// joined the same way — it does not check done again, so it may seal every
// stream still due in its turn; a pass that has not started cannot, for the
// worker checks done first at each turn's top as well. It returns at once
// before Start, and a second Stop is a no-op.
func (w *IdleSealer) Stop() {
	w.stop.Do(func() {
		w.mu.Lock()
		w.stopped = true
		if !w.waiting {
			close(w.idleCh)
			w.idleCh = make(chan struct{})
		}
		close(w.passCh)
		w.passCh = make(chan struct{})
		w.mu.Unlock()
		close(w.done)
	})
	w.wg.Wait()
}

// WaitPass waits until the worker is blocked on its timer and returns a
// channel closed when the pass that timer releases completes. A caller that
// advances the clock after it returns therefore waits for the pass its own
// advance woke, not for an earlier one. A stopped sealer returns a closed
// channel.
func (w *IdleSealer) WaitPass(ctx context.Context) (<-chan struct{}, error) {
	w.mu.Lock()
	for !w.waiting && !w.stopped {
		ch := w.idleCh
		w.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		w.mu.Lock()
	}
	defer w.mu.Unlock()
	if w.stopped {
		return closedPass, nil
	}
	return w.passCh, nil
}

// closedPass is the answer of a stopped sealer's WaitPass.
var closedPass = func() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// run is the worker's loop: one pass, then a wait for the pass's own next
// deadline on the clock, until Stop closes done. The done check at the top of
// each turn keeps a worker that was stopped while its previous wait was in
// flight from starting a pass a Stop already waited past.
//
// The wait is armed for what is left of the deadline when the pass returns,
// not for a span measured at the pass's readings: the clock may move while a
// pass seals, and a span armed from where it then stands would fall past the
// deadline. A clock that crosses the deadline between that reading and the
// arming would still set the timer late, so the worker reads it once more
// after arming and walks again at once when the deadline has passed.
func (w *IdleSealer) run() {
	defer w.wg.Done()
	for {
		select {
		case <-w.done:
			return
		default:
		}
		deadline := w.pass()
		w.mu.Lock()
		close(w.passCh)
		w.passCh = make(chan struct{})
		w.mu.Unlock()
		wake := w.clock.After(deadline - w.clock.Elapsed())
		if w.clock.Elapsed() >= deadline {
			continue
		}
		w.mu.Lock()
		w.waiting = true
		close(w.idleCh)
		w.mu.Unlock()
		select {
		case <-w.done:
			return
		case <-wake:
		}
		w.mu.Lock()
		w.waiting = false
		w.idleCh = make(chan struct{})
		w.mu.Unlock()
	}
}

// pass walks every stream once and returns the clock reading at which the
// worker should walk again. A stream past both bounds — idle for the age,
// holding more than the threshold beyond its last catalogued point — is sealed early
// unless the read-only check refuses it; a stream not due names the wait until
// it is.
//
// ponytail: one worker scans every stream on each wake, O(streams) per wake,
// with at most one wake per IdleSealAge plus one per distinct deadline. The
// upgrade, a deadline heap keyed by stream, is worth it when a profile shows
// the scan.
//
// decision: core.IdleSealAge here, and the threshold beside it in each
// stream's idleDue, are the idle seal's two bounds, and both are unmeasured
// constants (RFC 28 §3.1). They are long enough that a stream taking steady
// writes never seals early, and short enough that an idle tail is usually
// catalogued before a restart. They are overturned by active-segment scans
// dominating time to first read, or by a trickle workload whose early seals
// show up in footer writes. The core constant itself is where whoever
// retunes it will look first; this marker carries what overturns it.
//
// The fallback is core.IdleSealAge past the pass's first reading, never that
// reading itself, so a refusing check or a failed seal cannot spin the worker.
// It is safe as a bound too:
// a stream that is not a candidate now can only become one through an append
// that stamped some time t of the clock, and a stamp can predate this pass's
// reading only by the span its own append spent waiting — a lock, a drain
// park, a roll — which the append stamps as its arrival rather than its
// reservation. So its deadline t+IdleSealAge is never before this reading
// minus that span, and waking at the fallback and recomputing arms the
// exact remaining wait. That span apart, no seal is late: the worker wakes
// no more than one IdleSealAge after a stream's deadline, and the stamp's
// own error errs toward sealing sooner, never later. The age is the
// unmeasured constant the decision comment above names, whose bound this
// argument holds by.
func (w *IdleSealer) pass() time.Duration {
	next := w.clock.Elapsed() + core.IdleSealAge

	for i := 0; i < w.streams.Len(); i++ {
		s := w.streams.Stream(i)
		// Each stream is read against the clock as the pass reaches it, not
		// against one reading held for the whole pass: a seal this pass runs
		// for an earlier stream spends time a later stream's due verdict must
		// see. Its deadline is that reading plus its wait, so it holds
		// however long the rest of the pass takes.
		now := w.clock.Elapsed()
		due, wait := s.idleDue(now, w.threshold)
		if !due {
			if wait > 0 {
				next = min(next, now+wait)
			}
			continue
		}

		// This stream's own active segment still holding an unread record
		// never seals, however idle and however far past its catalogued
		// point: the seal marker would prove the record synced that no read
		// did, and the next open would report the crash as corruption. The
		// guard reaches only the segment a seal could touch — the stream's
		// open one — for it is the only segment whose options this pass
		// holds; the check runs outside any stream lock, holding nothing
		// the writer of the unread state could wait on. A record that reads
		// between the check and the seal is sealed by the next pass, and
		// the stream is re-read as the admit check below is.
		if w.unread != nil {
			if id, ok := s.OpenSegment(); ok && w.unread(id) {
				continue
			}
		}

		// decision: R89 — while the journal is read-only the idle seal
		// writes nothing it need not, so it stops while the check fails. The
		// cost is that an idle tail stays unsealed and is scanned at the next
		// open. Withdrawn if the read-only state ever allows writes that a
		// seal needs. The check runs outside any stream lock, holding nothing
		// the writer of the read-only flag could wait on; a stream that came
		// due meanwhile is re-read by the seal's own held check.
		if w.admit != nil {
			if err := w.admit(); err != nil {
				w.log.Debug("segment: the idle seal was refused by the read-only check",
					"stream", i, "err", err)
				continue
			}
		}

		// The idle seal is optional work, so its marker and footer are
		// admitted on the headroom before the seal: refused once only the
		// open reserve is left, drawn when the seal lands, and refunded when
		// it writes nothing.
		var drawn func(core.SegmentID)
		var refund func()
		if w.seal != nil {
			d, r, err := w.seal()
			if err != nil {
				w.log.Debug("segment: the idle seal was refused by the headroom",
					"stream", i, "err", err)
				continue
			}
			drawn, refund = d, r
		}

		sealed, res, err := s.sealIdle(now, w.threshold, drawn)
		if !sealed || (err != nil && !errors.Is(err, ErrLedgerDisagrees)) {
			// The re-check found nothing to seal, or the seal failed before
			// its marker was durable: the admission is handed back. A
			// ledger that disagreed stands past a durable marker, so its
			// draw is kept.
			if refund != nil {
				refund()
			}
		}
		switch {
		case !sealed && err == nil:
			// The re-check under the seal's own hold refused: an append
			// landed, another seal ran, the stream closed. The stream is
			// exactly as its own holder left it — nothing to report.
		case errors.Is(err, ErrStreamClosed):
			// The one race the idle seal can really lose: a close of the
			// stream beat the seal's drain park and the seal came back
			// refused by the stream's own closed flag. The sealer's held
			// check rules out the stream's ErrWrongState — a second seal
			// never starts — and a ledger refusal is the case below's.
			w.log.Debug("segment: the idle seal lost the segment to a close",
				"stream", i, "err", err)
		case errors.Is(err, ErrLedgerDisagrees):
			// The seal's marker, footer and trailer stand durable on disk,
			// and the ledger refused the transition anyway: the stream
			// reports the segment sealed — sealSealed, not ended, and its
			// next Sync does not answer ErrSegmentEnded — which is why this
			// refusal is an Error and never the lost-race Debug. The worker
			// retries no segment and never rolls.
			w.log.Error("segment: the idle seal's ledger refused a segment sealed durable on disk",
				"stream", i, "err", err)
		case err != nil:
			// The segment is ended: its next Sync reports ErrSegmentEnded to
			// the durability layer, which owns the records it acknowledged.
			// The worker retries no segment and never rolls.
			w.log.Error("segment: the idle seal failed and its segment is ended",
				"stream", i, "err", err)
		case res.TailErr != nil:
			w.log.Warn("segment: the idle seal left the tail; the segment is sealed at its cap",
				"stream", i, "err", res.TailErr)
		default:
			w.log.Debug("segment: the idle seal returned the segment's tail",
				"stream", i, "marker", res.Marker, "size", res.Size)
		}
	}
	return next
}
