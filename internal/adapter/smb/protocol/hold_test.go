package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// asyncCommand is SMB2_FLAGS_ASYNC_COMMAND (MS-SMB2 2.2.1.1); statusPending
// and statusCancelled are STATUS_PENDING and STATUS_CANCELLED (MS-ERREF 2.3.1).
const (
	asyncCommand    = 0x00000002
	statusPending   = 0x00000103
	statusCancelled = 0xC0000120
)

// decoded is msg's header on conn.
func decoded(t *testing.T, conn *Conn, msg []byte) core.Header {
	t.Helper()
	h, err := headerStage{conn}.Decode(&resources.Buf{B: msg}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// talking is a connection that has negotiated dialect with a client that names
// no cipher and the signing algorithms in signing.
func talking(dialect uint16, signing ...SigningAlg) *Conn {
	conn := &Conn{}
	conn.Negotiated.Store(NewNegotiated(dialect, Client{}, nil, signing))
	return conn
}

// received is a READ under message ID id that asks for ask credits, taken from
// conn's window.
func received(t *testing.T, conn *Conn, id uint64, ask uint16) core.Header {
	t.Helper()
	msg := request(cmdRead, 0, 0, id, 0, 0)
	binary.LittleEndian.PutUint16(msg[14:], ask)
	h := decoded(t, conn, msg)
	if _, err := (security{conn}).Unwrap(h, nil, nil); err != nil {
		t.Fatalf("message ID %d: %v", id, err)
	}
	return h
}

// granted is the CreditResponse of the reply b starts with.
func granted(b []byte) uint16 { return binary.LittleEndian.Uint16(b[14:]) }

// interim is the interim reply to h.
func interim(t *testing.T, h core.Header, grant bool, after ...core.Header) []byte {
	t.Helper()
	var out resources.Buf
	if err := (hold{}).Interim(h, grant, after, &out); err != nil {
		t.Fatal(err)
	}
	return out.B
}

// A CANCEL names a request put off by its message ID in the sync form, and by
// the AsyncId its interim carried in the async form, whose message ID may be 0
// or another request's: either gives the request's key, which is never 0 and
// no other request's. Every CANCEL is one, and nothing else is (MS-SMB2
// 3.3.4.2, 3.3.5.16). Catches a CANCEL matched by its message ID alone, and one
// of message ID 0 that names nothing.
func TestACancelNamesARequestByEitherID(t *testing.T) {
	keys := map[uint64]uint64{}
	for _, id := range []uint64{0, 1, 42, 1 << 40} {
		h := decoded(t, &Conn{}, request(cmdRead, 0, 0, id, 0, 0))
		key := hold{}.Key(h)
		if other, taken := keys[key]; key == 0 || taken {
			t.Errorf("message ID %d has key %d, 0 or message ID %d's", id, key, other)
		}
		keys[key] = id
		if _, ok := (hold{}).Cancels(h); ok {
			t.Errorf("a READ under message ID %d is a cancel", id)
		}
		if got, ok := (hold{}).Cancels(decoded(t, &Conn{}, request(cmdCancel, 0, 0, id, 4, 0))); !ok || got != key {
			t.Errorf("a CANCEL under message ID %d names %d, %v; want its request's key %d", id, got, ok, key)
		}
		put := binary.LittleEndian.Uint64(interim(t, h, true)[32:])
		for _, mid := range []uint64{0, 7} {
			c := request(cmdCancel, asyncCommand, 0, mid, 4, 0)
			binary.LittleEndian.PutUint64(c[32:], put)
			if got, ok := (hold{}).Cancels(decoded(t, &Conn{}, c)); !ok || got != key {
				t.Errorf("a CANCEL of AsyncId %d under message ID %d names %d, %v; want %d", put, mid, got, ok, key)
			}
		}
	}
	if key := (hold{}).Key(otherHeader{}); key == 0 {
		t.Error("a foreign header has key 0")
	}
	if _, ok := (hold{}).Cancels(otherHeader{}); ok {
		t.Error("a foreign header is a cancel")
	}
}

// The interim and the final reply to a request put off, byte for byte: its
// header in the async form, under the AsyncId its message ID gives, a response,
// with the request's priority kept, its SIGNED flag, signature and NextCommand
// gone, then the ERROR body for a status that is not success. The interim
// grants what is asked and the final nothing, though the record the request
// came in is another's by then (MS-SMB2 3.3.4.2, 3.3.4.4). Catches a final
// reply in the sync form, credits granted twice, and one that reads its record.
func TestAPutOffRequestsReplies(t *testing.T) {
	const signed, priority = 0x00000008, 0x00000030
	msg := request(cmdRead, signed|priority, 0, 1, 24, 0xee)
	copy(msg[48:], bytes.Repeat([]byte{0xdd}, 16)) // Signature
	reply := func(status uint32, credits uint16, body ...byte) []byte {
		b := request(cmdRead, 0x00000001|asyncCommand|priority, 0, 1, 0, 0)
		binary.LittleEndian.PutUint32(b[8:], status)
		binary.LittleEndian.PutUint16(b[14:], credits)
		binary.LittleEndian.PutUint64(b[32:], 1) // AsyncId, over Reserved and TreeId
		return append(b, body...)
	}
	errorBody := []byte{9, 0, 0, 0, 0, 0, 0, 0, 0}

	conn := &Conn{}
	h := decoded(t, conn, msg)
	if got, want := interim(t, h, true), reply(statusPending, 8, errorBody...); !bytes.Equal(got, want) {
		t.Errorf("the interim is\n% x\nwant\n% x", got, want)
	}
	for _, c := range []struct {
		status core.Status
		want   []byte
	}{
		{0, reply(0, 0)},
		{statusCancelled, reply(statusCancelled, 0, errorBody...)},
	} {
		again := bytes.Clone(msg)
		f := hold{}.Final(decoded(t, conn, again), false)
		clear(again)
		var out resources.Buf
		if err := (headerStage{conn}).Encode(f, c.status, &out); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(out.B, c.want) {
			t.Errorf("the final reply of status %#x is\n% x\nwant\n% x", uint32(c.status), out.B, c.want)
		}
	}
}

// An interim that withholds grants a client that holds no credit one, and
// otherwise none; the final reply grants the rest once, however often it is
// encoded. Until then the client holds none of it, so a request put off in
// between still leaves it one, though a park took its final header at once (RFC
// 22 §3.3). Catches a client left with no credit, credits lost, and credits
// granted twice.
func TestAnInterimThatWithholdsLeavesTheRestToTheFinalReply(t *testing.T) {
	conn := talking(0x0311)
	first := received(t, conn, 0, 100)
	if got := granted(interim(t, first, false)); got != 1 {
		t.Fatalf("a client with no credit is granted %d by an interim that withholds, want 1", got)
	}
	final := hold{}.Final(first, true)
	second := received(t, conn, 1, 3)
	if got := granted(interim(t, second, false)); got != 1 {
		t.Errorf("a client owed 99 credits and holding none is granted %d, want 1", got)
	}
	if got := granted(interim(t, received(t, conn, 2, 2), true)); got != 2 {
		t.Errorf("an interim that withholds nothing grants %d, want the 2 asked", got)
	}
	if got := granted(interim(t, received(t, conn, 3, 5), false)); got != 0 {
		t.Errorf("a client that holds a credit is granted %d by an interim that withholds, want 0", got)
	}
	held := func() uint64 { _, n := conn.credits.span(); return n }
	if n := held(); n != 1 {
		t.Fatalf("the client holds %d credits before the final reply, want 1", n)
	}
	for range 2 {
		var out resources.Buf
		if err := (headerStage{conn}).Encode(final, 0, &out); err != nil {
			t.Fatal(err)
		}
		if got := granted(out.B); got != 99 {
			t.Errorf("the final reply grants %d, want the 99 withheld", got)
		}
	}
	if n := held(); n != 100 {
		t.Errorf("the client holds %d credits after the final reply, want 100", n)
	}
	if n := conn.credits.owed; n != 2+5 {
		t.Errorf("%d credits are still owed, want the other two requests' 7", n)
	}
}

// The interim that ends a chain in a drain grants what its request asks and
// what each member after it asks, whose message IDs it takes: a CANCEL has
// none, and one outside the window is granted nothing. The sum stops at the
// credit target (RFC 22 §3.3, §16.5). Catches a client that loses a credit for
// each member not run, and an ID of a member that can be used again.
func TestADrainsRefusalGrantsForTheMembersAfterIt(t *testing.T) {
	later := func(conn *Conn, cmd uint16, id uint64, ask uint16) core.Header {
		msg := request(cmd, related, 0, id, 0, 0)
		binary.LittleEndian.PutUint16(msg[14:], ask)
		return decoded(t, conn, msg)
	}
	held := func(conn *Conn) uint64 { _, n := conn.credits.span(); return n }
	granted20 := func() *Conn {
		conn := talking(0x0311)
		if got := granted(interim(t, received(t, conn, 0, 20), true)); got != 20 {
			t.Fatalf("the first interim grants %d, want 20", got)
		}
		return conn
	}

	conn := granted20()
	got := granted(interim(t, received(t, conn, 1, 4), true,
		later(conn, cmdRead, 2, 5),
		later(conn, cmdCancel, 0, 50),
		later(conn, cmdCancel, 4, 50), // which names a request that has not come
		later(conn, cmdRead, 900, 50),
		later(conn, cmdClose, 3, 0)))
	if got != 4+5+1 {
		t.Errorf("the refusal grants %d credits, want its own 4, the READ's 5 and the CLOSE's 1", got)
	}
	if n := held(conn); n != 20-3+10 {
		t.Errorf("the client holds %d credits, want the 17 it has not used and the 10 granted", n)
	}
	if conn.credits.take(3, 1) {
		t.Error("a member's message ID is taken again after the refusal")
	}
	if !conn.credits.take(4, 1) {
		t.Error("the message ID a CANCEL names is taken by it, want it left for its request")
	}

	conn = granted20()
	first := received(t, conn, 1, 4)
	conn.Negotiated.Store(NewNegotiated(0x0311, Client{}, nil, nil))
	large := request(cmdRead, related, 0, 2, 0, 0)
	binary.LittleEndian.PutUint16(large[6:], 2) // CreditCharge: message IDs 2 and 3
	interim(t, first, true, decoded(t, conn, large))
	if conn.credits.take(3, 1) {
		t.Error("the second message ID of a member that spends two is taken again after the refusal")
	}
	if !conn.credits.take(4, 1) {
		t.Error("a member that spends two message IDs took a third")
	}

	conn = granted20()
	interim(t, received(t, conn, 1, 1), true, later(conn, cmdRead, 2, 0xffff)) // 1 more than 16 bits hold
	if n := held(conn); n != creditTarget {
		t.Errorf("two members that ask for 65536 between them leave the client %d credits, want 512", n)
	}
}

// Of every command and every error that may wait, only a CREATE that a
// recalled caching grant delays waits before its chain's last member (RFC 22
// §16.5, MS-SMB2 3.3.5.2.7). Catches a READ, or a CREATE on a frozen share,
// that goes pending mid-chain.
func TestOnlyACreateOnABreakPendsMidChain(t *testing.T) {
	waits := []error{vfs.ErrGrace, vfs.ErrUnavailable, vfs.ErrDelay, errors.New("other")}
	for c := vfs.DelayCause(0); c == 0 || c.Valid(); c++ {
		waits = append(waits, &vfs.Delay{Cause: c})
	}
	for cmd := uint16(0); cmd <= 0x12; cmd++ {
		h := decoded(t, &Conn{}, request(cmd, 0, 0, 1, 0, 0))
		for _, err := range waits {
			d := new(vfs.Delay)
			want := cmd == cmdCreate && errors.As(err, &d) && d.Cause == vfs.DelayRecall
			if got := (hold{}).Pends(h, fmt.Errorf("wrapped: %w", err)); got != want {
				t.Errorf("command %#x answered %v pends %v mid-chain, want %v", cmd, err, got, want)
			}
		}
	}
}
