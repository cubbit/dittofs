package core

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// member is one decoded member of a compound: its row, its invocation, its
// reply bound, as its room in the compound's record left it, whether that room
// already lowered it, and whether the drain refuses it.
type member struct {
	op      *Op
	inv     Invocation
	bound   int
	room    int  // the room its hook was handed at the second ask, handed again just before it runs
	short   bool // its second ask already answered less than its first, and counted it
	refused bool // judged while draining: its role is none (§4.7)
}

// members decodes the members of the compound row's request inv from rest,
// the bytes after the compound's own arguments. It refuses a Count past the
// row's MaxMembers with ErrTooLong before it reads a member. Each member's
// code is read with the members table's ReadOp, which takes at least one
// byte, its row's Versions checked against v, and its arguments read with
// that row's Decode, which takes no more than are left; the walk moves on by
// the bytes each took.
//
// It returns the members that decoded and, where one did not, names a code
// the table lacks or is refused for its version, that member's index, its
// code where it was read, and its error, the members before it to run first.
// With every member decoded, bytes left after the last are the compound's
// decode error, and no member is returned. A refusal of the compound whole,
// its cap or its trailing bytes, comes back with at -1.
func members(row *Op, inv Invocation, rest []byte, v Version) (ms []member, at int, code uint32, err error) {
	if inv.Count > row.MaxMembers {
		return nil, -1, 0, fmt.Errorf("%w: %d members, past the cap of %d", ErrTooLong, inv.Count, row.MaxMembers)
	}
	if inv.Count < 0 {
		return nil, -1, 0, fmt.Errorf("%w: a count of %d members", ErrDecode, inv.Count)
	}
	tb := row.Members
	ms = make([]member, 0, inv.Count)
	for i := range inv.Count {
		c, n, err := tb.ReadOp(rest)
		if err == nil && (n < 1 || n > len(rest)) {
			err = fmt.Errorf("a code of %d bytes, %d left", n, len(rest))
		}
		if err != nil {
			return ms, i, 0, fmt.Errorf("%w: member %d: %v", ErrDecode, i, err)
		}
		rest = rest[n:]
		op := tb.Ops[c]
		if op == nil {
			return ms, i, c, fmt.Errorf("%w: member %d's code %d", ErrNotSupported, i, c)
		}
		// decision: a member's version is judged before its arguments are
		// read, so one outside its row's Versions is never decoded: it takes
		// every byte left, as a code no version defines does, and is refused
		// with ErrVersion, never a decode error, however its bytes read under
		// v (§4.7). Overturned if a protocol's compound needs a member's
		// arguments read before its version is judged.
		if v < op.Versions.First || v > op.Versions.Last {
			return ms, i, c, fmt.Errorf("%w: member %d's code %d at version %d", ErrVersion, i, c, v)
		}
		minv, m, err := op.Decode(rest, v)
		if err == nil && (m < 0 || m > len(rest)) {
			err = fmt.Errorf("arguments of %d bytes, %d left", m, len(rest))
		}
		if err != nil {
			return ms, i, c, fmt.Errorf("%w: member %d: %v", ErrDecode, i, err)
		}
		rest = rest[m:]
		ms = append(ms, member{op: op, inv: minv})
	}
	if len(rest) > 0 {
		return nil, -1, 0, fmt.Errorf("%w: %d bytes after the last member", ErrDecode, len(rest))
	}
	return ms, len(ms), 0, nil
}

// roleOf is the role of a request to op, decoded as inv: its row's, unless
// its Invocation's Role, over the decoded arguments, says otherwise.
func roleOf(op *Op, inv Invocation, r *Request) Role {
	if inv.Role != nil {
		return inv.Role(r)
	}
	return op.Role
}

// judge says whether a compound runs whole while draining: each member's
// role, its row's or its Invocation's over its decoded arguments, asked
// before Resolve, is one the drain serves, and decoded, whether the walk,
// which ended in err, met no member that does not decode. A member refused
// for its version is not one: it takes no role, and the compound is judged by
// the members before it (§4.7). It marks each member whose role is none as
// refused, and collects every filehandle the members name, from which the
// drain's error is decided once for the whole compound.
func judge(ms []member, err error, r *Request) (whole, decoded bool, handles []vfs.Handle) {
	decoded = err == nil || errors.Is(err, ErrVersion)
	whole = decoded
	for i := range ms {
		m := &ms[i]
		if roleOf(m.op, m.inv, r) == RoleNone {
			m.refused, whole = true, false
		}
		handles = append(handles, handlesOf(m.inv)...)
	}
	return whole, decoded, handles
}

// compound runs a compound row's request from its members' walk to out:
// every member decoded first; each member's bound handed its room within the
// protocol's record cap; one reply buffer of the members' bounds, each with
// its result head, and the compound's header and head, refused past the
// record cap or a quarter of the reply pool's ceiling; while draining, the
// compound judged whole, the drain read once, after that buffer is reserved
// and before any member runs, and the drain's error its refused members get
// decided once; then each member in turn, through the row's checks, Resolve,
// the drain and its chain, carrying r between them, the first failure ending
// the reply, a NotFailure row's status being none (RFC 20 §4.3), and one a
// NoReply row maps leaving it unanswered. The head, which the compound's own
// Invocation encodes, goes first and again, in place, with the final status
// and count, unless the record, with the room its wrap adds, passes the cap,
// which is refused with the reply-too-big status. A compound refused whole is
// answered its status alone, whose head, with no results, its header's codec
// writes.
//
// Its stages are timed as a request's are, its decode_args on through the
// members' walk. route, the run of its own row checks, starts route's sum,
// and each member's runs of route, resolve_ids, map_error and encode add to
// their stage's; each stage is observed once, as the compound ends (RFC 20
// §10.1).
//
// decision: the compound's header and head, written before its first member
// and rewritten after its last, are no member's encode run, so, as any step
// between two stages, the write falls into the first member's route and the
// rewrite into wrap. Overturned if §10.1 counts them under encode.
func (p *pipeline) compound(tr *track, h Header, r *Request, tb *OpTable, row *Op, inv Invocation, rest []byte, route time.Duration, release func()) {
	ctx, v, errs := tr.ctx, h.Version(), tb.Errors
	var sum sums
	sum.add(stageRoute, route)
	defer sum.observe(tr)
	if inv.EncodeHead == nil {
		// A compound row whose Decode sets no head is a fault of the
		// protocol's wiring, since no reply could carry the compound's
		// status: the connection closes naming the row (RFC 20 §4.7).
		release()
		p.st.Replay.Drop(h)
		p.drop(tr, nil, fmt.Errorf("%w: the %s row's Decode sets no EncodeHead", errWiring, row.Name))
		return
	}
	ms, at, code, err := members(row, inv, rest, v)
	if at < 0 {
		p.refused(tr, stageDecodeArgs)
		p.lap(tr, stageDecodeArgs)
		p.finish(tr, h, tb, errs, row, Invocation{}, nil, err, release, alone{p}, nil)
		return
	}
	p.lap(tr, stageDecodeArgs)
	// The reply bound counts each member's result head, which the members'
	// EncodeResult writes ahead of its reply, beside its bound. Each member's
	// bound is first taken for the record cap less the compound's ReplyLen
	// and its own head, as a request's is, then handed its room: what the cap
	// leaves after ReplyLen, the members before it and their heads at their
	// bounds, its own head, and those after it with theirs. A READ's hook
	// lowers its count to fit, one the room leaves no byte refuses the
	// compound, and so do bounds no hook lowers that pass the cap, all before
	// any member runs. Each hook is asked a third time just before its member
	// runs, with the room it was handed at the second ask, its head already
	// counted: what a member before it resolved, an NFSv4.1 session's reply
	// budget, is then known, a hook may only lower its count or refuse, which
	// refuses that member alone, and the reservation below is not grown (RFC 20
	// §4.3).
	//
	// ReplyLen holds the header, the compound's head, the room the wrap adds
	// and one result head, the head of a member that does not decode, which
	// no member's own head stands for: fixed is the first three, and that
	// head, with its row's failure body, is counted only where a member did
	// not decode.
	mts := p.sh.tables[row.Members] // resolved with its parent's, at NewServer
	rh := mts.result                // one member's result head
	fixed := p.st.Header.ReplyLen(h) - rh
	rl, after := fixed, 0
	if err != nil {
		// The member that did not decode is answered a result head and,
		// unless its version refused it, its row's failure body. Both are
		// counted here, so the cap check and the reservation below hold them;
		// a version refusal's result is ILLEGAL's, void.
		rl += rh
		if !errors.Is(err, ErrVersion) {
			rl += failBound(row.Members, code, v)
		}
	}
	for i := range ms {
		ms[i].bound, _ = ms[i].inv.Bound(r, p.l.record-rl-rh)
		after += rh + ms[i].bound
	}
	n, shortened := rl, 0
	var big error
	for i := range ms {
		m := &ms[i]
		after -= rh + m.bound
		n += rh
		m.room = p.l.record - n - after
		b, err := m.inv.Bound(r, m.room)
		if err != nil {
			// Whatever the hook answered, a room it refuses is ErrReplyTooBig,
			// which NewOpTable guarantees every table maps (RFC 20 §4.3).
			big = fmt.Errorf("%w: member %d is refused within the record cap of %d: %v", ErrReplyTooBig, i, p.l.record, err)
			break
		}
		if b < m.bound {
			shortened++
			m.short = true
		}
		m.bound, n = b, n+b
	}
	switch {
	case big != nil:
	case n > p.l.record:
		big = fmt.Errorf("%w: a compound's reply of %d bytes past the record cap of %d", ErrReplyTooBig, n, p.l.record)
	// decision: one reply buffer for the whole compound, its charge refused
	// past a quarter of the reply pool's ceiling: held across every member's
	// call, a charge the whole ceiling could hold would let one compound
	// stall every reply on the node until it ends. The ceiling: a compound
	// within the record cap whose charge passes a quarter is refused, not
	// shortened; at the 16 MiB floor an NFS compound, within its transfer
	// class, never is. Charge the exact size past the transfer class when
	// such a compound is seen refused.
	//
	// ponytail: one reservation of the summed bounds, held whole while the
	// compound runs, as §4.3 has it, so four such compounds still fill the
	// pool until each client's turns bound its share. The reservation is
	// sized before SEQUENCE sets the session's reply budget: release what the
	// third ask frees when a profile shows the pool held by that excess.
	case p.sh.reply.Charge(n) > p.sh.reply.Ceiling()/4:
		big = fmt.Errorf("%w: a compound's reply of %d bytes", ErrReplyTooBig, n)
	}
	if big != nil {
		p.refused(tr, stageReplyTooBig)
		p.lap(tr, stageReplyTooBig)
		p.finish(tr, h, tb, errs, row, Invocation{}, nil, big, release, alone{p}, nil)
		return
	}
	reply, rerr := p.sh.reserveReply(ctx, p.l.remote, n)
	if rerr != nil {
		if st, ok := reservationStage(rerr); ok {
			p.refused(tr, st)
			p.lap(tr, st)
		}
		p.finish(tr, h, tb, errs, row, Invocation{}, nil, rerr, release, alone{p}, nil)
		return
	}
	p.lap(tr, stageReplyWait)
	// The drain is read once the reply is reserved, which can wait: a
	// compound that waited through the drain's start has not been handed to
	// the service, so it is a new request, which the drain judges (§3.1).
	var drained error // the drain's error, which every member it refuses gets
	if p.draining.Load() {
		if whole, decoded, handles := judge(ms, err, r); !whole {
			// A member that does not decode counts as refused with a NoReply
			// row, and a compound with any member refused with one answers
			// nothing and runs nothing; any other runs to its first refused
			// member and is answered there (§4.7).
			silent := !decoded
			drained = ErrDraining
			if !silent {
				// decision: asked before any member resolves, under r.Call,
				// which the Router builds once for the compound and every
				// member passes to the service: Resolve maps wire IDs alone,
				// and MoveTarget's admission resolves the identity on each
				// share. Overturned if a member's Resolve may change the call.
				drained = p.drainErr(ctx, r.Call, handles)
			}
			for _, m := range ms {
				if _, reply, _, _ := row.Members.Errors.Map(drained, m.op, v); m.refused && !reply {
					silent = true
				}
			}
			if silent {
				// decision: counted under decode_args, as §10.1 has it, judged whole
				// before any member resolves its IDs, though once the reply is
				// reserved (§3.1): decode_args and reply_wait are already observed,
				// so the judgment falls into map_error, timed from reply_wait's end.
				p.refused(tr, stageDecodeArgs)
				p.finish(tr, h, tb, errs, row, Invocation{}, reply, ErrDraining, release, alone{p}, nil)
				return
			}
		}
	}
	mts.readsShortened(shortened)
	reply.B = reply.B[:0]
	mt := row.Members
	if encErr := p.st.Header.Encode(h, 0, reply); encErr != nil {
		reply.Release()
		release()
		p.st.Replay.Drop(h)
		p.drop(tr, nil, stageFault(encErr))
		return
	}
	head := len(reply.B)
	if encErr := inv.EncodeHead(reply, 0, 0, v); encErr != nil {
		reply.Release()
		release()
		p.st.Replay.Drop(h)
		p.drop(tr, nil, stageFault(encErr))
		return
	}
	headLen := len(reply.B) - head

	var (
		status Status
		count  int
		last   error
		failed bool
		// a member that ran has a Cacheable row, whatever the members after
		// it answered
		ranCacheable bool
		// the connection's close cancelled the request after a member answered
		cancelled bool
	)

	for i, m := range ms {
		s, send, notFailure, ran, cut, closed, merr := p.member(
			tr, mts, mt.Errors, m, r, v, drained, &sum,
		)
		if ran && m.op.Cacheable {
			ranCacheable = true
		}

		if !send && !cut && ranCacheable && closed {
			// decision: a member that answers after the close's cancel, or
			// that the cancel left unanswered (it panicked, answered the
			// service's delay, mapped to the fault, or was refused before its
			// handler), once it or a member before it ran a Cacheable row, is
			// encoded as the status its table maps it, the fault where it
			// maps none (the cancel's own), and the compound is kept for its
			// retransmission and sent to no one: a retransmission is never
			// run again from the first member (RFC 20 §6.5), a later member's
			// delay or fault included. Overturned if a protocol must not answer
			// a member with the fault where its call may have changed state.
			if s == 0 {
				s = mt.Errors.fault
			}

			cut = true
		}

		if !send && !cut {
			p.unanswered(tr, h, tb, reply, merr, release)
			return
		}
		if encErr := p.result(mt, reply, m.op.Code, s, m.inv.Encode, v); encErr != nil {
			reply.Release()
			release()
			p.st.Replay.Drop(h)
			p.drop(tr, nil, stageFault(encErr))
			return
		}
		sum.add(stageEncode, p.since(tr))
		status, last, count = s, merr, count+1

		failed = s != 0 && !notFailure

		if cut {
			// decision: a compound the close cancelled after this member
			// answered is ended here, the member after it, if any, answered
			// as the table maps a service's delay (a table with no delay row
			// for it, NFSv4's, answers its fault status), so the reply is
			// whole and its retransmission is answered it, never run again
			// from its first member (RFC 20 §6.5). Overturned if a protocol's
			// delay row may not answer a member that never ran. A member that failed
			// ends the compound as it stands: no result follows it (RFC 8881
			// section 16.2.3), and its status stays the compound's.
			var more bool
			if !failed {
				if more = i+1 < len(ms); more {
					code = ms[i+1].op.Code
				} else {
					more = err != nil
				}
			}

			if more {
				var next *Op
				if i+1 < len(ms) {
					next = ms[i+1].op
				}

				status, _, _, _ = mt.Errors.Map(vfs.ErrDelay, next, v)
				// The next member's counted bound is its reply's largest
				// encoding, or a READ's clamp to the room, whose failure arm is
				// void, so the bound holds the failure body written here too. A
				// member that did not decode writes its row's body, counted
				// with its result head above, but not when its version refused
				// it: that result is ILLEGAL's, void, as the walk's ending is.
				var fail func(*resources.Buf, Version) error
				if i+1 < len(ms) || !errors.Is(err, ErrVersion) {
					fail = failBody(mt, code)
				}
				if encErr := p.result(mt, reply, code, status, fail, v); encErr != nil {
					reply.Release()
					p.st.Replay.Drop(h)
					release()
					p.drop(tr, nil, stageFault(encErr))

					return
				}

				count++
			}

			cancelled = true

			break
		}

		if failed {
			break
		}
	}

	if err != nil && !failed && !cancelled {
		// The member that did not decode, names a code the table lacks or is
		// refused for its version, once the members before it have run,
		// counted where a request alone's would be: a code the table lacks
		// and a version refused at route, the rest at decode_args. A version
		// refusal is mapped with the member's row, as a request alone's is.
		var op *Op
		if errors.Is(err, ErrVersion) {
			op = mt.Ops[code]
		}
		if errors.Is(err, ErrNotSupported) || errors.Is(err, ErrVersion) {
			mts.refused(stageRoute)
		} else {
			mts.refused(stageDecodeArgs)
		}
		var send bool
		status, send, _ = p.mapped(tr, mt.Errors, err, op, v, true)
		sum.add(stageMapError, p.since(tr))
		if !send {
			p.unanswered(tr, h, tb, reply, err, release)
			return
		}
		// A version refusal's result is OP_ILLEGAL's, void, so only a code
		// that did not decode carries its row's failure body.
		var fail func(*resources.Buf, Version) error
		if !errors.Is(err, ErrVersion) {
			fail = failBody(mt, code)
		}
		if encErr := p.result(mt, reply, code, status, fail, v); encErr != nil {
			reply.Release()
			release()
			p.st.Replay.Drop(h)
			p.drop(tr, nil, stageFault(encErr))
			return
		}
		sum.add(stageEncode, p.since(tr))
		last, count = err, count+1
	}
	// The record the wrap sends is what the members wrote past the header and
	// the head, and fixed, which holds those two and the room the wrap adds.
	// One past the record cap, which only a member whose Encode wrote past its
	// bound leaves, is refused with the reply-too-big status: its results are
	// not sent, the compound is answered its status alone, as one refused
	// whole, and the fault is logged at error, as an error no row maps is.
	//
	// decision: the refusal is answered through the compound row, which is
	// not Cacheable, so it is neither kept for a retransmission nor committed
	// to an NFSv4.1 slot, and a resend runs the members again, a WRITE or a
	// SETATTR among them, the resend RFC 20 §4.3 warns of: a refusal kept in
	// its place would answer every resend with a status that says nothing of
	// what ran, and none could succeed. Only a bound its Encode passes reaches
	// this. Overturned if a client is seen resending such a compound.
	size := recordLen(reply)
	if wrapped := size - head - headLen + fixed; wrapped > p.l.record {
		reply.Release()
		big := fmt.Errorf("%w: a compound's record of %d bytes, with the room its wrap adds, past the record cap of %d", ErrReplyTooBig, wrapped, p.l.record)
		p.sh.log.LogAttrs(ctx, slog.LevelError, "a compound's members wrote past their bounds", tr.attrs(big)...)
		p.finish(tr, h, tb, errs, row, Invocation{}, nil, big, release, alone{p}, nil)
		return
	}
	// The compound's head lies in the reply's first part, which a READ's
	// segment, lent after it, ends.
	again := &resources.Buf{B: reply.Head()[head : head : head+headLen]}
	if encErr := inv.EncodeHead(again, status, count, v); encErr != nil || len(again.B) != headLen {
		reply.Release()
		release()
		p.st.Replay.Drop(h)
		p.drop(tr, nil, fmt.Errorf("%w: a compound's head of %d bytes rewritten as %d (%v)", errWiring, headLen, len(again.B), encErr))
		return
	}
	// The compound row's own Cacheable column is not read: the reply is kept
	// where a member that ran has a Cacheable row, and never otherwise, so a
	// compound of reads alone cannot turn the cache over (§4.7). The place is
	// released after the store, so a retransmission that finds the place free
	// finds the reply kept (§4.7).
	if ranCacheable {
		p.st.Replay.Store(h, reply)
	} else {
		p.st.Replay.Drop(h)
	}

	release()

	if cancelled {
		// Kept for the retransmission, sent to no one: the connection is
		// gone (§6.5).
		reply.Release()
		p.end(tr, false, 0, 0, last)

		return
	}
	var key uint64
	if tb.Holds {
		key = p.st.Hold.Key(h)
	}
	p.end(tr, p.send(tr, h, reply, key), status, size, last)
}

// member runs one member of a compound to its status: the row's checks,
// Resolve, the expired credential, the drain, which answers a refused member
// drained, and its chain, under r as the member before left it. A refusal
// counts under the stage that refused it, in the members' table's series.
// send is false for an error a NoReply row maps, which leaves the whole
// compound unanswered (RFC 20 §4.3): a results array cut short under a
// success is malformed; and once the connection's close has cancelled the
// request's context, whatever the member answered, so the compound is
// ended with no member after it run (RFC 20 §6.5), kept for its retry where
// cut says the member answered whole. The close's own cancel
// is mapped as no error. notFailure is a NotFailure row's status, past which
// the compound runs its next member. ran says the member ran as the
// duplicate-request cache counts it: its handler was called and answered no
// error, or one its table maps to a status other than the fault, ErrDelay,
// the close's own cancel and a refusal before the handler never counted
// among them (§4.7). Its
// runs of route, resolve_ids and map_error are added to sum. closed is whether
// the close had cancelled the request when the member ended, read once for cut
// and send.
func (p *pipeline) member(
	tr *track, mts *tableSeries, errs *ErrorTable, m member,
	r *Request, v Version, drained error, sum *sums,
) (s Status, send, notFailure, ran, cut, closed bool, err error) {
	var called, tooBig bool
	err = p.check(m.op, r)
	sum.add(stageRoute, p.since(tr))
	if err != nil {
		mts.refused(stageRoute)
	} else {
		err = m.inv.Resolve(r)
		if err == nil && !m.refused {
			// A count is only ever lowered: a hook that answers more than it
			// reserved is refused like one with no byte left (RFC 20 §4.3).
			if b, berr := m.inv.Bound(r, m.room); berr != nil {
				err = fmt.Errorf("%w: a member's bound refuses it", berr)
				tooBig = true
			} else if b > m.bound {
				err = fmt.Errorf("%w: a member's bound passes what it reserved", ErrReplyTooBig)
				tooBig = true
			} else if b < m.bound && !m.short {
				// decision: counted when the bound is lowered, before the member's
				// expiry check and its handler, as the second ask counts before any
				// member runs, so a READ refused after this still counts. Move both
				// counts past the handler if the metric must mean reads answered short.
				mts.readsShortened(1)
			}
		}
		if err == nil && p.expired(r) && !m.op.Expired && roleOf(m.op, m.inv, r) != RoleRelease {
			err = ErrExpired
		}
		if err == nil && m.refused {
			err = drained
		}
		switch {
		case tooBig:
			mts.refused(stageReplyTooBig)
		case err != nil:
			mts.refused(stageResolveIDs)
		}
		if err != nil {
			sum.add(stageResolveIDs, p.since(tr))
		}
	}
	if err == nil {
		r.invoke = m.inv.Call
		tr.ran = true
		called = true
		err = mts.chains[m.op.Code](tr.ctx, r)
		// The hinge marks the call's start, which ends resolve_ids, and its
		// end, from which map_error is timed (§10.1).
		sum.add(stageResolveIDs, r.callStart.Sub(tr.mark))
		tr.mark = r.callEnd
	}
	send = true
	switch {
	case err == nil, p.endedByClose(err):
	case errors.Is(err, errPanicked):
		s = errs.fault
	default:
		s, send, notFailure = p.mapped(tr, errs, err, m.op, v, true)
	}

	// The close's own cancel is no result: a member it cut short did not run,
	// so a compound with nothing else Cacheable that ran is dropped and its
	// retransmission runs again (RFC 20 section 6.5).
	ran = called && !p.endedByClose(err) && !errors.Is(err, vfs.ErrDelay) && (err == nil || s != errs.fault)

	sum.add(stageMapError, p.since(tr))

	// cut: the member answered, its result is whole, and the close cancelled
	// the request after it; the cancel itself is no answer.
	//
	// A member sees the close once: a cancel landing between two reads would
	// have it cut and sent at the same time, or neither.
	closed = tr.ctx.Err() != nil
	cut = send && ran && closed

	if p.memberGap != nil {
		p.memberGap(tr.ctx)
	}

	return s, send && !closed, notFailure, ran, cut, closed, err
}

// recordLen is the bytes of every part of reply, a READ's lent segments among
// them: the record the writer sends, before the wrap.
func recordLen(reply *resources.Buf) int {
	var parts [8][]byte
	n := 0
	for _, part := range reply.AppendBuffers(parts[:0]) {
		n += len(part)
	}
	return n
}

// result encodes one member's result into reply: its head, then, where the
// member decoded, its own reply.
func (p *pipeline) result(mt *OpTable, reply *resources.Buf, code uint32, s Status, enc func(*resources.Buf, Version) error, v Version) error {
	if err := mt.EncodeResult(reply, code, s, v); err != nil {
		return err
	}
	if enc == nil {
		return nil
	}
	return enc(reply, v)
}

// failBody is the body a member's result carries when its arguments did not
// decode, or it never ran: the row's Fail, nil where the result's failure arm
// is void or the code names no row.
func failBody(mt *OpTable, code uint32) func(*resources.Buf, Version) error {
	if row := mt.Ops[code]; row != nil {
		return row.Fail
	}
	return nil
}

// failBound is the most bytes a member's failure body writes at v: the row's
// FailBound, or 0 where the code names no row or the row writes none.
func failBound(mt *OpTable, code uint32, v Version) int {
	if row := mt.Ops[code]; row != nil && row.FailBound != nil {
		return row.FailBound(v)
	}
	return 0
}
