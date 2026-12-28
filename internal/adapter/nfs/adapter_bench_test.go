package nfs

import (
	"context"
	"encoding/binary"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The adapter benchmark: each NFSv3 procedure and NFSv4.1 operation a client
// sends most, as real requests over loopback through the whole adapter, RPC
// framing, XDR, dispatch, the handler and the reply, against a null service
// that answers at once (fullReads), so what is timed is the adapter's own
// cost. Its figures compare only against the same host's.

// The numbers BenchmarkAdapter's requests carry beside those the other tests
// name: NFSv3's procedures (RFC 1813 section 3.3), NFSv4's operations (RFC
// 8881 section 18), the argument values its cases send, and the CREATE_SESSION
// its NFSv4.1 connections ask (RFC 8881 section 18.36.1).
const (
	nfs3Null        = 0
	nfs3Lookup      = 3
	nfs3Read        = 6
	nfs3Create      = 8
	nfs3Remove      = 12
	nfs3Readdirplus = 17
	nfs3Commit      = 21

	opCommit  = 5
	opGetFH   = 10
	opLookup  = 15
	opRead    = 25
	opSetAttr = 34

	access3All       = 0x3f     // ACCESS3_READ, _LOOKUP, _MODIFY, _EXTEND, _DELETE and _EXECUTE
	createUnchecked3 = 0        // createmode3's UNCHECKED
	unstableHow      = 0        // stable_how's UNSTABLE and stable_how4's UNSTABLE4
	benchMode        = 0o644    // the mode SETATTR and CREATE set
	benchSize        = 4 << 10  // the size SETATTR sets
	readdirDircount  = 4 << 10  // READDIRPLUS's dircount
	readdirMaxcount  = 32 << 10 // READDIRPLUS's maxcount

	foreCached = 4 << 10 // ca_maxresponsesize_cached: no request asks its reply kept
	backMax    = 4 << 10 // the back channel's ca_maxrequestsize and ca_maxresponsesize

	// seqIDAt is SEQUENCE's sa_sequenceid in the arguments of a COMPOUND of
	// an empty tag whose first operation SEQUENCE is: the tag's length, the
	// minor version, the operations' count and SEQUENCE's code, then
	// sa_sessionid.
	seqIDAt = xdrWord + xdrWord + xdrWord + xdrWord + sessionIDLen

	// percent is a percentile's whole.
	percent = 100

	// nodePool is the node's ceiling of each request pool.
	nodePool = 512 << 20

	// xidSpan is the XIDs each of a case's connections counts through, from
	// a start of its own above the set-up's calls, which count from 1, so no
	// two of its calls, nor one and a set-up call, go out under one XID.
	xidSpan = 1 << 24
)

// The names the cases send: the file each looks up, creates, removes or
// renames, and the name RENAME gives it.
var (
	benchName = []byte("file")
	benchTo   = []byte("renamed")
)

// statAttrs is the GETATTR bitmap of the attributes a stat reads: type,
// change, size and fileid in its first word, mode, numlinks and time_modify
// in its second.
var statAttrs = [2]uint32{
	1<<fattr4Type | 1<<fattr4Change | 1<<fattr4Size | 1<<fattr4FileID,
	1<<(fattr4Mode-bitsPerWord) | 1<<(fattr4Numlinks-bitsPerWord) | 1<<(fattr4Modify-bitsPerWord),
}

// fullReads is sessionNull but for Read, which answers dst full and short of
// the file's end.
//
// decision: Read answers len(dst) bytes and no EOF, where vfstest.Null
// answers none and the end, as a file at least as long as every read would:
// under Null's answer READ ships no data, so its 4 KiB, 64 KiB and 1 MiB
// cases would time the same empty reply. It breaks Read's promise to write
// every byte of dst[:n]: the bytes are what the read pool's buffer last
// held, which no check reads, and the adapter is timed without the copy a
// service makes. Overturned if Null comes to answer a read in full.
type fullReads struct{ sessionNull }

func (fullReads) Read(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, dst []byte) (vfs.ReadResult, error) {
	return vfs.ReadResult{N: len(dst)}, nil
}

// adapterBudgets is adaptertest.Budgets with each of its pools at the node's
// ceiling.
//
// decision: the pools are as wide as the node builds them, where adaptertest's
// are 8 MiB, its connection pool aside, so that a parallel run's GOMAXPROCS
// requests of 1 MiB in flight never wait on a pool, nor its connections find
// theirs full, as they would not on a node: a wait would time the pool, not the
// adapter. Overturned if the benchmark must show the pools' contention.
func adapterBudgets() *resources.Budgets {
	b := adaptertest.Budgets()
	b.Receive = resources.NewWaitBudget("receive", nodePool)
	b.Reply = resources.NewWaitBudget("reply", nodePool)
	b.Connection = resources.NewBudget("connection", nodePool)
	b.Hold = resources.NewBudget("hold", nodePool)
	return b
}

// wireEncoder is a generated codec's encode.
type wireEncoder interface {
	EncodeWire(v uint32, out *resources.Buf) error
}

// encoded is v's XDR at minor version minor, failing tb where its codec
// refuses v.
func encoded(tb testing.TB, v wireEncoder, minor uint32) []byte {
	tb.Helper()
	var out resources.Buf
	if err := v.EncodeWire(minor, &out); err != nil {
		tb.Fatal(err)
	}
	return out.B
}

// adapterCase is one request BenchmarkAdapter times: an NFSv3 procedure and
// its arguments, whose results check reads, or the operations an NFSv4.1
// COMPOUND carries after its SEQUENCE, whose results check4 reads.
type adapterCase struct {
	name  string
	proc  uint32                 // NFSv3's procedure; unread where ops is set
	args  wireEncoder            // NFSv3's arguments; nil: none, as NULL's
	check func(res []byte) error // NFSv3's results
	ops   []argop4               // NFSv4.1's operations after SEQUENCE; nil: an NFSv3 case
}

// adapterCases is every case, in one table: NFSv3's from the RPC floor, NULL,
// up, then NFSv4.1's, each COMPOUND starting with SEQUENCE and PUTFH.
func adapterCases() []adapterCase {
	dir := diropargs3{Dir: benchFH, Name: benchName}
	cases := []adapterCase{
		{name: "nfs3-null", proc: nfs3Null, check: checkNull3},
		{name: "nfs3-getattr", proc: procGetattr3, args: &object3Args{Object: benchFH}, check: checkGetattr3},
		{name: "nfs3-lookup", proc: nfs3Lookup, args: &dir, check: checkLookup3},
		{name: "nfs3-access", proc: nfs3Access, args: &access3Args{Object: benchFH, Access: access3All}, check: checkAccess3},
		{name: "nfs3-setattr-mode", proc: nfs3SetAttr, args: &setattr3Args{Object: benchFH, Attrs: sattr3{Mode: &mode3{Mode: benchMode}}}, check: checkWcc3},
		{name: "nfs3-setattr-size", proc: nfs3SetAttr, args: &setattr3Args{Object: benchFH, Attrs: sattr3{Size: &size3{Size: benchSize}}}, check: checkWcc3},
		{name: "nfs3-create", proc: nfs3Create, args: &create3Args{Where: dir, How: createhow3{Mode: createUnchecked3, Unchecked: sattr3{Mode: &mode3{Mode: benchMode}}}}, check: checkCreate3},
		{name: "nfs3-remove", proc: nfs3Remove, args: &dir, check: checkWcc3},
		{name: "nfs3-rename", proc: nfs3Rename, args: &rename3Args{From: dir, To: diropargs3{Dir: benchFH, Name: benchTo}}, check: checkRename3},
	}
	sizes := []int{4 << 10, 64 << 10, 1 << 20}
	for _, n := range sizes {
		cases = append(cases, adapterCase{
			name: "nfs3-read-" + sizeName(n), proc: nfs3Read,
			args: &read3Args{File: benchFH, Count: uint32(n)}, check: checkRead3(n),
		})
	}
	for _, n := range sizes {
		cases = append(cases, adapterCase{
			name: "nfs3-write-" + sizeName(n) + "-unstable", proc: nfs3Write,
			args: &write3Args{File: benchFH, Count: uint32(n), Stable: unstableHow, Data: make([]byte, n)}, check: checkWrite3(n),
		})
	}
	const synced = 64 << 10
	cases = append(cases,
		adapterCase{
			name: "nfs3-write-" + sizeName(synced) + "-filesync", proc: nfs3Write,
			args: &write3Args{File: benchFH, Count: synced, Stable: nfs3FileSync, Data: make([]byte, synced)}, check: checkWrite3(synced),
		},
		adapterCase{name: "nfs3-commit", proc: nfs3Commit, args: &commit3Args{File: benchFH}, check: checkCommit3},
		adapterCase{
			name: "nfs3-readdirplus", proc: nfs3Readdirplus,
			args: &readdirplus3Args{Dir: benchFH, Dircount: readdirDircount, Maxcount: readdirMaxcount}, check: checkReaddirplus3,
		},
	)

	putFH := argop4{Op: opPutFH, PutFH: putfh4Args{Object: benchFH}}
	v41 := func(name string, ops ...argop4) adapterCase {
		return adapterCase{name: "nfs41-" + name, ops: append([]argop4{putFH}, ops...)}
	}
	// Every stateid the cases send is the anonymous one, stateid4's zero
	// value, which names no open state.
	cases = append(cases,
		v41("getattr", argop4{Op: opGetattr, GetAttr: getattr4Args{Request: statAttrs}}),
		v41("lookup-getfh", argop4{Op: opLookup, Lookup: component4Args{Name: benchName}}, argop4{Op: opGetFH}),
		v41("setattr-mode", argop4{Op: opSetAttr, SetAttr: setattr4Args{Attrs: modeAttr4{Mask: [2]uint32{0, 1 << (fattr4Mode - bitsPerWord)}, Mode: benchMode}}}),
		v41("remove", argop4{Op: opRemove, Remove: component4Args{Name: benchName}}),
		v41("rename", argop4{Op: opSaveFH}, putFH, argop4{Op: opRename, Rename: rename4Args{OldName: benchName, NewName: benchTo}}),
	)
	for _, n := range sizes {
		cases = append(cases, v41("read-"+sizeName(n), argop4{Op: opRead, Read: read4Args{Count: uint32(n)}}))
	}
	for _, n := range sizes {
		cases = append(cases, v41("write-"+sizeName(n)+"-unstable", argop4{Op: opWrite, Write: write4Args{Stable: unstableHow, Data: make([]byte, n)}}))
	}
	return append(cases, v41("commit", argop4{Op: opCommit}))
}

// sizeName is n bytes in whole MiB, or else whole KiB.
func sizeName(n int) string {
	if n >= 1<<20 {
		return fmt.Sprintf("%dMiB", n>>20)
	}
	return fmt.Sprintf("%dKiB", n>>10)
}

// conns serves NFS's tables over fullReads on adapterBudgets, tracing off,
// and dials n connections to it, each set up for c and counting its XIDs
// from a start of its own: an NFSv4.1 one with a session of a client of its
// own, the i-th connection's client owner naming i. It returns them and the
// server's registry.
//
// decision: each connection counts through xidSpan XIDs of its own, the
// i-th from (i+1)*xidSpan, since the duplicate-request cache knows a client
// by its address without the port, as it knows a retransmission after a
// reconnect: two connections sending one XID and the same arguments, as
// every connection of a case does, would be one call and its
// retransmission, the second answered from the cache with the first's
// reply, or not at all while the first runs, and never reaching the
// service. A connection that sends xidSpan requests in one run wraps into
// its neighbour's. Overturned if the cache comes to key a client by its
// port too.
func (c adapterCase) conns(tb testing.TB, n int) ([]*benchConn, *metrics.Registry) {
	tb.Helper()
	addr, reg := serveBench(tb, fullReads{sessionNull{mem: memory.NewTB(tb)}}, adapterBudgets(), adapter.Deps{})
	conns := make([]*benchConn, n)
	for i := range conns {
		conns[i] = dialBench(tb, addr, c.name, c.setup(i))
		conns[i].xid = uint32(i+1) * xidSpan
	}
	return conns, reg
}

// setup is the set-up dialBench takes for the i-th connection of c: an
// NFSv3 case's call, or for an NFSv4.1 one a session opened first, then the
// COMPOUND of SEQUENCE on slot 0, sa_cachethis false, and c's operations,
// whose first request carries sequence ID 1.
func (c adapterCase) setup(i int) func(testing.TB, *nfsclient.Client) (nfsclient.Call, int, uint32) {
	return func(tb testing.TB, cl *nfsclient.Client) (nfsclient.Call, int, uint32) {
		tb.Helper()
		if c.ops == nil {
			var args []byte
			if c.args != nil {
				args = encoded(tb, c.args, 0)
			}
			return nfsclient.Call{Prog: progNFS, Vers: 3, Proc: c.proc, Cred: nfsclient.AuthSys(benchUID, benchUID), Args: args}, -1, 0
		}
		seq := argop4{Op: opSequence, Sequence: sequence4Args{SessionID: openSession(tb, cl, i), SequenceID: 1}}
		call := compound4Call(tb, append([]argop4{seq}, c.ops...)...)
		if got := binary.BigEndian.Uint32(call.Args[seqIDAt:]); got != 1 {
			tb.Fatalf("%s: the word at seqIDAt %d is %d, want SEQUENCE's sequence ID 1", c.name, seqIDAt, got)
		}
		return call, seqIDAt, 1
	}
}

// compound4Call is the COMPOUND of minor version 1 and an empty tag holding
// ops, under AUTH_SYS.
func compound4Call(tb testing.TB, ops ...argop4) nfsclient.Call {
	tb.Helper()
	args := encoded(tb, &compound4Args{Minor: benchMinor, Ops: ops}, benchMinor)
	return nfsclient.Call{Prog: progNFS, Vers: 4, Proc: procCompound4, Cred: nfsclient.AuthSys(benchUID, benchUID), Args: args}
}

// openSession sets an NFSv4.1 client up on cl, its owner naming owner:
// EXCHANGE_ID, then CREATE_SESSION asking one slot and requests and replies
// as large as a record, so a COMPOUND carrying 1 MiB of READ or WRITE fits,
// and no back channel. It returns the session's ID.
func openSession(tb testing.TB, cl *nfsclient.Client, owner int) [sessionIDLen]byte {
	tb.Helper()
	ctx := tb.Context()
	rep, err := cl.Do(ctx, compound4Call(tb, argop4{Op: opExchangeID, ExchangeID: exchangeID4Args{
		Owner:        fmt.Appendf(nil, "nfs-adapter-bench-%d", owner),
		StateProtect: sp4None{},
	}}))
	if err != nil {
		tb.Fatal(err)
	}
	if st := binary.BigEndian.Uint32(rep.Body[replyStatus:]); st != statusOK {
		tb.Fatalf("EXCHANGE_ID answered %d, want NFS4_OK", st)
	}
	id := binary.BigEndian.Uint64(rep.Body[replyClientID:])
	seq := binary.BigEndian.Uint32(rep.Body[replySeqID:])
	rep, err = cl.Do(ctx, compound4Call(tb, argop4{Op: opCreateSession, CreateSession: createSession4Args{
		ClientID: id,
		Sequence: seq,
		Fore:     channelAttrs4{MaxRequest: wire.MaxRecord, MaxResponse: wire.MaxRecord, MaxCached: foreCached, MaxOps: fewOps, MaxReqs: 1},
		Back:     channelAttrs4{MaxRequest: backMax, MaxResponse: backMax, MaxOps: backOps, MaxReqs: 1},
		Program:  cbProgram,
		SecParms: []cbSecParms4{{}},
	}}))
	if err != nil {
		tb.Fatal(err)
	}
	if st := binary.BigEndian.Uint32(rep.Body[replyStatus:]); st != statusOK {
		tb.Fatalf("CREATE_SESSION answered %d, want NFS4_OK", st)
	}
	var sid [sessionIDLen]byte
	copy(sid[:], rep.Body[replySession:])
	return sid
}

// do sends c's request on bc once and checks its reply.
func (c adapterCase) do(bc *benchConn) error {
	rec, err := bc.roundTrip()
	if err == nil {
		err = c.checkReply(rec, bc.xid)
	}
	return err
}

// checkReply fails unless rec answers xid accepted with SUCCESS and with the
// results c asks: NFSv3's as c.check reads them, NFSv4.1's as check4 does
// against c's operations.
func (c adapterCase) checkReply(rec []byte, xid uint32) error {
	res, err := replyResults(rec, xid)
	if err == nil && c.ops == nil {
		err = c.check(res)
	} else if err == nil {
		err = check4(res, c.ops)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", c.name, err)
	}
	return nil
}

// whole3 fails unless an NFSv3 reply that decoded as n bytes of res with err
// is NFS3_OK, status its status, and res holds nothing past it.
func whole3(status uint32, n int, err error, res []byte) error {
	switch {
	case err != nil:
		return err
	case status != statusOK:
		return fmt.Errorf("answered status %d, want NFS3_OK", status)
	case n != len(res):
		return fmt.Errorf("%d bytes past the results", len(res)-n)
	}
	return nil
}

func checkNull3(res []byte) error {
	if len(res) != 0 {
		return fmt.Errorf("NULL answered %d bytes of results, want none", len(res))
	}
	return nil
}

func checkGetattr3(res []byte) error {
	var r getattr3Reply
	n, err := r.DecodeWire(res, 0)
	return whole3(r.Status, n, err, res)
}

func checkLookup3(res []byte) error {
	var r lookup3Reply
	n, err := r.DecodeWire(res, 0)
	return whole3(r.Status, n, err, res)
}

func checkAccess3(res []byte) error {
	var r access3Reply
	n, err := r.DecodeWire(res, 0)
	return whole3(r.Status, n, err, res)
}

func checkWcc3(res []byte) error {
	var r wcc3Reply
	n, err := r.DecodeWire(res, 0)
	return whole3(r.Status, n, err, res)
}

func checkCreate3(res []byte) error {
	var r create3Reply
	n, err := r.DecodeWire(res, 0)
	return whole3(r.Status, n, err, res)
}

func checkRename3(res []byte) error {
	var r rename3Reply
	n, err := r.DecodeWire(res, 0)
	return whole3(r.Status, n, err, res)
}

func checkCommit3(res []byte) error {
	var r commit3Reply
	n, err := r.DecodeWire(res, 0)
	return whole3(r.Status, n, err, res)
}

func checkReaddirplus3(res []byte) error {
	var r readdirplus3Reply
	n, err := r.DecodeWire(res, 0)
	return whole3(r.Status, n, err, res)
}

// checkRead3 is the check of a READ of count bytes: its count and its data
// both count bytes.
func checkRead3(count int) func([]byte) error {
	return func(res []byte) error {
		var r read3Reply
		n, err := r.DecodeWire(res, 0)
		if err := whole3(r.Status, n, err, res); err != nil {
			return err
		}
		if int(r.OK.Count) != count || len(r.OK.Data) != count {
			return fmt.Errorf("READ answered count %d and %d bytes of data, want %d", r.OK.Count, len(r.OK.Data), count)
		}
		return nil
	}
}

// checkWrite3 is the check of a WRITE of count bytes: its count is count.
func checkWrite3(count int) func([]byte) error {
	return func(res []byte) error {
		var r write3Reply
		n, err := r.DecodeWire(res, 0)
		if err := whole3(r.Status, n, err, res); err != nil {
			return err
		}
		if int(r.OK.Count) != count {
			return fmt.Errorf("WRITE answered count %d, want the %d bytes sent", r.OK.Count, count)
		}
		return nil
	}
}

// check4 fails unless res, a COMPOUND's results, is NFS4_OK and answers
// SEQUENCE then ops, in order, each NFS4_OK, with nothing past the last: a
// READ's data the count it asked, a WRITE's count the bytes it sent, and a
// GETATTR's attributes no other than a stat reads.
func check4(res []byte, ops []argop4) error {
	var head compound4Head
	at, err := head.DecodeWire(res, benchMinor)
	switch {
	case err != nil:
		return err
	case head.Status != statusOK:
		return fmt.Errorf("COMPOUND answered status %d, want NFS4_OK", head.Status)
	case int(head.Count) != len(ops)+1:
		return fmt.Errorf("COMPOUND answered %d results, want %d", head.Count, len(ops)+1)
	}
	var r resop4
	for i := range len(ops) + 1 {
		var asked *argop4
		want := uint32(opSequence)
		if i > 0 {
			asked = &ops[i-1]
			want = asked.Op
		}
		n, err := r.DecodeWire(res[at:], benchMinor)
		if err != nil {
			return fmt.Errorf("result %d: %w", i, err)
		}
		// Every nfs_resop4's arm opens with its nfsstat4, after the code.
		st := binary.BigEndian.Uint32(res[at+xdrWord:])
		at += n
		switch {
		case r.Op != want:
			return fmt.Errorf("result %d is operation %d's, want %d's", i, r.Op, want)
		case st != statusOK:
			return fmt.Errorf("operation %d answered status %d, want NFS4_OK", r.Op, st)
		case r.Op == opRead && len(r.Read.OK.Data) != int(asked.Read.Count):
			return fmt.Errorf("READ answered %d bytes of data, want %d", len(r.Read.OK.Data), asked.Read.Count)
		case r.Op == opWrite && int(r.Write.OK.Count) != len(asked.Write.Data):
			return fmt.Errorf("WRITE answered count %d, want the %d bytes sent", r.Write.OK.Count, len(asked.Write.Data))
		case r.Op == opGetattr && r.GetAttr.OK.Unserved:
			return fmt.Errorf("GETATTR answered attributes past those asked, %x", statAttrs)
		}
	}
	if at != len(res) {
		return fmt.Errorf("%d bytes past the last result", len(res)-at)
	}
	return nil
}

// percentile is the p-th percentile of sorted, by rank rounded down.
func percentile(sorted []time.Duration, p int) time.Duration {
	return sorted[(len(sorted)-1)*p/percent]
}

// BenchmarkAdapter times each adapterCases case through NFS's whole adapter
// over loopback against fullReads, in two modes. serial is one connection
// with one request outstanding: ns/op is the response time, and p50-ns and
// p99-ns its percentiles as the client saw them. parallel is b.RunParallel,
// each goroutine on a connection of its own, an NFSv4.1 one with its own
// session: ns/op is the inverse of the throughput, which -cpu scales.
//
// decision: a request is timed from its send to its reply's arrival, what a
// client sees, not to its end on the server, which TestPipelineAllocs' run
// waits on: the next request goes out once the reply is read, as a client's
// would, so the work the server does after sending, releasing the request's
// buffers and ending its goroutine, overlaps the next request rather than
// being charged to this one. Overturned if a figure must carry that tail, as
// the pipeline's allocation count must.
func BenchmarkAdapter(b *testing.B) {
	for _, c := range adapterCases() {
		b.Run(c.name, func(b *testing.B) {
			b.Run("serial", func(b *testing.B) { benchSerial(b, c) })
			b.Run("parallel", func(b *testing.B) { benchParallel(b, c) })
		})
	}
}

// benchSerial times c on one connection, one request outstanding, after one
// untimed request whose reply is checked as every timed one's is.
func benchSerial(b *testing.B, c adapterCase) {
	conns, _ := c.conns(b, 1)
	bc := conns[0]
	if err := c.do(bc); err != nil {
		b.Fatal(err)
	}
	lat := make([]time.Duration, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		start := time.Now()
		rec, err := bc.roundTrip()
		lat[i] = time.Since(start)
		if err == nil {
			err = c.checkReply(rec, bc.xid)
		}
		if err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	slices.Sort(lat)
	b.ReportMetric(float64(percentile(lat, 50)), "p50-ns")
	b.ReportMetric(float64(percentile(lat, 99)), "p99-ns")
}

// benchParallel times c over b.RunParallel's goroutines, each on its own of
// GOMAXPROCS connections, the goroutines RunParallel starts at parallelism
// 1, after one untimed request on each, its reply checked.
func benchParallel(b *testing.B, c adapterCase) {
	conns, _ := c.conns(b, runtime.GOMAXPROCS(0))
	for _, bc := range conns {
		if err := c.do(bc); err != nil {
			b.Fatal(err)
		}
	}
	var next atomic.Int32
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		bc := conns[next.Add(1)-1]
		for pb.Next() {
			if err := c.do(bc); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

// Every BenchmarkAdapter case is answered as the benchmark checks it, in
// both of its modes: once on one connection, and once on each of
// GOMAXPROCS connections at the same time, each NFSv4.1 one on its own
// session. A case the adapter stops answering OK, or whose READ or WRITE
// count goes wrong, fails here, rather than a benchmark run timing its error;
// so does a request answered from the duplicate-request cache, which a
// benchmark would time as the cache's reply rather than the operation.
func TestEachAdapterCaseAnswersOK(t *testing.T) {
	for _, c := range adapterCases() {
		t.Run(c.name, func(t *testing.T) {
			serial, reg := c.conns(t, 1)
			if err := c.do(serial[0]); err != nil {
				t.Errorf("serial: %v", err)
			}
			if n := replayHits(t, reg); n != 0 {
				t.Errorf("serial: %v requests answered from the replay cache, want none", n)
			}
			parallel, reg := c.conns(t, runtime.GOMAXPROCS(0))
			var wg sync.WaitGroup
			for _, bc := range parallel {
				wg.Go(func() {
					if err := c.do(bc); err != nil {
						t.Errorf("parallel: %v", err)
					}
				})
			}
			wg.Wait()
			if n := replayHits(t, reg); n != 0 {
				t.Errorf("parallel: %v of %d requests answered from the replay cache, want none: one connection's call taken for another's retransmission", n, len(parallel))
			}
		})
	}
}

// replayHits is the requests of either NFS version that reg's server
// answered from its replay cache.
func replayHits(t *testing.T, reg *metrics.Registry) float64 {
	t.Helper()
	return recorded(t, reg, "adapter_replay_hits_total", "nfs3") + recorded(t, reg, "adapter_replay_hits_total", "nfs4")
}
