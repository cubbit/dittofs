package nfs

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/nfs/ops/cb"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// RecallAny through each value a Connect registered: a 4.1 client's, from
// the first CREATE_SESSION, a second one binding the back channel and a
// BIND_CONN_TO_SESSION, sends CB_RECALL_ANY keeping what the service asks,
// of read and write delegations; a 4.0 client's, from SETCLIENTID_CONFIRM,
// answers nil and sends nothing (RFC 21 section 5.3; RFC 8881 section 20.6).
func TestRecallAnyKeepsWhatTheServiceAsks(t *testing.T) {
	n := newCallbackNode(t)

	a := client(t, n.addr)

	rep, err := a.Do(within(t), exchangeIDCall(t, plainUID))
	if err != nil {
		t.Fatal(err)
	}

	cl := binary.BigEndian.Uint64(rep.Body[replyClientID:])
	seq := binary.BigEndian.Uint32(rep.Body[replySeqID:])

	if _, err := a.Do(within(t), createSessionCall(plainUID, cl, seq)); err != nil {
		t.Fatal(err)
	}

	first := n.last(t)

	rep, err = a.Do(within(t), backSessionCall(plainUID, cl, seq+1, 1, flavourNone, nil))
	if err != nil || len(rep.Body) != createReplyLen {
		t.Fatalf("the second CREATE_SESSION answered %x (%v)", rep.Body, err)
	}

	sess, ok := n.reg.Get(protocol.SessionID(rep.Body[replySession : replySession+16]))
	if !ok {
		t.Fatal("the node holds no session of the second CREATE_SESSION")
	}

	n.held = append(n.held, sess.Client)
	second := n.last(t)

	b := client(t, n.addr)
	bindOK(t, b, sess, bindBack)
	bound := n.last(t)

	v40 := n.client40(plainUID+1, "v40", 4)
	confirmed := n.last(t)

	for _, tc := range []struct {
		name string
		v    vfs.Callbacks
	}{
		{"first CREATE_SESSION", first},
		{"CREATE_SESSION binding the back channel", second},
		{"BIND_CONN_TO_SESSION", bound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.v.RecallAny(within(t), anyKeep); err != nil {
				t.Fatalf("RecallAny answered %v, want nil", err)
			}

			rec := callOn(t, b, "B, bound last")
			s := shift(rec)

			if len(rec) != cbcAnyMask+2*wire.XDRUnit+s {
				t.Fatalf(
					"the callback holds %d bytes, want one CB_RECALL_ANY of one mask word",
					len(rec),
				)
			}

			op := binary.BigEndian.Uint32(rec[cbcSecondOp+s:])
			keep := binary.BigEndian.Uint32(rec[cbcAnyKeep+s:])
			words := binary.BigEndian.Uint32(rec[cbcAnyMask+s:])
			mask := binary.BigEndian.Uint32(rec[cbcAnyMask+wire.XDRUnit+s:])

			if op != cb.OpRecallAny || keep != anyKeep || words != 1 || mask != recallReadWrite {
				t.Errorf(
					"the callback is operation %d keeping %d with %d mask words %#x, "+
						"want CB_RECALL_ANY keeping %d with 1 mask word %#x",
					op,
					keep,
					words,
					mask,
					anyKeep,
					recallReadWrite,
				)
			}

			r := okReply(t, rec, 0)
			binary.BigEndian.PutUint32(r[cbrRecallOp:], cb.OpRecallAny)
			answer(t, b, r)
		})
	}

	t.Run("SETCLIENTID_CONFIRM", func(t *testing.T) {
		if err := confirmed.RecallAny(within(t), anyKeep); err != nil {
			t.Errorf("RecallAny of an NFSv4.0 client answered %v, want nil", err)
		}

		nothingRead(t, b)
		nothingRead(t, v40.c)
	})
}

// Revoked of a grant or of the client by an administrator ends nothing: the
// session still answers SEQUENCE and a recall still goes on its connection
// (RFC 21 section 5.1).
func TestRevokedKeepsSessionsAndBackChannel(t *testing.T) {
	n := newCallbackNode(t)
	c, p, v := n.peer(t, 1)
	g, h := n.grant(t, p.sess, "f")

	for i, reason := range []vfs.RevokeReason{vfs.RevokedGrant, vfs.RevokedByAdmin} {
		v.Revoked(within(t), vfs.Revocation{
			Client: p.sess.Client,
			Grant:  g.ID,
			Reason: reason,
		})

		p.sequence(t, c)

		mustRecall(t, v, g, h)

		rec := readCall(t, c)
		wantSlotSeq(t, "the recall", rec, 0, uint32(i+1))
		answer(t, c, recallReply(t, rec, 0))
	}
}

// With the client answering nothing, every method returns well inside a 1 s
// context: the recalls once queued, the rest at once (RFC 20 section 3.3).
func TestCallbacksReturnWithTheClientSilent(t *testing.T) {
	n := newCallbackNode(t)
	c, p, v := n.peer(t, 2)
	g, h := n.grant(t, p.sess, "f")

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	sent, err := v.RecallGrant(ctx, vfs.SessionRef{}, nil, g, h, vfs.GrantNone)
	if !sent || err != nil || ctx.Err() != nil {
		t.Errorf(
			"RecallGrant answered %t, %v (context %v), want sent before the context ended",
			sent,
			err,
			ctx.Err(),
		)
	}

	if err := v.RecallAny(ctx, anyKeep); err != nil || ctx.Err() != nil {
		t.Errorf(
			"RecallAny answered %v (context %v), want nil before the context ended",
			err,
			ctx.Err(),
		)
	}

	if err := v.Notify(ctx, vfs.WatchID{}, nil); err != nil {
		t.Errorf("Notify answered %v, want nil", err)
	}

	if refused, err := v.LockWaitOver(ctx, vfs.LockWaiter{}, true); refused || err != nil {
		t.Errorf("LockWaitOver answered %t, %v, want neither refused nor an error", refused, err)
	}

	v.Revoked(ctx, vfs.Revocation{
		Client: p.sess.Client,
		Reason: vfs.RevokedGrant,
	})

	if ctx.Err() != nil {
		t.Errorf(
			"the methods returned once the context ended (%v), want them back before",
			ctx.Err(),
		)
	}

	readCall(t, c)
	readCall(t, c)
}

// Notify sends nothing: NFS registers no watch (RFC 21 section 5.3).
func TestNotifySendsNothing(t *testing.T) {
	n := newCallbackNode(t)
	c, _, v := n.peer(t, 1)

	if err := v.Notify(within(t), vfs.WatchID{}, nil); err != nil {
		t.Errorf("Notify answered %v, want nil", err)
	}

	nothingRead(t, c)
}

// An NFSv4 client's lock wait ends with nothing sent, neither refused nor an
// error: the client polls, and no CB_NOTIFY_LOCK goes out (RFC 21 section
// 5.5).
func TestLockWaitOverSendsNothingForNFSv4(t *testing.T) {
	n := newCallbackNode(t)
	c, _, v := n.peer(t, 1)

	if refused, err := v.LockWaitOver(within(t), vfs.LockWaiter{}, true); refused || err != nil {
		t.Errorf("LockWaitOver answered %t, %v, want neither refused nor an error", refused, err)
	}

	nothingRead(t, c)
}
