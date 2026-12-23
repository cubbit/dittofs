package nfs

import (
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/cb"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
)

// grantBudget is how many delegations one client holds before the service
// asks it to return some, and budgetKeep what it asks the client to keep:
// half (RFC 21 section 5.3).
const (
	grantBudget = 4096
	budgetKeep  = grantBudget / 2
)

// A client offered a delegation on each of 4,096 files reads no
// CB_RECALL_ANY before the 4,096th OPEN, and after it exactly one, keeping
// 2,048 read and write delegations; its 4,097th OPEN is offered
// OPEN_DELEGATE_NONE and sends it no other callback (RFC 21 section 5.3, RFC
// 8881 section 20.6). Catches a client at its budget never asked to return
// delegations, asked for the wrong count, asked again on each further OPEN,
// and the budget overrun.
func TestLoopbackGrantBudgetSendsOneRecallAny(t *testing.T) {
	n := newCallbackNode(t)
	// The service's record of 4,096 OPENs, which nothing here reads, is
	// dropped before the leak check weighs the heap.
	defer n.mem.Reset()

	n.user("alice", aliceUID)
	a := n.delegated(t, aliceUID)

	// A's OPENs go on a connection of their own, bound to its session for
	// the fore channel alone, so the callback, sent on the back channel
	// while the OPEN that started it is answered, is never read as its reply.
	sess, ok := n.reg.Get(a.sess)
	if !ok {
		t.Fatal("the node holds no session of A")
	}

	fore := *a
	fore.c = client(t, n.addr)
	bindOK(t, fore.c, sess, bindFore)

	opened := func(i int) uint32 {
		name := fmt.Sprintf("f%d", i)
		n.file(name, nil)
		typ, _, _ := fore.openOffered(n.mem.Store.Root, name, "oa", shareAccessRead)

		return typ
	}

	for i := 1; i < grantBudget; i++ {
		if typ := opened(i); typ != delegateRead {
			t.Fatalf("A's OPEN %d offered delegation type %d, want a read one", i, typ)
		}
	}

	nothingRead(t, a.c)

	if typ := opened(grantBudget); typ != delegateRead {
		t.Fatalf("A's OPEN %d offered delegation type %d, want a read one", grantBudget, typ)
	}

	rec := callOn(t, a.c, "A")

	s := shift(rec)
	if len(rec) != cbcAnyMask+2*wire.XDRUnit+s {
		t.Fatalf("the callback holds %d bytes, want one CB_RECALL_ANY of one mask word", len(rec))
	}

	op := binary.BigEndian.Uint32(rec[cbcSecondOp+s:])
	keep := binary.BigEndian.Uint32(rec[cbcAnyKeep+s:])

	mask := binary.BigEndian.Uint32(rec[cbcAnyMask+wire.XDRUnit+s:])
	if op != cb.OpRecallAny || keep != budgetKeep || mask != recallReadWrite {
		t.Errorf(
			"callback op %d keeping %d with mask %#x, want CB_RECALL_ANY keeping %d with %#x",
			op,
			keep,
			mask,
			budgetKeep,
			recallReadWrite,
		)
	}

	r := okReply(t, rec, 0)
	binary.BigEndian.PutUint32(r[cbrRecallOp:], cb.OpRecallAny)
	answer(t, a.c, r)

	if typ := opened(grantBudget + 1); typ != delegateNone {
		t.Errorf(
			"A's OPEN past its budget offered delegation type %d, want OPEN_DELEGATE_NONE",
			typ,
		)
	}

	nothingRead(t, a.c)
}
