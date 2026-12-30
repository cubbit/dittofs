// Package dcerpc serves DCE/RPC (C706, MS-RPCE) over a pipe's bytes: it binds
// a client to a pipe's one interface, puts its requests together, and runs
// each as a row of the interface's table. It knows nothing of what carries the
// bytes.
package dcerpc

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The bytes one endpoint holds.
//
// decision: a request is held to 256 KiB of arguments, where Samba allows 4
// MiB: it holds some 7,000 SIDs to look up, the largest call served, and a
// client that never finishes one holds no more. The replies nobody has read
// are held to four times that. Overturned by a client whose calls need more.
const (
	maxRequest = 256 << 10
	maxReply   = 1 << 20
)

// maxContexts is how many contexts a client may have accepted at once.
//
// decision: each names the pipe's one interface in its one encoding, so a
// client needs a single one, and one past the bound is refused as past a local
// limit. Overturned by a client that binds more.
const maxContexts = 16

// ErrLimit refuses bytes that would take the endpoint past a bound: a request
// longer than it takes, or one with no room for its answer until the replies
// before it are read. What it refuses is dropped, and the binding stays.
var ErrLimit = errors.New("dcerpc: past a pipe's bound")

// ErrBroken refuses every byte after one that was no RPC message: where the
// next message begins is unknown, so the client has to open the pipe again.
var ErrBroken = errors.New("dcerpc: the pipe's bytes are not RPC messages")

// Interface is an RPC interface and the pipe that serves it.
type Interface struct {
	Pipe         string // as \pipe\<Pipe> names it
	ID           UUID
	Major, Minor uint16
	// Table is its calls by opnum, over ErrorTable. Each reply is encoded twice,
	// to be measured and then held, to the same bytes, by a Writer whose Err the
	// encoder returns.
	Table *core.OpTable
	// State makes what an open pipe keeps between its calls, each of which finds
	// it in its core.Request's State; they run one at a time. nil: it keeps nothing.
	State func(Client) any
	// Wrote, where set, is given State's value as each Write returns, to drop what
	// is kept for the calls of that Write alone.
	Wrote func(state any)
}

// ErrorTable maps an interface's errors to the statuses of its faults: core's
// refusals, and rows, the interface's own. An error no row maps is an
// unspecified fault, so a call that can say why it failed does so in its
// reply.
func ErrorTable(rows ...core.ErrorRow) *core.ErrorTable {
	return core.NewErrorTable(faultUnspecified, append([]core.ErrorRow{
		{Err: core.ErrDecode, Status: faultBadStub},
		{Err: core.ErrNotSupported, Status: faultOpRange},
		{Err: core.ErrReplyTooBig, Status: faultReplyTooBig},
	}, rows...)...)
}

// Endpoint is one open pipe's side of an RPC connection. Its methods are safe
// for concurrent use.
type Endpoint struct {
	iface Interface
	state any // iface's, for the calls
	account

	// turn holds a token while no Write runs, and guards the fields up to mu.
	turn chan struct{}
	in   []byte // a PDU's first bytes, until the rest arrive
	binding
	call     *partial // the request whose last fragment has not arrived
	skipping bool     // a refused request's fragments are dropped up to its last
	charged  int      // what in and call are charged

	mu     sync.Mutex
	out    []byte // replies, every byte charged; only the Write holding the turn adds
	read   int    // how many of out's bytes were read, always under half
	broken bool   // bytes came that were no RPC, or were dropped, and out has the last reply; only that Write sets it
}

// binding is what a client's bind and alter_contexts settled.
type binding struct {
	bound    bool     // a bind was accepted
	contexts []uint16 // the contexts accepted
	frag     int      // the longest fragment to send
	group    uint32
}

// partial is a request being put together.
type partial struct {
	callID uint32
	request
}

// Read moves the oldest reply bytes into p, returning how many and how many
// are left. It never waits, for a call that is running least of all.
func (e *Endpoint) Read(p []byte) (n, left int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	n = copy(p, e.out[e.read:])
	e.read += n
	left = len(e.out) - e.read
	if e.read >= left {
		// What is left moves to a buffer of its own, which lets go of the
		// bytes read. It is never more than they were, so the moves together
		// copy no more than the reads did.
		gone := e.read
		e.out, e.read = append([]byte(nil), e.out[e.read:]...), 0
		e.give(gone)
	}
	return n, left
}

// Peek copies the oldest reply bytes into p, which stay to be read, and returns
// how many, and how many it left out.
func (e *Endpoint) Peek(p []byte) (n, left int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	n = copy(p, e.out[e.read:])
	return n, len(e.out) - e.read - n
}

// Broken reports a pipe whose bytes were no RPC, or were dropped: it takes no more, and once the
// replies it holds are read there is none to come.
func (e *Endpoint) Broken() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.broken
}

// breaks has the pipe take no more.
func (e *Endpoint) breaks() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.broken = true
}

// stopped is why a Write under ctx is to run no more requests, or nil.
func (e *Endpoint) stopped(ctx context.Context) error {
	if e.isClosed() {
		return ErrClosed
	}
	return ctx.Err()
}

// Write takes a client's bytes, cut anywhere, and answers each request they
// complete, with c and ctx for its service calls, before it returns. Writes
// take turns in the order they arrive, and those of a connection's keyless
// pipes run one at a time between them; one whose ctx ends first is refused
// with none of its bytes taken, and so, with ErrLimit, is one its connection
// or the pool has no room for. One whose ctx ends later, or whose pipe is closed,
// runs no request after the one that is running, and leaves the pipe broken, as
// the rest of its bytes are gone.
//
// ponytail: a call runs inside the Write that completes its request, so a slow
// one holds that request and those after it on the pipe, and on the connection's
// other keyless pipes where its own is one. Run it apart from the Write when
// lookups show in a profile.
func (e *Endpoint) Write(ctx context.Context, c vfs.Call, b []byte) error {
	select {
	case <-e.turn:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { e.turn <- struct{}{} }()
	if e.client.Keyless {
		select {
		case <-e.pipes.running:
		case <-ctx.Done():
			return e.stopped(ctx)
		}
		defer func() { e.pipes.running <- struct{}{} }()
	}
	if e.iface.Wrote != nil {
		defer e.iface.Wrote(e.state)
	}
	if err := ctx.Err(); err != nil {
		return err // both were ready, and select took either
	}
	if len(b) == 0 {
		return nil
	}
	if err := e.begin(); err != nil {
		return err
	}
	defer e.finish()
	if err := e.take(len(b)); err != nil {
		return err
	}
	e.charged += len(b)
	defer func() {
		held := len(e.in)
		if e.call != nil {
			held += len(e.call.stub)
		}
		e.give(e.charged - held)
		e.charged = held
	}()

	var refused error
	for len(b) > 0 {
		if e.Broken() {
			return ErrBroken
		}
		need := headerLen
		if len(e.in) >= headerLen {
			need = fragLen(e.in)
		}
		n := min(need-len(e.in), len(b))
		e.in, b = append(e.in, b[:n]...), b[n:]
		if len(e.in) < need {
			break
		}
		h, err := readHeader(NewReader(e.in))
		if err != nil {
			e.in, e.call = nil, nil
			err = e.unreadable(h, err)
			e.breaks()
			return err
		}
		if len(e.in) < int(h.fragLen) {
			continue
		}
		pdu := e.in
		e.in = nil // the next one's bytes are its own, and an idle pipe holds none
		if err := e.stopped(ctx); err != nil {
			e.call = nil
			e.breaks()
			return err
		}
		if err := e.serve(ctx, c, h, pdu); err != nil {
			refused = err
		}
	}
	return refused
}

// fragLen is the length a PDU whose header has arrived states for itself.
func fragLen(b []byte) int { return int(b[fragLenAt]) | int(b[fragLenAt+1])<<8 }

// unreadable answers a header err refused.
func (e *Endpoint) unreadable(h header, err error) error {
	if h.ptype == ptypeBind && errors.Is(err, errVersion) {
		return e.nak(h, nakVersion)
	}
	return e.fault(h, 0, faultProtocol, false)
}

// serve answers one whole PDU.
func (e *Endpoint) serve(ctx context.Context, c vfs.Call, h header, pdu []byte) error {
	r := NewReader(pdu)
	r.Bytes(headerLen)
	switch h.ptype {
	case ptypeBind:
		return e.bind(h, r)
	case ptypeAlterContext:
		return e.alter(h, r)
	case ptypeRequest:
		return e.request(ctx, c, h, r)
	case ptypeCancel:
		return nil // a call is answered in the Write that completes it, so none is left to cancel
	case ptypeOrphaned:
		if e.call != nil && e.call.callID == h.callID {
			e.call = nil
		}
		return nil
	}
	return e.fault(h, 0, faultProtocol, false)
}

// bind answers a bind.
//
// decision: one that asks for RPC authentication is refused, not accepted
// without it, so no client believes this layer authenticated it: whoever
// carries the bytes already has. Overturned by a client that insists on RPC
// security.
func (e *Endpoint) bind(h header, r *Reader) error {
	if h.authLen != 0 {
		return e.nak(h, nakAuthNotRecognized)
	}
	b, err := readBind(r)
	if err != nil || len(b.contexts) == 0 || e.bound {
		return e.nak(h, nakNotSpecified)
	}
	to := binding{bound: true, frag: int(b.fragment()), group: b.group}
	// decision: a group the client names is repeated and not looked up. It
	// would let two pipes share context handles, and here one is good on its
	// own pipe alone. Overturned if a client is found that shares one.
	if to.group == 0 {
		to.group = rand.Uint32() | 1 // never 0, which names none
	}
	return e.ack(h, ptypeBindAck, `\pipe\`+e.iface.Pipe, to, b.contexts)
}

// alter answers an alter_context, which proposes contexts on a connection
// already bound.
func (e *Endpoint) alter(h header, r *Reader) error {
	if h.authLen != 0 {
		return e.fault(h, 0, faultAccessDenied, false)
	}
	b, err := readBind(r)
	if err != nil || len(b.contexts) == 0 || !e.bound {
		return e.fault(h, 0, faultProtocol, false)
	}
	return e.ack(h, ptypeAlterResp, "", e.binding, b.contexts)
}

// ack judges each context proposed for the binding to and answers them all, in
// their order. The pipe is bound so only once the answer is held: one dropped
// for want of room leaves the binding as it was, for the client to ask again.
func (e *Endpoint) ack(h header, ptype uint8, address string, to binding, proposed []presentation) error {
	a := ack{frag: uint16(to.frag), group: to.group, address: address} //nolint:gosec // at most maxFragment
	for _, p := range proposed {
		a.results = append(a.results, e.judge(&to, p, ptype == ptypeBindAck))
	}
	if err := e.answer(func(out *resources.Buf) error { return appendAck(out, ptype, h.callID, a) }); err != nil {
		return err
	}
	e.binding = to
	return nil
}

// judge accepts a proposed context that names the pipe's interface and offers
// NDR, and keeps its ID in to. On a bind, one may instead ask which features the
// server has.
func (e *Endpoint) judge(to *binding, p presentation, onBind bool) result {
	if onBind && len(p.transfers) == 1 {
		if asked, ok := p.transfers[0].features(); ok {
			return result{result: resultNegotiateAck, reason: asked & featureKeepOnOrphan}
		}
	}
	known := slices.Contains(to.contexts, p.id)
	switch {
	case p.abstract.id != e.iface.ID || p.abstract.major != e.iface.Major || p.abstract.minor > e.iface.Minor:
		return result{result: resultProviderRejection, reason: reasonAbstractSyntax}
	case !slices.Contains(p.transfers, ndr32):
		return result{result: resultProviderRejection, reason: reasonTransferSyntaxes}
	case !known && len(to.contexts) == maxContexts:
		return result{result: resultProviderRejection, reason: reasonLocalLimit}
	case !known:
		to.contexts = append(to.contexts, p.id)
	}
	return result{result: resultAcceptance, transfer: ndr32}
}

// request takes one fragment of a request, and runs the call when it is the
// last. A refused fragment takes its whole request with it.
func (e *Endpoint) request(ctx context.Context, c vfs.Call, h header, r *Reader) error {
	first, last := h.flags&flagFirst != 0, h.flags&flagLast != 0
	if e.skipping && !first {
		e.skipping = !last
		return nil
	}
	e.skipping = false
	was := e.call
	e.call = nil
	refuse := func(context uint16, status uint32) error {
		e.skipping = !last
		return e.fault(h, context, status, false)
	}
	if h.authLen != 0 {
		return refuse(0, faultAccessDenied)
	}
	q, err := readRequest(r, h)
	switch {
	case err != nil, first != (was == nil), was != nil && was.callID != h.callID:
		return refuse(q.context, faultProtocol)
	case first && !slices.Contains(e.contexts, q.context):
		// Before a bind no context is accepted, so this refuses that too.
		return refuse(q.context, faultUnknownIf)
	case first:
		was = &partial{callID: h.callID, request: q} // a fragment is shorter than maxRequest
	case len(was.stub)+len(q.stub) > maxRequest:
		e.skipping = !last
		return ErrLimit
	default:
		was.stub = append(was.stub, q.stub...)
	}
	if !last {
		e.call = was
		return nil
	}
	return e.run(ctx, c, h, was.request)
}

// run runs a whole request as its row and holds its reply.
func (e *Endpoint) run(ctx context.Context, c vfs.Call, h header, q request) error {
	room := min(e.room(), e.left())
	if room < faultLen {
		return ErrLimit // whatever the call answered could not be held
	}
	n, encode, ran, err := e.invoke(ctx, c, q, stubRoom(room, e.frag))
	if err != nil {
		status, _, _, _ := e.iface.Table.Errors.Map(err, e.iface.Table.Ops[uint32(q.opnum)], 0)
		return e.fault(h, q.context, uint32(status), ran)
	}
	return e.reply(responseSize(n, e.frag), func(b []byte) error {
		stub := len(b) - n
		if err := encode(&resources.Buf{B: b[stub:stub]}); err != nil {
			return err
		}
		frameResponse(b, h.callID, q.context, n, e.frag)
		return nil
	})
}

// invoke runs q's row, and answers its reply's length, which is at most room
// bytes, and what encodes it. ran reports whether the handler was called.
//
// decision: arguments that leave bytes of the stub unread are accepted, as
// Samba accepts them: a client may append a verification trailer (MS-RPCE
// 2.2.2.13). Withdraw it if one is found to send calls whose tail matters.
func (e *Endpoint) invoke(ctx context.Context, c vfs.Call, q request, room int) (n int, encode func(*resources.Buf) error, ran bool, err error) {
	op := e.iface.Table.Ops[uint32(q.opnum)]
	if op == nil {
		return 0, nil, false, core.ErrNotSupported
	}
	inv, _, err := op.Decode(q.stub, 0)
	if err != nil {
		return 0, nil, false, fmt.Errorf("%w: %v", core.ErrDecode, err)
	}
	r := &core.Request{Call: c, Level: core.NeedsTree, State: e.state}
	if _, err := inv.Bound(r, room); err != nil {
		return 0, nil, false, err
	}
	if err := inv.Resolve(r); err != nil {
		return 0, nil, false, err
	}
	if err := inv.Call(ctx, r); err != nil {
		return 0, nil, true, err
	}
	encode = func(out *resources.Buf) error { return inv.Encode(out, 0) }
	if n, err = measure(encode); err != nil {
		return 0, nil, true, err
	}
	if n > room {
		return 0, nil, true, core.ErrReplyTooBig
	}
	return n, encode, true, nil
}

// stubRoom is the longest stub whose response fits room bytes in fragments of
// frag.
func stubRoom(room, frag int) int {
	return room/frag*(frag-responseLen) + max(0, room%frag-responseLen)
}

func (e *Endpoint) nak(h header, reason uint16) error {
	return e.answer(func(out *resources.Buf) error { return appendBindNak(out, h.callID, reason) })
}

func (e *Endpoint) fault(h header, context uint16, status uint32, ran bool) error {
	return e.answer(func(out *resources.Buf) error { return appendFault(out, h.callID, context, status, ran) })
}

// answer replies with the PDU encode writes.
func (e *Endpoint) answer(encode func(*resources.Buf) error) error {
	n, err := measure(encode)
	if err != nil {
		return err
	}
	return e.reply(n, func(b []byte) error { return encode(&resources.Buf{B: b[:0]}) })
}

// reply holds the n bytes of PDUs write fills until they are read. They are
// charged before their buffer is made, or refused, with ErrLimit, when the
// replies before them, or its connection's bytes, leave no room.
func (e *Endpoint) reply(n int, write func([]byte) error) error {
	if n > e.room() {
		return ErrLimit
	}
	if err := e.take(n); err != nil {
		return err
	}
	held := false
	defer func() {
		if !held {
			e.give(n)
		}
	}()
	b := make([]byte, n)
	if err := write(b); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.out) == 0 {
		e.out = b
	} else {
		e.out = append(e.out, b...)
	}
	held = true
	return nil
}

// room is what the replies not read leave of a pipe's bound. Only the Write
// that holds the turn makes it less.
func (e *Endpoint) room() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return maxReply - (len(e.out) - e.read)
}
