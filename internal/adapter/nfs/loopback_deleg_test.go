package nfs

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/cb"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The operation, the status and the values the delegation rows send and read
// beside those of the state rows, from RFC 8881 sections 18.6, 15.1, 18.16.1
// and 5.6.
const (
	opDelegReturn = 8
	nfs4ErrDelay  = 10008  // NFS4ERR_DELAY
	wantReadDeleg = 0x0100 // OPEN4_SHARE_ACCESS_WANT_READ_DELEG
	wndNotWanted  = 0      // WND4_NOT_WANTED
	changedMode   = 0o600  // the mode a SETATTR row sets
	ownerWrites   = 0o644  // a file only its owner may write
	fileMode      = 0o666  // the mode stateNode.file makes a file of
)

// delegated is delegatedAt minor version 1.
func (n *callbackNode) delegated(t *testing.T, uid uint32) *v4client {
	t.Helper()

	return n.delegatedAt(t, uid, 1)
}

// delegatedAt is the client of uid on its own connection as a scripted client
// of minor version minor, its session's back channel bound to that connection
// with one slot: the holder of a row's delegation, which reads the recalls
// sent to it on that connection.
func (n *callbackNode) delegatedAt(t *testing.T, uid, minor uint32) *v4client {
	t.Helper()

	c := client(t, n.addr)
	sess := backSessionAt(t, c, n.reg, minor, uid, 1, flavourNone, nil)
	n.held = append(n.held, sess.Client)

	return &v4client{
		n:     n.stateNode,
		c:     c,
		uid:   uid,
		minor: minor,
		id:    uint64(sess.Client),
		sess:  sess.ID,
		seq:   2,
	}
}

// offer reads the open_delegation4 an OPEN's result ends with (RFC 8881
// section 18.16.2): its type, the delegation's stateid for a read or a write
// one, and the reason past OPEN_DELEGATE_NONE_EXT.
func offer(t *testing.T, body []byte) (typ uint32, sid []byte, why uint32) {
	t.Helper()

	r := &xdrReader{t: t, b: body}
	r.take(stateidLen + changeInfo4 + wire.XDRUnit) // the open's stateid, cinfo and rflags
	r.bitmap()

	switch typ = r.word(); typ {
	case delegateRead, delegateWrite:
		sid = bytes.Clone(r.take(stateidLen))
	case delegateNoneExt:
		why = r.word()
	}

	return typ, sid, why
}

// openOffered sends cl's OPEN of name in the directory dir for owner, asking
// access, fails t unless it is served, and answers the delegation it offered
// as offer reads it.
func (cl *v4client) openOffered(
	dir vfs.Handle,
	name, owner string,
	access uint32,
) (uint32, []byte, uint32) {
	t := cl.n.t
	t.Helper()

	r := cl.do(putFH(dir), open4(0, access, cl.id, owner, false, name))
	r.want(t, "the OPEN of "+name, nfs4OK, nfs4OK)

	return offer(t, r.body(1))
}

// delegReturn4 is DELEGRETURN of the delegation stateid sid (RFC 8881
// section 18.6).
func delegReturn4(sid []byte) []byte {
	return append(words(opDelegReturn), sid...)
}

// setMode4 is SETATTR of mode under the anonymous stateid: a bitmap4 of two
// words holding FATTR4_MODE, and its value.
func setMode4(mode uint32) []byte {
	b := append(words(codeSetAttr), make([]byte, stateidLen)...)
	b = append(b, words(2, 0, 1<<(fattr4Mode-bitsPerWord))...)

	return append(b, opaque(words(mode))...)
}

// sidOf is the bytes of the stateid a CB_RECALL names.
func sidOf(s cb.Stateid) []byte {
	return append(words(s.Seqid), s.Other[:]...)
}

// An NFSv4.1 OPEN is offered over the wire the delegation its want asks: one
// for read and write stating no want gets a write delegation, one for read
// alone stating no want a read one, so another client's OPEN for read is
// served at once, one for read asking a read delegation a read one, and one
// asking none OPEN_DELEGATE_NONE_EXT with WND4_NOT_WANTED (RFC 8881 sections
// 18.16.2 and 18.16.3, RFC 21 section 5.3). Catches a want the adapter never
// passes to the service, and a second reader made to wait on the recall of a
// write delegation the first never needed.
func TestLoopbackOffer(t *testing.T) {
	n := newCallbackNode(t)
	n.user("alice", aliceUID)

	for _, name := range []string{"w", "ro", "r", "none"} {
		n.file(name, nil)
	}

	a := n.delegated(t, aliceUID)

	typ, sid, _ := a.openOffered(n.mem.Store.Root, "w", "ow", shareAccessBoth)
	if typ != delegateWrite || len(sid) != stateidLen {
		t.Errorf("an OPEN for read and write stating no want offered delegation type %d, "+
			"want a write one", typ)
	}

	typ, _, _ = a.openOffered(n.mem.Store.Root, "ro", "oro", shareAccessRead)
	if typ != delegateRead {
		t.Errorf("an OPEN for read stating no want offered delegation type %d, "+
			"want a read one", typ)
	}

	b := n.client41(plainUID, "b", 1, fewOps)
	b.do(putFH(n.mem.Store.Root), open4(0, shareAccessRead, b.id, "ob", false, "ro")).
		want(t, "B's OPEN for read of the file A opened for read", nfs4OK, nfs4OK)

	typ, sid, _ = a.openOffered(n.mem.Store.Root, "r", "or", shareAccessRead|wantReadDeleg)
	if typ != delegateRead || len(sid) != stateidLen {
		t.Errorf("an OPEN for read asking a read delegation offered delegation type %d, "+
			"want a read one", typ)
	}

	typ, _, why := a.openOffered(n.mem.Store.Root, "none", "on", shareAccessBoth|wantNoDeleg)
	if typ != delegateNoneExt || why != wndNotWanted {
		t.Errorf("an OPEN asking no delegation offered type %d, reason %d; "+
			"want OPEN_DELEGATE_NONE_EXT, WND4_NOT_WANTED", typ, why)
	}
}

// Another client's OPEN for write of a file whose delegation A holds is
// answered NFS4ERR_DELAY, and CB_RECALL of that delegation and of the file's
// handle reaches A on its back channel, in a CB_COMPOUND of the minor version
// A created its session at; once A answers it and returns the delegation, the
// other client's OPEN again is served (RFC 8881 sections 10.2, 19.2.3 and
// 20.2, RFC 7862 section 2, RFC 21 sections 3.4 and 5.3). Catches a conflict
// that never recalls, and a recall of an NFSv4.2 client that names minor
// version 1, which the client answers NFS4ERR_BADSESSION, finding no session
// of that minor version.
func TestLoopbackRecall(t *testing.T) {
	for _, minor := range []uint32{1, 2} {
		t.Run(fmt.Sprintf("NFSv4.%d", minor), func(t *testing.T) {
			n := newCallbackNode(t)
			n.user("alice", aliceUID)
			h := n.file("f", []byte("held"))
			root := putFH(n.mem.Store.Root)

			a := n.delegatedAt(t, aliceUID, minor)

			typ, sid, _ := a.openOffered(n.mem.Store.Root, "f", "oa", shareAccessBoth)
			if typ != delegateWrite {
				t.Fatalf("A's OPEN offered delegation type %d, want a write one", typ)
			}

			b := n.client41(plainUID, "b", 1, fewOps)
			b.do(root, open4(0, shareAccessBoth, b.id, "ob", false, "f")).
				want(t, "B's OPEN of the file A holds a delegation of", nfs4OK, nfs4ErrDelay)

			rec := callOn(t, a.c, "A")
			if got := binary.BigEndian.Uint32(rec[cbcMinor+shift(rec):]); got != minor {
				t.Errorf("the CB_COMPOUND names minor version %d, want %d, that of A's session", got, minor)
			}

			if got := sidOf(recalled(t, rec, h)); !bytes.Equal(got, sid) {
				t.Errorf("CB_RECALL names the stateid %x, want A's delegation %x", got, sid)
			}

			answer(t, a.c, recallReply(t, rec, nfs4OK))
			a.do(putFH(h), delegReturn4(sid)).want(t, "A's DELEGRETURN", nfs4OK, nfs4OK)

			b.do(root, open4(0, shareAccessBoth, b.id, "ob", false, "f")).
				want(t, "B's OPEN once the delegation is returned", nfs4OK, nfs4OK)
		})
	}
}

// An NFSv4.1 client whose back channel offered one operation a callback is
// offered no delegation, since a recall is CB_SEQUENCE and CB_RECALL, two;
// one whose back channel offered two is offered a read delegation (RFC 21
// section 3.1). Catches a delegation offered where its recall is refused and
// a conflicting open waits out the recall deadline.
func TestLoopbackNoDelegOnASmallBackChannel(t *testing.T) {
	for _, tc := range []struct {
		name string
		ops  uint32
		want uint32
	}{{"one operation", 1, delegateNone}, {"two operations", 2, delegateRead}} {
		t.Run(tc.name, func(t *testing.T) {
			n := newCallbackNode(t)
			n.file("f", nil)

			cl := n.conn(plainUID, 1)
			id, seq := cl.exchangeID("small", 1)
			cl.id = id
			cl.createSessionBack(seq, fewOps, tc.ops, flagConnBackChan)

			typ, _, _ := cl.openOffered(n.mem.Store.Root, "f", "o", shareAccessRead)
			if typ != tc.want {
				t.Errorf("an OPEN for read on a back channel of %s offered delegation type %d, "+
					"want %d", tc.name, typ, tc.want)
			}
		})
	}
}

// A recall goes over the back channel bound last, whichever session the OPEN
// came on, so the operations that channel takes decide the offer.
func TestLoopbackDelegGoesByTheChannelARecallTakes(t *testing.T) {
	for _, tc := range []struct {
		name        string
		first, last uint32 // the operations each session's back channel takes
		want        uint32
	}{{"the last takes one", 2, 1, delegateNone}, {"the last takes two", 1, 2, delegateRead}} {
		t.Run(tc.name, func(t *testing.T) {
			n := newCallbackNode(t)
			n.file("f", nil)

			first, last := n.conn(plainUID, 1), n.conn(plainUID, 1)
			id, seq := first.exchangeID("two channels", 1)
			first.id, last.id = id, id
			first.createSessionBack(seq, fewOps, tc.first, flagConnBackChan)
			last.createSessionBack(first.next, fewOps, tc.last, flagConnBackChan)

			if typ, _, _ := first.openOffered(n.mem.Store.Root, "f", "o", shareAccessRead); typ != tc.want {
				t.Errorf("an OPEN for read on the first session was offered delegation type %d, want %d", typ, tc.want)
			}
		})
	}
}

// An NFSv4.0 client is offered no delegation, for a read OPEN or for a write
// one, though it names a callback address and its open owner is confirmed,
// the one state a delegation is offered in (RFC 21 section 5.3). Catches a
// delegation offered to an NFSv4.0 client.
func TestLoopbackV40NoDeleg(t *testing.T) {
	n := newStateNode(t, only4)
	n.file("f", []byte("held"))
	root := putFH(n.mem.Store.Root)

	a := n.conn(plainUID, 0)
	r := a.do(setClientID4("v40", 1))
	r.want(t, "SETCLIENTID", nfs4OK)
	a.id = binary.BigEndian.Uint64(r.body(0))
	n.held = append(n.held, vfs.ClientID(a.id))
	a.do(setClientIDConfirm4(a.id, [verifierLen]byte(r.body(0)[wire.XDRHyper:]))).
		want(t, "SETCLIENTID_CONFIRM", nfs4OK)

	// The owner's first OPEN and its OPEN_CONFIRM take its seqids 1 and 2.
	const confirmedSeqid = 3

	a.opened("f", "o", shareAccessRead)

	for i, o := range []struct {
		name   string
		access uint32
	}{{"for read", shareAccessRead}, {"for write", shareAccessBoth}} {
		seqid := uint32(confirmedSeqid + i)
		r := a.do(root, open4(seqid, o.access, a.id, "o", false, "f"))
		r.want(t, "the NFSv4.0 OPEN "+o.name, nfs4OK, nfs4OK)

		if typ, _, _ := offer(t, r.body(1)); typ != delegateNone {
			t.Errorf("the NFSv4.0 OPEN %s of a confirmed owner offered delegation type %d, "+
				"want OPEN_DELEGATE_NONE", o.name, typ)
		}
	}
}

// unchanged fails t unless name in the directory dir is still the file h of
// mode, read as the administrator.
func unchanged(
	t *testing.T,
	n *callbackNode,
	dir vfs.Handle,
	name string,
	h vfs.Handle,
	mode uint32,
) {
	t.Helper()

	got, f, err := n.mem.Lookup(t.Context(), n.mem.Admin(), dir, []byte(name))
	if err != nil || !bytes.Equal(got, h) || f.Mode != mode {
		t.Fatalf(
			"%s is the file %x of mode %o (%v), want %x of mode %o, unchanged",
			name,
			got,
			f.Mode,
			err,
			h,
			mode,
		)
	}
}

// A change another client makes to a file whose delegation A holds, a
// SETATTR of mode, a REMOVE, a RENAME of it and a RENAME onto it under a
// write delegation, and a REMOVE and a LINK under a read one, is answered
// NFS4ERR_DELAY, with A's CB_RECALL sent first and the file left unchanged
// until A returns the delegation; then the change is served (RFC 8881 section
// 10.4.1, RFC 21 section 5.3). Catches a change made before the recall and a conflict
// checked for write delegations only.
func TestLoopbackChangeRecall(t *testing.T) {
	for _, c := range []struct {
		name   string
		access uint32
		want   uint32
		change func(dir, h []byte) [][]byte
	}{
		{"setattr mode", shareAccessBoth, delegateWrite, func(_, h []byte) [][]byte {
			return [][]byte{h, setMode4(changedMode)}
		}},
		{"remove", shareAccessBoth, delegateWrite, func(dir, _ []byte) [][]byte {
			return [][]byte{dir, remove4("f")}
		}},
		{"rename source", shareAccessBoth, delegateWrite, func(dir, _ []byte) [][]byte {
			return [][]byte{dir, words(opSaveFH), dir, rename4("f", "g")}
		}},
		{"rename target", shareAccessBoth, delegateWrite, func(dir, _ []byte) [][]byte {
			return [][]byte{dir, words(opSaveFH), dir, rename4("other", "f")}
		}},
		{
			"remove under a read delegation", shareAccessRead | wantReadDeleg, delegateRead,
			func(dir, _ []byte) [][]byte {
				return [][]byte{dir, remove4("f")}
			},
		},
		{
			"link under a read delegation", shareAccessRead | wantReadDeleg, delegateRead,
			func(dir, h []byte) [][]byte {
				return [][]byte{h, words(opSaveFH), dir, link4("g")}
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newCallbackNode(t)
			n.user("alice", aliceUID)
			dir := n.dir("d")
			h := n.made(dir, "f", vfs.CreateRegular, []byte("held"))
			other := n.made(dir, "other", vfs.CreateRegular, nil)

			a := n.delegated(t, aliceUID)

			typ, sid, _ := a.openOffered(dir, "f", "oa", c.access)
			if typ != c.want {
				t.Fatalf("A's OPEN offered delegation type %d, want %d", typ, c.want)
			}

			ops := c.change(putFH(dir), putFH(h))
			statuses := make([]uint32, len(ops))
			statuses[len(ops)-1] = nfs4ErrDelay

			b := n.client41(plainUID, "b", 1, fewOps)
			b.do(ops...).want(t, "B's "+c.name, statuses...)

			rec := callOn(t, a.c, "A")
			if got := sidOf(recalled(t, rec, h)); !bytes.Equal(got, sid) {
				t.Errorf("CB_RECALL names the stateid %x, want A's delegation %x", got, sid)
			}

			unchanged(t, n, dir, "f", h, fileMode)
			unchanged(t, n, dir, "other", other, fileMode)

			answer(t, a.c, recallReply(t, rec, nfs4OK))
			a.do(putFH(h), delegReturn4(sid)).want(t, "A's DELEGRETURN", nfs4OK, nfs4OK)

			statuses[len(ops)-1] = nfs4OK
			b.do(ops...).want(t, "B's "+c.name+" once the delegation is returned", statuses...)
		})
	}
}

// A WRITE and a SETATTR of size by another client, under the anonymous
// stateid, on a file whose read delegation A holds and which that client may
// not write, are refused NFS4ERR_ACCESS with no recall sent: A's delegation
// still serves its READ (RFC 21 section 5.3, RFC 8881 section 10.4.1).
// Catches a recall sent before the caller is authorised.
func TestLoopbackOtherClientNoRecall(t *testing.T) {
	n := newCallbackNode(t)
	n.user("alice", aliceUID)

	data := []byte("held")

	made, err := n.mem.Create(t.Context(), n.mem.Admin(), n.mem.Store.Root, []byte("f"),
		vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(ownerWrites)})
	if err != nil {
		t.Fatal(err)
	}

	h := made.Handle

	_, err = n.mem.Write(t.Context(), n.mem.Admin(), vfs.Anonymous(h), 0, data, vfs.FileSync)
	if err != nil {
		t.Fatal(err)
	}

	a := n.delegated(t, plainUID)

	typ, sid, _ := a.openOffered(n.mem.Store.Root, "f", "oa", shareAccessRead|wantReadDeleg)
	if typ != delegateRead {
		t.Fatalf("A's OPEN offered delegation type %d, want a read one", typ)
	}

	anon := make([]byte, stateidLen)
	b := n.client41(aliceUID, "b", 1, fewOps)
	b.do(putFH(h), write4(anon, 0, []byte("x"))).want(t, "B's WRITE", nfs4OK, nfs4ErrAccess)
	b.do(putFH(h), setSize4(anon, 0)).want(t, "B's SETATTR of size", nfs4OK, nfs4ErrAccess)

	nothingRead(t, a.c)

	r := a.do(putFH(h), read4(sid, 0, uint32(len(data))))
	r.want(t, "A's READ under its delegation", nfs4OK, nfs4OK)

	if got := readBack(t, r.body(1)); !bytes.Equal(got, data) {
		t.Errorf("A's READ under its delegation read %q, want %q", got, data)
	}
}

// A service's StateNoRecall, which no NFSv4 operation meets, has a row of its
// own: a DELEGRETURN whose AckRecall answers it, as faults make it, is
// answered NFS4ERR_SERVERFAULT and counted as no unmapped error (RFC 21
// section 11.5). Catches the row removed, which answers the same status but
// counts an unmapped error.
func TestNoRecallRow(t *testing.T) {
	const fault = 10006 // NFS4ERR_SERVERFAULT

	n := newCallbackNode(t)
	n.user("alice", aliceUID)
	h := n.file("f", []byte("held"))
	a := n.delegated(t, aliceUID)

	typ, sid, _ := a.openOffered(n.mem.Store.Root, "f", "oa", shareAccessBoth)
	if typ != delegateWrite {
		t.Fatalf("A's OPEN offered delegation type %d, want a write one", typ)
	}

	unmapped := recorded(t, n.metrics, "adapter_unmapped_errors_total", "nfs4")

	n.faults.Fail(vfs.OpAckRecall, &vfs.StateError{Kind: vfs.StateNoRecall})
	a.do(putFH(h), delegReturn4(sid)).want(t, "A's DELEGRETURN met by StateNoRecall", nfs4OK, fault)

	if got := recorded(t, n.metrics, "adapter_unmapped_errors_total", "nfs4") - unmapped; got != 0 {
		t.Errorf("StateNoRecall counted %v unmapped errors, want none: its row maps it", got)
	}
}
