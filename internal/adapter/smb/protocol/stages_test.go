package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/resources"
)

// Command codes and the related flag, written from MS-SMB2 2.2.1.2's tables,
// not taken from wire, so a code read wrong there fails here.
const (
	cmdNegotiate = 0x0000
	cmdCreate    = 0x0005
	cmdClose     = 0x0006
	cmdRead      = 0x0008
	cmdCancel    = 0x000C
	related      = 0x00000004 // SMB2_FLAGS_RELATED_OPERATIONS
)

// statusInternalError is STATUS_INTERNAL_ERROR (MS-ERREF 2.3.1), the fault
// status of the test's error table (RFC 22 §16.5); statusInvalidParameter is
// STATUS_INVALID_PARAMETER (MS-ERREF 2.3.1), its ErrDecode row's answer.
const (
	statusInternalError    = 0xC00000E5
	statusInvalidParameter = 0xC000000D
)

// request is an SMB2 request in the sync form, its header written field by
// field from MS-SMB2 2.2.1.2 and independent of wire, then args bytes of fill.
// It asks for 8 credits, so a reply that echoes the request's ask is told
// from one that grants 1.
func request(cmd uint16, flags, next uint32, id uint64, args int, fill byte) []byte {
	b := make([]byte, 64, 64+args)
	copy(b, "\xfeSMB")                           // ProtocolId
	binary.LittleEndian.PutUint16(b[4:], 64)     // StructureSize
	binary.LittleEndian.PutUint16(b[6:], 1)      // CreditCharge
	binary.LittleEndian.PutUint16(b[12:], cmd)   // Command
	binary.LittleEndian.PutUint16(b[14:], 8)     // CreditRequest
	binary.LittleEndian.PutUint32(b[16:], flags) // Flags
	binary.LittleEndian.PutUint32(b[20:], next)  // NextCommand
	binary.LittleEndian.PutUint64(b[24:], id)    // MessageId
	binary.LittleEndian.PutUint32(b[36:], 5)     // TreeId
	binary.LittleEndian.PutUint64(b[40:], 7)     // SessionId
	return append(b, bytes.Repeat([]byte{fill}, args)...)
}

// chainOfThree is a CREATE, a related READ and a related CLOSE in one record,
// at offsets 0, 80 and 168: each member's arguments, filled with a byte of its
// own, padding to 8, then the next member's header. The READ's NextCommand,
// 88, is relative to its own header, so it differs from its successor's
// offset.
func chainOfThree() []byte {
	b := request(cmdCreate, 0, 80, 10, 12, 0xa0)
	b = append(b, 0, 0, 0, 0)
	b = append(b, request(cmdRead, related, 88, 11, 20, 0xa1)...)
	b = append(b, 0, 0, 0, 0)
	return append(b, request(cmdClose, related, 0, 12, 24, 0xa2)...)
}

// decodeAll decodes each member of rec's chain in turn, from offset 0.
func decodeAll(t *testing.T, rec *resources.Buf) []core.Header {
	t.Helper()
	var hs []core.Header
	for off := 0; ; {
		h, err := headerStage{&Conn{}}.Decode(rec, off)
		if h == nil || err != nil {
			t.Fatalf("Decode at %d = %v, %v", off, h, err)
		}
		hs = append(hs, h)
		if off = h.Next(); off == 0 {
			return hs
		}
	}
}

// Next is the record's offset of the next member, not NextCommand, which
// counts from the member's own header: core's walk follows Next.
func TestDecodeWalksAChainByTheRecordsOffsets(t *testing.T) {
	h, err := headerStage{&Conn{}}.Decode(&resources.Buf{B: request(cmdNegotiate, 0, 0, 1, 36, 0)}, 0)
	if h == nil || err != nil || h.Op() != cmdNegotiate || h.Next() != 0 || h.Related() || h.Version() != 0 {
		t.Fatalf("a single NEGOTIATE: Decode = %v, %v; want Op 0, Next 0, not related, version 0", h, err)
	}

	hs := decodeAll(t, &resources.Buf{B: chainOfThree()})
	want := []struct {
		op      uint32
		next    int
		related bool
	}{{cmdCreate, 80, false}, {cmdRead, 168, true}, {cmdClose, 0, true}}
	if len(hs) != len(want) {
		t.Fatalf("the walk reached %d members, want %d", len(hs), len(want))
	}
	for i, w := range want {
		if h := hs[i]; h.Op() != w.op || h.Next() != w.next || h.Related() != w.related || h.Version() != 0 {
			t.Errorf("member %d: Op %#x, Next %d, Related %v, Version %d; want %#x, %d, %v, 0", i, h.Op(), h.Next(), h.Related(), h.Version(), w.op, w.next, w.related)
		}
	}
}

// A header no reply can be addressed to comes back with none; a malformed one
// that can be answered comes back with its flaw, for Unwrap. A refused NextCommand
// reports a Next past the record's end, so the walk ends there; a header
// refused for anything else keeps its step.
func TestDecodeKeepsTheHeaderOfWhatCanBeAnswered(t *testing.T) {
	ok := request(cmdNegotiate, 0, 0, 1, 36, 0)
	patched := func(b []byte, at int, v ...byte) []byte {
		b = bytes.Clone(b)
		copy(b[at:], v)
		return b
	}
	chain := chainOfThree()
	for _, c := range []struct {
		name string
		rec  []byte
		off  int
	}{
		{"63 bytes", ok[:63], 0},
		{"a member with 63 bytes left", chain[:80+63], 80},
		{"command 0x0013", patched(ok, 12, 0x13), 0},
		{"protocol ID 0xFC 'SMB'", patched(ok, 0, 0xfc), 0},
	} {
		if h, err := (headerStage{&Conn{}}).Decode(&resources.Buf{B: c.rec}, c.off); h != nil || err == nil {
			t.Errorf("%s: Decode = %v, %v; want no header and an error", c.name, h, err)
		}
	}

	// A NEGOTIATE with room for 200 bytes after its header, so a step of 68
	// lands inside the record.
	roomy := request(cmdNegotiate, 0, 0, 1, 200, 0)
	second := append(request(cmdCreate, 0, 80, 10, 16, 0), roomy...)
	for _, c := range []struct {
		name      string
		rec       []byte
		off       int
		next      int  // -1: past the record's end
		keepsStep bool // refused for something other than its NextCommand
	}{
		{"StructureSize 65", patched(ok, 4, 0x41), 0, 0, true},
		{"NextCommand 68", patched(roomy, 20, 68), 0, -1, false},
		{"NextCommand 68, past the first", patched(second, 80+20, 68), 80, -1, false},
		{"StructureSize 65 and NextCommand 80, past the first", patched(patched(second, 80+20, 80), 80+4, 0x41), 80, 160, true},
	} {
		h, err := headerStage{&Conn{}}.Decode(&resources.Buf{B: c.rec}, c.off)
		v, ok := h.(*header)
		if !ok || err != nil || v.flaw == nil || errors.Is(v.flaw, wire.ErrNextCommand) == c.keepsStep {
			t.Errorf("%s: Decode = %+v, %v; want the header and its flaw", c.name, h, err)
			continue
		}
		if c.next < 0 && h.Next() <= len(c.rec) {
			t.Errorf("%s: Next %d lies inside the record of %d bytes; the walk would follow it", c.name, h.Next(), len(c.rec))
		}
		if c.next >= 0 && h.Next() != c.next {
			t.Errorf("%s: Next %d, want %d", c.name, h.Next(), c.next)
		}
	}
}

// A refusal is the request's header with MS-SMB2 3.3.4.4's changes and the
// credits it asks, then the ERROR response's 9 bytes; a success, or a status that
// is no failure of its command, is the header alone, its body the command's.
func TestEncodeAnswersAFailureWithTheErrorBody(t *testing.T) {
	const queryInfo = 0x0010
	reply := func(cmd uint16, status []byte) []byte {
		b := bytes.Clone(request(cmd, 0, 0, 42, 36, 0)[:64])
		copy(b[8:], status)              // Status
		copy(b[14:], []byte{8, 0})       // CreditResponse: the 8 asked
		copy(b[16:], []byte{1, 0, 0, 0}) // Flags: SERVER_TO_REDIR
		return b
	}
	errorBody := []byte{9, 0, 0, 0, 0, 0, 0, 0, 0} // MS-SMB2 2.2.2, no error data
	overflow := []byte{0x05, 0, 0, 0x80}
	for _, c := range []struct {
		name string
		cmd  uint16
		s    core.Status
		want []byte
	}{
		{"STATUS_NOT_SUPPORTED", cmdRead, wire.StatusNotSupported, append(reply(cmdRead, []byte{0xbb, 0, 0, 0xc0}), errorBody...)},
		{"STATUS_NO_MORE_FILES, a warning", cmdRead, core.Status(0x80000006), append(reply(cmdRead, []byte{0x06, 0, 0, 0x80}), errorBody...)},
		{"STATUS_SUCCESS", cmdRead, 0, reply(cmdRead, []byte{0, 0, 0, 0})},
		{"STATUS_BUFFER_OVERFLOW of a QUERY_INFO", queryInfo, core.Status(0x80000005), reply(queryInfo, overflow)},
		{"STATUS_BUFFER_OVERFLOW of another command", cmdRead, core.Status(0x80000005), append(reply(cmdRead, overflow), errorBody...)},
	} {
		h, err := headerStage{&Conn{}}.Decode(&resources.Buf{B: request(c.cmd, 0, 0, 42, 36, 0)}, 0)
		if err != nil {
			t.Fatal(err)
		}
		out := &resources.Buf{}
		if err := (headerStage{&Conn{}}).Encode(h, c.s, out); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !bytes.Equal(out.B, c.want) {
			t.Errorf("%s: Encode = % x\nwant % x", c.name, out.B, c.want)
		}
	}
}

// Three replies chained in one buffer each start at a multiple of 8, each
// NextCommand stepping to the next, the last's 0, each under its request's
// message ID.
func TestChainedRepliesLieAtMultiplesOfEight(t *testing.T) {
	hs := decodeAll(t, &resources.Buf{B: chainOfThree()})
	statuses := []core.Status{wire.StatusNotSupported, 0, statusInvalidParameter}
	out := &resources.Buf{}
	var starts []int
	for i, h := range hs {
		if i > 0 {
			if err := (headerStage{&Conn{}}).Chain(out, starts[i-1]); err != nil {
				t.Fatal(err)
			}
		}
		starts = append(starts, len(out.B))
		if err := (headerStage{&Conn{}}).Encode(h, statuses[i], out); err != nil {
			t.Fatal(err)
		}
		if statuses[i] == 0 {
			out.B = append(out.B, 1, 2, 3, 4, 5) // a command's body of odd length
		}
	}
	for i, at := range starts {
		next := binary.LittleEndian.Uint32(out.B[at+20:])
		id := binary.LittleEndian.Uint64(out.B[at+24:])
		want := uint32(0)
		if i < len(starts)-1 {
			want = uint32(starts[i+1] - at)
		}
		if at%8 != 0 || next != want || id != uint64(10+i) {
			t.Errorf("reply %d at %d: NextCommand %d, MessageId %d; want a multiple of 8, %d, %d", i, at, next, id, want, 10+i)
		}
	}
}

// Each member's arguments are its own bytes and padding, up to the next
// member's header.
func TestArgsAreEachMembersOwn(t *testing.T) {
	rec := &resources.Buf{B: chainOfThree()}
	want := [][]byte{
		append(bytes.Repeat([]byte{0xa0}, 12), 0, 0, 0, 0),
		append(bytes.Repeat([]byte{0xa1}, 20), 0, 0, 0, 0),
		bytes.Repeat([]byte{0xa2}, 24),
	}
	for i, h := range decodeAll(t, rec) {
		if got := (headerStage{&Conn{}}).Args(rec, h); !bytes.Equal(got, want[i]) {
			t.Errorf("member %d: Args = % x\nwant % x", i, got, want[i])
		}
	}
}

// What Encode writes for any status, padded by Chain, fits in ReplyLen.
func TestReplyLenBoundsEncode(t *testing.T) {
	for i, h := range decodeAll(t, &resources.Buf{B: chainOfThree()}) {
		for _, s := range []core.Status{0, wire.StatusNotSupported, statusInvalidParameter, statusInternalError} {
			out := &resources.Buf{}
			if err := (headerStage{&Conn{}}).Encode(h, s, out); err != nil {
				t.Fatal(err)
			}
			if err := (headerStage{&Conn{}}).Chain(out, 0); err != nil {
				t.Fatal(err)
			}
			if n := (headerStage{&Conn{}}).ReplyLen(h); len(out.B) > n {
				t.Errorf("member %d, status %#x: Encode and Chain write %d bytes, past ReplyLen %d", i, uint32(s), len(out.B), n)
			}
		}
	}
}

// newRouter is a connection's router over an empty table with ErrDecode's row.
func newRouter() *router {
	errs := core.NewErrorTable(statusInternalError, core.ErrorRow{Err: core.ErrDecode, Status: statusInvalidParameter})
	return &router{table: core.NewOpTable(errs, false), conn: &core.Conn{}, smb: &Conn{}}
}

// Every command, related or not, is routed to the one table, at version 0 and
// level NeedsNothing, on the router's connection, with a State on the
// router's Conn that holds no session, tree, table or open. A related member
// comes after one whose request is at level NeedsTree, a level it does not
// take.
func TestRouteGivesTheOneTableAtNoLevel(t *testing.T) {
	for cmd := uint16(0); cmd <= 0x0012; cmd++ {
		for _, flags := range []uint32{0, related} {
			r := newRouter()
			h, err := headerStage{r.smb}.Decode(&resources.Buf{B: request(cmd, flags, 0, 1, 8, 0)}, 0)
			if err != nil {
				t.Fatal(err)
			}
			var prev *core.Request
			if flags == related {
				prev = &core.Request{Level: core.NeedsTree, State: &State{Conn: r.smb}}
			}
			tbl, req, err := r.Route(h, prev)
			if err != nil || tbl != r.table || req == nil {
				t.Fatalf("command %#x: Route = table %p, a request %v, %v; want the router's table %p and a request", cmd, tbl, req != nil, err, r.table)
			}
			if req.Version != 0 || req.Level != core.NeedsNothing || req.Conn != r.conn {
				t.Errorf("command %#x: the request is at version %d, level %d, on Conn %p; want 0, NeedsNothing, %p", cmd, req.Version, req.Level, req.Conn, r.conn)
			}
			s, ok := req.State.(*State)
			if !ok || s.Conn != r.smb || s.Session != nil || s.Tree != nil || s.Files != nil || s.Current != nil {
				t.Errorf("command %#x, flags %#x: the request's state is %+v; want a State on the router's Conn with no session, tree, table or open", cmd, flags, req.State)
			}
		}
	}
}

// Requests on one connection run at once: core decodes each on the reader
// and routes and answers it on a goroutine of its own. Each keeps its own
// header and Request, so each reply carries its own message ID.
func TestConcurrentRequestsOnOneConnectionKeepTheirOwn(t *testing.T) {
	const n = 8
	hs := headerStage{&Conn{}}
	r := newRouter()
	headers := make([]core.Header, n)
	for i := range headers {
		h, err := hs.Decode(&resources.Buf{B: request(cmdRead, 0, 0, uint64(100+i), 36, 0)}, 0)
		if err != nil {
			t.Fatal(err)
		}
		headers[i] = h
	}
	replies := make([][]byte, n)
	reqs := make([]*core.Request, n)
	var wg sync.WaitGroup
	for i, h := range headers {
		wg.Go(func() {
			_, req, err := r.Route(h, nil)
			if err != nil {
				t.Error(err)
				return
			}
			out := &resources.Buf{}
			if err := hs.Encode(h, wire.StatusNotSupported, out); err != nil {
				t.Error(err)
				return
			}
			replies[i], reqs[i] = out.B, req
		})
	}
	wg.Wait()
	seen := map[*core.Request]bool{}
	for i, b := range replies {
		if id := binary.LittleEndian.Uint64(b[24:]); id != uint64(100+i) {
			t.Errorf("request %d answered under message ID %d, want %d", i, id, 100+i)
		}
		if seen[reqs[i]] {
			t.Errorf("request %d shares its Request with another", i)
		}
		seen[reqs[i]] = true
	}
}

// A header costs one allocation wherever it lies and whatever is wrong with
// it, and its reply's none.
func TestHeaderStageAllocs(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector changes allocation counts")
	}
	hs := headerStage{&Conn{}}
	single := &resources.Buf{B: request(cmdRead, 0, 0, 1, 36, 0)}
	structure := request(cmdRead, 0, 0, 1, 200, 0)
	structure[4] = 0x41 // StructureSize 65
	for _, c := range []struct {
		name string
		rec  []byte
		off  int
	}{
		{"a single message", single.B, 0},
		{"StructureSize 65", structure, 0},
		{"NextCommand 68", request(cmdRead, 0, 68, 1, 200, 0), 0},
		{"a member past the first", chainOfThree(), 80},
	} {
		rec := &resources.Buf{B: c.rec}
		if n := testing.AllocsPerRun(100, func() { _, _ = hs.Decode(rec, c.off) }); n != 1 {
			t.Errorf("%s: its header's decode allocates %v times, want 1", c.name, n)
		}
	}

	h, err := hs.Decode(single, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := &resources.Buf{B: make([]byte, 0, replyLen)}
	if n := testing.AllocsPerRun(100, func() {
		for _, s := range []core.Status{0, wire.StatusNotSupported} {
			out.B = out.B[:0]
			_ = hs.Encode(h, s, out)
		}
	}); n != 0 {
		t.Errorf("a reply's encode allocates %v times, want 0", n)
	}
}

// otherHeader is a header of another protocol, not a double of one: it exists
// only to reach the stage's type checks.
type otherHeader struct{}

func (otherHeader) Op() uint32            { return 0 }
func (otherHeader) Version() core.Version { return 0 }
func (otherHeader) Next() int             { return 0 }
func (otherHeader) Related() bool         { return false }

// A header the stage did not decode is refused by Encode and has no arguments.
func TestAForeignHeader(t *testing.T) {
	out := &resources.Buf{}
	if err := (headerStage{&Conn{}}).Encode(otherHeader{}, 0, out); !errors.Is(err, errForeign) {
		t.Errorf("Encode of a foreign header returns %v", err)
	}
	if args := (headerStage{&Conn{}}).Args(&resources.Buf{B: make([]byte, 64)}, otherHeader{}); args != nil {
		t.Errorf("Args of a foreign header is %v", args)
	}
}

// The reply to an async-form request is granted as any synchronous one, the
// credits it asks and the sync form: no request is put off here, so the reply
// falls under 3.3.4.4's Otherwise, not its CreditResponse 0 branch, which
// keys on Request.AsyncId, the server's own, rather than on the form the
// request arrives with; ASYNC_COMMAND is not a bit a reply echoes, the
// async reply being the hold stage's with the AsyncId it chose (MS-SMB2
// 3.3.5.2, 3.3.1.2, 2.2.1.1's flags table; RFC 22 section 3.3).
func TestAnAsyncFormsReplyIsGrantedAsAnySynchronousOne(t *testing.T) {
	req := request(cmdRead, wire.FlagAsyncCommand, 0, 42, 0, 0)
	h, err := headerStage{&Conn{}}.Decode(&resources.Buf{B: req}, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := &resources.Buf{}
	if err := (headerStage{&Conn{}}).Encode(h, wire.StatusNotSupported, out); err != nil {
		t.Fatal(err)
	}
	if got := binary.LittleEndian.Uint16(out.B[14:]); got != 8 {
		t.Errorf("the reply to an async-form request grants %d credits, want the 8 it asks", got)
	}
	if got := binary.LittleEndian.Uint32(out.B[16:]); got != wire.FlagServerToRedir {
		t.Errorf("the reply to an async-form request carries flags %#x, want SERVER_TO_REDIR alone", got)
	}
}

// The framer's record cap is a message's, 8 MiB and 4 KiB, written from
// RFC 22 section 3.3 rather than taken from wire, in one fragment, since
// every Direct TCP header ends its record: a response record, a chain's
// joined one among them, is held to the same cap (RFC 22 section 3.3, RFC 20
// section 4.7).
func TestTheRecordCapIsAMessagesCap(t *testing.T) {
	const capBytes = 8<<20 + 4<<10
	if n, frags := (framer{}).MaxRecord(); n != capBytes || frags != 1 {
		t.Errorf("MaxRecord = %d bytes in %d fragments, want %d bytes in 1", n, frags, capBytes)
	}
}

// A request is a chain's member only where it is flagged related and follows
// another, and a request after it that shares its State is judged afresh.
func TestRouteTellsAChainsMember(t *testing.T) {
	hs, r := headerStage{&Conn{}}, &router{smb: &Conn{}}
	var prev *core.Request
	for i, c := range []struct {
		flags uint32
		after bool // routed with the request before it
		want  bool
	}{{0, false, false}, {related, true, true}, {0, true, false}, {related, false, false}} {
		h, err := hs.Decode(&resources.Buf{B: request(cmdRead, c.flags, 0, uint64(i), 36, 0)}, 0)
		if err != nil {
			t.Fatal(err)
		}
		p := prev
		if !c.after {
			p = nil
		}
		_, req, err := r.Route(h, p)
		if err != nil {
			t.Fatal(err)
		}
		if got := req.State.(*State).Chained; got != c.want {
			t.Errorf("request %d of flags %#x, after another %t: Chained is %t, want %t", i, c.flags, c.after, got, c.want)
		}
		prev = req
	}
}
