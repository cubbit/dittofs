package resources

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
)

// classes are the buffer sizes a pool hands out, smallest first: small,
// directory, transfer and large. A request draws the smallest class that holds
// it.
//
// ponytail: past the small class the steps are 16 times, and a request is
// charged its class's capacity, so one just past a class pays for the next: a
// 69,633-byte record reserves 1 MiB and 12 KiB, about 14 times its size, and
// the receive budget admits that many fewer at once. Add a class between the
// directory and the transfer one, with RFC 24 §3.1, when the receive budget
// is shown queuing behind requests between 64 KiB and 1 MiB.
var classes = [...]int{4 << 10, 64 << 10, 1 << 20, 8 << 20}

// headerRoom is what a class that carries a payload holds past its size, so a
// payload of the class's size still fits with its protocol's headers.
//
// ponytail: 4 KiB, fixed, the same for every protocol, and charged. It is a
// cost figure and not a limit: a record past its class's size plus this room
// draws the next class and costs more. Make it the protocol's own figure when
// a protocol's records are shown to pass it often enough to matter.
const headerRoom = 4 << 10

// overhead is charged with every buffer for what its request holds besides
// it: its goroutine's stack, its decoded arguments, its context.
//
// ponytail: a flat 8 KiB per request, not measured, so a request whose stack
// grows past it is under-charged. Charge the measured p99 stack when RFC 24
// §8's M1 shows stacks past an eighth of the unpooled quarter at the receive
// pool's ceiling.
const overhead = 8 << 10

// poisonByte is what a released buffer is filled with under the race detector.
const poisonByte = 0xdb

// unpooled is the class of a buffer larger than the largest class.
const unpooled = len(classes)

// capacity is the bytes a buffer of class holds, and is charged for: its size,
// plus the header room on every class but the small one, which carries
// headers only.
func capacity(class int) int {
	if class == 0 {
		return classes[0]
	}
	return classes[class] + headerRoom
}

// classOf is the smallest class whose capacity holds n bytes, or unpooled.
func classOf(n int) int {
	for class := range classes {
		if n <= capacity(class) {
			return class
		}
	}
	return unpooled
}

// Buf is one pooled buffer, shared by reference count. Its reservation is
// released with its bytes, at its last Release, so no byte a holder has is
// uncharged. An idle free list holds bytes no budget counts: see BufPool.
type Buf struct {
	// B is the record's or reply's bytes. Get hands it out empty, its
	// capacity its class's: the class size plus, on every class but the small
	// one, 4 KiB of header room. Past its length lie the last holder's bytes,
	// never cleared, so a holder grows B by appending to it; one that reads
	// into B, a record off the connection or a READ's data, reslices it to the
	// bytes it reads and cuts it to those it filled before any byte of it is
	// read or sent.
	B []byte

	// decision: the pool keeps its own slice of the bytes Get took, since a
	// holder may cut or reassign B: the last Release poisons and pools these,
	// not whatever B holds by then.
	// ended holds each ended segment's bytes in send order and segs the
	// buffers Attach lent, retained until the last Release: a reply's own
	// bytes, then its lent segments, then the tail appended after the last
	// one, which is B. All are nil until the first Attach, and a Buf that
	// reaches its last Release with none is pooled as it always was.
	mem   []byte
	pool  *BufPool // nil on a literal Buf, which has no bytes to return
	class int
	res   Reservation
	ended [][]byte
	segs  []*Buf

	// decision: borrowers counts the holders beyond the first, so a literal
	// Buf, as a codec test builds one, is one reference like a buffer from
	// Get: Retain and Release pair on it and its last Release frees nothing.
	// The last Release leaves it at -1, where one more Release and any Retain
	// panic, in tests and in production. That holds only while the buffer
	// sits released: once the pool hands it out again, a stale Retain or
	// Release cannot be told from the new holder's. Under the race detector
	// a stale holder that reads sees the poison until the next Get, and past
	// the new holder's length after it; a stale Release is not
	// caught where it happens: it returns the new holder's bytes and
	// reservation, and the next Get can hand the same bytes to a second
	// request. The panic falls on whichever holder releases last, unless a
	// further Get takes the buffer first; outside the race detector nothing
	// is poisoned, so one request can read another's bytes undetected.
	borrowers atomic.Int32
}

// BufPool hands out buffers in the classes above, each reserved from its
// budget before it is taken, so a Get waits in the budget, never in the
// allocator.
//
// ponytail: a sync.Pool per class behind the reservation counter, so
// collection frees idle pooled buffers, and until it does a free list keeps
// bytes no budget counts: resident memory can pass the ceiling by each
// class's recent peak, at worst about three times the ceiling across the
// directory, transfer and large classes, kept one more cycle by sync.Pool's
// victim cache. A []byte holds no pointers, so collection does not scan it;
// a dropped buffer costs the next Get a fresh allocation and its zeroing.
// Replace it with a fixed-size slab per class, allocated once at start, when
// a profile shows that allocation from transfer-class buffers limits
// throughput.
type BufPool struct {
	budget *WaitBudget
	free   [len(classes)]sync.Pool // of *Buf
}

// NewBufPool builds a pool whose every buffer is reserved from b, a receive
// or reply budget.
func NewBufPool(b *WaitBudget) *BufPool {
	p := &BufPool{budget: b}
	for class := range p.free {
		p.free[class].New = func() any {
			return &Buf{mem: make([]byte, capacity(class)), pool: p, class: class}
		}
	}
	return p
}

// Get takes one reservation for key, as Reserve does, of the capacity of n's
// class plus the fixed 8 KiB per-request overhead, released with the buffer;
// then a buffer with one reference, whose B is empty, with room for n bytes.
func (p *BufPool) Get(ctx context.Context, key netip.Addr, n int) (*Buf, error) {
	if n < 0 {
		return nil, fmt.Errorf("resources: get a %d-byte buffer", n)
	}
	class, charge := chargeOf(n)
	res, err := p.budget.Reserve(ctx, key, charge)
	if err != nil {
		return nil, fmt.Errorf("resources: get a %d-byte buffer: %w", n, err)
	}
	return p.take(class, n, res), nil
}

// TryGet is Get's one try with no context: it takes Get's charge for key only
// when it fits and no waiter is ahead of it, and otherwise returns false at
// once, allocating nothing.
func (p *BufPool) TryGet(key netip.Addr, n int) (*Buf, bool) {
	if n < 0 {
		return nil, false
	}
	class, charge := chargeOf(n)
	res, ok := p.budget.try(key, charge)
	if !ok {
		return nil, false
	}
	return p.take(class, n, res), true
}

// Ceiling is the pool's budget's ceiling, what one charge is bounded by.
func (p *BufPool) Ceiling() int64 {
	return p.budget.ceiling()
}

// Charge is what Get would charge for a buffer of n bytes: n's class's
// capacity, or n itself past the largest class, plus the per-request
// overhead.
func (p *BufPool) Charge(n int) int64 {
	_, charge := chargeOf(n)
	return charge
}

// chargeOf is n's class and what a buffer of n bytes is charged: its class's
// capacity, or n itself past the largest class, plus the overhead.
func chargeOf(n int) (class int, charge int64) {
	class = classOf(n)
	if class == unpooled {
		return class, int64(n) + overhead
	}
	return class, int64(capacity(class)) + overhead
}

// take hands out a buffer of class, empty with room for n bytes, holding res.
func (p *BufPool) take(class, n int, res Reservation) *Buf {
	// decision: a buffer past the largest class is charged n and the
	// overhead exactly, allocated at n, and dropped at its last Release. The
	// largest class is the pool's own, since a pool is told no protocol.
	if class == unpooled {
		mem := make([]byte, n)
		return &Buf{B: mem[:0], mem: mem, pool: p, class: unpooled, res: res}
	}
	b := p.free[class].Get().(*Buf)
	b.res = res
	// decision: B is handed out empty and its bytes are not cleared: none of
	// the last holder's bytes shows through it, and no Get pays to zero bytes
	// its holder overwrites, a 1 MiB reply's or READ's among them. A holder
	// appends within cap(B), since an append past it allocates bytes no
	// budget is charged; one that reslices B past its length, to read into
	// it, writes every byte it exposes, or cuts B to those it wrote, before
	// any byte of B is read or sent.
	b.B = b.mem[:0]
	// The count leaves -1 last, so a stale call on the buffer panics until
	// it is ready to hand out.
	b.borrowers.Store(0)
	return b
}

// Retain adds a borrower: the service, the writer, a held request.
func (b *Buf) Retain() *Buf {
	b.borrow(1, "resources: retain of a released buffer")
	return b
}

// borrow moves the count of borrowers by delta and returns what it was. On a
// released buffer it panics having written nothing, so a Get that hands the
// buffer out in the same moment finds its count intact.
func (b *Buf) borrow(delta int32, released string) (was int32) {
	for {
		was = b.borrowers.Load()
		if was < 0 {
			panic(released)
		}
		if b.borrowers.CompareAndSwap(was, was+delta) {
			return was
		}
	}
}

// Join is a chain's record (RFC 20 §4.7): an empty buffer with room for n
// bytes that takes over every reservation of bufs, with no new charge and no
// wait, and carries them to its last Release. The caller appends each
// member's bytes, with what goes between them, and releases the member,
// which then returns bytes only. n is at most the members' charges summed,
// and they share one budget and one key; Join panics otherwise. The record's
// bytes are in no class: allocated at n and dropped at its last Release. A
// Join of one buffer returns it unchanged.
//
// From Join until the caller releases them, the members hold their bytes
// with no reservation, their record having taken it: resident memory passes
// what the pool counts by at most the record's length, the one exception to
// reserving before holding (RFC 24 §2.5).
//
// decision: the record takes over its members' reservations rather than
// reserving its own, which would wait on the reply pool while the chain
// holds reply reservations (RFC 24 §2.6), or, tried once, could be refused
// with the replies already encoded. Reserve the record with TryGet, keeping
// each member's reservation until its release, if chains are seen taking
// resident memory past the ceiling.
func Join(n int, bufs ...*Buf) *Buf {
	var res Reservation
	for i, b := range bufs {
		if i > 0 && (b.res.b != res.b || b.res.w != res.w || b.res.key != res.key) {
			panic("resources: Join of buffers charged to another budget or key")
		}
		res.b, res.w, res.key, res.n = b.res.b, b.res.w, b.res.key, res.n+b.res.n
	}
	if int64(n) > res.n {
		panic(fmt.Sprintf("resources: Join of room for %d bytes past its members' charges of %d", n, res.n))
	}
	if len(bufs) == 1 {
		return bufs[0]
	}
	var pool *BufPool
	for _, b := range bufs {
		b.res = Reservation{}
		if pool == nil {
			pool = b.pool
		}
	}
	mem := make([]byte, n)
	return &Buf{B: mem[:0], mem: mem, pool: pool, class: unpooled, res: res}
}

// Recharge moves b's whole charge to a reservation from to: it reserves the
// charge from to, and only then releases b's old reservation and keeps the
// new one, so the charge is never absent. Refused, it returns the error and
// nothing changes. A buffer already charged to to keeps its reservation, so
// a chain's record one member moved is not charged again for the next. The
// last Release then returns the charge to to. A holder calls it, and Charge,
// while no other holder does.
func (b *Buf) Recharge(to *Budget) error {
	if b.res.b == to {
		return nil
	}
	res, err := to.Reserve(b.res.n)
	if err != nil {
		return err
	}
	old := b.res
	b.res = res
	old.Release()
	return nil
}

// Charge is b's whole charge, its class's capacity and the per-request
// overhead, which a held request counts against its connection's floor.
func (b *Buf) Charge() int64 {
	return b.res.n
}

// Attach ends b's current segment and lends seg as the next one (RFC 20
// §5.3): a READ's data joins its reply as a segment of its own, never copied.
// The reply it builds is for the writer's gather, for a security stage
// through Head, GrowHead and Join, for a compound's head, rewritten in place
// in Head, for a compound's record, measured part by part through
// AppendBuffers for the record cap and the span's sent bytes, for a session's
// slot, which copies every part through AppendBuffers, and for a chain's record,
// a chain's copy of a replay hit and a parked reply, each joined into one part:
// nothing else reads a message whole.
// The bytes b held at the call end as one part, seg's follow it, and what the
// caller appends to b afterwards — the padding and any later result — starts
// b's bytes over past the part just ended, in b's own charged bytes: appending
// there never overwrites what ended, and neither the parts' slices nor the
// tail allocates on a pooled reply, whose lists keep their capacity across
// its releases. seg is retained here and released with b, so its bytes go back
// to their pool only once the reply's own last Release runs, after the writer
// sent it. Attach of a nil seg panics.
func (b *Buf) Attach(seg *Buf) {
	if seg == nil {
		panic("resources: Attach of a nil segment")
	}
	b.ended = append(b.ended, b.B, seg.B)
	b.segs = append(b.segs, seg.Retain())
	// The tail continues past the part just ended: appending there never
	// overwrites it, and keeps the tail in b's own charged bytes.
	b.B = b.B[len(b.B):]
}

// AppendBuffers appends b's bytes to dst in send order with no copy: the
// bytes b held before each Attach, every segment Attach lent, and the tail
// appended after the last one, which is b.B. A reply the writer queues goes
// out with its parts in this order inside the record's framing (RFC 20
// §6.2). A Buf that never attached is its one part, b.B, as it always was.
func (b *Buf) AppendBuffers(dst net.Buffers) net.Buffers {
	if len(b.segs) == 0 {
		return append(dst, b.B)
	}
	for _, part := range b.ended {
		if len(part) > 0 {
			dst = append(dst, part)
		}
	}
	if len(b.B) > 0 {
		dst = append(dst, b.B)
	}
	return dst
}

// Head is b's first part: the bytes it held before its first Attach, or b.B
// when it never attached. A reply's header lies in it, which a security stage
// signs there.
func (b *Buf) Head() []byte {
	if len(b.ended) == 0 {
		return b.B
	}
	return b.ended[0]
}

// GrowHead lengthens b's first part by n bytes, the n past its end, moving
// the bytes b holds after it, up to its tail b.B, n further along its array;
// no lent segment moves. The n bytes are zeros, never an earlier holder's,
// for the caller to write. It reports false, changing nothing, when the
// array's capacity cannot hold n more, or b's own bytes no longer lie in one
// array, as they stop doing when b.B is appended past its capacity.
func (b *Buf) GrowHead(n int) bool {
	if len(b.ended) == 0 {
		if cap(b.B)-len(b.B) < n {
			return false
		}
		b.B = b.B[:len(b.B)+n]
		clear(b.B[len(b.B)-n:])
		return true
	}
	head := b.ended[0]
	end := cap(head) - cap(b.B) + len(b.B) // b's own bytes end with its tail
	if !sameArray(head, b.B) || cap(head)-end < n {
		return false
	}
	all := head[:cap(head)]
	copy(all[len(head)+n:], all[len(head):end])
	clear(all[len(head) : len(head)+n])
	b.ended[0] = all[:len(head)+n]
	// Every own part between two segments moves with the tail.
	for i := 2; i < len(b.ended); i += 2 {
		off := cap(head) - cap(b.ended[i]) + n
		b.ended[i] = all[off : off+len(b.ended[i])]
	}
	off := cap(head) - cap(b.B) + n
	b.B = all[off : off+len(b.B)]
	return true
}

// Join makes b one part, b.B: front bytes for the caller to write, and then
// each of b's own parts and every lent segment, in send order, in b's own
// array. The segments stay retained until b's last Release. It reports false,
// changing nothing, when the array's capacity cannot hold the whole, or b's own
// bytes no longer lie in one array.
func (b *Buf) Join(front int) bool {
	if len(b.ended) == 0 && front == 0 {
		return true
	}
	head := b.Head()
	total := front + len(b.B)
	for _, part := range b.ended {
		total += len(part)
	}
	if !sameArray(head, b.B) || cap(head) < total {
		return false
	}
	all := head[:total]
	// From the back: each own part lands at or past where it lies, so one
	// moved never overwrites one not yet moved.
	end := total - copy(all[total-len(b.B):], b.B)
	for i := len(b.ended) - 1; i >= 0; i-- {
		end -= copy(all[end-len(b.ended[i]):], b.ended[i])
	}
	b.B = all
	clear(b.ended)
	b.ended = b.ended[:0]
	return true
}

// sameArray reports whether a and b, each running to the end of its array's
// capacity, are slices of one array.
func sameArray(a, b []byte) bool {
	if cap(a) == 0 || cap(b) == 0 {
		return cap(a) == cap(b)
	}
	return &a[:cap(a)][cap(a)-1] == &b[:cap(b)][cap(b)-1]
}

// Release drops a borrower; the last release returns the bytes and the
// reservation. One more panics. The last release also releases every segment
// Attach lent, which is what keeps a READ's buffer until its reply was sent
// (RFC 20 §5.3).
func (b *Buf) Release() {
	if b.borrow(-1, "resources: release of a released buffer") > 0 {
		return
	}
	for _, seg := range b.segs {
		seg.Release()
	}
	// The parts' lists keep their capacity for the next pooled holder.
	clear(b.segs)
	clear(b.ended)
	b.segs, b.ended = b.segs[:0], b.ended[:0]
	if b.pool == nil {
		return
	}
	poison(b.mem)
	res := b.res
	b.res = Reservation{}
	if b.class != unpooled {
		b.pool.free[b.class].Put(b)
	}
	res.Release()
}
