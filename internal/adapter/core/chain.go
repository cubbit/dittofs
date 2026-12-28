package core

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/cubbit/dittofs/pkg/resources"
)

// entry is one chain member as the walk reaches it.
type entry struct {
	off       int
	tr        *track
	h, u      Header // as Decode and Unwrap returned them; u is nil where Decode refused
	unwrapped bool   // Unwrap ran, and a refusal was mapped, on the reader, for the first member
	cancel    bool   // it cancels a hold, and is answered nothing
	key       uint64 // with cancel, the key of the request it cancels
	st        stage  // the stage that refused it, read only with err
	err       error
	s         Status // with err, the status its refusal maps to
	send      bool   // with err, whether that status is sent
	release   func() // its admission
}

// next is the offset of the member after e, 0 for none: what the header Unwrap
// returned says, which an encrypted record's first header hides.
//
// decision: core does not check that a hidden member's next clears its wrapping:
// the first member's offset is 0, so a next that points back into the wrapping
// passes the walk. The protocol refuses one, as SMB's Decode refuses a
// NextCommand under 64, unaligned or past the record. Only a first header may
// hide a chain, since later reads a later member's next before its Unwrap.
// Overturned if a protocol wraps each member on its own.
func (e *entry) next() int {
	if e.u != nil {
		return e.u.Next()
	}
	return e.h.Next()
}

// held is one member's reply in the record a chain is building.
type held struct {
	tr    *track
	h     Header
	reply *resources.Buf
	key   uint64
	s     Status
	n     int  // the reply's bytes, before the join
	final bool // a final reply, not an interim
	err   error
}

// chain is one record of chained messages as it runs (§4.7): the replies it
// holds for the record it is building, and what the member before left.
type chain struct {
	p        *pipeline
	rec      *resources.Buf
	held     []held
	charge   int64 // the held replies' charges
	clear    bool  // the record is a header's refusal, which no Wrap sees, until it ends
	isolated bool  // the record is a refusal's, which ends before the next unrelated member
	prevH    Header
	prevR    *Request
	failed   bool // the related members after are answered failS (§4.3)
	failS    Status
	cur      entry     // the member running
	stopped  bool      // a NoReply member ended the chain, or the connection closed
	slot     bool      // the chain holds the connection's one status wait
	slotAt   time.Time // with slot, the deadline takeStatus returned for it
	kept     func()    // the place of the last member admitted, until the next is admitted or would wait

	// The hand-over of a member held between attempts, whose answer runs the
	// rest of the chain: one goroutine runs the chain at a time.
	mu   sync.Mutex
	away bool   // the goroutine that held the member has let go of the chain
	then func() // the member's answer, come before that goroutine let go
}

// serveChain takes a record whose messages chain (§4.7), its first member
// unwrapped to u, or refused with err: by Decode where u is nil, else by
// Unwrap. On the reader it admits the first member, blocking in Admit as serve
// does, so a connection at its bound is not read; the chain runs on a goroutine
// of its own from there. A refusal of the first member, at Decode, Unwrap or
// Admit, goes to the chain too, which answers it and runs on.
func (p *pipeline) serveChain(tr *track, rec *resources.Buf, h, u Header, err error) {
	e := entry{tr: tr, h: h, u: u, unwrapped: true}
	tr.bytes = memberBytes(rec, 0, e.next())
	switch {
	case u == nil:
		e.st, e.err = stageDecodeHeader, fmt.Errorf("%w: %v", ErrDecode, err)
	case err != nil:
		e.st, e.err = stageUnwrap, err
	default:
		if key, ok := p.st.Hold.Cancels(u); ok {
			e.cancel, e.key = true, key
			break
		}
		release, err := p.st.Flow.Admit(tr.ctx, u)
		p.lap(tr, stageAdmit)
		if err != nil {
			e.st, e.err = stageAdmit, err
		} else {
			e.release = release
		}
	}
	// A first member refused is mapped and takes the connection's one status
	// wait here, on the reader, as a refusal alone does: the next such chain
	// then holds the reader until this one's status is reserved, so the
	// records waiting for a status stay one per connection, and the wait
	// falls into encode, as every status's does (§10.1). The status's 30 s,
	// where this wait blocks, runs on into its wait for its buffer on the
	// chain's goroutine. One whose admission the close ended is no refusal:
	// the closed context below ends it, as it ends a later member.
	slot := false
	var at time.Time
	if e.err != nil && !p.endedByClose(e.err) {
		mh := e.u // as a refusal alone maps: under Unwrap's header, or Decode's where it refused
		if e.st == stageDecodeHeader {
			mh = h
		}
		e.s, e.send = p.mapRefusal(tr, mh, e.st, e.err)
		at, slot = p.takeStatus(p.ctx)
	}
	p.add()
	if p.ctx.Err() != nil {
		p.done()
		if slot {
			<-p.status
		}
		if e.release != nil {
			e.release()
		}
		p.end(tr, false, 0, 0, nil)
		rec.Release()
		return
	}
	c := &chain{p: p, rec: rec, slot: slot, slotAt: at}
	go c.run(e)
}

// run takes the chain's members in turn, from e, each at the next of the one
// before, and sends what the chain holds once the last has run. A member held
// between attempts hands the chain over to its answer, which runs the members
// after it on the goroutine that gives it (§4.7).
func (c *chain) run(e entry) {
	for {
		held := c.one(&e)
		c.free() // a first member answered with no status wait gives the slot back
		if held {
			answer := c.handOver()
			if answer == nil {
				return
			}
			answer()
		}
		if !c.next(&e) {
			c.end()
			return
		}
	}
}

// errWalk is a chain closed at a step that is not a valid one: a member's
// next behind it or past its record (RFC 20 section 10.1's walk).
var errWalk = errors.New("core: a chain's step is not a valid step")

// next moves e on to the member at its next, or reports false: once the
// chain has stopped, and after the last member, once what the chain holds
// has gone out. A step that does not lead forward to a header inside the
// record ends the chain too: what it holds goes out, and the connection
// closes, since the members past it can be neither read nor answered (§4.7).
func (c *chain) next(e *entry) bool {
	if c.stopped {
		return false
	}
	next := e.next()
	if next == 0 {
		c.flush(splits, nil)
		return false
	}
	if next <= e.off || next >= len(c.rec.B) {
		c.flush(splits, nil)
		if !c.stopped {
			c.p.l.closeAfterSent(
				fmt.Errorf(
					"%w: %w: a chain's step from %d to %d, in a record of %d bytes",
					errWalk,
					ErrDecode,
					e.off,
					next,
					len(c.rec.B),
				),
			)
		}
		return false
	}
	*e = c.at(next)
	return e.tr != nil
}

// end gives back what the chain holds once none of its members runs: the
// place it kept, the status wait, its record and its count.
func (c *chain) end() {
	c.giveBack()
	c.free()
	c.rec.Release()
	c.p.done()
}

// handOver lets go of the chain at a member held between attempts, giving
// back the place it kept, since a held request keeps none (§4.6): the
// member's answer, on the goroutine that gives it, runs the rest. An answer
// that came before is returned, for this goroutine to run.
func (c *chain) handOver() func() {
	c.giveBack()
	c.mu.Lock()
	defer c.mu.Unlock()
	answer := c.then
	c.then, c.away = nil, answer == nil
	return answer
}

// resume runs a held member's answer into the chain and then, on the same
// goroutine, the members after it, each admitted as §4.7 says: a re-drive's
// timer goroutine, a cancel's own, or the close's, whose member after it is
// dropped as one admitted after a close is (§4.6, §4.7). An answer that comes
// before the goroutine that held the member has let go is left for that
// goroutine to run.
func (c *chain) resume(answer func()) {
	c.mu.Lock()
	if !c.away {
		c.then = answer
		c.mu.Unlock()
		return
	}
	c.away = false
	c.mu.Unlock()
	answer()
	if e := c.cur; c.next(&e) {
		c.run(e)
		return
	}
	c.end()
}

// at is the member whose header is at off. A nil header closes the
// connection, and nothing more is sent.
func (c *chain) at(off int) entry {
	p := c.p
	tr := p.begin(c.rec)
	h, err := p.decodeMember(c.rec, off)
	p.lap(tr, stageDecodeHeader)
	if h == nil {
		c.abort(tr, fmt.Errorf("%w: %v", ErrDecode, err))
		return entry{}
	}
	tr.bytes = memberBytes(c.rec, off, h.Next())
	e := entry{off: off, tr: tr, h: h}
	if err != nil {
		e.st, e.err = stageDecodeHeader, fmt.Errorf("%w: %v", ErrDecode, err)
	}
	return e
}

// memberBytes is the bytes of the member at off: to its next where that
// leads forward inside the record, and to the record's end otherwise.
func memberBytes(rec *resources.Buf, off, next int) int {
	if next > off && next < len(rec.B) {
		return next - off
	}
	return len(rec.B) - off
}

// one runs one member: unwrapped under the member before where related,
// admitted, and run as a request alone runs, its answer held for the record;
// or refused, which for a header that did not decode or that Unwrap refused
// splits the chain (§4.7). It reports whether the member is held between
// attempts, its answer to come.
func (c *chain) one(e *entry) bool {
	p := c.p
	c.cur = *e
	related := e.h.Related()
	if c.isolated && !related {
		c.flush(splits, e.tr) // a refusal's record ends before the next unrelated member
		c.clear, c.isolated = false, false
	}
	if e.err != nil && e.st == stageDecodeHeader {
		c.flush(splitDecode, e.tr)
		c.clear, c.isolated = true, true
		c.prevH = e.h
		c.refusal(e, e.h)
		return false
	}
	if !e.unwrapped {
		var prev Header
		if related {
			prev = c.prevH
		}
		u, err := p.st.Security.Unwrap(e.h, c.rec, prev)
		p.lap(e.tr, stageUnwrap)
		if u == nil {
			if err == nil {
				err = errUnwrapNeither
			} else {
				err = fmt.Errorf("%w: %w", errUnwrapClose, err)
			}
			c.abort(e.tr, err)
			return false
		}
		e.u = u
		switch {
		case err != nil:
			e.st, e.err = stageUnwrap, err
		default:
			if key, ok := p.st.Hold.Cancels(u); ok {
				e.cancel, e.key = true, key
				break
			}
			c.admit(e)
			p.lap(e.tr, stageAdmit)
			if c.stopped || (p.ctx.Err() != nil && (e.err == nil || p.endedByClose(e.err))) {
				// A member admitted after close, one whose admission the
				// close ended, or one after a split that closed the
				// connection, is not run, as a first message is not:
				// nothing more is sent, counted or logged.
				if e.release != nil {
					e.release()
				}
				c.drop(e.tr, nil)
				return false
			}
		}
	}
	c.prevH = e.u
	switch {
	case e.cancel:
		// The cancel is the member before the next and sets no handle, so a
		// related member after it starts from no request (§4.7, Related)
		// and is not answered a failure from before the cancel (§4.3).
		c.prevR = nil
		c.failed, c.failS = false, 0
		p.end(e.tr, false, 0, 0, nil)
		p.endHold(e.key)
		return false
	case e.err == nil:
	case e.st == stageUnwrap:
		c.flush(splitUnwrap, e.tr)
		c.clear, c.isolated = false, true
		c.refusal(e, e.u)
		return false
	case e.st == stageAdmit:
		c.refusal(e, e.u)
		return false
	}
	e.tr.label.admitted(p.st.Flow)
	e.tr.flight = true
	if related && c.failed {
		c.answerFailed(e)
		return false
	}
	var prev *Request
	if related {
		prev = c.prevR
	}
	// decision: a replay hit builds no request, so a related member after a
	// related hit is handed the request from before the hit, whose state the
	// cached reply's call had started from; after an unrelated hit it starts
	// from no request, as that call did. Overturned if a protocol that chains
	// returns cached copies and a hit's own state must carry over.
	release := e.release
	keep := func() { c.keep(release) }
	r, held := p.message(e.tr, c.rec, e.u, prev, keep, c)
	if r != nil || !e.tr.cached || !related {
		c.prevR = r
	}
	return held
}

// admit admits a member after the first, as §4.7 has it: tried once under
// an ended context in the place of the member before it, so a member flow
// control refuses waits for its status in that place, and a try that admits
// holds both places for that moment; where the try would wait, the place is
// given back and it is tried once more; and where it would still wait, the
// replies the chain holds go out first. A chain splits only where it would
// wait anyway, and never waits on flow control holding reply reservations or
// a place.
func (c *chain) admit(e *entry) {
	p := c.p
	try := e.tr.ended()
	release, err := p.st.Flow.Admit(try, e.u)
	if err != nil && errors.Is(err, context.DeadlineExceeded) {
		c.giveBack() // never wait at flow control holding a place

		if release, err = p.st.Flow.Admit(try, e.u); err != nil &&
			errors.Is(err, context.DeadlineExceeded) {
			c.flush(splitFlow, e.tr)
			release, err = p.st.Flow.Admit(e.tr.ctx, e.u)
		}
	}
	if err != nil {
		// Refused on the first try, the member keeps the chain's place for
		// its status; refused once the place was given back, it holds none,
		// which core's cap does only on close.
		e.st, e.err = stageAdmit, err
		return
	}
	c.giveBack()
	e.release = release
	// A member after the first starts its attempt at its own admission, so
	// one that waited behind the members before it does not start on their
	// spent deadline (§6.4).
	e.tr.req.start = c.p.sh.clock.Now()
}

// refusal answers e's refusal at its stage, before Route, as the stages'
// table maps it, under h, into the record the chain is building: mapped
// here, or, for the first member, on the reader.
func (c *chain) refusal(e *entry, h Header) {
	p := c.p
	if !e.unwrapped {
		e.s, e.send = p.mapRefusal(e.tr, h, e.st, e.err)
	}
	c.failed, c.failS = true, e.s
	if !e.send {
		p.end(e.tr, false, 0, 0, e.err)
		return
	}
	c.status1(e, h, e.s, e.err)
}

// answerFailed answers a related member the status of the failed one it would
// have inherited from, with no call (§4.3).
func (c *chain) answerFailed(e *entry) {
	if e.release != nil {
		c.keep(e.release)
	}
	c.status1(e, e.u, c.failS, nil)
}

// status1 holds a reply of status s alone to e, under h.
func (c *chain) status1(e *entry, h Header, s Status, cause error) {
	p := c.p
	buf := c.status(e.tr.ctx, p.st.Header.ReplyLen(h))
	if buf == nil {
		p.end(e.tr, false, 0, 0, cause)
		return
	}
	buf.B = buf.B[:0]
	if err := p.st.Header.Encode(h, s, buf); err != nil {
		buf.Release()
		c.abort(e.tr, stageFault(err))
		return
	}
	p.lap(e.tr, stageEncode)
	c.hold(held{tr: e.tr, h: h, reply: buf, s: s, final: true, err: cause})
}

// reserve takes a member's reply buffer for the chain: when its charge would
// take the chain's held reservations past a quarter of the reply pool's
// ceiling, its bytes the record join frames past the protocol's cap, or it
// does not fit at once while the chain holds replies, those go out first, so
// a chain never waits on the reply pool holding it (§4.7).
func (c *chain) reserve(ctx context.Context, n int) (*resources.Buf, error) {
	p := c.p
	c.room(n)
	// decision: a member that does not fit at once is not refused: the
	// replies before it go out, and it waits under its deadline, since a
	// refusal's status would itself need a buffer from the pool its chain
	// fills. Overturned if a protocol must answer such a member at once.
	//
	// ponytail: TryGet grants only when nothing waits, so under any
	// contention a chain goes out one record per member, each wrapped and
	// written apart, which the reply_pool count shows. Split only when
	// waiting could stall on the chain's own bytes, once the pool reports
	// what it holds outside one request.
	if buf, ok := p.sh.reply.TryGet(p.l.remote, n); ok {
		return buf, nil
	}
	c.flush(splitReplyPool, c.cur.tr)
	return p.sh.reserveReply(ctx, p.l.remote, n)
}

// room sends what the chain holds first when a reservation of n bytes would
// take its held reservations past a quarter of the reply pool's ceiling, or
// the record join frames past the protocol's record cap, so one Frame header
// can state it (§4.7). The record is counted as join frames it: the replies
// held, as encoded, n, Chain's padding between them, and what Wrap adds,
// which the first member's ReplyLen bounds.
func (c *chain) room(n int) {
	p := c.p
	if len(c.held) == 0 {
		return
	}
	if c.charge+p.sh.reply.Charge(n) > p.sh.reply.Ceiling()/4 {
		c.flush(splitQuarter, c.cur.tr)
		return
	}
	size := n + chainPadding*len(c.held) + p.st.Header.ReplyLen(c.held[0].h)
	for _, m := range c.held {
		size += m.n
	}
	if size > p.l.record {
		c.flush(splitRecord, c.cur.tr)
	}
}

// status takes a status's buffer for the chain, as reserve takes a reply's,
// and waits for it only holding the connection's one status wait, the slot
// a refusal alone holds too, both waits within one statusWait from the
// start of the first.
//
// A later member's status takes the slot on the chain's own goroutine, not
// the reader's, while the chain holds the place of the last member it
// admitted (keep), so the chains waiting for the slot stay within the flow
// cap.
func (c *chain) status(ctx context.Context, n int) *resources.Buf {
	p := c.p
	c.room(n)
	if buf, ok := p.sh.reply.TryGet(p.l.remote, n); ok {
		c.free()
		return buf
	}
	c.flush(splitReplyPool, c.cur.tr)
	if !c.slot {
		if c.slotAt, c.slot = p.takeStatus(ctx); !c.slot {
			return nil
		}
	}
	defer c.free()
	return p.sh.reserveStatus(ctx, p.l.remote, n, c.slotAt, p.l.close)
}

// keep holds the place of a member just answered, where message would give
// it back: the chain gives it back once the next member is admitted, once
// that member's first try would wait, or at the chain's end. A refused
// member, which holds no admission of its own, so waits for its status while
// the chain still holds one place, and the chains waiting for a status stay
// within the flow cap (§4.7). The chain never waits holding a place; admit
// makes its first try in one.
func (c *chain) keep(release func()) {
	c.giveBack()
	c.kept = release
}

// giveBack gives back the place keep holds, if any.
func (c *chain) giveBack() {
	if c.kept != nil {
		k := c.kept
		c.kept = nil
		k()
	}
}

// free gives back the connection's status wait, where the chain holds it.
func (c *chain) free() {
	if c.slot {
		c.slot = false
		<-c.p.status
	}
}

// lookup asks the replay cache under an ended context first: when its
// copy's reservation would wait, the replies the chain holds go out, and it
// is asked again under the member's attempt deadline, so the chain never
// waits on the reply pool holding it (§4.7, §6.4).
func (c *chain) lookup(tr *track, h Header) (*resources.Buf, error) {
	cached, err := c.p.st.Replay.Lookup(tr.ended(), h)
	if !copyWaits(err) {
		return cached, err
	}
	c.flush(splitReplyPool, c.cur.tr)
	ctx, cancel := c.p.sh.attempt(tr.ctx)
	defer cancel()
	return c.p.st.Replay.Lookup(ctx, h)
}

func (c *chain) answered(tr *track, h Header, reply *resources.Buf, key uint64, s Status, failed bool, err error) {
	c.failed, c.failS = failed, s
	if tr.cached {
		// A hit's copy is reserved under no client's key, which Join refuses
		// beside the chain's buffers: it is copied into a buffer of the
		// chain's own, tried at once. When that does not fit, the replies
		// before it go out and the hit goes in a record of its own, so
		// nothing waits holding the cache's copy (§4.7).
		//
		// ponytail: only a test protocol both chains and returns copies.
		// Drop the copy once Lookup is handed the client's key, when a
		// protocol that chains returns copies.
		n := recordLen(reply)
		c.room(n)
		own, ok := c.p.sh.reply.TryGet(c.p.l.remote, n)
		if !ok {
			c.flush(splitReplyPool, tr)
			c.hold(held{tr: tr, h: h, reply: reply, key: key, final: true, err: err})
			c.flush(splits, nil)
			return
		}
		own.B = own.B[:0]
		appendParts(own, reply)
		reply.Release()
		reply = own
	}
	c.hold(held{tr: tr, h: h, reply: reply, key: key, s: s, final: true, err: err})
}

// unanswered ends the chain at a member a NoReply row answered: the members
// after it do not run, and the replies before it go out with its interim,
// where its table holds, which grants its credits and those of the members
// after it, whose headers alone are decoded (§4.7). tb is nil for a member
// whose interim is out, which is sent nothing more.
//
// decision: with tb nil the members after it are granted no credits, since there
// are none: Park refuses a member before the last, and the drain's check runs
// before the call. Overturned if a handler can return a NoReply error after its
// interim, before the last member, on a connection that stays open.
func (c *chain) unanswered(tr *track, h Header, tb *OpTable, reply *resources.Buf, err error, release func()) {
	p := c.p
	release()
	defer func() { c.stopped = true }() // once its interim, if any, is out
	if tb == nil || !tb.Holds {
		if reply != nil {
			reply.Release()
		}
		p.end(tr, false, 0, 0, err)
		c.flush(splits, nil)
		return
	}
	if reply == nil {
		if reply = c.status(tr.ctx, p.st.Header.ReplyLen(h)); reply == nil {
			p.end(tr, false, 0, 0, err)
			c.flush(splits, nil)
			return
		}
	}
	after := laterHeaders.Get().(*[]Header)
	*after = c.later(*after)
	reply.B = reply.B[:0]
	ierr := p.st.Hold.Interim(h, true, *after, reply)
	clear(*after)
	*after = (*after)[:0]
	laterHeaders.Put(after)
	if ierr != nil {
		reply.Release()
		p.end(tr, false, 0, 0, ierr)
		c.flush(splits, nil)
		c.close(stageFault(ierr))
		return
	}
	c.hold(held{tr: tr, h: h, reply: reply, err: err})
	c.flush(splits, nil)
}

// pended holds a pending member's interim, which carries no track since its
// request goes on, and sends it at once with the replies before it (§4.7).
func (c *chain) pended(h Header, interim *resources.Buf, key uint64) {
	c.hold(held{h: h, reply: interim, key: key})
	c.flush(splits, nil)
}

// unannounced sends the replies before a member held with no interim (RFC 24
// §4.3: a held call holds no reply reservation).
func (c *chain) unannounced() { c.flush(splits, nil) }

// laterHeaders is the slices of later members' headers an interim is handed,
// taken only on a drain's refusal: a connection runs up to its cap of
// requests at once, so no per-connection slice is safe (§4.7).
var laterHeaders = sync.Pool{New: func() any { s := make([]Header, 0, 8); return &s }}

// later appends to hs the headers of the members after the one running, each
// at the next of the one before; one that does not decode, or a step that is
// not forward inside the record, ends them.
func (c *chain) later(hs []Header) []Header {
	p := c.p
	off, next := c.cur.off, c.cur.next()
	for next > off && next < len(c.rec.B) {
		h, err := p.decodeMember(c.rec, next)
		if h == nil || err != nil {
			break
		}
		hs = append(hs, h)
		off, next = next, h.Next()
	}
	return hs
}

// hold adds a reply to the record the chain is building; once the chain has
// stopped, the reply is dropped and its request ended unsent.
func (c *chain) hold(m held) {
	if c.stopped {
		m.reply.Release()
		c.p.end(m.tr, false, 0, 0, m.err)
		return
	}
	m.n = recordLen(m.reply)
	c.held = append(c.held, m)
	c.charge += m.reply.Charge()
}

// flush sends the record the chain holds, joined and wrapped once, unless it
// is a header's refusal, which no Wrap sees; tr is the member that sends it,
// if any, under whose series why, where it is one of the split reasons,
// counts the split. A flush that holds nothing changes nothing, and a
// refusal's record keeps its clear and isolated marks across a split inside
// it: only its end clears them. Once the connection's close has cancelled
// the members' contexts, what the chain holds is dropped, neither joined nor
// wrapped, each member ended unsent (§6.5).
func (c *chain) flush(why split, tr *track) {
	p := c.p
	if len(c.held) == 0 {
		return
	}
	defer func() { c.held, c.charge = c.held[:0], 0 }()
	if p.ctx.Err() != nil {
		for _, m := range c.held {
			m.reply.Release()
			p.end(m.tr, false, 0, 0, m.err)
		}
		return
	}
	if why < splits && tr != nil {
		tr.series().split(why)
	}
	// The record's wrap, its join included, and its send are observed once,
	// as its first reply's request's, timed from here, so no member's run
	// lands in them; a record of an interim alone, which answers no request,
	// times neither, as an interim alone does (§10.1).
	var first *track
	if c.held[0].final {
		first = c.held[0].tr
		first.mark = p.sh.clock.Now()
	}
	rec, err := c.join()
	if err == nil && !c.clear {
		err = p.st.Security.Wrap(c.held[0].h, rec)
	}
	if err != nil {
		if rec != nil {
			rec.Release()
		}
		for _, m := range c.held {
			p.end(m.tr, false, 0, 0, err)
		}
		c.close(stageFault(err))
		return
	}
	if !c.clear {
		p.lap(first, stageWrap)
	}
	// The record is queued under the least and greatest of its members'
	// keys, so a callback naming any member goes ahead of it (§6.2); not the
	// first and last, since a client picks its message IDs and a chain's need
	// not rise.
	lo, hi := c.held[0].key, c.held[0].key
	for _, m := range c.held[1:] {
		lo, hi = min(lo, m.key), max(hi, m.key)
	}
	sent := p.out(rec, lo, hi)
	p.lap(first, stageSend)
	if tr != nil {
		// The member that sends it times the stage it is in from the
		// record's end, so that stage holds none of the record's time.
		tr.mark = first.mark
	}
	for _, m := range c.held {
		p.end(m.tr, sent && m.final, m.s, m.n, m.err)
	}
}

// chainPadding is the room a joined record keeps for what HeaderCodec.Chain
// adds before each reply, which the record cap's check counts too: each
// member's ReplyLen already counts its padding, and a record that grows past
// its room reallocates.
const chainPadding = 7

// join makes one record of the held replies: one alone as it is, more
// through resources.Join, each appended after HeaderCodec.Chain points the
// one before at it, every part of it, a lent segment's bytes too, and
// released once copied, so its bytes are held past its
// charge for that copy alone (RFC 24 §2.5). The record's room is its
// replies' bytes, Chain's padding between them, and what Wrap adds in place,
// which the first member's ReplyLen bounds, never past the members' charges,
// which Join refuses: a reply an encoder grew past its charge grows the
// record past its room, uncharged, as a request alone sends such a reply.
func (c *chain) join() (*resources.Buf, error) {
	if len(c.held) == 1 {
		// One reply needs no join: it is the record as the member holds it,
		// its own charge carrying it to the writer unchanged.
		return c.held[0].reply, nil
	}
	n := 0
	bufs := make([]*resources.Buf, len(c.held))
	for i, m := range c.held {
		n += m.n
		bufs[i] = m.reply
	}
	n += chainPadding*(len(c.held)-1) + c.p.st.Header.ReplyLen(c.held[0].h)
	rec := resources.Join(min(n, int(c.charge)), bufs...)
	prev := 0
	var err error
	for i, m := range c.held {
		if i > 0 && err == nil {
			err = c.p.st.Header.Chain(rec, prev)
		}
		prev = len(rec.B)
		appendParts(rec, m.reply)
		m.reply.Release()
	}
	return rec, err
}

// appendParts copies every part of reply to rec's end, a lent segment's bytes
// among them.
func appendParts(rec, reply *resources.Buf) {
	var parts [8][]byte // so a reply of few parts allocates no list
	for _, part := range reply.AppendBuffers(parts[:0]) {
		rec.B = append(rec.B, part...)
	}
}

// abort ends the chain on a nil header or a reply that does not encode: the
// connection closes with err, and nothing more is sent.
func (c *chain) abort(tr *track, err error) {
	c.drop(tr, err)
	c.close(err)
}

// drop ends the chain with nothing more sent: each held reply is released
// and its request ended with err, and so is tr's.
func (c *chain) drop(tr *track, err error) {
	p := c.p
	for _, m := range c.held {
		m.reply.Release()
		p.end(m.tr, false, 0, 0, err)
	}
	c.held, c.charge = c.held[:0], 0
	p.end(tr, false, 0, 0, err)
	c.stopped = true
}

// halted says the chain has stopped, its connection closed or a NoReply
// member answered, so the member running neither calls nor answers.
func (c *chain) halted() bool { return c.stopped }

// close closes the connection with err and stops the chain.
func (c *chain) close(err error) {
	c.stopped = true
	c.p.l.close(err)
}
