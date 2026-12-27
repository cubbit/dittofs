package v4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The numbers below are the ones no other test of the package names, written
// from RFC 8881 sections 15.1 and 5 and RFC 21 section 3.1, not read back from
// the code: NFS4ERR_RETRY_UNCACHED_REP, the layout attributes and mdsthreshold,
// and the two sizes the cached reply is tested against.
const (
	s4RetryUncache = 10068
	s4ReqTooBig    = 10065
	s4OpNotInSess  = 10071
	s4NotOnlyOp    = 10081

	s4FirstLayout  = 62 // fs_layout_types, the first of the layout attributes
	s4LastLayout   = 66 // layout_alignment
	s4MDSThreshold = 68 // pNFS-only too, and not served (RFC 21 appendix B)
	s4OneMiB       = 1 << 20
	s4StateidLen   = 16 // stateid4: a seqid and twelve bytes of other
	s4SeqidLen     = 4  // seqid4
	s4CachedCap    = 8192
)

// s4Result is one member's result: its operation, its status and, for a
// result that succeeded, the generated struct its bytes decoded into.
type s4Result struct {
	op, status uint32
	ok         any
}

// s4Reply is a COMPOUND's reply: its head, its results and the bytes it came
// in.
type s4Reply struct {
	head    compoundHead
	results []s4Result
	raw     []byte
}

// s4Ok answers the result i of r as the generated struct T, failing t when it
// decoded into another or did not succeed.
func s4Ok[T any](t *testing.T, r s4Reply, i int) *T {
	t.Helper()

	v, ok := r.results[i].ok.(*T)
	if !ok {
		t.Fatalf("result %d holds %T, want %T", i, r.results[i].ok, v)
	}

	return v
}

// s4OkResult is the generated struct the successful result of op decodes
// into: void for PUTROOTFH and LOOKUP, whose rows have no result bytes. It is
// nil for an operation these tests send and expect no success from.
func s4OkResult(op uint32) interface {
	DecodeWire(b []byte, v uint32) (int, error)
} {
	switch op {
	case opSequence:
		return new(sequenceResOk)
	case opExchangeID:
		return new(exchangeIDResOk)
	case opCreateSession:
		return new(createSessionResOk)
	case codeGetAttr:
		return new(getattrResOk)
	case codeRemove:
		return new(removeResOk)
	case codePutRootFH, codeLookup:
		return new(void)
	}

	return nil
}

// s4Parse reads a reply with the generated decoders: the head, then each
// member's head and, when it succeeded, its result. A result that succeeded
// for an operation with no decoder here stops the walk, since its length is
// unknown: a test that reaches one has already failed on its status.
func s4Parse(t *testing.T, b []byte) s4Reply {
	t.Helper()

	r := s4Reply{raw: b}

	off, err := r.head.DecodeWire(b, 1)
	if err != nil {
		t.Fatalf("the reply head: %v", err)
	}

	for range r.head.Count {
		var h resultHead

		n, err := h.DecodeWire(b[off:], 1)
		if err != nil {
			t.Fatalf("a result head: %v", err)
		}

		off += n
		res := s4Result{op: h.Op, status: h.Status}

		if h.Status == statusOK {
			dec := s4OkResult(h.Op)
			if dec == nil {
				r.results = append(r.results, res)

				return r
			}

			n, err := dec.DecodeWire(b[off:], 1)
			if err != nil {
				t.Fatalf("the result of operation %d: %v", h.Op, err)
			}

			off += n
			res.ok = dec
		}

		r.results = append(r.results, res)
	}

	if off != len(b) {
		t.Fatalf("the reply has %d bytes past its results: %x", len(b)-off, b[off:])
	}

	return r
}

// wantStatuses fails t unless the reply is the compound status and the result
// statuses given.
func (r s4Reply) wantStatuses(t *testing.T, status uint32, results ...uint32) {
	t.Helper()

	var got []uint32
	for _, res := range r.results {
		got = append(got, res.status)
	}

	if r.head.Status != status || fmt.Sprint(got) != fmt.Sprint(results) {
		t.Fatalf("the reply is status %d, results %v; want status %d, results %v",
			r.head.Status, got, status, results)
	}
}

// s4Send sends one COMPOUND of the minor version given, holding ops, and
// answers its reply.
func s4Send(t *testing.T, n *budgetServer, minor uint32, ops ...[]byte) s4Reply {
	t.Helper()

	return s4Parse(t, n.send(t, minor, "", ops...))
}

// s4SeqSlot is SEQUENCE4args for the slot given, the highest slot the same,
// cachethis false: seqOp only names slot 0.
func s4SeqSlot(id [16]byte, seq, slot uint32) []byte {
	return append(append(words(opSequence), id[:]...), words(seq, slot, slot, 0)...)
}

// s4PutRoot, s4LookupOp and s4RemoveOp are the three operations that walk to
// the share and change it, with their arguments (RFC 8881 sections 18.21, 18.13
// and 18.25).
func s4PutRoot() []byte {
	return words(codePutRootFH)
}

func s4LookupOp(name string) []byte {
	return append(words(codeLookup), opaque([]byte(name))...)
}

func s4RemoveOp(name string) []byte {
	return append(words(codeRemove), opaque([]byte(name))...)
}

// s4Share is a node whose share "data", the in-memory service's own, admits
// AUTH_SYS and whose root any caller may change.
type s4Share struct {
	*budgetServer
	mem  *memory.Service
	root vfs.Handle
}

func s4Node(t *testing.T) *s4Share {
	t.Helper()

	n := budgetNode(t)
	mem := n.mem
	share, root := mem.Store.Share.ID, mem.Store.Root
	mem.Admit(t, share, memory.Policy{Flavors: []string{"sys"}})

	// A root anyone may change, so the AUTH_SYS caller may remove from it.
	if _, err := mem.SetAttr(t.Context(), mem.Admin(), vfs.Target{H: root},
		vfs.AttrChange{Attrs: vfs.Attrs{}.WithMode(0o777)}); err != nil {
		t.Fatalf("SetAttr: %v", err)
	}

	return &s4Share{budgetServer: n, mem: mem, root: root}
}

// create makes the regular file name in the share's root, where it may be
// made again after a removal.
func (s *s4Share) create(t *testing.T, name string) {
	t.Helper()

	if _, err := s.mem.Create(t.Context(), s.mem.Admin(), s.root, []byte(name),
		vfs.CreateArgs{Kind: vfs.CreateRegular}); err != nil {
		t.Fatalf("Create %q: %v", name, err)
	}
}

// s4Session is a client's session as the wire gave it.
type s4Session struct {
	id     [16]byte
	flags  uint32 // eir_flags
	cached uint32 // the granted ca_maxresponsesize_cached of the fore channel
	slots  uint32 // the granted ca_maxrequests of the fore channel
	last   uint32 // the sequence ID of slot 0 most recently handed out by seq
}

// seq answers the next sequence ID of slot 0, so a subtest run alone takes the
// ID its place in the session gives it and not the one its index in a table
// does.
func (s *s4Session) seq() uint32 {
	s.last++

	return s.last
}

// s4Open makes a client and a session of the fore channel given, over minor
// version 1.
func s4Open(t *testing.T, n *budgetServer, fore []byte) *s4Session {
	t.Helper()

	got := s4Send(t, n, 1, append(words(opExchangeID), args("c1", verifier2, 0, spNone())...))
	got.wantStatuses(t, statusOK, statusOK)

	eid := s4Ok[exchangeIDResOk](t, got, 0)
	a := ask{
		client: eid.ClientID,
		seq:    eid.SequenceID,
		fore:   fore,
		back:   chanArgs(4096, 4096, 0, 2, 1),
		sec:    [][]byte{secNone()},
	}
	s := &s4Session{flags: eid.Flags}

	got = s4Send(t, n, 1, append(words(opCreateSession), a.bytes()...))
	got.wantStatuses(t, statusOK, statusOK)

	cs := s4Ok[createSessionResOk](t, got, 0)
	s.id = cs.SessionID
	s.cached = cs.Fore.MaxCached
	s.slots = cs.Fore.MaxReqs

	return s
}

// A session made over a real socket reaches the share it names: the four
// operations after EXCHANGE_ID and CREATE_SESSION are answered, SEQUENCE
// echoes the session and slot it was sent, and the directory the LOOKUP lands
// in is the share's root, by its type and its filehandle (RFC 8881 sections
// 18.46, 18.13, 5.8.1.2 and 5.8.1.13).
func TestASessionOverASocketReachesTheShare(t *testing.T) {
	n := s4Node(t)
	s := s4Open(t, n.budgetServer, fore(s4OneMiB, 4096, 8))

	attrs := words(codeGetAttr, 1, 1<<bitType|1<<bitFilehandle)
	got := s4Send(t, n.budgetServer, 1,
		seqOp(s.id, s.seq(), false), s4PutRoot(), s4LookupOp("data"), attrs)
	got.wantStatuses(t, statusOK, statusOK, statusOK, statusOK, statusOK)

	seq := s4Ok[sequenceResOk](t, got, 0)
	if seq.SessionID != s.id || seq.SequenceID != 1 || seq.SlotID != 0 {
		t.Errorf("SEQUENCE answered %+v, want session %x, sequence 1, slot 0", *seq, s.id)
	}

	// The attributes returned are the two asked for, and their values.
	attr := s4Ok[getattrResOk](t, got, 3).Attrs
	if want := [3]uint32{1<<bitType | 1<<bitFilehandle}; attr.Mask != want {
		t.Errorf(
			"GETATTR returned the bitmap %x, want only the type and the filehandle, %x",
			attr.Mask,
			want,
		)
	}

	if attr.Type != typeDir {
		t.Errorf("the share's root has type %d, want %d, a directory", attr.Type, typeDir)
	}

	if !bytes.Equal(attr.Filehandle, n.root) {
		t.Errorf(
			"LOOKUP \"data\" landed on the handle %x, want the share's root %x",
			attr.Filehandle,
			[]byte(n.root),
		)
	}
}

// A client whose reply was lost resends the same slot and sequence ID and is
// answered the reply the server kept, byte for byte, without the REMOVE
// running a second time: the name recreated between the two sends is still
// there, and the next sequence ID of the slot and the other slot are served
// (RFC 8881 section 2.10.6.1.3, RFC 21 section 3.1).
func TestAResentRemoveIsAnsweredItsKeptReplyAndRunsOnce(t *testing.T) {
	n := s4Node(t)
	s := s4Open(t, n.budgetServer, chanArgs(s4OneMiB, s4OneMiB, 4096, 8, 2))

	// The last send uses slot 1.
	if s.slots < 2 {
		t.Fatalf("the session was granted %d slots, want at least 2", s.slots)
	}

	n.create(t, "f")

	remove := func(seq uint32, name string) s4Reply {
		return s4Send(t, n.budgetServer, 1,
			seqOp(s.id, seq, true), s4PutRoot(), s4LookupOp("data"), s4RemoveOp(name))
	}

	first := remove(1, "f")
	first.wantStatuses(t, statusOK, statusOK, statusOK, statusOK, statusOK)

	n.create(t, "f")

	again := remove(1, "f")
	if !bytes.Equal(again.raw, first.raw) {
		t.Errorf("the resend was answered %x, want the first reply %x", again.raw, first.raw)
	}

	// The name made after the first send is still there: a second removal
	// would have taken it.
	// The last result is a LOOKUP, so a reply replayed from the REMOVE of
	// sequence ID 1, which holds the same statuses, would not pass.
	next := s4Send(t, n.budgetServer, 1,
		seqOp(s.id, 2, false), s4PutRoot(), s4LookupOp("data"), s4LookupOp("f"))
	next.wantStatuses(t, statusOK, statusOK, statusOK, statusOK, statusOK)

	if next.results[3].op != codeLookup {
		t.Errorf(
			"sequence ID 2 was answered operation %d last, want LOOKUP, %d",
			next.results[3].op,
			codeLookup,
		)
	}

	s4Send(t, n.budgetServer, 1,
		s4SeqSlot(s.id, 1, 1), s4PutRoot(), s4LookupOp("data"), s4LookupOp("f")).
		wantStatuses(t, statusOK, statusOK, statusOK, statusOK, statusOK)
}

// A resend whose reply the server did not keep, because the first send did not
// set cachethis, is not answered from a guess: SEQUENCE answers its own result
// and the member after it NFS4ERR_RETRY_UNCACHED_REP, so the name recreated
// after the first send stays. Apart from that, the session's cached reply is
// capped at 8192 bytes whatever a client asks (RFC 8881 section 2.10.6.1.3, RFC
// 21 section 3.1).
func TestAResentRequestWhoseReplyWasNotKeptIsRefused(t *testing.T) {
	n := s4Node(t)
	s := s4Open(t, n.budgetServer, chanArgs(s4OneMiB, s4OneMiB, s4OneMiB, 8, 1))

	if s.cached != s4CachedCap {
		t.Errorf(
			"the session was granted a cached reply of %d bytes, want %d",
			s.cached,
			s4CachedCap,
		)
	}

	n.create(t, "f")

	remove := func(seq uint32) s4Reply {
		return s4Send(t, n.budgetServer, 1,
			seqOp(s.id, seq, false), s4PutRoot(), s4LookupOp("data"), s4RemoveOp("f"))
	}

	remove(1).wantStatuses(t, statusOK, statusOK, statusOK, statusOK, statusOK)
	n.create(t, "f")

	// The refusal is checked without stopping the test, so a resend that ran
	// the REMOVE again fails the lookup below as well.
	again := remove(1)

	var got []uint32
	for _, res := range again.results {
		got = append(got, res.status)
	}

	if again.head.Status != s4RetryUncache ||
		fmt.Sprint(got) != fmt.Sprint([]uint32{statusOK, s4RetryUncache}) {
		t.Errorf("the resend is status %d, results %v; want status %d, results [0 %d]",
			again.head.Status, got, s4RetryUncache, s4RetryUncache)
	}

	if len(again.results) > 1 && again.results[1].op != codePutRootFH {
		t.Errorf(
			"the refusal is on operation %d, want PUTROOTFH, %d",
			again.results[1].op,
			codePutRootFH,
		)
	}

	s4Send(t, n.budgetServer, 1,
		seqOp(s.id, 2, false), s4PutRoot(), s4LookupOp("data"), s4LookupOp("f")).
		wantStatuses(t, statusOK, statusOK, statusOK, statusOK, statusOK)
}

// A resent request whose reply was not kept, and whose second operation is
// one NFSv4.0 alone serves, is answered that operation's own NFS4ERR_NOTSUPP
// again, never NFS4ERR_RETRY_UNCACHED_REP, which the replier "MUST NOT ever
// return" for an operation the minor version must not support (RFC 8881
// sections 2.10.6.1.3, 8.8 and 15.2).
func TestAResentNFSv40OperationIsAnsweredNotSupp(t *testing.T) {
	n := s4Node(t)
	s := s4Open(t, n.budgetServer, fore(s4OneMiB, 4096, 8))
	client := binary.BigEndian.AppendUint64(nil, 1)
	confirm := append(append([]byte(nil), client...), verifier1[:]...)

	for _, row := range []struct {
		name string
		op   uint32
		args []byte
	}{
		{"RENEW", opRenewNo, client},
		{"SETCLIENTID", opSetClientIDNo, setArgs("c2", verifier1, callbackNetID, callbackAddr, 7)},
		{"SETCLIENTID_CONFIRM", opConfirmNo, confirm},
		{"RELEASE_LOCKOWNER", opReleaseLockOwner, append(append([]byte(nil), client...), opaque([]byte("owner"))...)},
		// An OPEN_CONFIRM4args of a zero stateid and seqid: refused for its
		// minor version before its missing filehandle is.
		{"OPEN_CONFIRM", opOpenConfirm, make([]byte, s4StateidLen+s4SeqidLen)},
	} {
		t.Run(row.name, func(t *testing.T) {
			seq := s.seq()
			send := func() s4Reply {
				return s4Send(t, n.budgetServer, 1, seqOp(s.id, seq, false), append(words(row.op), row.args...))
			}

			send().wantStatuses(t, statusNotSupp, statusOK, statusNotSupp)

			again := send()
			again.wantStatuses(t, statusNotSupp, statusOK, statusNotSupp)

			if again.results[1].op != row.op {
				t.Errorf("the resend's refusal is on operation %d, want %d", again.results[1].op, row.op)
			}
		})
	}
}

// The server offers no pNFS: its EXCHANGE_ID says it is a non-metadata server
// and no more, its supported attributes hold none of the layout
// attributes and no mdsthreshold, and every layout and device operation, sent inside a session, is
// NFS4ERR_NOTSUPP (RFC 21 section 3.3, RFC 8881 sections 13.1 and 18.35).
func TestTheServerOffersNoPNFS(t *testing.T) {
	n := s4Node(t)
	s := s4Open(t, n.budgetServer, fore(s4OneMiB, 4096, 8))

	if s.flags&(flagsNonPNFS|flagsPNFSBits) != flagsNonPNFS {
		t.Errorf(
			"EXCHANGE_ID flags are %#x, want only the non-pNFS role bit, %#x, "+
				"among the three role bits (%#x)",
			s.flags,
			flagsNonPNFS,
			flagsNonPNFS|flagsPNFSBits,
		)
	}

	got := s4Send(t, n.budgetServer, 1,
		seqOp(s.id, s.seq(), false), s4PutRoot(), words(codeGetAttr, 1, 1<<bitSupportedAttrs))
	got.wantStatuses(t, statusOK, statusOK, statusOK, statusOK)

	supported := s4Ok[getattrResOk](t, got, 2).Attrs.SupportedAttrs

	if !inMask(supported[:], bitSupportedAttrs) {
		t.Errorf("supported_attrs %x does not list supported_attrs", supported)
	}

	pnfsOnly := []int{s4MDSThreshold}
	for bit := s4FirstLayout; bit <= s4LastLayout; bit++ {
		pnfsOnly = append(pnfsOnly, bit)
	}

	for _, bit := range pnfsOnly {
		if inMask(supported[:], bit) {
			t.Errorf("supported_attrs lists the pNFS attribute %d", bit)
		}
	}

	// Each with the arguments RFC 8881 section 18 gives it, as the minor 0
	// test of loopback_test.go builds them.
	for _, row := range []struct {
		name string
		op   uint32
		args []byte
	}{
		{"GETDEVICEINFO", codeGetDeviceInfo, join(make([]byte, deviceIDSize), words(layoutFiles, 0, 0))},
		{"GETDEVICELIST", codeGetDeviceList,
			join(words(layoutFiles, 0), hyper(0), make([]byte, verifierSize))},
		{"LAYOUTCOMMIT", codeLayoutCommit,
			join(hyper(0), hyper(0), words(xdrFalse), anonymous, words(xdrFalse, xdrFalse, layoutFiles), opaque(nil))},
		{"LAYOUTGET", codeLayoutGet,
			join(words(xdrFalse, layoutFiles, iomodeRead), hyper(0), hyper(0), hyper(0), anonymous, words(0))},
		{"LAYOUTRETURN", codeLayoutReturn, words(xdrFalse, layoutFiles, iomodeRead, returnAll)},
	} {
		t.Run(row.name, func(t *testing.T) {
			got := s4Send(t, n.budgetServer, 1,
				seqOp(s.id, s.seq(), false), append(words(row.op), row.args...))
			got.wantStatuses(t, statusNotSupp, statusOK, statusNotSupp)

			if got.results[1].op != row.op {
				t.Errorf("the refusal is on operation %d, want %d", got.results[1].op, row.op)
			}
		})
	}
}

// Each minor version serves its own operations and no other's: NFSv4.1's
// operations are OP_ILLEGAL over a COMPOUND of minor version 0, and NFSv4.0's
// client operations, which NFSv4.1 replaced, are NFS4ERR_NOTSUPP inside a
// session (RFC 8881 section 8.8, RFC 7530 section 15.2.4, RFC 21 section 11.5).
func TestEachMinorVersionServesOnlyItsOwnOperations(t *testing.T) {
	n := s4Node(t)

	// Each with the arguments RFC 8881 section 18 gives it.
	var sessionID [16]byte

	for _, row := range []struct {
		name string
		op   uint32
		args []byte
	}{
		{"BACKCHANNEL_CTL", opBackchannelCtl, append(words(callbackProgram, 1), secNone()...)},
		{"BIND_CONN_TO_SESSION", opBindConnToSession, append(append([]byte(nil), sessionID[:]...), words(1, 0)...)},
		{"EXCHANGE_ID", opExchangeID, args("c1", verifier2, 0, spNone())},
		{"CREATE_SESSION", opCreateSession, plainAsk(1, 1).bytes()},
		{"DESTROY_SESSION", opDestroySession, sessionID[:]},
		{"SEQUENCE", opSequence, append(append([]byte(nil), sessionID[:]...), words(1, 0, 0, 0)...)},
		{"DESTROY_CLIENTID", opDestroyClientID, binary.BigEndian.AppendUint64(nil, 1)},
		{"RECLAIM_COMPLETE", opReclaimComplete, words(0)},
	} {
		t.Run("minor 0, "+row.name, func(t *testing.T) {
			got := s4Send(t, n.budgetServer, 0, append(words(row.op), row.args...))
			got.wantStatuses(t, statusOpIllegal, statusOpIllegal)

			if got.results[0].op != codeIllegal {
				t.Errorf(
					"the result is for operation %d, want OP_ILLEGAL, %d",
					got.results[0].op,
					codeIllegal,
				)
			}
		})
	}

	s := s4Open(t, n.budgetServer, fore(s4OneMiB, 4096, 8))
	client := binary.BigEndian.AppendUint64(nil, 1)
	confirm := append(append([]byte(nil), client...), verifier1[:]...)

	for _, row := range []struct {
		name string
		op   uint32
		args []byte
	}{
		{"RENEW", opRenewNo, client},
		{"SETCLIENTID", opSetClientIDNo, setArgs("c2", verifier1, callbackNetID, callbackAddr, 7)},
		{"SETCLIENTID_CONFIRM", opConfirmNo, confirm},
	} {
		t.Run("minor 1, "+row.name, func(t *testing.T) {
			got := s4Send(t, n.budgetServer, 1,
				seqOp(s.id, s.seq(), false), append(words(row.op), row.args...))
			got.wantStatuses(t, statusNotSupp, statusOK, statusNotSupp)

			if got.results[1].op != row.op {
				t.Errorf("the refusal is on operation %d, want %d", got.results[1].op, row.op)
			}
		})
	}
}

// An operation other than SEQUENCE, BIND_CONN_TO_SESSION, EXCHANGE_ID,
// CREATE_SESSION or DESTROY_SESSION that begins a COMPOUND of minor version 1
// or above is refused whole NFS4ERR_OP_NOT_IN_SESSION (RFC 8881 section
// 18.46.3).
func TestAnOperationOutsideASessionIsRefused(t *testing.T) {
	n := s4Node(t)

	s4Send(t, n.budgetServer, 1, s4PutRoot()).wantStatuses(t, s4OpNotInSess)
}

// A CREATE_SESSION that neither follows a SEQUENCE nor is the only operation is
// refused whole NFS4ERR_NOT_ONLY_OP (RFC 8881 section 18.36.3).
func TestACreateSessionBesideAnotherOperationIsRefused(t *testing.T) {
	n := s4Node(t)

	got := s4Send(t, n.budgetServer, 1, append(words(opExchangeID), args("c23", verifier2, 0, spNone())...))
	got.wantStatuses(t, statusOK, statusOK)

	eid := s4Ok[exchangeIDResOk](t, got, 0)
	a := ask{
		client: eid.ClientID,
		seq:    eid.SequenceID,
		fore:   fore(s4OneMiB, 4096, 8),
		back:   chanArgs(4096, 4096, 0, 2, 1),
		sec:    [][]byte{secNone()},
	}

	s4Send(t, n.budgetServer, 1,
		append(words(opCreateSession), a.bytes()...), s4PutRoot()).
		wantStatuses(t, s4NotOnlyOp)
}

// A request past the session's ca_maxrequestsize is refused NFS4ERR_REQ_TOO_BIG
// on its SEQUENCE, before any member runs (RFC 8881 sections 2.10.6.4 and
// 18.46.3).
func TestARequestPastTheSessionsSizeIsRefused(t *testing.T) {
	n := s4Node(t)
	s := s4Open(t, n.budgetServer, chanArgs(512, 8192, 8192, 8, 1))

	long := make([]byte, 0, 500)
	for range 100 {
		long = append(long, []byte("12345")...)
	}

	s4Send(t, n.budgetServer, 1,
		seqOp(s.id, s.seq(), false), s4PutRoot(),
		append(words(codeLookup), opaque(long)...)).
		wantStatuses(t, s4ReqTooBig, s4ReqTooBig)
}

// createFrom is a node whose connection-state pool gives an address quarter
// bytes, and what connects a client to it from an address, as owner. That
// answers what asks for one session more of the client, with 64 slots.
func createFrom(t *testing.T, quarter int64) func(from, owner string) func() (*budgetServer, s4Reply) {
	t.Helper()

	b := watchedBudgets(t)
	b.Connection = resources.NewBudget("connection", 4*quarter)
	mem := memory.New(t)
	n := budgetNodeOver(t, b, mem, mem)

	return func(from, owner string) func() (*budgetServer, s4Reply) {
		c, err := nfsclient.DialFrom(loopWithin(t), netip.MustParseAddr(from), n.addr)
		if errors.Is(err, syscall.EADDRNOTAVAIL) {
			t.Skipf("%s cannot be a source here: %v", from, err)
		}

		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			_ = c.Close()
		})

		on := &budgetServer{loopNode: n.loopNode, c: c}
		got := s4Send(t, on, 1, append(words(opExchangeID), args(owner, verifier2, 0, spNone())...))
		eid := s4Ok[exchangeIDResOk](t, got, 0)
		a := plainAsk(vfs.ClientID(eid.ClientID), eid.SequenceID)
		a.fore = chanArgs(s4OneMiB, s4OneMiB, s4CachedCap, 8, 64)

		return func() (*budgetServer, s4Reply) {
			got := s4Send(t, on, 1, append(words(opCreateSession), a.bytes()...))
			if got.head.Status == statusOK {
				a.seq++
			}

			return on, got
		}
	}
}

// granted is the session create answers, which must have want slots, and the
// connection it was asked for on.
func granted(t *testing.T, create func() (*budgetServer, s4Reply), want uint32) (*budgetServer, [16]byte) {
	t.Helper()

	on, got := create()
	got.wantStatuses(t, statusOK, statusOK)

	ok := s4Ok[createSessionResOk](t, got, 0)
	if ok.Fore.MaxReqs != want {
		t.Errorf("the session is granted %d slots, want %d", ok.Fore.MaxReqs, want)
	}

	return on, ok.SessionID
}

// The sessions of one address stop at a quarter of the connection-state pool,
// whichever client and connection they are of: CREATE_SESSION then answers
// NFS4ERR_DELAY. Another address has a quarter of its own, and a session
// destroyed gives its room back (RFC 24 section 4.5).
func TestTheSessionsOfOneAddressStopAtAQuarterOfThePool(t *testing.T) {
	const sessions = 12 // enough that the pool, four quarters, takes the connections too

	client := createFrom(t, sessions*(sessionBytes+oneSlot))
	one, two := client("127.0.0.1", "one"), client("127.0.0.1", "two")

	on, first := granted(t, one, 1)
	for range sessions/2 - 1 {
		granted(t, one, 1)
	}

	for range sessions / 2 {
		granted(t, two, 1)
	}

	_, got := one()
	got.wantStatuses(t, statusDelay, statusDelay)

	granted(t, client("127.0.0.2", "three"), 1)

	s4Send(t, on, 1, append(words(opDestroySession), first[:]...)).wantStatuses(t, statusOK, statusOK)
	granted(t, two, 1)
}

// A session is granted the slots that fit in a 64th of what its address has
// left, so the second one of an address gets fewer than its first, and another
// address's first gets as many (RFC 24 section 4.5).
func TestTheSlotsOfASessionShrinkWithWhatItsAddressHasLeft(t *testing.T) {
	client := createFrom(t, 64*(sessionBytes+10*oneSlot))

	granted(t, client("127.0.0.1", "one"), 10)
	granted(t, client("127.0.0.1", "two"), 9)
	granted(t, client("127.0.0.2", "three"), 10)
}
