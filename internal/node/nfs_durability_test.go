package node_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// The calls below are the scripted client's NFSv3 and NFSv4.1 requests,
// their arguments written and their results read with nfswire's XDR writer
// and reader, sharing no codec with the server they check. Every row on the
// composed node that writes, commits or reads a file through the wire builds
// its calls with them.

// XDR's widths (RFC 4506), named for the fields they serve.
const (
	xdrWord    = 4 // an unsigned int: a status, an enum, a bool, a count
	xdrHyperW  = 8 // an unsigned hyper: an offset, a size, a client ID
	writeVerfW = 8 // writeverf3 (RFC 1813 section 2.5) and verifier4 (RFC 8881 section 3.1)
)

// NFSv3's attribute layouts (RFC 1813 section 2.6): a wcc_attr, the size
// and the two times a pre_op_attr carries; where the size and the mtime lie
// in a fattr3; and a whole fattr3.
const (
	nfstime3W     = 8           // seconds and nanoseconds
	specdata3W    = 2 * xdrWord // rdev's two numbers
	wccAttrW      = xdrHyperW + 2*nfstime3W
	fattr3SizeAt  = 5 * xdrWord                                                       // past type, mode, nlink, uid and gid
	fattr3MtimeAt = fattr3SizeAt + 2*xdrHyperW + specdata3W + 2*xdrHyperW + nfstime3W // past size, used, rdev, fsid, fileid and atime
	fattr3W       = fattr3MtimeAt + 2*nfstime3W                                       // through mtime and ctime
)

// NFSv3's procedures these calls send (RFC 1813 section 3).
const (
	proc3Read   = 6
	proc3Write  = 7
	proc3Remove = 12
	proc3Commit = 21
)

// stableHow is stable_how (RFC 1813 section 3.3.7), whose values
// stable_how4 (RFC 8881 section 18.32.1) repeats.
type stableHow uint32

const (
	unstable stableHow = 0 // UNSTABLE
	dataSync stableHow = 1 // DATA_SYNC
	fileSync stableHow = 2 // FILE_SYNC
)

// The statuses these rows read: NFS3ERR_* and NFS4ERR_* share each value
// (RFC 1813 section 2.6, RFC 8881 section 15.1).
const (
	nfsOK      = 0
	nfsErrIO   = 5
	nfsNoSpc   = 28
	nfsDQuot   = 69
	nfsJukebox = 10008 // NFS3ERR_JUKEBOX, NFS4ERR_DELAY
)

// statusName names a status these rows read, for a failure message.
func statusName(st uint32) string {
	switch st {
	case nfsOK:
		return "OK"
	case nfsErrIO:
		return "ERR_IO"
	case nfsNoSpc:
		return "ERR_NOSPC"
	case nfsDQuot:
		return "ERR_DQUOT"
	case nfsJukebox:
		return "JUKEBOX/DELAY"
	}
	return fmt.Sprintf("status %d", st)
}

// writeVerf is a write verifier as the wire carries it.
type writeVerf [writeVerfW]byte

// dataClient is one scripted client's data calls on a file named by its
// handle, at one NFS version: the status of each reply, and what the call
// answers on success. A call that gets no reply returns the error; a test
// running one on another goroutine reads that error on its own.
type dataClient interface {
	// version names the client's protocol in a failure message.
	version() string
	// write writes p at off of fh as how asks, answering the reply's
	// verifier.
	write(ctx context.Context, fh []byte, off uint64, p []byte, how stableHow) (uint32, writeVerf, error)
	// commit commits the whole of fh, answering the reply's verifier.
	commit(ctx context.Context, fh []byte) (uint32, writeVerf, error)
	// read reads n bytes of fh from off.
	read(ctx context.Context, fh []byte, off uint64, n uint32) (uint32, []byte, error)
}

// v3Client is the scripted client's NFSv3 calls over one connection, under
// one credential. Handles are the node's own, as a share's file handles are
// opaque to a client: no MNT is needed to name one.
type v3Client struct {
	c    *nfsclient.Client
	cred nfsclient.Auth
}

func (*v3Client) version() string { return "NFSv3" }

// call sends proc with args and answers the reply's status, and a reader
// past it.
func (v *v3Client) call(ctx context.Context, proc uint32, args []byte) (uint32, *nfswire.Reader, error) {
	rep, err := v.c.Do(ctx, nfsclient.Call{Prog: progNFS, Vers: 3, Proc: proc, Cred: v.cred, Args: args})
	if err != nil {
		return 0, nil, err
	}
	if rep.Denied || rep.Stat != 0 {
		return 0, nil, fmt.Errorf("NFSv3 procedure %d: the call was not accepted: %+v", proc, rep)
	}
	r := nfswire.NewReader(rep.Body)
	st, err := r.Uint32()
	return st, r, err
}

// skipOptional reads past an optional field: its bool, then n bytes when set.
func skipOptional(r *nfswire.Reader, n int) error {
	set, err := r.Uint32()
	if err == nil && set != 0 {
		_, err = r.Fixed(n)
	}
	return err
}

// skipWCC reads past a wcc_data: a pre_op_attr, then a post_op_attr.
func skipWCC(r *nfswire.Reader) error {
	if err := skipOptional(r, wccAttrW); err != nil {
		return err
	}
	return skipOptional(r, fattr3W)
}

func (v *v3Client) write(ctx context.Context, fh []byte, off uint64, p []byte, how stableHow) (uint32, writeVerf, error) {
	// WRITE3args: file, offset, count, stable, data.
	var w nfswire.Writer
	w.Opaque(fh)
	w.Uint64(off)
	w.Uint32(uint32(len(p)))
	w.Uint32(uint32(how))
	w.Opaque(p)
	st, r, err := v.call(ctx, proc3Write, w.Bytes())
	if err != nil || st != nfsOK {
		return st, writeVerf{}, err
	}
	// WRITE3resok: file_wcc, count, committed, verf.
	if err := skipWCC(r); err != nil {
		return st, writeVerf{}, err
	}
	if _, err := r.Fixed(2 * xdrWord); err != nil {
		return st, writeVerf{}, err
	}
	return verfOf(st, r)
}

func (v *v3Client) commit(ctx context.Context, fh []byte) (uint32, writeVerf, error) {
	// COMMIT3args: file, offset, count; a count of 0 commits to the end.
	var w nfswire.Writer
	w.Opaque(fh)
	w.Uint64(0)
	w.Uint32(0)
	st, r, err := v.call(ctx, proc3Commit, w.Bytes())
	if err != nil || st != nfsOK {
		return st, writeVerf{}, err
	}
	if err := skipWCC(r); err != nil {
		return st, writeVerf{}, err
	}
	return verfOf(st, r)
}

func (v *v3Client) read(ctx context.Context, fh []byte, off uint64, n uint32) (uint32, []byte, error) {
	// READ3args: file, offset, count.
	var w nfswire.Writer
	w.Opaque(fh)
	w.Uint64(off)
	w.Uint32(n)
	st, r, err := v.call(ctx, proc3Read, w.Bytes())
	if err != nil || st != nfsOK {
		return st, nil, err
	}
	// READ3resok: file_attributes, count, eof, data.
	if err := skipOptional(r, fattr3W); err != nil {
		return st, nil, err
	}
	if _, err := r.Fixed(2 * xdrWord); err != nil {
		return st, nil, err
	}
	data, err := r.Opaque()
	return st, bytes.Clone(data), err
}

// sizeAndMtime is GETATTR of fh: its size and its mtime's seconds and
// nanoseconds, as fattr3 carries them.
func (v *v3Client) sizeAndMtime(ctx context.Context, fh []byte) (uint32, uint64, uint64, error) {
	var w nfswire.Writer
	w.Opaque(fh)
	st, r, err := v.call(ctx, procGetattr, w.Bytes())
	if err != nil || st != nfsOK {
		return st, 0, 0, err
	}
	attr, err := r.Fixed(fattr3W)
	if err != nil {
		return st, 0, 0, err
	}
	at := nfswire.NewReader(attr[fattr3SizeAt:])
	size, _ := at.Uint64()
	at = nfswire.NewReader(attr[fattr3MtimeAt:])
	mtime, err := at.Uint64()
	return st, size, mtime, err
}

// verfOf reads a verifier off r.
func verfOf(st uint32, r *nfswire.Reader) (uint32, writeVerf, error) {
	b, err := r.Fixed(writeVerfW)
	var v writeVerf
	copy(v[:], b)
	return st, v, err
}

// NFSv4's COMPOUND (RFC 8881 section 16.2) and the operations these calls
// send (RFC 8881 section 18).
const (
	nfsV4         = 4
	minor41       = 1
	procCompound  = 1
	op4Commit     = 5
	op4PutFH      = 22
	op4Read       = 25
	op4Write      = 38
	op4ExchangeID = 42
	op4CreateSess = 43
	op4Sequence   = 53
	op4ReclaimCmp = 58
)

// NFSv4.1's fixed widths (RFC 8881 section 3.2): a session ID, a stateid's
// other field; SEQUENCE4resok past its session ID, five words (section
// 18.46.2).
const (
	sessionIDW      = 16
	stateOtherW     = 12
	sequenceResRest = 5 * xdrWord
)

// CREATE_SESSION's channels (RFC 8881 section 18.36.1): a fore channel of 1
// MiB requests and replies and one slot, so slot 0 is the client's only
// one, and the least back channel a server takes.
const (
	foreMax       = 1<<20 + 4<<10 // a 1 MiB WRITE and its header
	foreMaxCached = 4 << 10
	foreMaxOps    = 8
	backMax       = 4 << 10
	backMaxOps    = 2
	oneSlot       = 1
	cbProgram     = 0x40000000 // the first of the transient range (RFC 5531 section 7.3)
	authNoneFlav  = 0
)

// v41Client is one NFSv4.1 client, its own client ID and session, over one
// connection, under one credential: slot 0 and the seqid it took last.
type v41Client struct {
	c    *nfsclient.Client
	cred nfsclient.Auth
	sid  []byte
	seq  uint32
}

func (*v41Client) version() string { return "NFSv4.1" }

// ops is one COMPOUND's operations: their count and bytes.
type ops struct {
	n uint32
	w nfswire.Writer
}

// op writes code and answers the writer its arguments go to.
func (o *ops) op(code uint32) *nfswire.Writer {
	o.n++
	o.w.Uint32(code)
	return &o.w
}

// compound sends o and answers the COMPOUND's status, and a reader at its
// first operation's result.
func (v *v41Client) compound(ctx context.Context, o *ops) (uint32, *nfswire.Reader, error) {
	rep, err := v.c.Do(ctx, nfsclient.Call{Prog: progNFS, Vers: nfsV4, Proc: procCompound, Cred: v.cred, Args: compoundArgs(o)})
	if err != nil {
		return 0, nil, err
	}
	if rep.Denied || rep.Stat != 0 {
		return 0, nil, fmt.Errorf("COMPOUND: the call was not accepted: %+v", rep)
	}
	return compoundReply(rep.Body)
}

// compoundArgs is COMPOUND4args holding o: an empty tag, minor version 1
// and o's operations.
func compoundArgs(o *ops) []byte {
	var w nfswire.Writer
	w.String("")
	w.Uint32(minor41)
	w.Uint32(o.n)
	return append(w.Bytes(), o.w.Bytes()...)
}

// compoundReply reads a COMPOUND4res's status, tag and result count off
// body, and answers the status and a reader at its first operation's result.
func compoundReply(body []byte) (uint32, *nfswire.Reader, error) {
	r := nfswire.NewReader(body)
	st, err := r.Uint32()
	if err == nil {
		_, err = r.Opaque() // the tag
	}
	if err == nil {
		_, err = r.Uint32() // the result count
	}
	return st, r, err
}

// result reads one nfs_resop4's code and status.
func result(r *nfswire.Reader, want uint32) (uint32, error) {
	code, err := r.Uint32()
	if err != nil {
		return 0, err
	}
	if code != want {
		return 0, fmt.Errorf("a result of operation %d, want %d", code, want)
	}
	return r.Uint32()
}

// owners numbers the clients newV41 sets up, so no two share an owner.
var owners atomic.Uint64

// newV41 dials addr and sets up an NFSv4.1 client under owner over the
// connection, as openV41 does. The connection is closed when the test ends.
func newV41(t testing.TB, addr netip.AddrPort, cred nfsclient.Auth, owner string) *v41Client {
	t.Helper()
	c, err := nfsclient.Dial(durWithin(t), addr)
	if err != nil {
		t.Fatalf("dial the node's NFS port: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return openV41(t, c, cred, owner)
}

// openV41 sets up an NFSv4.1 client under owner over c: EXCHANGE_ID,
// CREATE_SESSION with no back channel, and RECLAIM_COMPLETE (RFC 8881
// section 18.51.3).
func openV41(t testing.TB, c *nfsclient.Client, cred nfsclient.Auth, owner string) *v41Client {
	t.Helper()
	owner = fmt.Sprint(owner, "-", owners.Add(1)) // every client its own, never a second EXCHANGE_ID of one
	ctx := durWithin(t)
	v := &v41Client{c: c, cred: cred}

	// EXCHANGE_ID4args: the owner's verifier and name, no flags, SP4_NONE,
	// no implementation ID.
	var o ops
	w := o.op(op4ExchangeID)
	w.Fixed([]byte("durable!"))
	w.String(owner)
	w.Uint32(0)
	w.Uint32(0)
	w.Uint32(0)
	st, r, err := v.compound(ctx, &o)
	if err != nil || st != nfsOK {
		t.Fatalf("EXCHANGE_ID of %s: %s, %v; want OK", owner, statusName(st), err)
	}
	if _, err := result(r, op4ExchangeID); err != nil {
		t.Fatalf("EXCHANGE_ID of %s: %v", owner, err)
	}
	clientID, err := r.Uint64()
	if err != nil {
		t.Fatalf("EXCHANGE_ID of %s: the client ID: %v", owner, err)
	}
	csSeq, err := r.Uint32()
	if err != nil {
		t.Fatalf("EXCHANGE_ID of %s: the sequence ID: %v", owner, err)
	}

	// CREATE_SESSION4args: client ID, sequence, no flags, the two
	// channels, the callback program and one AUTH_NONE parameter.
	o = ops{}
	w = o.op(op4CreateSess)
	w.Uint64(clientID)
	w.Uint32(csSeq)
	w.Uint32(0)
	for _, ch := range [][5]uint32{
		{foreMax, foreMax, foreMaxCached, foreMaxOps, oneSlot},
		{backMax, backMax, 0, backMaxOps, oneSlot},
	} {
		w.Uint32(0) // ca_headerpadsize
		for _, x := range ch {
			w.Uint32(x)
		}
		w.Uint32(0) // ca_rdma_ird: none
	}
	w.Uint32(cbProgram)
	w.Uint32(1)
	w.Uint32(authNoneFlav)
	st, r, err = v.compound(ctx, &o)
	if err != nil || st != nfsOK {
		t.Fatalf("CREATE_SESSION of %s: %s, %v; want OK", owner, statusName(st), err)
	}
	if _, err := result(r, op4CreateSess); err != nil {
		t.Fatalf("CREATE_SESSION of %s: %v", owner, err)
	}
	sid, err := r.Fixed(sessionIDW)
	if err != nil {
		t.Fatalf("CREATE_SESSION of %s: the session ID: %v", owner, err)
	}
	v.sid = bytes.Clone(sid)

	// RECLAIM_COMPLETE4args: rca_one_fs false.
	o = v.sequenced()
	o.op(op4ReclaimCmp).Uint32(0)
	if st, _, err := v.send(ctx, &o, op4ReclaimCmp); err != nil || st != nfsOK {
		t.Fatalf("RECLAIM_COMPLETE of %s: %s, %v; want OK", owner, statusName(st), err)
	}
	return v
}

// sequenced starts a COMPOUND with SEQUENCE4args on slot 0 at the next
// seqid: highest slot 0, cachethis false.
func (v *v41Client) sequenced() ops {
	var o ops
	w := o.op(op4Sequence)
	w.Fixed(v.sid)
	w.Uint32(v.seq + 1)
	w.Uint32(0)
	w.Uint32(0)
	w.Uint32(0)
	return o
}

// send sends o, which sequenced started and whose last operation is last,
// past SEQUENCE's and every PUTFH's result: it answers last's status and a
// reader at its result's body, or the status that ended the COMPOUND before
// it. The slot's seqid moves on once SEQUENCE succeeds.
func (v *v41Client) send(ctx context.Context, o *ops, last uint32) (uint32, *nfswire.Reader, error) {
	st, r, err := v.compound(ctx, o)
	if err != nil {
		return 0, nil, err
	}
	return v.results(st, r, last)
}

// results reads, off r at the first result of a COMPOUND whose status is st,
// what send answers.
func (v *v41Client) results(st uint32, r *nfswire.Reader, last uint32) (uint32, *nfswire.Reader, error) {
	seqSt, err := result(r, op4Sequence)
	if err != nil {
		return 0, nil, err
	}
	if seqSt != nfsOK {
		return seqSt, nil, nil
	}
	v.seq++
	if _, err := r.Fixed(sessionIDW + sequenceResRest); err != nil {
		return 0, nil, err
	}
	for {
		code, err := r.Uint32()
		if err != nil {
			return st, nil, nil // the COMPOUND ended before last: its status is the one
		}
		opSt, err := r.Uint32()
		if err != nil {
			return 0, nil, err
		}
		if code == last || opSt != nfsOK {
			return opSt, r, nil
		}
	}
}

// onFile starts a sequenced COMPOUND that makes fh current.
func (v *v41Client) onFile(fh []byte) ops {
	o := v.sequenced()
	o.op(op4PutFH).Opaque(fh)
	return o
}

// anonymous writes the anonymous stateid, all zeros (RFC 8881 section
// 8.2.3): an I/O no open or lock names.
func anonymous(w *nfswire.Writer) {
	w.Uint32(0)
	w.Fixed(make([]byte, stateOtherW))
}

func (v *v41Client) write(ctx context.Context, fh []byte, off uint64, p []byte, how stableHow) (uint32, writeVerf, error) {
	// WRITE4args: stateid, offset, stable, data.
	o := v.onFile(fh)
	w := o.op(op4Write)
	anonymous(w)
	w.Uint64(off)
	w.Uint32(uint32(how))
	w.Opaque(p)
	st, r, err := v.send(ctx, &o, op4Write)
	if err != nil || st != nfsOK {
		return st, writeVerf{}, err
	}
	// WRITE4resok: count, committed, verifier.
	if _, err := r.Fixed(2 * xdrWord); err != nil {
		return st, writeVerf{}, err
	}
	return verfOf(st, r)
}

func (v *v41Client) commit(ctx context.Context, fh []byte) (uint32, writeVerf, error) {
	// COMMIT4args: offset, count; a count of 0 commits to the end.
	o := v.onFile(fh)
	w := o.op(op4Commit)
	w.Uint64(0)
	w.Uint32(0)
	st, r, err := v.send(ctx, &o, op4Commit)
	if err != nil || st != nfsOK {
		return st, writeVerf{}, err
	}
	return verfOf(st, r)
}

func (v *v41Client) read(ctx context.Context, fh []byte, off uint64, n uint32) (uint32, []byte, error) {
	// READ4args: stateid, offset, count.
	o := v.onFile(fh)
	w := o.op(op4Read)
	anonymous(w)
	w.Uint64(off)
	w.Uint32(n)
	st, r, err := v.send(ctx, &o, op4Read)
	if err != nil || st != nfsOK {
		return st, nil, err
	}
	// READ4resok: eof, data.
	if _, err := r.Uint32(); err != nil {
		return st, nil, err
	}
	data, err := r.Opaque()
	return st, bytes.Clone(data), err
}

// durWithin is the test's context bounded by a generous real-time backstop:
// a reply that never comes fails the call rather than the test binary.
func durWithin(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// The rows below run on a node built with nodetest.Faults.

// durNode is a started node built with nodetest.Faults, serving NFS on
// loopback and one share, /durable, whose root everyone may read and write,
// squashing nobody, so root's AUTH_SYS claim lays out and writes its files.
type durNode struct {
	h    *nodetest.Harness
	sh   entity.Share
	root vfs.Handle
}

// durRoot is root's AUTH_SYS claim, which the share does not squash.
var durRoot = nfsclient.AuthSys(0, 0)

// newDurNode builds the node with opts, its journal opened with extra after
// the harness's own, and starts it. adaptertest.CheckLeaks runs first, so its
// check follows the node's stop.
func newDurNode(t *testing.T, extra []journal.Option, opts ...nodetest.Option) *durNode {
	t.Helper()
	adaptertest.CheckLeaks(t, nil)
	h := nodetest.New(t, append(opts, nodetest.Faults(), nodetest.WithNew(func(cfg node.Config) (*node.Node, error) {
		cfg.Journal = append(cfg.Journal, extra...)
		return node.New(cfg)
	}))...)
	putSettings(t, h, adapterRows("adapters.nfs", true, 0))
	configure(t, h, storeA)
	sh := openShare(t, h, "durable")
	started(t, h)
	caughtUp(t, h)
	n := &durNode{h: h, sh: sh, root: entity.NewHandle(sh.ID, sh.Root)}
	// A new journal refuses a write retry-later while it makes its spare
	// segments; one write waits that out before any row's call.
	warm := n.file(t, "warm-up")
	if err := writeSpared(t, h, sh.ID, warm.File.ID, 0, []byte("x")); err != nil {
		t.Fatalf("the warm-up write: %v", err)
	}
	return n
}

// openShare creates the share name on storeA, whose root everyone may read
// and write, squashing nobody.
func openShare(t testing.TB, h *nodetest.Harness, name string) entity.Share {
	t.Helper()
	sh := createShare(t, h, name, storeA)
	cp := h.Store().ControlPlane()
	if _, err := cp.SetGrant(t.Context(), entity.ShareGrant{Share: sh.ID, Principal: entity.Everyone, Access: entity.AccessReadWrite}, 0); err != nil {
		t.Fatalf("grant everyone the share %s: %v", name, err)
	}
	pol, err := cp.ExportPolicy(t.Context(), sh.ID)
	if err != nil {
		t.Fatalf("read the share %s's export policy: %v", name, err)
	}
	pol.Squash = entity.SquashNone
	if _, err := cp.PutExportPolicy(t.Context(), pol, pol.Version); err != nil {
		t.Fatalf("write the share %s's export policy: %v", name, err)
	}
	return sh
}

// file creates the regular file name in the share's root as root, mode 0666.
func (n *durNode) file(t *testing.T, name string) vfs.CreateResult {
	t.Helper()
	r, err := n.h.Node().Service().Create(t.Context(), rootCall(), n.root, []byte(name), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o666)})
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	return r
}

// v3 is an NFSv3 client of the node as root, on a connection of its own.
func (n *durNode) v3(t *testing.T) *v3Client {
	t.Helper()
	c, err := nfsclient.Dial(durWithin(t), nfsAt(t, n.h))
	if err != nil {
		t.Fatalf("dial the node's NFS port: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return &v3Client{c: c, cred: durRoot}
}

// v41 is an NFSv4.1 client of the node as root, under owner, on a
// connection and session of its own.
func (n *durNode) v41(t *testing.T, owner string) *v41Client {
	t.Helper()
	return newV41(t, nfsAt(t, n.h), durRoot, owner)
}

// clients is how each row reaches the node: a new client of each version.
var clients = []struct {
	name string
	dial func(t *testing.T, n *durNode, owner string) dataClient
}{
	{"NFSv3", func(t *testing.T, n *durNode, _ string) dataClient { return n.v3(t) }},
	{"NFSv4.1", func(t *testing.T, n *durNode, owner string) dataClient { return n.v41(t, owner) }},
}

// crash simulates a power loss under the node, builds it again over what
// is left and starts it.
func (n *durNode) crash(t *testing.T) {
	t.Helper()
	n.h.Crash(t)
	if err := n.h.Node().Start(t.Context()); err != nil {
		t.Fatalf("Start after the crash: %v", err)
	}
	caughtUp(t, n.h)
}

// readBack reads n bytes of fh at 0 over NFSv3 and fails unless they are
// want; what names the step.
func (n *durNode) readBack(t *testing.T, fh []byte, want []byte, what string) {
	t.Helper()
	st, got, err := n.v3(t).read(durWithin(t), fh, 0, uint32(len(want)))
	if err != nil || st != nfsOK || !bytes.Equal(got, want) {
		t.Errorf("%s: READ = %s, %q, %v; want OK and %q", what, statusName(st), got, err, want)
	}
}

// mustWrite writes p at off of fh as how asks and fails unless the reply is
// OK; it answers the verifier.
func mustWrite(t *testing.T, c dataClient, fh []byte, off uint64, p []byte, how stableHow, what string) writeVerf {
	t.Helper()
	st, v, err := c.write(durWithin(t), fh, off, p, how)
	if err != nil || st != nfsOK {
		t.Fatalf("%s over %s: %s, %v; want OK", what, c.version(), statusName(st), err)
	}
	return v
}

// "§9.1 stability", its first step: a DATA_SYNC write answered OK outlives
// a crash beneath the node, with the size and mtime the reply's file showed.
// A reply sent before the write's sync, or a stable write answered as
// unstable, loses the bytes in the crash.
func TestADataSyncWriteSurvivesACrash(t *testing.T) {
	n := newDurNode(t, nil)
	data := []byte("data-sync bytes that outlive the crash")
	type written struct {
		fh          []byte
		size, mtime uint64
	}
	var files []written
	for _, cl := range clients {
		f := n.file(t, "data-sync-"+cl.name)
		mustWrite(t, cl.dial(t, n, "data-sync"), f.Handle, 0, data, dataSync, "the DATA_SYNC WRITE")
		st, size, mtime, err := n.v3(t).sizeAndMtime(durWithin(t), f.Handle)
		if err != nil || st != nfsOK {
			t.Fatalf("GETATTR before the crash: %s, %v", statusName(st), err)
		}
		files = append(files, written{f.Handle, size, mtime})
	}

	n.crash(t)

	for i, cl := range clients {
		f := files[i]
		n.readBack(t, f.fh, data, cl.name+"'s DATA_SYNC file after the crash")
		st, size, mtime, err := n.v3(t).sizeAndMtime(durWithin(t), f.fh)
		if err != nil || st != nfsOK || size != f.size || mtime != f.mtime {
			t.Errorf("%s's DATA_SYNC file after the crash: GETATTR %s, size %d, mtime %#x, %v; want OK, size %d, mtime %#x as before it",
				cl.name, statusName(st), size, mtime, err, f.size, f.mtime)
		}
	}
}

// errSync is the device's answer to the sync the rows fail.
var errSync = fmt.Errorf("the device failed the sync: %w", syscall.EIO)

// failWindow is the journal device's fault for the rows that fail a sync
// window, as the engine's fixture fails one: once armed, the segment the
// next write goes to fails its next sync, once, and serves its durable image
// to every read from then on, so the failed window's records do not verify
// when the journal reads them again and are lost rather than appended
// elsewhere. The failure ends the segment, so no later write lands on it.
type failWindow struct {
	seam   *kit.Seam
	mu     sync.Mutex
	armed  bool
	target string // the segment whose next sync fails
	fired  int
}

func (f *failWindow) At(op string, key []byte) (time.Duration, int, error) {
	name := string(key)
	if !strings.HasSuffix(name, ".seg") {
		return 0, 0, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case op == kit.OpWrite && f.armed:
		f.armed, f.target = false, name
		f.seam.StaleReads(name)
	case op == kit.OpSync && name == f.target:
		f.target = ""
		f.fired++
		return 0, 0, errSync
	}
	return 0, 0, nil
}

// arm makes the segment the next write goes to fail its next sync.
func (f *failWindow) arm() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.armed = true
}

// failedOnce fails t unless exactly one sync failed since the fault was set.
func (f *failWindow) failedOnce(t *testing.T, what string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fired != 1 {
		t.Fatalf("%s: %d syncs failed, want the one the row armed", what, f.fired)
	}
}

// failWindows sets a failWindow on the journal device's seam, unarmed.
func (n *durNode) failWindows(t *testing.T) *failWindow {
	t.Helper()
	f := &failWindow{seam: n.h.Seam()}
	n.h.Seam().SetFault(f)
	t.Cleanup(func() { n.h.Seam().SetFault(nil) })
	return f
}

// "§9.1 loss verifier": unstable writes whose sync window failed reach the
// next COMMIT as a verifier other than the writes', and the COMMIT itself
// succeeds; the client resends under it, and the data reads back. A loss
// reported as a COMMIT error, or a COMMIT answered under the writes'
// verifier, fails it.
func TestALostSyncWindowReachesCommitAsANewVerifier(t *testing.T) {
	n := newDurNode(t, nil)
	data := []byte("unstable bytes the failed window lost")
	for _, cl := range clients {
		t.Run(cl.name, func(t *testing.T) {
			c := cl.dial(t, n, "loss-verifier")
			fh := n.file(t, "loss-"+cl.name).Handle
			fail := n.failWindows(t)
			fail.arm()
			v := mustWrite(t, c, fh, 0, data, unstable, "the UNSTABLE WRITE")
			st, cv, err := c.commit(durWithin(t), fh)
			fail.failedOnce(t, "COMMIT over the failed window")
			if err != nil || st != nfsOK {
				t.Fatalf("COMMIT over the failed window: %s, %v; want OK with a new verifier", statusName(st), err)
			}
			if cv == v {
				t.Fatalf("COMMIT over the failed window answered the writes' verifier %x, want another", v)
			}
			// The client resends what it wrote under the old verifier.
			if got := mustWrite(t, c, fh, 0, data, unstable, "the resent WRITE"); got != cv {
				t.Errorf("the resent WRITE's verifier %x, want the COMMIT's %x", got, cv)
			}
			if st, again, err := c.commit(durWithin(t), fh); err != nil || st != nfsOK || again != cv {
				t.Errorf("COMMIT of the resent WRITE: %s, %x, %v; want OK and %x", statusName(st), again, err, cv)
			}
			n.readBack(t, fh, data, "the resent data")
		})
	}
}

// "§9.1 failed stable write (1 node)": a FILE_SYNC WRITE whose journal sync
// failed is answered retry-later, NFS3ERR_JUKEBOX or NFS4ERR_DELAY, never OK
// and never an I/O error; the resent WRITE succeeds and reads back.
func TestAFailedStableWriteIsRetryLater(t *testing.T) {
	n := newDurNode(t, nil)
	data := []byte("a stable write over a failed sync")
	for _, cl := range clients {
		t.Run(cl.name, func(t *testing.T) {
			c := cl.dial(t, n, "failed-stable")
			fh := n.file(t, "failed-stable-"+cl.name).Handle
			fail := n.failWindows(t)
			fail.arm()
			if st, _, err := c.write(durWithin(t), fh, 0, data, fileSync); err != nil || st != nfsJukebox {
				t.Fatalf("FILE_SYNC WRITE over a failed sync: %s, %v; want JUKEBOX/DELAY", statusName(st), err)
			}
			fail.failedOnce(t, "the FILE_SYNC WRITE over a failed sync")
			mustWrite(t, c, fh, 0, data, fileSync, "the resent FILE_SYNC WRITE")
			n.readBack(t, fh, data, "the resent stable write")
		})
	}
}

// heldCommits holds every store transaction the node starts, at the store,
// from the moment it is set on the node's KV until it is released: a
// metadata store that commits nothing while it lasts.
type heldCommits struct {
	reachedOnce, releaseOnce sync.Once
	reached, released        chan struct{}
}

func (h *heldCommits) At(op string, _ []byte) (time.Duration, int, error) {
	if op == kvtest.OpUpdate {
		h.reachedOnce.Do(func() { close(h.reached) })
		<-h.released
	}
	return 0, 0, nil
}

// release lets every held transaction, and every later one, through.
func (h *heldCommits) release() { h.releaseOnce.Do(func() { close(h.released) }) }

// holdCommits holds the node's store transactions until release, which the
// test's end calls before the node stops.
func (n *durNode) holdCommits(t *testing.T) *heldCommits {
	t.Helper()
	h := &heldCommits{reached: make(chan struct{}), released: make(chan struct{})}
	n.h.KV().SetFault(h)
	t.Cleanup(h.release)
	return h
}

// committed writes p at 0 of the file and commits its existence, so p is
// committed content that a later write overwrites.
func (n *durNode) committed(t *testing.T, f vfs.CreateResult, p []byte) {
	t.Helper()
	mustWrite(t, n.v3(t), f.Handle, 0, p, fileSync, "the first FILE_SYNC WRITE")
	if err := n.h.Node().Engine().CommitExistence(t.Context(), n.sh.ID, f.File.ID); err != nil {
		t.Fatalf("commit the file's existence: %v", err)
	}
}

// appendLen is each append's bytes.
const appendLen = 16

// "§9.1 stability": with the metadata store committing nothing, appends
// FILE_SYNC appends to a new file are each answered OK: a stability reply
// never waits for an append's existence commit, which recovery makes from
// the journal after a crash. An append waiting on a metadata transaction is
// answered retry-later at its deadline instead, or never.
func TestStableAppendsAreAnsweredWithTheStoreStalled(t *testing.T) {
	n := newDurNode(t, nil)
	type appended struct {
		fh   []byte
		last []byte
	}
	var files []appended
	cs := make([]dataClient, len(clients))
	for i, cl := range clients {
		cs[i] = cl.dial(t, n, "appends")
		files = append(files, appended{fh: n.file(t, "appends-"+cl.name).Handle})
	}
	held := n.holdCommits(t)
	// Each version's client appends on a goroutine of its own, the two at
	// once; each answers the first append that failed.
	failed := make([]error, len(cs))
	// One backstop for the whole append phase: a per-append context would leave
	// every call's cleanup and timer live until the test ends, growing the heap
	// the leak check sees by more than its slack.
	ctx := durWithin(t)
	var wg sync.WaitGroup
	for i, c := range cs {
		wg.Go(func() {
			f := &files[i]
			for k := range appends {
				p := pattern(fmt.Sprint(c.version(), k), appendLen)
				st, _, err := c.write(ctx, f.fh, uint64(k*appendLen), p, fileSync)
				if err != nil || st != nfsOK {
					failed[i] = fmt.Errorf("FILE_SYNC append %d over %s with the store stalled: %s, %v; want OK", k, c.version(), statusName(st), err)
					return
				}
				f.last = p
			}
		})
	}
	wg.Wait()
	for _, err := range failed {
		if err != nil {
			t.Error(err)
		}
	}
	if t.Failed() {
		return
	}
	held.release()
	for i, c := range cs {
		st, got, err := c.read(durWithin(t), files[i].fh, uint64((appends-1)*appendLen), appendLen)
		if err != nil || st != nfsOK || !bytes.Equal(got, files[i].last) {
			t.Errorf("READ of the last append over %s: %s, %x, %v; want OK and %x", c.version(), statusName(st), got, err, files[i].last)
		}
	}
}

// callReply is one call's answer, from the goroutine that made it.
type callReply struct {
	st   uint32
	verf writeVerf
	err  error
}

// "§9.1 stability": a FILE_SYNC overwrite of committed bytes with the store
// committing nothing gets no success: it waits for its existence commit and
// is answered retry-later, NFS3ERR_JUKEBOX or NFS4ERR_DELAY, at its
// deadline; once the store commits, the resent overwrite succeeds and reads
// back. An unstable overwrite is answered at once, and the COMMIT after it
// waits the same way. An overwrite answered stable before its existence
// commit, which recovery could not tell from the content under it, fails it.
//
// The call's deadline is the adapter's attempt deadline, 30 s on the
// runtime's clock, which the node's test clock does not move: the wait for
// each answer is that deadline itself, so the four calls wait out one
// together.
//
// ponytail: the test waits out the adapter's real 30 s deadline, since the
// adapter takes no clock from the node. Advance an injected clock instead
// once the adapter's pipeline takes the node's.
func TestAStableOverwriteWaitsForItsExistenceCommit(t *testing.T) {
	n := newDurNode(t, nil)
	old, overwrite := []byte("committed bytes, overwritten"), []byte("new bytes over committed ones")
	type held struct {
		what   string
		commit bool // a COMMIT after an UNSTABLE overwrite, else a FILE_SYNC overwrite
		c      dataClient
		fh     []byte
		verf   writeVerf // the unstable overwrite's, for a COMMIT
		call   func(ctx context.Context) (uint32, writeVerf, error)
		done   chan callReply
	}
	var calls []*held
	for _, cl := range clients {
		for _, stable := range []bool{true, false} {
			f := n.file(t, fmt.Sprintf("overwrite-%s-%t", cl.name, stable))
			n.committed(t, f, old)
			h := &held{commit: !stable, c: cl.dial(t, n, fmt.Sprint("overwrite-", stable)), fh: f.Handle, done: make(chan callReply, 1)}
			if stable {
				h.what = cl.name + "'s FILE_SYNC overwrite"
				h.call = func(ctx context.Context) (uint32, writeVerf, error) {
					return h.c.write(ctx, h.fh, 0, overwrite, fileSync)
				}
			} else {
				h.what = cl.name + "'s COMMIT of an UNSTABLE overwrite"
				h.call = func(ctx context.Context) (uint32, writeVerf, error) { return h.c.commit(ctx, h.fh) }
			}
			calls = append(calls, h)
		}
	}
	store := n.holdCommits(t)
	answered := make(chan *held, len(calls)) // each call once it has its answer
	for _, h := range calls {
		if h.commit {
			h.verf = mustWrite(t, h.c, h.fh, 0, overwrite, unstable, "the UNSTABLE overwrite with the store held")
		}
		go func() {
			st, v, err := h.call(durWithin(t))
			h.done <- callReply{st, v, err}
			answered <- h
		}()
	}
	early := func(h *held) {
		r := <-h.done
		t.Fatalf("%s answered %s, %v while the store commits nothing, want no answer before its deadline", h.what, statusName(r.st), r.err)
	}
	select {
	case <-store.reached:
	case h := <-answered:
		early(h)
	case <-time.After(time.Minute): // a backstop: the store is asked to commit once a call waits on it
		t.Fatal("no call asked the store to commit within a minute")
	}
	select {
	case h := <-answered:
		early(h)
	default:
	}
	for _, h := range calls {
		if r := <-h.done; r.err != nil || r.st != nfsJukebox {
			t.Errorf("%s at its deadline with the store committing nothing: %s, %v; want JUKEBOX/DELAY", h.what, statusName(r.st), r.err)
		}
	}
	store.release()
	for _, h := range calls {
		st, v, err := h.call(durWithin(t))
		if err != nil || st != nfsOK || h.commit && v != h.verf {
			t.Errorf("%s again once the store commits: %s, %x, %v; want OK", h.what, statusName(st), v, err)
		}
		n.readBack(t, h.fh, overwrite, h.what+" once the store commits")
	}
}

// "§9.1 stability": a FILE_SYNC overwrite of committed bytes answered OK
// outlives a crash: the reply followed the sync mark that covers it, so the
// node built again reads the new bytes. A reply sent before that mark is
// recorded leaves recovery the content under the overwrite.
func TestAStableOverwriteSurvivesACrash(t *testing.T) {
	n := newDurNode(t, nil)
	old, overwrite := []byte("committed bytes, overwritten"), []byte("new bytes over committed ones")
	var fhs [][]byte
	for _, cl := range clients {
		f := n.file(t, "overwrite-crash-"+cl.name)
		n.committed(t, f, old)
		mustWrite(t, cl.dial(t, n, "overwrite-crash"), f.Handle, 0, overwrite, fileSync, "the FILE_SYNC overwrite")
		fhs = append(fhs, f.Handle)
	}

	n.crash(t)

	for i, cl := range clients {
		n.readBack(t, fhs[i], overwrite, cl.name+"'s FILE_SYNC overwrite after the crash")
	}
}

// "§11.5 full journal", its quota steps: a WRITE past a user quota is
// NFS3ERR_DQUOT or NFS4ERR_DQUOT at once, and past a project quota or a
// share-wide one NFS3ERR_NOSPC or NFS4ERR_NOSPC at once; a quota is never
// answered retry-later, and the node's clock never moves. Each quota is set
// in its turn, the share-wide one last, and charges a file of its own: the
// user's a file its user owns, the project's a file in the project's tree.
func TestAQuotaIsAnsweredAtOnce(t *testing.T) {
	n := newDurNode(t, nil)
	ctx := t.Context()
	fs := n.h.Node().Service()
	cp := n.h.Store().ControlPlane()
	owner := entity.User{Principal: entity.NewUser(), Name: "quota-owner"}
	if _, err := cp.PutUser(ctx, owner, 0, entity.Alloc{}); err != nil {
		t.Fatalf("create the user: %v", err)
	}
	owned := n.file(t, "owned")
	if _, err := n.h.Store().Files().SetAttrs(ctx, anAdmin, owned.Handle, entity.Attrs{}.WithOwner(owner.Principal), nil, nil); err != nil {
		t.Fatalf("give the file its owner: %v", err)
	}
	tree, err := fs.Create(ctx, rootCall(), n.root, []byte("tree"), vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: entity.Attrs{}.WithMode(0o777)})
	if err != nil {
		t.Fatalf("create the project's tree: %v", err)
	}
	project, err := n.h.Store().Files().SetProject(ctx, anAdmin, tree.Handle)
	if err != nil {
		t.Fatalf("make the tree a project: %v", err)
	}
	inTree, err := fs.Create(ctx, rootCall(), tree.Handle, []byte("in-tree"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o666)})
	if err != nil {
		t.Fatalf("create the file in the tree: %v", err)
	}
	const limit = 4 // bytes: what each quota allows, below every write here
	for _, q := range []struct {
		scope string
		quota entity.Quota
		fh    []byte
		want  uint32
	}{
		{"a user quota", entity.Quota{Principal: owner.Principal}, owned.Handle, nfsDQuot},
		{"a project quota", entity.Quota{Project: project}, inTree.Handle, nfsNoSpc},
		{"a share-wide quota", entity.Quota{}, n.file(t, "shared").Handle, nfsNoSpc},
	} {
		q.quota.Hard = entity.Limit{Bytes: limit}
		if _, err := cp.SetQuota(ctx, n.sh.ID, q.quota, 0); err != nil {
			t.Fatalf("set %s: %v", q.scope, err)
		}
		for _, cl := range clients {
			c := cl.dial(t, n, "quota")
			st, _, err := c.write(durWithin(t), q.fh, 0, []byte("past the quota"), unstable)
			if err != nil || st != q.want {
				t.Errorf("WRITE over %s past %s: %s, %v; want %s at once", cl.name, q.scope, statusName(st), err, statusName(q.want))
			}
		}
	}
}

// pastEveryDeadline is how far past the host's time the node's clock is set
// for the full journal's refusals: the adapter's attempt deadline is 30 s on
// the host's time, so every call the row makes within the hour has passed
// its deadline on the clock the engine judges it by.
const pastEveryDeadline = time.Hour

// fullChunk is each WRITE's bytes into the full journal: the fill's own
// chunk, which the journal's maximum refused.
const fullChunk = 256 << 10

// roomChunks is the room file's chunks, a segment of the fill's journal
// (fillSettings): what its removal frees, room for every client's chunk.
const roomChunks = (1 << 20) / fullChunk

// "§11.5 full journal", the steps a node without a remote tier runs: with
// the journal filled to its maximum by live data, nothing the share's sync
// and repack can free, a WRITE is NOSPC at once; with the node's clock past the call's
// deadline, a WRITE is answered retry-later, NFS3ERR_JUKEBOX or
// NFS4ERR_DELAY, never NOSPC, and so is the WRITE resent; once a file is
// removed, room returns and the resent WRITE succeeds and reads back. A
// refusal turned into no space because its deadline passed fails it.
//
// The node's clock starts at the host's time and is jumped past every
// deadline for the refusals, then back for the resent WRITEs, each a new
// attempt whose deadline lies ahead, as a client's next one does: a call past
// its deadline is answered retry-later before the engine looks for room. A
// jump moves the time a deadline is judged by and fires none of the node's
// timers, so no lease or age of the node's ends an hour early.
func TestAFullJournalIsRetryLaterPastTheDeadline(t *testing.T) {
	n := newDurNode(t, []journal.Option{journal.WithSettings(fillSettings(fillMax + roomChunks*fullChunk))}, nodetest.StartAt(time.Now()))
	// The journal is the fill's with a segment more, which the room file
	// takes: its bytes are what its removal frees. The fill file then takes
	// the journal to its maximum, which refuses the chunk at accepted.
	room := n.file(t, "room")
	for k := range roomChunks {
		if err := jwrite(t, n.h, n.sh.ID, room.File.ID, int64(k*fullChunk), pattern(fmt.Sprint("room", k), fullChunk)); err != nil {
			t.Fatalf("write the room file's chunk %d: %v", k, err)
		}
	}
	fill := n.file(t, "fill")
	accepted, err := fillToTheMaximum(t, n.h, n.sh.ID, fill.File.ID)
	if !errors.Is(err, vfserr.ErrNoSpace) || !strings.Contains(err.Error(), "the journal limit") {
		t.Fatalf("the fill's refusal = %v after %d bytes, want no space naming the journal's limit", err, accepted)
	}
	// Before any deadline, with every held byte live data, nothing the
	// share's sync and repack can free: a WRITE is NOSPC at once, never
	// retry-later (RFC 8 section 10.2's second row).
	for _, cl := range clients {
		c := cl.dial(t, n, "full-journal-live")
		if st, _, err := c.write(durWithin(t), fill.Handle, uint64(accepted), pattern("live-"+cl.name, fullChunk), unstable); err != nil || st != nfsNoSpc {
			t.Errorf("WRITE over %s into the journal full of live data: %s, %v; want NOSPC", cl.name, statusName(st), err)
		}
	}
	clock := n.h.Clock()
	past := time.Since(clock.Now()) + pastEveryDeadline
	clock.Jump(past)

	// Each client writes the chunk past the fill's end, the next client the
	// one after it, each refused as the fill's was, then resent.
	type full struct {
		c   dataClient
		off uint64
		p   []byte
	}
	var writes []full
	for i, cl := range clients {
		w := full{c: cl.dial(t, n, "full-journal"), off: uint64(accepted) + uint64(i*fullChunk), p: pattern("full-"+cl.name, fullChunk)}
		for _, try := range []string{"WRITE", "the resent WRITE"} {
			if st, _, err := w.c.write(durWithin(t), fill.Handle, w.off, w.p, unstable); err != nil || st != nfsJukebox {
				t.Errorf("%s over %s into the full journal past its deadline: %s, %v; want JUKEBOX/DELAY", try, cl.name, statusName(st), err)
			}
		}
		writes = append(writes, w)
	}
	if t.Failed() {
		return
	}

	if _, err := n.h.Node().Service().Unlink(t.Context(), rootCall(), vfs.Target{H: n.root}, []byte("room")); err != nil {
		t.Fatalf("remove the room file: %v", err)
	}
	clock.Jump(-past)
	for _, w := range writes {
		deadline := time.Now().Add(60 * time.Second)
		for {
			st, _, err := w.c.write(durWithin(t), fill.Handle, w.off, w.p, fileSync)
			if err == nil && st == nfsOK {
				break
			}
			if err != nil || st != nfsJukebox {
				t.Fatalf("the WRITE over %s resent once the room file is removed: %s, %v; want OK, or JUKEBOX/DELAY until room returns", w.c.version(), statusName(st), err)
			}
			if time.Now().After(deadline) {
				t.Fatalf("the WRITE over %s was answered JUKEBOX/DELAY for 60s after the room file was removed, want room to return", w.c.version())
			}
			time.Sleep(time.Millisecond) // a pause between polls of the real condition
		}
		if st, got, err := n.v3(t).read(durWithin(t), fill.Handle, w.off, fullChunk); err != nil || st != nfsOK || !bytes.Equal(got, w.p) {
			t.Errorf("READ of %s's WRITE once room returned: %s, %d bytes, %v; want OK and the %d bytes written", w.c.version(), statusName(st), len(got), err, len(w.p))
		}
	}
}

// shareJournalLimit is the limited share's journal_limit: sixteen of the
// fill's chunks.
const shareJournalLimit = 16 * fullChunk

// "§11.5 full journal", one share's journal limit reached: two shares on one
// journal, the limited one's journal_limit set through its settings row and
// applied by reconcile. With the limited share filled to its limit by live
// data, nothing its sync and repack can free, a WRITE to it is NOSPC at once
// (RFC 8 section 10.2's second row), while a WRITE to the other share is OK:
// the journal itself has room. Once the limited share's file is removed, its
// sync and repack free room and its WRITE succeeds, answered retry-later at
// most until room returns. Catches a share's limit that never reaches its
// binding, and a share's limit that refuses the other shares too.
func TestAShareAtItsJournalLimitIsRefusedWhileAnotherWrites(t *testing.T) {
	// The journal is the fill's with room for the limited share's limit
	// twice over, so only the share's limit refuses its writes.
	n := newDurNode(t, []journal.Option{journal.WithSettings(fillSettings(fillMax + 2*shareJournalLimit))})
	other := &durNode{h: n.h, sh: openShare(t, n.h, "other")}
	other.root = entity.NewHandle(other.sh.ID, other.sh.Root)
	putRowGen(t, n.h, entity.SettingScope{Kind: entity.ScopeShare, ID: n.sh.ID}, "journal_limit", []byte(fmt.Sprint(shareJournalLimit)))
	caughtUp(t, n.h)
	if got, ok := shareLimitOf(n.h, n.sh.ID); !ok || got != shareJournalLimit {
		t.Fatalf("share %s's journal limit once its row is applied: %d (bound %v), want %d", n.sh.Name, got, ok, shareJournalLimit)
	}

	fill := n.file(t, "fill")
	again := n.file(t, "again")
	accepted, err := fillToTheMaximum(t, n.h, n.sh.ID, fill.File.ID)
	if !errors.Is(err, vfserr.ErrNoSpace) || !strings.Contains(err.Error(), "the share limit") {
		t.Fatalf("share %s's fill refusal = %v after %d bytes, want no space naming the share's limit", n.sh.Name, err, accepted)
	}
	for _, cl := range clients {
		c := cl.dial(t, n, "share-limit")
		if st, _, err := c.write(durWithin(t), fill.Handle, uint64(accepted), pattern("limited-"+cl.name, fullChunk), unstable); err != nil || st != nfsNoSpc {
			t.Errorf("WRITE over %s to share %s at its journal limit, full of live data: %s, %v; want NOSPC", cl.name, n.sh.Name, statusName(st), err)
		}
	}
	for _, cl := range clients {
		f := other.file(t, "beside-"+cl.name)
		p := pattern("other-"+cl.name, fullChunk)
		if st, _, err := cl.dial(t, other, "share-limit-other").write(durWithin(t), f.Handle, 0, p, unstable); err != nil || st != nfsOK {
			t.Errorf("WRITE over %s to share %s beside share %s at its journal limit: %s, %v; want OK", cl.name, other.sh.Name, n.sh.Name, statusName(st), err)
		}
	}
	if t.Failed() {
		return
	}

	if _, err := n.h.Node().Service().Unlink(t.Context(), rootCall(), vfs.Target{H: n.root}, []byte("fill")); err != nil {
		t.Fatalf("remove share %s's fill file: %v", n.sh.Name, err)
	}
	c := n.v3(t)
	p := pattern("again", fullChunk)
	deadline := time.Now().Add(60 * time.Second)
	for {
		st, _, err := c.write(durWithin(t), again.Handle, 0, p, fileSync)
		if err == nil && st == nfsOK {
			break
		}
		if err != nil || st != nfsJukebox {
			t.Fatalf("WRITE to share %s once its fill file is removed: %s, %v; want OK, or JUKEBOX until room returns", n.sh.Name, statusName(st), err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("WRITE to share %s was answered JUKEBOX for 60s after its fill file was removed, want room to return", n.sh.Name)
		}
		time.Sleep(time.Millisecond) // a pause between polls of the real condition
	}
}

// errReleaseRefused is the store's answer to the release in the row below.
var errReleaseRefused = errors.New("the store refused the release")

// refusedRelease is the node's KV fault that holds op on key, once armed,
// until let is closed, then fails it; it arms on a Set of arm, or at once
// when arm is nil, and reached closes at the first such op. Keys are as the
// fault is handed them, keys.Describe's.
type refusedRelease struct {
	op       string
	key, arm []byte
	armed    atomic.Bool
	once     sync.Once
	reached  chan struct{}
	let      chan struct{}
}

func (f *refusedRelease) At(op string, key []byte) (time.Duration, int, error) {
	if op == kvtest.OpSet && bytes.Equal(key, f.arm) {
		f.armed.Store(true)
	}
	if op == f.op && bytes.Equal(key, f.key) && (f.arm == nil || f.armed.Load()) {
		f.once.Do(func() { close(f.reached) })
		<-f.let
		return 0, 0, errReleaseRefused
	}
	return 0, 0, nil
}

// remove3 removes name from the directory dir over NFSv3, answering the
// status.
func (v *v3Client) remove3(ctx context.Context, dir []byte, name string) (uint32, error) {
	// REMOVE3args: a diropargs3, the directory and the name.
	var w nfswire.Writer
	w.Opaque(dir)
	w.String(name)
	st, _, err := v.call(ctx, proc3Remove, w.Bytes())
	return st, err
}

// RFC 17 §5.3, a release after a remove: a REMOVE is answered OK while the
// release of the file it orphaned is held, and, that release then refused
// and a crash beneath the node, the file is still freed at the next start: the File record is gone and the
// share's usage is what it was before the file was made. Refused before
// the engine's Delete, the file's read once the unlink committed its
// pending release, the release is run by the recovery at grace's end;
// refused at its phase 1, the deletion of the File record, the journal's
// durable Delete is replayed at the start. A release lost with the crash
// and recovered by neither leaves the file and its bytes charged for good,
// and a REMOVE that waits on its release is never answered.
func TestARemoveAnsweredBeforeItsReleaseFreesTheFileAfterACrash(t *testing.T) {
	for _, row := range []struct {
		name    string
		op      string
		armedBy byte // the key, past the File record's, whose Set arms the fault, 0 for none
	}{
		{"refused before the engine's Delete", kvtest.OpGet, keys.FRel},
		{"refused at phase 1", kvtest.OpDelete, 0},
	} {
		t.Run(row.name, func(t *testing.T) {
			n := newDurNode(t, nil)
			ctx := durWithin(t)
			usage := func() entity.Usage {
				t.Helper()
				u, err := n.h.Store().Capacity().Usage(ctx, n.sh.ID)
				if err != nil {
					t.Fatalf("read the share's usage: %v", err)
				}
				return u
			}
			base := usage()
			f := n.file(t, "doomed")
			n.committed(t, f, pattern("doomed", 64<<10))
			if u := usage(); u.Files != base.Files+1 || u.Bytes <= base.Bytes {
				t.Fatalf("usage with the file written = %+v, want one more file and more bytes than %+v", u, base)
			}
			record := keys.ID(keys.ID([]byte{keys.KindF}, n.sh.ID[:]), f.File.ID[:])
			fault := &refusedRelease{op: row.op, key: []byte(keys.Describe(record)), reached: make(chan struct{}), let: make(chan struct{})}
			let := sync.OnceFunc(func() { close(fault.let) })
			t.Cleanup(let)
			if row.armedBy != 0 {
				fault.arm = []byte(keys.Describe(append(record, row.armedBy)))
			}
			n.h.KV().SetFault(fault)

			if st, err := n.v3(t).remove3(ctx, n.root, "doomed"); err != nil || st != nfsOK {
				t.Fatalf("REMOVE of the file: %s, %v; want OK", statusName(st), err)
			}
			select {
			case <-fault.reached:
			case <-ctx.Done():
				t.Fatalf("the file's release never reached the refusal: %v", ctx.Err())
			}
			let()

			n.crash(t)

			h := entity.NewHandle(n.sh.ID, f.File.ID)
			var err error
			for range graceSteps {
				_, err = n.h.Store().Files().Get(ctx, entity.Identity{Privileged: true, Access: entity.AccessAdmin}, h)
				if errors.Is(err, entity.ErrStale) && usage() == base {
					return
				}
				n.h.Clock().Advance(graceStep)
				caughtUp(t, n.h)
			}
			t.Errorf("%v after the restart: the removed file's record read %v, usage %+v; want it stale and usage %+v as before the file",
				graceSteps*graceStep, err, usage(), base)
		})
	}
}
