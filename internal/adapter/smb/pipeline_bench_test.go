package smb

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"runtime"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The pipeline micro-benchmark and its allocation gate (RFC 20 §6.10): SMB's whole
// pipeline over loopback, in a session of 3.1.1 that signs, against a service that
// answers at once, with a registry and a logger at a level that drops every line.

// pipelineCase is one record: a request, or a chain on the open its first makes.
type pipelineCase struct {
	name string
	asks func(open []byte) []ask // given an open's FileId
}

// ask is one request of a record, on the session and the tree every case shares.
type ask struct {
	cmd  uint16
	body []byte
}

// transfer is what the READ and the WRITE each move, as much as one credit pays for.
const transfer = 64 << 10

// pipelineCases is the cases TestPipelineAllocs counts, named as
// testdata/pipeline-allocs.txt names them. The chain is what Linux's client sends for a
// stat.
var pipelineCases = []pipelineCase{
	{"query-info", func(open []byte) []ask { return []ask{{wire.CommandQueryInfo, queryAll(open)}} }},
	{"read-64k", func(open []byte) []ask { return []ask{{wire.CommandRead, readsAll(open)}} }},
	{"write-64k", func(open []byte) []ask { return []ask{{wire.CommandWrite, writesAll(open)}} }},
	{"create-query-info-close", func([]byte) []ask {
		return []ask{{wire.CommandCreate, opens()}, {wire.CommandQueryInfo, queryAll(chained)}, {wire.CommandClose, closes(chained)}}
	}},
}

// chained is the FileId of the open that the request before it in a chain made
// (MS-SMB2 3.3.5.2.7.2).
var chained = binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint64(nil, ^uint64(0)), ^uint64(0))

// opens is the body of a CREATE that opens the file f to read and write, and shares it
// with every other open (MS-SMB2 2.2.13).
func opens() []byte {
	const fixed = 56
	b := make([]byte, fixed, fixed+2)
	le := binary.LittleEndian
	le.PutUint16(b, fixed+1)
	le.PutUint32(b[4:], 2)                     // Impersonation
	le.PutUint32(b[24:], 0x0012019F)           // FILE_GENERIC_READ and FILE_GENERIC_WRITE
	le.PutUint32(b[32:], 7)                    // shared to read, to write and to delete
	le.PutUint32(b[36:], 1)                    // FILE_OPEN
	le.PutUint16(b[44:], wire.HeaderLen+fixed) // NameOffset
	le.PutUint16(b[46:], 2)                    // NameLength
	return append(b, 'f', 0)
}

// createdID is where a CREATE's reply has the open's FileId, past its header (MS-SMB2
// 2.2.14).
const createdID = 64

// queryAll is the body of a QUERY_INFO for FileAllInformation, which Linux's client asks
// for a stat (MS-SMB2 2.2.37, MS-FSCC 2.4.2).
func queryAll(open []byte) []byte {
	const fixed = 40
	b := make([]byte, fixed)
	b[0], b[2], b[3] = fixed+1, 1, 18
	binary.LittleEndian.PutUint32(b[4:], 4<<10) // OutputBufferLength
	copy(b[24:], open)
	return b
}

// readsAll is the body of a READ of transfer bytes (MS-SMB2 2.2.19).
func readsAll(open []byte) []byte {
	const fixed = 48
	b := make([]byte, fixed+1)
	b[0] = fixed + 1
	binary.LittleEndian.PutUint32(b[4:], transfer)
	copy(b[16:], open)
	return b
}

// writesAll is the body of a WRITE of transfer bytes (MS-SMB2 2.2.21).
func writesAll(open []byte) []byte {
	const fixed = 48
	b := make([]byte, fixed+transfer)
	b[0], b[2] = fixed+1, wire.HeaderLen+fixed // StructureSize, DataOffset
	binary.LittleEndian.PutUint32(b[4:], transfer)
	copy(b[16:], open)
	return b
}

// closes is the body of a CLOSE that asks for no attributes (MS-SMB2 2.2.15).
func closes(open []byte) []byte {
	const fixed = 24
	b := make([]byte, fixed)
	b[0] = fixed
	copy(b[8:], open)
	return b
}

// nullService is vfstest.Null but for the calls that set a session and a tree up and end
// them, which go to the filesystem over memory, and for Open and Read.
//
// decision: the gate counts the pipeline against Null, so only what runs once a
// connection, before the count or after it, goes to memory: a request that reached it
// would have its allocations charged to the pipeline. Open answers an open, granted what
// it is asked, and Read fills what it is given, bytes that no one checks: under Null's
// zero answers a CREATE is refused for an open that no FileId names, a QUERY_INFO for want
// of a right, and a READ is at the file's end. Overturned if Null comes to answer so itself.
type nullService struct {
	vfstest.Null
	mem *memory.Service
}

func (s nullService) ServerNames(ctx context.Context) (vfs.ServerNames, error) {
	return s.mem.ServerNames(ctx)
}

func (s nullService) SignIn(ctx context.Context, step vfs.SignInStep) (vfs.SignInResult, error) {
	return s.mem.SignIn(ctx, step)
}

func (s nullService) Connect(ctx context.Context, c vfs.Call, info vfs.ClientInfo, cb vfs.Callbacks) (vfs.ClientID, uint64, error) {
	return s.mem.Connect(ctx, c, info, cb)
}

func (s nullService) Disconnect(ctx context.Context, c vfs.Call, cl vfs.ClientID, session vfs.SessionRef, how vfs.SessionEnd) (uint64, error) {
	return s.mem.Disconnect(ctx, c, cl, session, how)
}

func (s nullService) Root(ctx context.Context, c vfs.Call, share vfs.ShareRef) (vfs.Handle, vfs.ShareInfo, error) {
	return s.mem.Root(ctx, c, share)
}

func (s nullService) StatFS(ctx context.Context, c vfs.Call, h vfs.Handle) (vfs.FilesystemInfo, error) {
	return s.mem.StatFS(ctx, c, h)
}

func (nullService) Open(_ context.Context, _ vfs.Call, req vfs.OpenRequest) (vfs.OpenResult, error) {
	return vfs.OpenResult{Ref: vfs.OpenRef{Kind: vfs.RefOpened, Open: 1}, Granted: req.Access}, nil
}

func (nullService) Read(_ context.Context, _ vfs.Call, _ vfs.OpenRef, _ int64, dst []byte) (vfs.ReadResult, error) {
	return vfs.ReadResult{N: len(dst)}, nil
}

// directLen is the length of a Direct TCP header (MS-SMB2 2.1), and messageID is where a
// message's header has its MessageId (MS-SMB2 2.2.1.2).
const (
	directLen = 4
	messageID = 24
)

// benchConn is one connection's client end: its record encoded once, which each run
// numbers and signs in place, and one buffer every reply is read into, so a run allocates
// nothing on the client's side.
type benchConn struct {
	name   string
	nc     net.Conn
	b      *resources.Budgets
	signer *protocol.Signer
	rec    []byte   // the record, its Direct TCP header first
	msgs   [][]byte // each message of rec, with its padding
	id     uint64   // the next message ID
	buf    []byte
}

// newBenchConn serves SMB on b, tracing as tracing's Tracer, SampleRatio and TraceIDs say
// (zero: off), and returns a connection to it that has signed in, connected to the share
// and opened a file, with c's record to send.
func newBenchConn(tb testing.TB, c pipelineCase, b *resources.Budgets, tracing adapter.Deps) *benchConn {
	tb.Helper()
	const user, password = "admin", "Passw0rd!"
	mem := memory.WithPassword(tb, password)
	nc, err := net.Dial("tcp", serveBench(tb, nullService{mem: mem}, b, tracing).String())
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = nc.Close() })
	ctx, cancel := context.WithTimeout(tb.Context(), patience)
	defer cancel()

	cl := smbclient.New(nc)
	offer := smbclient.Offer{GUID: [16]byte{1}, Dialects: []uint16{wire.Dialect311}, Signing: []protocol.SigningAlg{protocol.SigningAESGMAC}}
	const credits = 8 // past what the longest chain spends
	if m, err := cl.Negotiate(ctx, smbclient.Encode(offer.Request(credits))); err != nil || m.Status != 0 {
		tb.Fatalf("the NEGOTIATE was answered %+v, %v, want a success", m, err)
	}
	s := cl.NewSession()
	if m, err := s.SignIn(ctx, gsstest.SPNEGO(gsstest.Offer{OID: gsstest.OIDNTLM, Mechanism: gsstest.NTLM(user, password, "")})); err != nil || m.Status != 0 {
		tb.Fatalf("the sign-in was answered %+v, %v, want a success", m, err)
	}
	var tree uint32
	do := func(a ask) smbclient.Message {
		r := s.Request(a.cmd, a.body...)
		r.Tree = tree
		if err := s.Send(s.Encode(r)); err != nil {
			tb.Fatal(err)
		}
		ms, err := s.Read(ctx)
		if err != nil || ms[0].Status != 0 || !s.Signed(ms[0]) {
			tb.Fatalf("command %#x was answered %+v, %v, want a success that is signed", a.cmd, ms, err)
		}
		return ms[0]
	}
	tree = do(ask{wire.CommandTreeConnect, connects(mem.Store.Share.Name)}).Tree
	open := do(ask{wire.CommandCreate, opens()}).Body[createdID:][:len(chained)]

	var rs []smbclient.Request
	for i, a := range c.asks(open) {
		r := s.Request(a.cmd, a.body...)
		if r.Tree = tree; i > 0 {
			r.Flags = wire.FlagRelatedOperations
		}
		rs = append(rs, r)
	}
	msg := smbclient.Encode(rs...)
	bc := &benchConn{
		name: c.name, nc: nc, b: b, signer: s.Signer, id: rs[0].ID,
		rec: append(binary.BigEndian.AppendUint32(nil, uint32(len(msg))), msg...),
		buf: make([]byte, 2*transfer),
	}
	for rest := bc.rec[directLen:]; len(rest) > 0; {
		n := len(rest)
		if next := (*wire.Header)(rest).NextCommand(); next != 0 {
			n = int(next)
		}
		bc.msgs, rest = append(bc.msgs, rest[:n]), rest[n:]
	}
	// One run before the count, which checks the case is answered a success at all.
	if err := bc.run(); err != nil {
		tb.Fatal(err)
	}
	return bc
}

// connects is the body of a TREE_CONNECT to share, whose name is ASCII (MS-SMB2 2.2.9).
func connects(share string) []byte {
	const fixed = 8
	path := `\\nas\` + share
	b := []byte{fixed + 1, 0, 0, 0, wire.HeaderLen + fixed, 0, byte(2 * len(path)), 0}
	for _, c := range []byte(path) {
		b = append(b, c, 0)
	}
	return b
}

// serveBench serves SMB over svc on b, tracing as tracing says, with a registry and a
// logger at a level that drops every line, stops the server when tb ends, and returns its
// address.
func serveBench(tb testing.TB, svc vfs.Service, b *resources.Budgets, tracing adapter.Deps) netip.AddrPort {
	tb.Helper()
	d := tracing
	d.VFS, d.Budgets, d.Metrics = svc, b, metrics.New("v", "c")
	d.Logger = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError + 1}))
	s := settings.DefaultSMB()
	s.Addrs, s.Port = []netip.Addr{netip.MustParseAddr("127.0.0.1")}, 0
	// decision: no idle deadline is armed, which New would refuse. A connection arms it
	// again at each moment nothing runs, after the end of a request that the gate waits
	// for, so its cost would land in one run or the next at random; it is a connection's
	// cost for each idle moment, not the pipeline's for a request. Overturned if the gate
	// must count it.
	s.IdleTimeout = 0
	srv, err := build(d, s)
	if err != nil {
		tb.Fatal(err)
	}
	if err := srv.Start(tb.Context()); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := srv.Stop(context.Background()); err != nil {
			tb.Errorf("Stop: %v", err)
		}
	})
	return srv.Addrs()[adapter.Socket{Service: "smb", Network: "tcp"}][0]
}

// patience bounds a connection's setup and each run's wait for its reply, so a server that
// stops answering fails the run that waited rather than the test binary's timeout.
const patience = 10 * time.Second

// run sends the record under the next message IDs, reads what answers it, fails unless
// every reply is a success, and returns once the record's requests have ended on the
// server.
//
// decision: their end is read off the budgets, the reply and the receive pool both empty,
// and not off the pipeline's count of what runs, which this package cannot reach. It
// relies on core keeping a record's receive buffer until the last step of the goroutine
// that serves it. If core let it go earlier, the wait would stop meaning that they ended.
// Overturned if core gains an exported way to read that count.
func (c *benchConn) run() error {
	for _, msg := range c.msgs {
		binary.LittleEndian.PutUint64(msg[messageID:], c.id)
		c.id++
		c.signer.Sign(msg)
	}
	if _, err := c.nc.Write(c.rec); err != nil {
		return err
	}
	if err := c.nc.SetReadDeadline(time.Now().Add(patience)); err != nil {
		return err
	}
	for got := 0; got < len(c.msgs); {
		n, err := c.replies()
		if err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
		got += n
	}
	for i := 0; c.b.Reply.Reserved() > 0 || c.b.Receive.Reserved() > 0; i++ {
		if i == 1<<24 {
			return fmt.Errorf("%s: the record did not end: %d reply bytes and %d receive bytes reserved", c.name, c.b.Reply.Reserved(), c.b.Receive.Reserved())
		}
		runtime.Gosched()
	}
	return nil
}

// replies reads one record and returns how many replies are in it, each a success.
func (c *benchConn) replies() (int, error) {
	if _, err := io.ReadFull(c.nc, c.buf[:directLen]); err != nil {
		return 0, err
	}
	n := binary.BigEndian.Uint32(c.buf)
	if n < wire.HeaderLen || int(n) > len(c.buf) {
		return 0, fmt.Errorf("a record of %d bytes, want one reply at least and %d bytes at most", n, len(c.buf))
	}
	rec := c.buf[:n]
	if _, err := io.ReadFull(c.nc, rec); err != nil {
		return 0, err
	}
	for got := 1; ; got++ {
		h := (*wire.Header)(rec)
		if st := h.Status(); st != 0 {
			return 0, fmt.Errorf("command %#x was answered status %#x, want a success", h.Command(), st)
		}
		next := h.NextCommand()
		if next == 0 {
			return got, nil
		}
		rec = rec[next:]
	}
}

// allocs is the allocations per record of the case on its own server, tracing as tracing
// says. The server is a subtest's, because a test holds what its cleanups reach until it
// ends, and a closed service's store with its caches is 2 MiB.
func (c pipelineCase) allocs(t *testing.T, b *resources.Budgets, tracing adapter.Deps) (n float64) {
	t.Helper()
	t.Run(c.name, func(t *testing.T) {
		n = adaptertest.AllocsPerRecord(t, c.name, newBenchConn(t, c, b, tracing).run)
	})
	return n
}

// SMB's pipeline allocates per record the number checked in, which may only fall, whether
// tracing is off or samples at 0.01 and rejects the record. A record starts one goroutine
// and leaves none running. Catches an allocation added to the path of every request, one
// that an unsampled request pays for tracing, and a goroutine started beside a request's.
func TestPipelineAllocs(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector changes allocation counts")
	}
	b := adaptertest.Budgets()
	adaptertest.CheckLeaks(t, b)
	unsampled := adaptertest.Unsampled(sdktrace.NewTracerProvider().Tracer("gate"))
	off := map[string]float64{}
	for _, c := range pipelineCases {
		off[c.name] = c.allocs(t, b, adapter.Deps{})
		if n := c.allocs(t, b, unsampled); n != off[c.name] {
			t.Errorf("%s unsampled at ratio 0.01 allocates %v times per record, %v with tracing off; want the same", c.name, n, off[c.name])
		}
	}
	adaptertest.CheckAllocs(t, "testdata/pipeline-allocs.txt", off)
}

// BenchmarkPipeline reports ns and allocations per record of each case, one in flight on
// one connection, each run waiting for its requests' end on the server.
func BenchmarkPipeline(b *testing.B) {
	for _, c := range pipelineCases {
		b.Run(c.name, func(b *testing.B) {
			bc := newBenchConn(b, c, adaptertest.Budgets(), adapter.Deps{})
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err := bc.run(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
