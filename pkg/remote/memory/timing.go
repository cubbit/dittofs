package memory

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
)

// Waiter is the clock a Link waits on: pkg/sim's Waiter, redeclared because
// this package imports no pkg/sim. pkg/sim's TestClock satisfies it, and so
// does a real clock's After.
type Waiter interface {
	After(d time.Duration) <-chan struct{}
}

// End is a Hold's position after a put's last body byte is read, before the
// store answers.
const End int64 = -1

type (
	flipEffect struct{ off int64 }
	holdEffect struct {
		at      int64
		release <-chan struct{}
	}
	linkEffect struct {
		c                Waiter
		perCall, perByte time.Duration
	}
)

func (flipEffect) effect() string         { return "Flip" }
func (flipEffect) applies(op string) bool { return op == "get" }

// covers says whether a get of r, the block's whole extent for a whole-block
// get, reads block offset f.off.
func (f flipEffect) covers(r remote.Range) bool { return r.Off <= f.off && f.off < r.Off+r.Len }

func (holdEffect) effect() string { return "Hold" }

func (h holdEffect) applies(op string) bool {
	return op == "put" || op == "get" && h.at != End || op == "health" && h.at == 0
}

func (linkEffect) effect() string         { return "Link" }
func (linkEffect) applies(op string) bool { return op == "put" || op == "get" }

// Flip makes a get that covers block offset off yield the byte there with its
// low bit flipped. The stored block is never changed, so the next get the rule
// does not fire on reads it clean. A get whose range does not cover off does
// not match the rule, so it is neither changed nor counted: a whole-block get
// covers off only when the block, as the get enters, is longer than off.
// Several Flips at one offset flip it once. A negative off panics.
func Flip(off int64) Effect {
	if off < 0 {
		panic(fmt.Sprintf("memory: Flip at offset %d", off))
	}

	return flipEffect{off}
}

// Hold makes a call wait until release closes: a put's or a get's body at body
// byte at, having yielded exactly at bytes (0 is before its first), a put's
// at End, and a probe at 0, before the store is reached. A body that ends
// before byte at is not held, and a put's body longer than its size never
// reaches End, since the store stops reading it one byte past. A wait also
// ends, with the call's ctx.Err(), once its context ends, and a get's once its
// reader is closed. An at below End or a nil release panics.
func Hold(at int64, release <-chan struct{}) Effect {
	if at < End {
		panic(fmt.Sprintf("memory: Hold at byte %d", at))
	}

	if release == nil {
		panic("memory: Hold with a nil release")
	}

	return holdEffect{at, release}
}

// Link slows a put or a get as a link would, on c: a get waits perCall before
// its first body byte and a put after its last, and each waits n*perByte
// after each body read that yields n bytes. Each wait is one c.After from the
// clock's time when it starts, and also ends as a Hold's does. A nil c or a
// negative duration panics, so a mistaken rule fails where it is injected.
func Link(c Waiter, perCall, perByte time.Duration) Effect {
	if c == nil {
		panic("memory: Link on a nil Waiter")
	}

	if perCall < 0 || perByte < 0 {
		panic(fmt.Sprintf("memory: Link of %v per call, %v per byte", perCall, perByte))
	}

	return linkEffect{c, perCall, perByte}
}

// errClosed is a get's body read after its Close, a read parked on a wait
// included.
var errClosed = fmt.Errorf("memory: read of a closed body: %w: %w", remote.ErrInvalid, fs.ErrClosed)

// wait returns once ch closes, with ctx.Err() once ctx ends, or with errClosed
// once closed does; a nil closed never does. A ch already closed wins.
func wait(ctx context.Context, ch, closed <-chan struct{}) error {
	select {
	case <-ch:
		return nil
	default:
	}

	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-closed:
		return errClosed
	}
}

// timed is a put's or a get's body under the Flips, Holds and Links that fire
// on the call, which act as the body is read.
//
// decision: a body's Holds and Links act inside the store's call, on the
// store's reads of a put's body and the caller's reads of a get's, so the
// store's record counts a held or slowed call in flight for as long as it is
// held or slowed, as a call outliving its worker is counted. A probe has no
// body and is held before the store's call, so the record does not count a
// held probe.
type timed struct {
	ctx   context.Context
	r     io.Reader
	put   bool
	flips []int64 // body indices whose byte is flipped
	holds []holdEffect
	links []linkEffect

	closed    chan struct{} // closed by a get's Close
	closeOnce sync.Once

	pos     int64 // bytes yielded
	started bool  // the first Read has begun
	ended   bool  // r has ended; every later Read runs the end's waits once and returns io.EOF
	err     error // a wait's error, returned by every later Read
}

// newTimed returns body under the timing effects among effs, or nil when
// there are none. off is the get's range's offset in the block, 0 for a put.
func newTimed(ctx context.Context, body io.Reader, effs []Effect, put bool, off int64) *timed {
	t := &timed{ctx: ctx, r: body, put: put, closed: make(chan struct{})}

	for _, e := range effs {
		switch e := e.(type) {
		case flipEffect:
			if !slices.Contains(t.flips, e.off-off) {
				t.flips = append(t.flips, e.off-off)
			}
		case holdEffect:
			t.holds = append(t.holds, e)
		case linkEffect:
			t.links = append(t.links, e)
		}
	}

	if len(t.flips)+len(t.holds)+len(t.links) == 0 {
		return nil
	}

	return t
}

func (t *timed) Read(p []byte) (int, error) {
	select {
	case <-t.closed:
		return 0, errClosed
	default:
	}

	if t.err == nil && t.ended {
		t.err = t.end()
	}

	if t.err != nil {
		return 0, t.err
	}

	if t.err = t.before(); t.err != nil {
		return 0, t.err
	}

	// Stop short of the next Hold's byte, so the body yields exactly that
	// many bytes before it is held.
	for _, h := range t.holds {
		if h.at > t.pos && int64(len(p)) > h.at-t.pos {
			p = p[:h.at-t.pos]
		}
	}

	n, err := t.r.Read(p)

	for _, i := range t.flips {
		if i >= t.pos && i < t.pos+int64(n) {
			p[i-t.pos] ^= 1
		}
	}

	t.pos += int64(n)

	for _, l := range t.links {
		if t.err = t.after(l.c, time.Duration(n)*l.perByte); t.err != nil {
			return n, t.err
		}
	}

	if err == io.EOF {
		// The bytes that came with the end are yielded first, so the end's
		// waits run once the store has every body byte.
		t.ended = true

		if n > 0 {
			return n, nil
		}

		if t.err = t.end(); t.err != nil {
			return 0, t.err
		}
	}

	return n, err
}

// before runs the waits due before the body yields byte t.pos: each Hold at
// it, once, and before a get's first byte each Link's perCall.
func (t *timed) before() error {
	for i := 0; i < len(t.holds); i++ {
		if h := t.holds[i]; h.at == t.pos {
			t.holds = append(t.holds[:i], t.holds[i+1:]...)
			i--

			if err := wait(t.ctx, h.release, t.closed); err != nil {
				return err
			}
		}
	}

	if t.started {
		return nil
	}

	t.started = true

	if !t.put {
		for _, l := range t.links {
			if err := t.after(l.c, l.perCall); err != nil {
				return err
			}
		}
	}

	return nil
}

// end runs the waits due once the body has ended, once, and returns io.EOF:
// each Hold at the body's length, which a body ending with its last bytes
// never reached in before, and for a put each Hold at End and each Link's
// perCall.
func (t *timed) end() error {
	for _, h := range t.holds {
		if h.at == t.pos || (t.put && h.at == End) {
			if err := wait(t.ctx, h.release, t.closed); err != nil {
				return err
			}
		}
	}

	if t.put {
		for _, l := range t.links {
			if err := t.after(l.c, l.perCall); err != nil {
				return err
			}
		}
	}

	return io.EOF
}

// after waits d on c, from now; a d of zero waits for nothing.
//
// decision: a wait that ends early, on the context or the body's Close, leaves
// its c.After pending, since Waiter has no way to cancel one: a TestClock's
// Pending still counts it until an Advance reaches its deadline. A test that
// asserts Pending after a cancel advances past the deadline first. Give Waiter
// a stop if a test ever needs the count exact without that advance.
func (t *timed) after(c Waiter, d time.Duration) error {
	if d <= 0 {
		return nil
	}

	return wait(t.ctx, c.After(d), t.closed)
}

// timedReadCloser is a timed get's body. Its Close ends a read parked on a
// wait, as a real body's Close does, then closes the store's reader.
type timedReadCloser struct {
	*timed
	io.Closer
}

func (t timedReadCloser) Close() error {
	t.closeOnce.Do(func() { close(t.closed) })
	return t.Closer.Close()
}
