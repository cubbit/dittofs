package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// Call is one step of the middleware chain: the handler, or what wraps it.
type Call func(ctx context.Context, r *Request) error

// Middleware wraps a Call: recovery, trace span, metrics, deadline, in that
// fixed order.
type Middleware func(next Call) Call

// chain is op's middleware around the request's own handler, built once per
// row in their fixed order (§4.7): recovery outermost, so it sees a panic
// only after the span and the clock have recorded it; then the trace span,
// the metrics hinge, and the deadline, which the handler's context derives
// from.
func (sh *shared) chain(op *Op, ts *tableSeries) Call {
	order := []Middleware{sh.recovery(op, ts), sh.trace(op, ts), sh.metrics(ts), sh.deadline}
	call := Call(invoke)
	for i := len(order) - 1; i >= 0; i-- {
		call = order[i](call)
	}
	return call
}

// invoke is where every chain ends: the handler the pipeline gave the
// request.
func invoke(ctx context.Context, r *Request) error { return r.invoke(ctx, r) }

// trace opens a compound member's span, a child of the request's, named
// adapter.<protocol>.<operation> with §10.2's attributes, and ends it in a
// deferred call that records the fault if the call panicked. A call outside
// a compound runs under the request's span, and with no tracer there is
// none (§10.2). A request not sampled opens none either, so it costs nothing
// (RFC 25 §6.3).
func (sh *shared) trace(op *Op, ts *tableSeries) Middleware {
	if sh.tracer == nil || !ts.member {
		return func(next Call) Call { return next }
	}
	name, label := "adapter."+ts.protocol+"."+op.Name, strings.ToLower(op.Name)
	return func(next Call) Call {
		return func(ctx context.Context, r *Request) (err error) {
			if !trace.SpanContextFromContext(ctx).IsSampled() {
				return next(ctx, r)
			}
			ctx, span := sh.tracer.Start(ctx, name)
			returned := false
			defer func() {
				switch {
				case !returned:
					span.RecordError(errPanicked)
				case span.IsRecording():
					if i := serviceError(err); err == nil || i >= 0 {
						result := "ok"
						if err != nil {
							result = serviceErrors[i].name
						}
						span.SetAttributes(attribute.String("result", result))
					}
				}
				span.End()
			}()
			if span.IsRecording() {
				span.SetAttributes(attribute.String("protocol", ts.protocol), attribute.Int64("version", int64(r.Version)), attribute.String("op", label))
			}
			err = next(ctx, r)
			returned = true
			return err
		}
	}
}

// metrics is the stage clock's hinge (§10.1): it marks the call's start,
// which ends resolve_ids, and, as the call returns or panics, the call's
// end, from which map_error is timed. It observes no time: the pipeline
// times and observes every stage, and the call itself is the service's to
// time. It counts under ts a call that a record answered.
func (sh *shared) metrics(ts *tableSeries) Middleware {
	return func(next Call) Call {
		return func(ctx context.Context, r *Request) error {
			r.callStart, r.Replayed = sh.clock.Now(), false
			defer func() { r.callEnd = sh.clock.Now() }()
			err := next(ctx, r)
			if err == nil && r.Replayed {
				ts.recordReplays.Add(1)
			}
			return err
		}
	}
}

// attemptDeadline is how long an attempt of a service call may run, from the
// attempt's start (§6.4).
const attemptDeadline = 30 * time.Second

// clock is the time the pipeline reads and arms its timers on.
//
// decision: one clock per server, the runtime's in a server and a test's own
// through hooks_test.go, so a test at the seam moves time instead of waiting
// it out; the attempt's deadline is a context on it, since one on the
// runtime's time cannot be moved. Overturned if the seam tests run in a
// testing/synctest bubble whole, where the runtime's time is the test's.
type clock interface {
	Now() time.Time
	AfterFunc(d time.Duration, f func()) timer
}

// timer is f armed on a clock; Stop reports whether it kept f from running.
type timer interface{ Stop() bool }

type runtimeClock struct{}

func (runtimeClock) Now() time.Time                            { return time.Now() }
func (runtimeClock) AfterFunc(d time.Duration, f func()) timer { return time.AfterFunc(d, f) }

// attemptKey is what a request's own context answers with itself, the
// *requestCtx that keeps its attempt's start and its hold (§6.4).
type attemptKey struct{}

// deadline gives the call its attempt's deadline and its hold. The handler's
// context is the deadline's own, so a context the handler derives starts no
// goroutine to watch it.
func (sh *shared) deadline(next Call) Call {
	return func(ctx context.Context, r *Request) error {
		at, rc := sh.attemptAt(ctx)
		ctx, cancel := withClockDeadline(sh.withHold(ctx, rc, at), sh.clock, at)
		defer cancel()
		return next(ctx, r)
	}
}

// attempt is ctx with its attempt's deadline on the server's clock (§6.4).
// The call and the attempt's reply reservation each wait under it.
func (sh *shared) attempt(ctx context.Context) (context.Context, func()) {
	at, _ := sh.attemptAt(ctx)
	return withClockDeadline(ctx, sh.clock, at)
}

// attemptAt is the deadline of ctx's attempt, and the request that keeps
// it: 30 s from the attempt's start its request keeps, or the hold's
// deadline where that is sooner; with no request, 30 s from the clock's now
// (§6.4).
func (sh *shared) attemptAt(ctx context.Context) (time.Time, *requestCtx) {
	rc, ok := ctx.Value(attemptKey{}).(*requestCtx)
	if !ok {
		return sh.clock.Now().Add(attemptDeadline), nil
	}
	at := rc.start.Add(attemptDeadline)
	if !rc.hold.IsZero() && rc.hold.Before(at) {
		at = rc.hold
	}
	return at, rc
}

// withHold is ctx carrying vfs.WithHold, the most the call may wait in the
// service behind a clone (§4.6; RFC 17 §5.9), at being its attempt's
// deadline and rc its request.
//
// decision: in a table that holds, the time from the attempt's start to the
// deadline the clone wait's row returned at the request's arrival, and none
// where no row holds the clone wait; elsewhere the time left to the
// attempt's deadline, always passed, so every held call is bounded by its own
// deadline and none is refused for want of a session. How many of a
// session's calls wait at once is not a hold: the NFS adapter puts the
// session's wait gate (vfs.WithWaitGate) beside this hold, and the service
// asks it as a wait begins. Overturned if a table must bound the clone wait
// apart from its hold.
func (sh *shared) withHold(ctx context.Context, rc *requestCtx, at time.Time) context.Context {
	if rc != nil && rc.holds {
		if rc.clone.IsZero() {
			return ctx
		}
		return vfs.WithHold(ctx, max(rc.clone.Sub(rc.start), 0))
	}
	return vfs.WithHold(ctx, max(at.Sub(sh.clock.Now()), 0))
}

// errPanicked is recovery's answer for a handler that panicked: the pipeline
// answers it the table's fault status without Map, so a panic is not also
// counted as an unmapped error.
var errPanicked = errors.New("core: handler panicked")

// recovery turns op's panic into errPanicked, counted under op in ts and
// logged at error with the operation, the panic value's type and the stack,
// a noisy subject's line: at most once a minute per operation and the frame
// that panicked, with the count suppressed since that frame's last line, so
// a client that can make a handler panic gets no stack line per request, and
// one frame's panic does not hide another's (RFC 20 §4.2, RFC 25 §5.2). The
// stack is captured only for a line that is written. The panic counter
// counts every one. The value is the handler's own text and may hold a name a
// user chose, which RFC 25 §5.4 keeps below Info, so it is logged at debug.
func (sh *shared) recovery(op *Op, ts *tableSeries) Middleware {
	lines := ts.panicLines[op.Code]
	return func(next Call) Call {
		return func(ctx context.Context, r *Request) (err error) {
			defer func() {
				if p := recover(); p != nil {
					keys := []any{"op", op.Name, "trace_id", traceOf(r)}
					if id := spanIDOf(ctx); id != "" {
						keys = append(keys, "span_id", id)
					}
					keys = slices.Clip(keys) // each line appends its own to a copy
					if ok, suppressed := lines.at(panicFrame()).take(sh.clock.Now()); ok {
						sh.log.ErrorContext(ctx, "handler panicked", append(keys, "panic_type", fmt.Sprintf("%T", p), "suppressed", suppressed, "stack", string(debug.Stack()))...)
					}
					sh.log.DebugContext(ctx, "handler panicked", append(keys, "panic", p)...)
					ts.panicked(op)
					err = errPanicked
				}
			}()
			return next(ctx, r)
		}
	}
}

// panicLineEvery is how often an operation's panic writes its error line
// (RFC 25 §5.2).
const panicLineEvery = time.Minute

// frame is where a panic was raised: its function and line.
//
// decision: a frame is its function and line, as a stack names it, so a
// panic raised at one place in the code is one frame wherever the compiler
// inlined that place; a program counter would make each inlined copy a frame
// of its own. Overturned if two panics on one line must write apart.
type frame struct {
	function string
	line     int
}

// panicFrames bounds the frames panicFrame reads past recovery's deferred
// call: runtime.gopanic and the runtime's own frames between it and the
// frame that panicked, three in all for a nil dereference or an index out of
// range, and a library call's own, with room to spare.
const panicFrames = 8

// panicFrame is the frame that panicked, read from recovery's deferred call:
// the first past it outside the standard library, the runtime included, so a
// panic the runtime raises, for a nil dereference, an index out of range or
// a nil map's write, or a library call raises, for a short buffer's read, is
// keyed by the frame whose code raised it. It reads panicFrames frames
// whatever the stack's depth; with none outside the standard library among
// them it is the zero frame.
//
// decision: a standard-library frame is passed over, as the runtime's are,
// since two handlers that panic in one library call, a short buffer's
// binary.LittleEndian read above all, would otherwise share its frame, and
// one FSCTL's panic would hide another's (RFC 20 §4.2). The standard library
// is the import paths whose first element has no dot. Overturned if a
// library's own frame must be the line's subject.
func panicFrame() frame {
	var pcs [panicFrames]uintptr
	// Skips runtime.Callers, panicFrame and recovery's deferred call.
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs[:])])
	for {
		f, more := frames.Next()
		if path, _, ok := strings.Cut(f.Function, "/"); ok && strings.Contains(path, ".") {
			return frame{f.Function, f.Line}
		}
		if !more {
			return frame{}
		}
	}
}

// lineLimiter decides when a noisy subject's line is written: the first,
// then the first a minute or more after the last, with the count of those
// in between.
type lineLimiter struct {
	mu         sync.Mutex
	last       time.Time
	suppressed int64
}

// take reports whether a line at now is written, and how many were
// suppressed since the last.
func (l *lineLimiter) take(now time.Time) (bool, int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.last.IsZero() && now.Sub(l.last) < panicLineEvery {
		l.suppressed++
		return false, 0
	}
	n := l.suppressed
	l.last, l.suppressed = now, 0
	return true, n
}

// frameLines is an operation's panic lines: a lineLimiter per frame that
// panicked, each frame a noisy subject of its own.
//
// decision: one per protocol label and operation, keyed as
// adapter_handler_panics_total{protocol, op} counts a panic, so it is shared
// across a protocol's tables and a compound row's Members; within it each
// frame keeps its own minute and count. Overturned if a line must be keyed
// apart from the counter.
type frameLines struct {
	mu     sync.Mutex
	frames map[frame]*lineLimiter
}

// at is f's limiter, made at f's first panic.
func (fl *frameLines) at(f frame) *lineLimiter {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	l, ok := fl.frames[f]
	if !ok {
		l = &lineLimiter{}
		fl.frames[f] = l
	}
	return l
}

// acceptLine is the limiter of reason's close-at-accept line, one per reason
// per server, resolved under sh.mu.
func (sh *shared) acceptLine(r reason) *lineLimiter {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return sh.acceptLineLocked(r)
}

// acceptLineLocked is acceptLine with sh already held.
func (sh *shared) acceptLineLocked(r reason) *lineLimiter {
	if l, ok := sh.closes[r]; ok {
		return l
	}
	l := &lineLimiter{}
	sh.closes[r] = l
	return l
}

// addressLinesMax bounds the per-address line map: a client rotating through
// a prefix grows it no further, and every address past the cap shares the
// reason's own line, one a minute, so the noisy-client mean the per-address
// minute buys stays and the total stays bounded (RFC 25 section 5.2).
const addressLinesMax = 1024

// addressLine is the limiter of the per_address close at accept's line, one
// per address per server, resolved under sh.mu.
//
// decision: the per_address line's minute is held per address, where every
// other close-at-accept reason holds its minute per reason (RFC 20
// section 10.3), so one noisy client cannot spend the reason's minute for
// every other address.
func (sh *shared) addressLine(addr netip.Addr) *lineLimiter {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if l, ok := sh.addressLines[addr]; ok {
		return l
	}
	if len(sh.addressLines) >= addressLinesMax {
		// The map is at its cap: this address shares the reason's own
		// line rather than growing the server's memory.
		return sh.acceptLineLocked(rsnPerAddress)
	}
	l := &lineLimiter{}
	sh.addressLines[addr] = l
	return l
}

// closeLine writes a connection's close, at its reason's level (§10.3), under
// the label whose series ls holds: one line per close, and for one closed at
// accept, a noisy subject (RFC 20 §10.3), at most one a minute per reason
// carrying the count held back since the last (RFC 25 §5.2), on the server's
// clock, which decides the minute.
func (sh *shared) closeLine(ls *labelSeries, r reason, err error, atAccept bool) {
	if atAccept {
		ok, held := sh.acceptLine(r).take(sh.clock.Now())
		if !ok {
			return
		}
		sh.log.LogAttrs(context.Background(), r.level(), "a connection closed at accept",
			slog.String("reason", reasonNames[r]), slog.String("protocol", ls.protocol),
			slog.Any("error", err), slog.Int64("suppressed", held))
		return
	}
	sh.log.LogAttrs(context.Background(), r.level(), "a connection closed",
		slog.String("reason", reasonNames[r]), slog.String("protocol", ls.protocol),
		slog.Any("error", err))
}

// closeAddressLine writes the per_address close at accept's line, naming the
// address its quarter held back: warning, at most once a minute per
// address, the next line carrying the count held back since the last
// (RFC 25 section 5.2), on the server's clock, which decides the minute.
// The line names the address because no metric may carry a client label,
// so the log is where the noisy client is found.
func (sh *shared) closeAddressLine(ls *labelSeries, addr netip.Addr, err error) {
	ok, held := sh.addressLine(addr).take(sh.clock.Now())
	if !ok {
		return
	}
	sh.log.LogAttrs(context.Background(), rsnPerAddress.level(), "a connection closed at accept",
		slog.String("reason", reasonNames[rsnPerAddress]), slog.String("protocol", ls.protocol),
		slog.String("client", addr.String()), slog.Any("error", err), slog.Int64("suppressed", held))
}

// panicLine is op's panic lines under protocol p, taken as NewServer
// resolves its tables.
func (sh *shared) panicLine(p, op string) *frameLines {
	k := [2]string{p, op}
	if fl, ok := sh.panics[k]; ok {
		return fl
	}
	fl := &frameLines{frames: map[frame]*lineLimiter{}}
	sh.panics[k] = fl
	return fl
}

// clockCtx is a context whose deadline is on a clock: its Deadline, Done and
// Err follow the clock, or its parent where that ends first. It implements
// AfterFunc, which the standard library looks for on a parent that is not
// its own, so a context derived from it starts no goroutine to watch it.
type clockCtx struct {
	context.Context
	at   time.Time
	done chan struct{}

	mu      sync.Mutex
	err     error
	timer   timer       // the clock's, at at
	unwatch func() bool // stops the parent's watch
	funcs   map[int]func()
	next    int
}

// withClockDeadline is parent with a deadline at at on clk; cancel ends it
// as Canceled and stops its timer. A parent already done, or a deadline
// already spent, ends it before it is returned, not later from a watch's or
// a timer's goroutine, so the call sees either from its start (§6.4, §6.5).
func withClockDeadline(parent context.Context, clk clock, at time.Time) (ctx context.Context, cancel func()) {
	if d, ok := parent.Deadline(); ok && d.Before(at) {
		at = d
	}
	c := &clockCtx{Context: parent, at: at, done: make(chan struct{})}
	cancel = func() { c.end(context.Canceled) }
	if err := parent.Err(); err != nil {
		c.end(err)
		return c, cancel
	}
	now := clk.Now()
	if !at.After(now) {
		c.end(context.DeadlineExceeded)
		return c, cancel
	}
	unwatch := context.AfterFunc(parent, func() { c.end(parent.Err()) })
	t := clk.AfterFunc(at.Sub(now), func() { c.end(context.DeadlineExceeded) })
	c.mu.Lock()
	c.timer, c.unwatch = t, unwatch
	ended := c.err != nil
	c.mu.Unlock()
	if ended {
		t.Stop()
		unwatch()
	}
	return c, cancel
}

func (c *clockCtx) Deadline() (time.Time, bool) { return c.at, true }
func (c *clockCtx) Done() <-chan struct{}       { return c.done }

func (c *clockCtx) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// AfterFunc runs f in its own goroutine once c is done, as context.AfterFunc
// does; stop reports whether it kept f from running.
func (c *clockCtx) AfterFunc(f func()) (stop func() bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		go f()
		return func() bool { return false }
	}
	if c.funcs == nil {
		c.funcs = map[int]func(){}
	}
	id := c.next
	c.next++
	c.funcs[id] = f
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, ok := c.funcs[id]
		delete(c.funcs, id)
		return ok
	}
}

// end makes c done with err, once.
func (c *clockCtx) end(err error) {
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return
	}
	c.err = err
	close(c.done)
	t, unwatch, funcs := c.timer, c.unwatch, c.funcs
	c.funcs = nil
	c.mu.Unlock()
	if t != nil {
		t.Stop()
		unwatch()
	}
	for _, f := range funcs {
		go f()
	}
}

// traceOf is r's trace ID, for a log line; empty for no request.
func traceOf(r *Request) string {
	if r == nil {
		return ""
	}
	return r.trace.String()
}

// spanIDOf is ctx's span ID, where its span has one: a call with no span, or
// under a tracer that draws none, logs no span_id (RFC 25 §5.3).
func spanIDOf(ctx context.Context) string {
	if id := trace.SpanContextFromContext(ctx).SpanID(); id.IsValid() {
		return id.String()
	}
	return ""
}
