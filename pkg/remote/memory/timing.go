package memory

import (
	"context"
	"fmt"
	"io"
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

// covers says whether a get of r reads block offset f.off.
//
// decision: the zero Range covers every offset, since the wrapper counts a
// call as it enters, before the store says how long the block is. A
// whole-block get of a block no longer than f.off is counted and yields the
// block unchanged, using up a Count without flipping a byte. Read the block's
// size before counting if a check aims a Flip past a block's end and needs the
// get not counted.
func (f flipEffect) covers(r remote.Range) bool {
	return r == (remote.Range{}) || (r.Off <= f.off && f.off < r.Off+r.Len)
}

func (holdEffect) effect() string { return "Hold" }

func (h holdEffect) applies(op string) bool {
	switch h.at {
	case End:
		return op == "put"
	case 0:
		return op == "put" || op == "get" || op == "health"
	}

	return op == "put" || op == "get"
}

func (linkEffect) effect() string         { return "Link" }
func (linkEffect) applies(op string) bool { return op == "put" || op == "get" }

// Flip makes a get that covers block offset off yield the byte there with its
// low bit flipped. The stored block is never changed, so the next get the rule
// does not fire on reads it clean. A get whose range does not cover off does
// not match the rule, so it is neither changed nor counted. A negative off
// panics.
func Flip(off int64) Effect {
	if off < 0 {
		panic(fmt.Sprintf("memory: Flip at offset %d", off))
	}

	return flipEffect{off}
}

// Hold makes a call wait until release closes: a put's or a get's body at body
// byte at, having yielded exactly at bytes (0 is before its first), a put's
// at End, and a probe at 0, before the store is reached. A body that ends
// before byte at is not held. A wait also ends, with the call's ctx.Err(),
// once its context ends. An at below End or a nil release panics.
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
// its first body byte and a put after its last, and each waits len(p)*perByte
// after each body read of p. Each wait is one c.After from the clock's time
// when it starts, and also ends, with the call's ctx.Err(), once its context
// ends. A nil c or a negative duration panics.
func Link(c Waiter, perCall, perByte time.Duration) Effect {
	if c == nil {
		panic("memory: Link on a nil Waiter")
	}

	if perCall < 0 || perByte < 0 {
		panic(fmt.Sprintf("memory: Link of %v per call, %v per byte", perCall, perByte))
	}

	return linkEffect{c, perCall, perByte}
}

// wait returns once ch closes, or with ctx.Err() once ctx ends.
func wait(ctx context.Context, ch <-chan struct{}) error {
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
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

	pos     int64 // bytes yielded
	started bool  // the first Read has begun
	ended   bool  // r has ended; every later Read runs the end's waits once and returns io.EOF
	err     error // a wait's error, returned by every later Read
}

// newTimed returns body under the timing effects among effs, or nil when
// there are none. off is the get's range's offset in the block, 0 for a put.
func newTimed(ctx context.Context, body io.Reader, effs []Effect, put bool, off int64) *timed {
	t := &timed{ctx: ctx, r: body, put: put}

	for _, e := range effs {
		switch e := e.(type) {
		case flipEffect:
			t.flips = append(t.flips, e.off-off)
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

			if err := wait(t.ctx, h.release); err != nil {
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

// end runs the waits due after a put's last body byte, each Hold at End and
// each Link's perCall, once, and returns io.EOF.
func (t *timed) end() error {
	if !t.put {
		return io.EOF
	}

	for _, h := range t.holds {
		if h.at == End {
			if err := wait(t.ctx, h.release); err != nil {
				return err
			}
		}
	}

	t.holds = nil

	for _, l := range t.links {
		if err := t.after(l.c, l.perCall); err != nil {
			return err
		}
	}

	t.links = nil

	return io.EOF
}

// after waits d on c, from now; a d of zero waits for nothing.
func (t *timed) after(c Waiter, d time.Duration) error {
	if d <= 0 {
		return nil
	}

	return wait(t.ctx, c.After(d))
}

// timedReadCloser is a timed get's body, whose Close closes the store's
// reader.
type timedReadCloser struct {
	*timed
	io.Closer
}
