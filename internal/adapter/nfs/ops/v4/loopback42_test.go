package v4

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// The numbers the NFSv4.2 loopback rows send: LISTXATTRS' maxcount, the
// copy row's source and the bytes its service answers for the first COPY,
// the slots of a session that needs no more than one, the most operations a
// session's COMPOUND carries (RFC 21 section 11.5), and a session's largest
// request and, but in the record-cap row, reply.
const (
	listMax   = 1024
	copySize  = 256 << 10
	copyTorn  = 64 << 10
	oneSlot42 = 1
	maxOps42  = 128
	sessionIO = 1 << 20
)

// node42 is a node over memory.New behind vfstest.Faults with an NFSv4.2
// session of slots fore-channel slots and replies of up to resp bytes, on the
// administrator's credential, and its session's ID.
func node42(t *testing.T, slots, resp uint32) (*gateNode, [16]byte) {
	t.Helper()

	n := newGateNode(t)

	return n, n.budgetServer.session(t, chanArgs(sessionIO, resp, 0, maxOps42, slots))
}

// in42 is a COMPOUND of minor version 2 opened by SEQUENCE on slot 0 of id
// at seq.
func in42(t *testing.T, id [16]byte, seq uint32) *loopCompound {
	return newLoopCompound(t, 2).op(opSequence, &sequenceArgs{SessionID: id, SequenceID: seq})
}

// read40 is the bytes of h from 0 up to n, read with one NFSv4.0 READ on cl.
func read40(t *testing.T, cl *nfsclient.Client, h vfs.Handle, n uint32) []byte {
	t.Helper()

	return newLoopCompound(t, 0).op(codePutFH, &putfhArgs{Object: h}).op(codeRead, &readArgs{Count: n}).
		run(cl, "the READ of the file")[1].read.Data.B
}

// Every NFSv4.2 operation this server holds a row for, SEEK, DEALLOCATE,
// COPY, CLONE, READ_PLUS, the extended attribute operations, the offload
// operations and the not-supported set, sent after PUTROOTFH under NFSv4.0
// and in an NFSv4.1 session, is answered NFS4ERR_OP_ILLEGAL with OP_ILLEGAL
// as its result's operation, the COMPOUND ending there (RFC 21 section 11.5,
// RFC 7862 section 15).
func TestLoopbackNFSv42OperationsAreIllegalBelowNFSv42(t *testing.T) {
	n, id := node42(t, oneSlot42, sessionIO)
	cl := n.c

	seq := uint32(0)

	for _, c := range []struct {
		name string
		code uint32
		args []byte
	}{
		{"SEEK", codeSeek, seekArgsOf(anonymous, 0, seekForData)},
		{"DEALLOCATE", codeDeallocate, deallocateArgsOf(anonymous, 0, block)},
		{"COPY", codeCopy, copyArgsOf(anonymous, anonymous, 0, 0, block)},
		{"CLONE", codeClone, cloneArgsOf(anonymous, anonymous, 0, 0, block)},
		{"READ_PLUS", codeReadPlus, readPlusArgsOf(anonymous, 0, block)},
		{"GETXATTR", codeGetXattr, opaque([]byte("a"))},
		{"SETXATTR", codeSetXattr, setxattrOf(optionEither, "a", "1")},
		{"LISTXATTRS", codeListXattrs, listxattrsOf(0, listMax)},
		{"REMOVEXATTR", codeRemoveXattr, opaque([]byte("a"))},
		{"OFFLOAD_CANCEL", codeOffloadCancel, anonymous},
		{"OFFLOAD_STATUS", codeOffloadStatus, anonymous},
		{"ALLOCATE", codeAllocate, deallocateArgsOf(anonymous, 0, block)},
		{"COPY_NOTIFY", codeCopyNotify, nil},
		{"IO_ADVISE", codeIOAdvise, nil},
		{"WRITE_SAME", codeWriteSame, nil},
		{"LAYOUTERROR", codeLayoutError, nil},
		{"LAYOUTSTATS", codeLayoutStats, nil},
	} {
		seq++

		for _, v := range []struct {
			minor uint32
			call  *loopCompound
		}{
			{0, newLoopCompound(t, 0).op(codePutRootFH).raw(c.code, c.args)},
			{1, newLoopCompound(t, 1).op(opSequence, &sequenceArgs{SessionID: id, SequenceID: seq}).
				op(codePutRootFH).raw(c.code, c.args)},
		} {
			r := v.call.do(cl)
			ran := len(v.call.codes) - 1 // every member before the NFSv4.2 one

			if r.status != statusOpIllegal || len(r.results) != ran+1 || slices.ContainsFunc(r.results[:ran], func(r loopResult) bool { return r.status != statusOK }) {
				t.Errorf("%s under NFSv4.%d: answered %d with results %v, want NFS4ERR_OP_ILLEGAL after %d NFS4_OK, nothing after", c.name, v.minor, r.status, r.results, ran)

				continue
			}

			if got := r.results[ran]; got.op != codeIllegal || got.status != statusOpIllegal {
				t.Errorf("%s under NFSv4.%d: the result is operation %d status %d, want OP_ILLEGAL %d, NFS4ERR_OP_ILLEGAL %d", c.name, v.minor, got.op, got.status, codeIllegal, statusOpIllegal)
			}
		}
	}
}

// RFC 21 section 13's "copy and clone" on one node, the steps that need no
// running clone: a CLONE and a COPY of one file onto an overlapping range of
// itself are the service's own NFS4ERR_INVAL and leave the file unchanged; a
// CLONE one byte over clone_max_len is NFS4ERR_INVAL; a COPY and a CLONE
// between namespaces are NFS4ERR_XDEV, each leaving its destination
// unchanged. memory.New bounds no clone's length and holds one namespace, so
// those two refusals are the service's, injected (RFC 21 section 9.3).
func TestLoopbackCopyAndCloneRefusals(t *testing.T) {
	const (
		cloneMaxLen = 1 << 30 // the engine's clone_max_len, which the injected refusal stands for
		size        = 4 * block
	)

	n, id := node42(t, oneSlot42, sessionIO)
	src, dst := n.file(t, "src"), n.file(t, "dst")
	data := pattern(block)

	before := read40(t, n.c, dst, size)

	seq := uint32(0)
	member := func(from, to vfs.Handle, code uint32, args []byte) loopResult {
		seq++
		r := in42(t, id, seq).op(codePutFH, &putfhArgs{Object: from}).op(codeSaveFH).
			op(codePutFH, &putfhArgs{Object: to}).raw(code, args).do(n.c)

		if len(r.results) != 5 {
			t.Fatalf("operation %d: answered %d with results %v, want its own result after SEQUENCE, PUTFH, SAVEFH and PUTFH", code, r.status, r.results)
		}

		return r.results[4]
	}

	cross := &vfs.CrossError{Kind: vfs.CrossNamespace}

	for _, c := range []struct {
		name     string
		from, to vfs.Handle
		code     uint32
		args     []byte
		inject   vfs.Op
		err      error
		want     uint32
		file     vfs.Handle // the file that must read as before
		unchange []byte
	}{
		{"a CLONE onto an overlap", src, src, codeClone, cloneArgsOf(anonymous, anonymous, 0, 1, block-1), 0, nil, statusInval, src, data},
		{"a COPY onto an overlap", src, src, codeCopy, copyArgsOf(anonymous, anonymous, 0, 1, block-1), 0, nil, statusInval, src, data},
		{"a CLONE over clone_max_len", src, dst, codeClone, cloneArgsOf(anonymous, anonymous, 0, 0, cloneMaxLen+1), vfs.OpClone, vfs.ErrInvalid, statusInval, dst, before},
		{"a COPY between namespaces", src, dst, codeCopy, copyArgsOf(anonymous, anonymous, 0, 0, block), vfs.OpCopy, cross, statusXDev, dst, before},
		{"a CLONE between namespaces", src, dst, codeClone, cloneArgsOf(anonymous, anonymous, 0, 0, block), vfs.OpClone, cross, statusXDev, dst, before},
	} {
		if c.err != nil {
			n.faults.Fail(c.inject, c.err)
		}

		if got := member(c.from, c.to, c.code, c.args); got.op != c.code || got.status != c.want {
			t.Errorf("%s: answered operation %d status %d, want %d", c.name, got.op, got.status, c.want)
		}

		if got := read40(t, n.c, c.file, size); !bytes.Equal(got, c.unchange) {
			t.Errorf("%s: the file reads %d bytes %x..., want it unchanged, %d bytes", c.name, len(got), got[:min(len(got), 8)], len(c.unchange))
		}
	}

	if left := n.faults.Disarm(); len(left) != 0 {
		t.Errorf("injected refusals %v never reached the service", left)
	}
}

// RFC 21 section 13's "copies are synchronous": a COPY with ca_synchronous
// false is answered synchronously, with no copy stateid and both
// requirements met; cut short at its deadline it answers the bytes copied,
// not those asked, and a COPY resent from that count finishes, the
// destination then reading the source; OFFLOAD_STATUS and OFFLOAD_CANCEL of
// any stateid are NFS4ERR_BAD_STATEID (RFC 21 section 9.4, RFC 7862 sections
// 15.2.3, 15.8 and 15.9).
func TestLoopbackCopiesAreSynchronous(t *testing.T) {
	n, id := node42(t, oneSlot42, sessionIO)
	src, dst := n.file(t, "src"), n.file(t, "dst")
	data := pattern(copySize)

	admin := n.mem.Admin()
	if _, err := n.mem.Write(t.Context(), admin, vfs.Anonymous(src), 0, data, vfs.FileSync); err != nil {
		t.Fatalf("Write src: %v", err)
	}

	// The service's tear has written every byte, where a copy ended at its
	// deadline leaves the rest unwritten: the destination is cut back to the
	// count answered, so the resent COPY's bytes are what it reads after.
	n.faults.Tear(vfs.OpCopy, copyTorn, nil)

	res := in42(t, id, 1).op(codePutFH, &putfhArgs{Object: src}).op(codeSaveFH).op(codePutFH, &putfhArgs{Object: dst}).
		raw(codeCopy, copyArgsAsking(anonymous, anonymous, 0, 0, copySize, false)).run(n.c, "the COPY cut at its deadline")

	if got := res[4].copied; got.CallbackIDs != 0 || !got.Synchronous || !got.Consecutive || got.Count != copyTorn {
		t.Fatalf("a COPY with ca_synchronous false cut at %d answered %d callback IDs, synchronous %v, consecutive %v, wr_count %d; want none, true, true, %d", copyTorn, got.CallbackIDs, got.Synchronous, got.Consecutive, got.Count, copyTorn)
	}

	if _, err := n.mem.SetAttr(t.Context(), admin, vfs.Target{H: dst}, vfs.AttrChange{Attrs: vfs.Attrs{}.WithSize(copyTorn)}); err != nil {
		t.Fatalf("cutting the destination back to %d: %v", copyTorn, err)
	}

	count := res[4].copied.Count
	res = in42(t, id, 2).op(codePutFH, &putfhArgs{Object: src}).op(codeSaveFH).op(codePutFH, &putfhArgs{Object: dst}).
		raw(codeCopy, copyArgsAsking(anonymous, anonymous, count, count, copySize-count, false)).run(n.c, "the resent COPY")

	if got := res[4].copied.Count; got != copySize-count {
		t.Errorf("the resent COPY answered wr_count %d, want the %d bytes left", got, copySize-count)
	}

	if got := read40(t, n.c, dst, copySize+1); !bytes.Equal(got, data) {
		t.Errorf("after the resent COPY the destination reads %d bytes, want the source's %d", len(got), len(data))
	}

	for i, code := range []uint32{codeOffloadStatus, codeOffloadCancel} {
		r := in42(t, id, uint32(3+i)).op(codePutFH, &putfhArgs{Object: dst}).raw(code, stateid(1, 0x5a)).do(n.c)
		if r.status != statusBadStateid || len(r.results) != 3 || r.results[2].op != code {
			t.Errorf("operation %d of a stateid answered %d with results %v, want NFS4ERR_BAD_STATEID %d as its third result", code, r.status, r.results, statusBadStateid)
		}
	}
}

// RFC 21 section 13's "a compound's reply under the record cap", its NFSv4.2
// step on a file of 2 MiB: SEQUENCE, PUTFH, READ_PLUS of maxIO and GETATTRs
// of fixed-size attributes past the header room answer the READ_PLUS short,
// one data segment of at least a byte, the file's first, and eof false, each
// GETATTR whole, the record within the cap, and adapter_reads_shortened_total
// rising by one (RFC 21 section 2.3).
func TestLoopbackAReadPlusIsShortenedToTheRecordCap(t *testing.T) {
	n, id := node42(t, oneSlot42, recordCap)
	big, _ := loopFiles(t, n.loopNode, n.c)
	data := pattern(bigSize)
	before := shortenedReads(t, n.m)

	c := in42(t, id, 1).op(codePutFH, &putfhArgs{Object: big}).raw(codeReadPlus, readPlusArgsOf(anonymous, 0, maxIO))
	for range fixedGetattrs {
		c.op(codeGetAttr, askFor(fixedAttrs...))
	}

	r := c.do(n.c)
	res := c.want("SEQUENCE, PUTFH, READ_PLUS and the GETATTRs", r)

	got := res[2].readPlus
	if got.EOF || len(got.Contents) != 1 || got.Contents[0].What != seekForData {
		t.Fatalf("the READ_PLUS beside %d GETATTRs answered eof %v and segments %+v, want eof false and one data segment", fixedGetattrs, got.EOF, got.Contents)
	}

	if seg := got.Contents[0].Data; seg.Offset != 0 || len(seg.Data.B) == 0 || len(seg.Data.B) >= maxIO || !bytes.Equal(seg.Data.B, data[:len(seg.Data.B)]) {
		t.Errorf("the READ_PLUS's segment is %d bytes at %d, want the file's first bytes, at least one and fewer than %d", len(seg.Data.B), seg.Offset, maxIO)
	}

	for i, g := range res[3:] {
		if got := g.attrs; got.Mask != askFor(fixedAttrs...).Request || got.Type != typeReg || got.Size != bigSize {
			t.Fatalf("GETATTR %d answered mask %x type %d size %d, want the four asked, a regular file of %d bytes", i, got.Mask, got.Type, got.Size, bigSize)
		}
	}

	if r.size > recordCap {
		t.Errorf("the reply's record is %d bytes, past the cap of %d", r.size, recordCap)
	}

	if got := shortenedReads(t, n.m); got != before+1 {
		t.Errorf("adapter_reads_shortened_total is %v after the READ_PLUS beside the GETATTRs, want %v", got, before+1)
	}
}

// RFC 21 section 13's "hold budget (1 node)", its adapter half: on a session
// of 16 fore-channel slots, writes from 8 slots into a file a clone holds
// are 4 held, each carrying its remaining deadline, and 4 answered
// NFS4ERR_DELAY at once, while 4 writes in flight to a file no clone holds
// take no place and a READ of another file on the session is served; on a
// session of 2 slots, one is held. Each held write is answered NFS4_OK once
// the clone lets it through (RFC 21 section 9.3).
func TestLoopbackTheHoldBudgetIsAQuarterOfTheSlots(t *testing.T) {
	for _, c := range []struct {
		slots, writes, places, plain uint32
	}{
		{slots: 16, writes: 8, places: 4, plain: 4},
		{slots: 2, writes: 2, places: 1, plain: 0},
	} {
		t.Run(fmt.Sprintf("%d slots", c.slots), func(t *testing.T) {
			n, id := node42(t, c.slots, sessionIO)
			other, cloned, read := n.file(t, "other"), n.file(t, "cloned"), n.file(t, "read")

			write := func(slot uint32, h vfs.Handle) <-chan uint32 {
				return send(n.another(t).c, 2, seqAt(id, slot, 1), putFHOp(h), op(codeWrite, writeArgsOf(anonymous, 0, unstable, []byte("x"))))
			}

			var (
				plain        []*vfstest.Hold
				plainAnswers []<-chan uint32
			)

			for i := range c.plain {
				h := n.faults.Hold(vfs.OpWrite)
				plainAnswers = append(plainAnswers, write(c.writes+i, other))
				arrived(t, h, "a write to the file no clone holds")

				plain = append(plain, h)
			}

			var (
				held        []*vfstest.Hold
				heldAnswers []<-chan uint32
			)

			// The writes arrive one at a time, so the first places are held and
			// the rest refused. A held write that was refused instead answers
			// NFS4ERR_DELAY once released, and a refused one that was held is
			// never answered within the backstop: both fail on their assertion.
			for slot := range c.writes {
				h := n.faults.Hold(vfs.OpWrite).Clone()
				ans := write(slot, cloned)
				arrived(t, h, "a write behind the clone")

				if max, ok := h.Bound(); !ok || max <= 0 || max > callDeadline {
					t.Errorf("%d slots: write %d carried the hold %v, %v; want the remaining deadline, in (0, %v]", c.slots, slot, max, ok, callDeadline)
				}

				if slot < c.places {
					held = append(held, h)
					heldAnswers = append(heldAnswers, ans)

					continue
				}

				if s := statusWithin(t, ans, "a write past the session's places"); s != statusDelay {
					t.Errorf("%d slots: write %d past the session's %d places answered %d, want NFS4ERR_DELAY (%d) at once", c.slots, slot, c.places, s, statusDelay)
				}
			}

			// The last write's slot answered NFS4ERR_DELAY, so its next sequence
			// ID is free for the READ.
			if s := statusWithin(t, send(n.another(t).c, 2, seqAt(id, c.writes-1, 2), putFHOp(read), op(codeRead, readArgsOf(anonymous, 0, block))), "the READ of another file"); s != statusOK {
				t.Errorf("%d slots: a READ of another file while the writes wait answered %d, want NFS4_OK", c.slots, s)
			}

			for i, h := range held {
				h.Release()

				if s := statusWithin(t, heldAnswers[i], "a held write"); s != statusOK {
					t.Errorf("%d slots: held write %d once let through answered %d, want NFS4_OK", c.slots, i, s)
				}
			}

			for i, h := range plain {
				h.Release()

				if s := statusWithin(t, plainAnswers[i], "a write to the file no clone holds"); s != statusOK {
					t.Errorf("%d slots: write %d to the file no clone holds answered %d, want NFS4_OK", c.slots, i, s)
				}
			}
		})
	}
}
