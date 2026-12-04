package v4

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// The statuses DESTROY_SESSION, DESTROY_CLIENTID and BIND_CONN_TO_SESSION answer
// that no other test file names (RFC 8881 section 15.1), written out so no test
// reads them back from the code.
const (
	statusClientBusy = 10074 // NFS4ERR_CLIENTID_BUSY
	statusNotOnlyOp  = 10081 // NFS4ERR_NOT_ONLY_OP
)

var (
	// disconnects names a request due the one Disconnect that ends the last
	// session of its client.
	disconnects = adaptertest.Expect{Call: vfs.OpDisconnect}
	// destroys names a DESTROY_CLIENTID due the service's Destroy.
	destroys = adaptertest.Expect{Call: vfs.OpDestroy}
)

// retrier is the node's retrier as a test holds it: the calls it was handed,
// run by the test when it chooses, never on a timer.
type retrier struct {
	mu    sync.Mutex
	calls []func(ctx context.Context) error
}

func (r *retrier) Retry(call func(ctx context.Context) error) {
	r.mu.Lock()

	defer r.mu.Unlock()

	r.calls = append(r.calls, call)
}

func (r *retrier) held() int {
	r.mu.Lock()

	defer r.mu.Unlock()

	return len(r.calls)
}

// run runs the oldest call the retrier holds, and drops it where it answered
// nil, as the node's retrier does.
func (r *retrier) run(t *testing.T) error {
	t.Helper()

	return r.runIn(t, t.Context())
}

// runIn is run under ctx, the context the node's retrier cancels at its Stop.
func (r *retrier) runIn(t *testing.T, ctx context.Context) error {
	t.Helper()

	r.mu.Lock()

	if len(r.calls) == 0 {
		r.mu.Unlock()
		t.Fatal("the retrier holds no call")
	}

	call := r.calls[0]
	r.mu.Unlock()

	err := call(ctx)
	if err == nil {
		r.mu.Lock()
		r.calls = r.calls[1:]
		r.mu.Unlock()
	}

	return err
}

// member runs the operation code over r and answers its result bytes.
func (s *seqNode) member(
	t *testing.T,
	code uint32,
	r *core.Request,
	a []byte,
	e adaptertest.Expect,
) []byte {
	t.Helper()

	return nfsharness.Member(t, s.rn, s.members, code, r, a, e)
}

// lone is a request on the connection whose list is b, for a COMPOUND whose
// only operation is the one the test runs, as Route lays it on the call.
func (s *seqNode) lone(call vfs.Call, b *protocol.Bound) *core.Request {
	r := request(call, b)
	r.Level = core.NeedsNegotiated
	r.State.(*protocol.State).Sole = true

	return r
}

// behind is a request on the connection whose list is b, for a COMPOUND with
// no SEQUENCE and more than one operation, as Route lays it on the call: Sole
// is not set.
func (s *seqNode) behind(call vfs.Call, b *protocol.Bound) *core.Request {
	r := s.lone(call, b)
	r.State.(*protocol.State).Sole = false

	return r
}

// named is a request on the connection whose list is b, for a COMPOUND whose
// first operation is a SEQUENCE that named sess, as Route lays it on the call.
func (s *seqNode) named(call vfs.Call, b *protocol.Bound, sess *protocol.Session) *core.Request {
	r := request(call, b)
	r.Call.Client, r.Call.Session = sess.Client, sess.Ref
	r.Level = core.NeedsSession
	r.State.(*protocol.State).SeqFirst = true

	return r
}

// bound is a connection's list with sess bound to it.
func (s *seqNode) bound(t *testing.T, sess *protocol.Session) *protocol.Bound {
	t.Helper()

	b := new(protocol.Bound)
	if !s.sessions.Bind(sess, b) {
		t.Fatal("the registry did not bind the session")
	}

	return b
}

// destroyArgs is DESTROY_SESSION4args, with extra bytes after it where the
// COMPOUND carries operations after the member: PUTROOTFH's code.
func destroyArgs(id protocol.SessionID, more bool) []byte {
	b := append([]byte(nil), id[:]...)
	if more {
		b = append(b, words(24)...)
	}

	return b
}

// clientArg is DESTROY_CLIENTID4args.
func clientArg(cl vfs.ClientID) []byte {
	return binary.BigEndian.AppendUint64(nil, uint64(cl))
}

// held fails t unless the registry holds sess still.
func (s *seqNode) held(t *testing.T, sess *protocol.Session, want bool) {
	t.Helper()

	if _, got := s.sessions.Get(sess.ID); got != want {
		t.Errorf("the registry holds the session %v, want %v", got, want)
	}
}

// The first of a client's two sessions to end calls nothing on the service and
// leaves the client's other session working; the second, its last, sends one
// Disconnect with Last, the node entry's Gen and the session's reference: the
// service stops listing the node, so the client can be destroyed. A last
// Disconnect sent for the first session would end the client's state under its
// other session.
func TestDestroySessionDisconnectsOnlyTheLastSession(t *testing.T) {
	s := newSeqNode(t, 1, false)
	second := reclaimSecond(t, s)

	b := s.bound(t, s.sess)
	s.sessions.Bind(second, b)

	got := s.member(t, opDestroySession, s.lone(s.call, b), destroyArgs(s.sess.ID, false), refuse)
	wantStatus(t, got, statusOK)
	s.held(t, s.sess, false)
	s.held(t, second, true)

	if !s.sessions.Holds(s.cl) {
		t.Error("the node holds no session of the client after its first ended")
	}

	rec, err := s.rn.Mem.Record(t.Context(), s.call, s.cl)
	if err != nil {
		t.Fatal(err)
	}

	got = s.member(
		t,
		opDestroySession,
		s.lone(s.call, b),
		destroyArgs(second.ID, false),
		disconnects,
	)
	wantStatus(t, got, statusOK)

	if s.sessions.Holds(s.cl) {
		t.Error("the node holds a session of the client after its last ended")
	}

	var sent []vfstest.Mutation

	for _, m := range s.rn.Rec.Calls() {
		if m.Op == vfs.OpDisconnect {
			sent = append(sent, m)
		}
	}

	if len(sent) < 1 {
		t.Fatalf("the service saw no Disconnect: %v", s.rn.Rec.Ops())
	}

	last := sent[len(sent)-1]
	if !last.End.Last || last.End.Gen != rec.Reach.Gen || last.Session != second.Ref {
		t.Errorf(
			"the Disconnect was %+v, want Last, Gen %d and the second session's reference",
			last,
			rec.Reach.Gen,
		)
	}
}

// A client whose last session ended, and that the node no longer lists, can be
// destroyed: DESTROY_CLIENTID is refused while the node holds a session of it,
// and answered once the last one is gone, by the service's one Destroy.
func TestDestroyClientIDFollowsItsLastSession(t *testing.T) {
	s := newSeqNode(t, 1, false)
	b := s.bound(t, s.sess)

	got := s.member(t, opDestroyClientID, s.lone(s.call, b), clientArg(s.cl), refuse)
	wantStatus(t, got, statusClientBusy)

	got = s.member(
		t,
		opDestroySession,
		s.lone(s.call, b),
		destroyArgs(s.sess.ID, false),
		disconnects,
	)
	wantStatus(t, got, statusOK)

	if ops := s.rn.Rec.Ops(); len(ops) != 1 || ops[0] != vfs.OpDisconnect {
		t.Errorf("the service saw %v, want one Disconnect", ops)
	}

	got = s.member(t, opDestroyClientID, s.lone(s.call, b), clientArg(s.cl), destroys)
	wantStatus(t, got, statusOK)

	if ops := s.rn.Rec.Ops(); len(ops) != 1 || ops[0] != vfs.OpDestroy {
		t.Errorf("the service saw %v, want one Destroy", ops)
	}

	if _, err := s.rn.Mem.Record(t.Context(), s.call, s.cl); !errors.Is(
		err,
		&vfs.StateError{Kind: vfs.StateStaleClient},
	) {
		t.Errorf("the client's record answered %v, want stale: the client is gone", err)
	}
}

// A client holding an open sends DESTROY_SESSION then DESTROY_CLIENTID: the
// destroy is NFS4ERR_CLIENTID_BUSY, the open being the client ID's, which the
// session's end leaves alone (RFC 8881 sections 18.37.3 and 18.50.3). The open
// serves a READ from the client's next session; once it is closed and that
// session has ended, the client is destroyed (RFC 21 section 5.1).
func TestDestroySessionKeepsTheClientsOpens(t *testing.T) {
	s := newSeqNode(t, 1, false)
	b := s.bound(t, s.sess)
	h := newFile(t, s.rn, "f", vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})

	on := s.call
	on.Client, on.Session = s.cl, s.sess.Ref
	ref := opened(t, s.rn, on, h)

	got := s.member(t, opDestroySession, s.lone(s.call, b), destroyArgs(s.sess.ID, false), disconnects)
	wantStatus(t, got, statusOK)

	got = s.member(t, opDestroyClientID, s.lone(s.call, b), clientArg(s.cl), destroys)
	wantStatus(t, got, statusClientBusy)

	second := reclaimSecond(t, s)
	on.Session = second.Ref

	got = member(t, s.rn, on, 1, h, codeRead, readArgsOf(quote(ref.State), 0, 4), adaptertest.Expect{})
	if statusOf(got) != statusOK {
		t.Fatalf("READ through the open from the next session answered %x, want NFS4_OK", got)
	}

	if _, err := s.rn.Mem.Close(t.Context(), on, ref, vfs.Seqs{}); err != nil {
		t.Fatalf("Close from the next session: %v", err)
	}

	b = s.bound(t, second)
	got = s.member(t, opDestroySession, s.lone(s.call, b), destroyArgs(second.ID, false), disconnects)
	wantStatus(t, got, statusOK)

	got = s.member(t, opDestroyClientID, s.lone(s.call, b), clientArg(s.cl), destroys)
	wantStatus(t, got, statusOK)
}

// A Disconnect that fails leaves the session ended and the reply OK: the client
// asked for its end and it happened. The node's retrier repeats the Disconnect
// until the service answers, the whole call handed over, the record read again
// at each try; a transient answer is repeated, and the success leaves no node
// listed.
func TestDestroySessionRepeatsAFailedDisconnect(t *testing.T) {
	s := newSeqNode(t, 1, false)
	rt := new(retrier)
	s.h.Retry = rt.Retry
	b := s.bound(t, s.sess)

	s.rn.Faults.Fail(vfs.OpDisconnect, &vfs.Delay{Cause: vfs.DelayResources})

	got := s.member(
		t,
		opDestroySession,
		s.lone(s.call, b),
		destroyArgs(s.sess.ID, false),
		disconnects,
	)
	wantStatus(t, got, statusOK)
	s.held(t, s.sess, false)

	if n := rt.held(); n != 1 {
		t.Fatalf("the retrier holds %d calls, want 1", n)
	}

	s.rn.Faults.Fail(vfs.OpDisconnect, &vfs.Delay{Cause: vfs.DelayConflict})

	if err := rt.run(t); err == nil {
		t.Fatal("a repeat whose Disconnect failed answered nil, so the retrier would drop it")
	}

	if err := rt.run(t); err != nil {
		t.Fatalf("a repeat the service answered answered %v, want nil", err)
	}

	rec, err := s.rn.Mem.Record(t.Context(), s.call, s.cl)
	if err != nil {
		t.Fatal(err)
	}

	if len(rec.Reach.Sessions) != 0 {
		t.Errorf("the record lists %v, want no node", rec.Reach.Sessions)
	}

	if n := rt.held(); n != 0 {
		t.Fatalf("the retrier holds %d calls after the success, want none", n)
	}

	s.h.ends.mu.Lock()

	left := len(s.h.ends.cur)

	s.h.ends.mu.Unlock()

	if left != 0 {
		t.Errorf("the adapter still numbers %d endings after the success, want none", left)
	}
}

// A client the service forgot is no failure: the Disconnect answered stale
// inline is not repeated, and a repeat that finds the record gone, or that the
// node holds a session of the client again, answers nil and stops.
func TestDestroySessionStopsOnAGoneClientOrANewSession(t *testing.T) {
	t.Run("stale inline", func(t *testing.T) {
		s := newSeqNode(t, 1, false)
		rt := new(retrier)
		s.h.Retry = rt.Retry
		b := s.bound(t, s.sess)

		s.rn.Faults.Fail(vfs.OpDisconnect, &vfs.StateError{Kind: vfs.StateStaleClient})

		got := s.member(
			t,
			opDestroySession,
			s.lone(s.call, b),
			destroyArgs(s.sess.ID, false),
			disconnects,
		)
		wantStatus(t, got, statusOK)

		if n := rt.held(); n != 0 {
			t.Errorf("the retrier holds %d calls, want none for a client already gone", n)
		}
	})

	t.Run("stale on the repeat", func(t *testing.T) {
		s := newSeqNode(t, 1, false)
		rt := new(retrier)
		s.h.Retry = rt.Retry

		var logged bytes.Buffer

		s.h.Log = slog.New(slog.NewTextHandler(&logged, nil))
		b := s.bound(t, s.sess)

		s.rn.Faults.Fail(vfs.OpDisconnect, &vfs.Delay{Cause: vfs.DelayResources})

		got := s.member(
			t,
			opDestroySession,
			s.lone(s.call, b),
			destroyArgs(s.sess.ID, false),
			disconnects,
		)
		wantStatus(t, got, statusOK)

		if err := s.rn.Mem.Store.Store.Clients().Delete(t.Context(), s.cl); err != nil {
			t.Fatal(err)
		}

		if err := rt.run(t); err != nil {
			t.Errorf("a repeat over a gone client answered %v, want nil", err)
		}

		if out := logged.String(); out != "" {
			t.Errorf("a repeat over a gone client logged %q, want nothing: it is no refusal", out)
		}
	})

	t.Run("a new session", func(t *testing.T) {
		s := newSeqNode(t, 1, false)
		rt := new(retrier)
		s.h.Retry = rt.Retry
		b := s.bound(t, s.sess)

		s.rn.Faults.Fail(vfs.OpDisconnect, &vfs.Delay{Cause: vfs.DelayResources})

		got := s.member(
			t,
			opDestroySession,
			s.lone(s.call, b),
			destroyArgs(s.sess.ID, false),
			disconnects,
		)
		wantStatus(t, got, statusOK)

		reclaimSecond(t, s)

		before := len(s.rn.Rec.Ops())

		if err := rt.run(t); err != nil {
			t.Errorf("a repeat over a client with a new session answered %v, want nil", err)
		}

		if after := len(s.rn.Rec.Ops()); after != before {
			t.Errorf(
				"the repeat sent %d calls, want none: the node holds a session again",
				after-before,
			)
		}
	})
}

// A Disconnect refused for good is reported once, in the log, and not
// repeated: the retrier is told it is done. The line names no client, which
// the owner's name would identify.
func TestDestroySessionLogsAPermanentFailureOnce(t *testing.T) {
	s := newSeqNode(t, 1, false)
	rt := new(retrier)
	s.h.Retry = rt.Retry

	var logged bytes.Buffer

	s.h.Log = slog.New(slog.NewTextHandler(&logged, nil))
	b := s.bound(t, s.sess)

	s.rn.Faults.Fail(vfs.OpDisconnect, &vfs.Delay{Cause: vfs.DelayResources})

	got := s.member(
		t,
		opDestroySession,
		s.lone(s.call, b),
		destroyArgs(s.sess.ID, false),
		disconnects,
	)
	wantStatus(t, got, statusOK)

	s.rn.Faults.Fail(vfs.OpDisconnect, vfs.ErrInvalid)

	if err := rt.run(t); err != nil {
		t.Fatalf("a repeat refused for good answered %v, want nil: nothing is left to try", err)
	}

	out := logged.String()
	if n := strings.Count(out, "level=ERROR"); n != 1 {
		t.Errorf("the log holds %d error lines, want 1: %q", n, out)
	}

	if strings.Contains(out, "client=") || strings.Contains(out, "c1") {
		t.Errorf("the log names the client: %q", out)
	}
}

// A repeat that a newer ending of the same client overtook does nothing: its
// Disconnect would end the client under the newer one.
func TestDestroySessionRepeatStopsWhenOvertaken(t *testing.T) {
	s := newSeqNode(t, 1, false)
	rt := new(retrier)
	s.h.Retry = rt.Retry
	b := s.bound(t, s.sess)

	s.rn.Faults.Fail(vfs.OpDisconnect, &vfs.Delay{Cause: vfs.DelayResources})

	got := s.member(
		t,
		opDestroySession,
		s.lone(s.call, b),
		destroyArgs(s.sess.ID, false),
		disconnects,
	)
	wantStatus(t, got, statusOK)

	second := reclaimSecond(t, s)
	b2 := s.bound(t, second)

	s.rn.Faults.Fail(vfs.OpDisconnect, &vfs.Delay{Cause: vfs.DelayResources})

	got = s.member(
		t,
		opDestroySession,
		s.lone(s.call, b2),
		destroyArgs(second.ID, false),
		disconnects,
	)
	wantStatus(t, got, statusOK)

	if n := rt.held(); n != 2 {
		t.Fatalf("the retrier holds %d calls, want 2", n)
	}

	before := len(s.rn.Rec.Ops())

	if err := rt.run(t); err != nil {
		t.Fatalf("the overtaken repeat answered %v, want nil", err)
	}

	if after := len(s.rn.Rec.Ops()); after != before {
		t.Errorf("the overtaken repeat sent %d calls, want none", after-before)
	}
}

// A later listing of this node that arrives while the first Disconnect is on
// its way is not left behind: the Disconnect is sent again at the newer Gen,
// until the node's entry is gone.
func TestDestroySessionDisconnectFollowsANewerEntry(t *testing.T) {
	s := newSeqNode(t, 1, false)
	b := s.bound(t, s.sess)

	left := s.rn.Faults.Hold(vfs.OpDisconnect)
	done := make(chan error, 1)

	go func() {
		r := s.lone(s.call, b)
		r.State.(*protocol.State).Last = true

		_, err := s.h.DestroySession(t.Context(), r, destroySessionArgs{SessionID: s.sess.ID})
		done <- err
	}()

	waitReached(t, left)

	rec, err := s.rn.Mem.Record(t.Context(), s.call, s.cl)
	if err != nil {
		t.Fatal(err)
	}

	later, err := s.rn.Mem.AddSession(t.Context(), s.call, s.cl, rec.Adapter, rec.Adapter)
	if err != nil {
		t.Fatal(err)
	}

	left.Release()

	if err := waitDone(t, done, "DESTROY_SESSION"); err != nil {
		t.Fatal(err)
	}

	var sent []vfs.SessionEnd

	for _, m := range s.rn.Rec.Calls() {
		if m.Op == vfs.OpDisconnect {
			sent = append(sent, m.End)
		}
	}

	if len(sent) != 2 || sent[1].Gen != later.Reach.Gen || !sent[1].Last {
		t.Errorf(
			"the service saw %+v, want a second Last at the later Gen, %d",
			sent,
			later.Reach.Gen,
		)
	}

	end, err := s.rn.Mem.Record(t.Context(), s.call, s.cl)
	if err != nil {
		t.Fatal(err)
	}

	if len(end.Reach.Sessions) != 0 {
		t.Errorf("the record lists %v, want no node", end.Reach.Sessions)
	}
}

// DESTROY_SESSION that a SEQUENCE named the same session of must be the last
// operation of its COMPOUND: one after it is NFS4ERR_NOT_ONLY_OP and the session
// is not ended. Naming another session, it ends that one only from a connection
// bound to it: another is NFS4ERR_CONN_NOT_BOUND and the session stays (RFC 8881
// section 18.37.3). As the last operation it ends its own.
func TestDestroySessionPositionAfterSequence(t *testing.T) {
	s := newSeqNode(t, 1, false)
	other := reclaimSecond(t, s)
	b := s.bound(t, s.sess)

	got := s.member(
		t,
		opDestroySession,
		s.named(s.call, b, s.sess),
		destroyArgs(s.sess.ID, true),
		refuse,
	)
	wantStatus(t, got, statusNotOnlyOp)
	s.held(t, s.sess, true)

	got = s.member(
		t,
		opDestroySession,
		s.named(s.call, b, s.sess),
		destroyArgs(other.ID, true),
		refuse,
	)
	wantStatus(t, got, statusConnNotBound)
	s.held(t, other, true)

	if !s.sessions.Bind(other, b) {
		t.Fatal("the registry did not bind the second session")
	}

	got = s.member(
		t,
		opDestroySession,
		s.named(s.call, b, s.sess),
		destroyArgs(other.ID, true),
		refuse,
	)
	wantStatus(t, got, statusOK)
	s.held(t, other, false)
	s.held(t, s.sess, true)

	got = s.member(
		t,
		opDestroySession,
		s.named(s.call, b, s.sess),
		destroyArgs(s.sess.ID, false),
		disconnects,
	)
	wantStatus(t, got, statusOK)
	s.held(t, s.sess, false)
}

// Without a SEQUENCE the operation must be the COMPOUND's only one, and on a
// connection bound to the session: another connection's DESTROY_SESSION is
// NFS4ERR_CONN_NOT_BOUND, and one with operations after it NFS4ERR_NOT_ONLY_OP,
// each leaving the session held. An unknown ID is NFS4ERR_BADSESSION.
func TestDestroySessionWithoutSequence(t *testing.T) {
	s := newSeqNode(t, 1, false)
	b := s.bound(t, s.sess)

	got := s.member(t, opDestroySession, s.behind(s.call, b), destroyArgs(s.sess.ID, false), refuse)
	wantStatus(t, got, statusNotOnlyOp)

	got = s.member(
		t,
		opDestroySession,
		s.lone(s.call, new(protocol.Bound)),
		destroyArgs(s.sess.ID, false),
		refuse,
	)
	wantStatus(t, got, statusConnNotBound)
	s.held(t, s.sess, true)

	got = s.member(
		t,
		opDestroySession,
		s.lone(s.call, b),
		destroyArgs(protocol.SessionID{9}, false),
		refuse,
	)
	wantStatus(t, got, statusBadSession)
	s.held(t, s.sess, true)
}

// Under SP4_MACH_CRED only the machine that made the client ends its session:
// another principal is NFS4ERR_WRONG_CRED, so is the owner's principal whose
// call does not prove the machine (no ticket, or no integrity), and the session
// stays held; the owner proved ends it. The refusal holds whether or not the
// client named the operation in must_enforce.
func TestDestroySessionUnderMachineCredentials(t *testing.T) {
	for name, enforce := range map[string][]uint32{
		"named in must_enforce": {0, 1 << 12}, // operation 44 is bit 12 of word 1
		"not named":             {0},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSeqNodeEnforcing(t, 1, true, enforce, &clock{})
			b := s.bound(t, s.sess)

			other := alice(t, s.rn)
			other.Identity.Protection = vfs.ProtectionIntegrity

			unproved := s.call
			unproved.Identity.Proof = vfs.ProofNone

			plainOwner := s.call
			plainOwner.Identity.Protection = vfs.ProtectionNone

			for who, call := range map[string]vfs.Call{
				"another principal": other,
				"no proof":          unproved,
				"no integrity":      plainOwner,
			} {
				got := s.member(
					t,
					opDestroySession,
					s.lone(call, b),
					destroyArgs(s.sess.ID, false),
					refuse,
				)
				if len(got) < headLen || status(got) != statusWrongCred {
					t.Errorf("%s: answered %x, want status %d", who, got, statusWrongCred)
				}

				s.held(t, s.sess, true)
			}

			got := s.member(
				t,
				opDestroySession,
				s.lone(s.call, b),
				destroyArgs(s.sess.ID, false),
				disconnects,
			)
			wantStatus(t, got, statusOK)
			s.held(t, s.sess, false)
		})
	}
}

// A session of a client with no machine protection is ended by any principal:
// the check is the client's own.
func TestDestroySessionWithoutProtectionAnyPrincipal(t *testing.T) {
	s := newSeqNode(t, 1, false)
	b := s.bound(t, s.sess)

	got := s.member(
		t,
		opDestroySession,
		s.lone(alice(t, s.rn), b),
		destroyArgs(s.sess.ID, false),
		disconnects,
	)
	wantStatus(t, got, statusOK)
	s.held(t, s.sess, false)
}

// The three operations that end or bind are the table's, with the roles the
// drain needs: the two that end are releases, which a draining node still
// serves, and the binds are refused by it.
func TestTheEndingRowsAndTheirRoles(t *testing.T) {
	members := Table(&Handlers{}).Ops[wire.ProcCompound].Members

	for code, want := range map[uint32]core.Role{
		opDestroySession:    core.RoleRelease,
		opDestroyClientID:   core.RoleRelease,
		opBindConnToSession: core.RoleNone,
		opBackchannelCtl:    core.RoleNone,
	} {
		row := members.Ops[code]
		if row == nil || row.Role != want ||
			row.Versions != (core.Range{First: 1, Last: lastMinor}) {
			t.Errorf("row %d is %+v, want role %v from minor 1", code, row, want)
		}
	}
}

// A connection that sees many sessions come and go keeps no ID of an ended one:
// each DESTROY_SESSION takes its session off the connection's list, and the
// lease's expiry takes every session of the client off. A list that kept the
// IDs would grow without bound on a connection that lives for days. Each round
// makes the next session before it ends the one before, so the client always
// holds one and no round calls the service.
func TestEndedSessionsLeaveNoIDOnTheConnection(t *testing.T) {
	s := newSeqNode(t, 1, false)
	b := s.bound(t, s.sess)
	cur := s.sess

	for range 64 {
		next := reclaimSecond(t, s)
		s.seq++

		if !s.sessions.Bind(next, b) {
			t.Fatal("the registry did not bind the session")
		}

		got := s.member(t, opDestroySession, s.lone(s.call, b), destroyArgs(cur.ID, false), refuse)
		wantStatus(t, got, statusOK)

		cur = next
	}

	if ids := b.IDs(); len(ids) != 1 || ids[0] != cur.ID {
		t.Errorf("the connection lists %d sessions after 64 ended, want the one left", len(ids))
	}

	// the connection its CREATE_SESSION came on, and this one
	if n := s.sessions.Conns(cur); n != 2 {
		t.Errorf("the session left has %d connections, want 2", n)
	}

	for range 3 {
		next := reclaimSecond(t, s)
		s.seq++

		if !s.sessions.Bind(next, b) {
			t.Fatal("the registry did not bind the session")
		}
	}

	s.sessions.EndClient(s.cl)

	if ids := b.IDs(); len(ids) != 0 {
		t.Errorf(
			"the connection lists %d sessions after the client's lease ended, want none",
			len(ids),
		)
	}
}

// A Disconnect the service refuses for good at the first try is reported once
// in the log and never handed to the retrier: a repeat cannot change the
// answer (only a transient failure is retried). The
// reply is still OK, the session is ended. Catches a permanent answer that is
// repeated for ever.
func TestDestroySessionDoesNotRetryAPermanentInlineFailure(t *testing.T) {
	s := newSeqNode(t, 1, false)
	rt := new(retrier)
	s.h.Retry = rt.Retry

	var logged bytes.Buffer

	s.h.Log = slog.New(slog.NewTextHandler(&logged, nil))
	b := s.bound(t, s.sess)

	s.rn.Faults.Fail(vfs.OpDisconnect, vfs.ErrInvalid)

	got := s.member(
		t,
		opDestroySession,
		s.lone(s.call, b),
		destroyArgs(s.sess.ID, false),
		disconnects,
	)
	wantStatus(t, got, statusOK)

	if n := rt.held(); n != 0 {
		t.Errorf("the retrier was handed %d calls, want none for a permanent answer", n)
	}

	if n := strings.Count(logged.String(), "level=ERROR"); n != 1 {
		t.Errorf("the log holds %d error lines, want 1: %q", n, logged.String())
	}
}

// The retrier repeats a Disconnect only for an answer the next try may not see:
// the service asking to try again or unreachable. A client the service forgot
// is a success, and any other answer is the service's for good, so it is
// reported once and not repeated. Catches an answer that is repeated for ever
// or one that is dropped while the service is only busy.
func TestDestroySessionRepeatsOnlyATransientAnswer(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nothing", nil, false},
		{"delay", &vfs.Delay{Cause: vfs.DelayResources}, true},
		{"unavailable", vfs.ErrUnavailable, true},
		{"io", vfs.ErrIO, false},
		{"canceled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, false},
		{"stale client", &vfs.StateError{Kind: vfs.StateStaleClient}, false},
		{"busy client", &vfs.StateError{Kind: vfs.StateClientBusy}, false},
		{"another", errors.New("refused"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := transient(tc.err); got != tc.want {
				t.Errorf("transient(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// A repeat whose client record lists a newer Gen than the ending read decides
// again at that Gen while the adapter serves, and ends once the adapter has
// stopped: a Connect since then lists a session another adapter holds, which a
// stopped adapter must not disconnect (RFC 20 section 3.2). A stopped adapter
// still repeats at the Gen it read, until the service takes it: only a newer
// Gen ends the repeats.
func TestDestroySessionRepeatFollowsANewerGenOnlyWhileTheAdapterServes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stopped bool
		newer   bool
	}{
		{"serving", false, true},
		{"stopped", true, true},
		{"stopped at the same Gen", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSeqNode(t, 1, false)
			rt := new(retrier)
			s.h.Retry = rt.Retry
			b := s.bound(t, s.sess)

			s.rn.Faults.Fail(vfs.OpDisconnect, &vfs.Delay{Cause: vfs.DelayResources})

			got := s.member(
				t,
				opDestroySession,
				s.lone(s.call, b),
				destroyArgs(s.sess.ID, false),
				disconnects,
			)
			wantStatus(t, got, statusOK)

			rec, err := s.rn.Mem.Record(t.Context(), s.call, s.cl)
			if err != nil {
				t.Fatal(err)
			}

			later := rec

			if tc.newer {
				var err error

				later, err = s.rn.Mem.AddSession(
					t.Context(),
					s.call,
					s.cl,
					rec.Adapter,
					rec.Adapter,
				)
				if err != nil {
					t.Fatal(err)
				}

				if later.Reach.Gen == rec.Reach.Gen {
					t.Fatalf("the later entry kept the Gen %d", rec.Reach.Gen)
				}
			}

			s.h.Stopped = func() bool {
				return tc.stopped
			}

			s.rn.Rec.Reset()

			if err := rt.run(t); err != nil {
				t.Fatalf("the repeat answered %v, want nil", err)
			}

			var sent []vfs.SessionEnd

			for _, m := range s.rn.Rec.Calls() {
				if m.Op == vfs.OpDisconnect {
					sent = append(sent, m.End)
				}
			}

			if tc.stopped && tc.newer {
				if len(sent) != 0 {
					t.Errorf("a stopped adapter sent %+v, want no Disconnect", sent)
				}

				return
			}

			if len(sent) != 1 || sent[0].Gen != later.Reach.Gen || !sent[0].Last {
				t.Errorf(
					"the service saw %+v, want one Last at the later Gen %d",
					sent,
					later.Reach.Gen,
				)
			}
		})
	}
}

// A Disconnect that a stopped adapter sent answers a newer Gen, a Connect
// having listed the client again while it ran: the adapter does not send a
// second one at that Gen, which would end a session it cannot see. A serving
// adapter decides again at the newer Gen.
func TestDestroySessionRepeatStopsAtANewerGenTheServiceReturnsOnceStopped(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stopped bool
		want    int
	}{
		{"serving", false, 2},
		{"stopped", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSeqNode(t, 1, false)
			rt := new(retrier)
			s.h.Retry = rt.Retry
			b := s.bound(t, s.sess)

			s.rn.Faults.Fail(vfs.OpDisconnect, &vfs.Delay{Cause: vfs.DelayResources})

			got := s.member(
				t,
				opDestroySession,
				s.lone(s.call, b),
				destroyArgs(s.sess.ID, false),
				disconnects,
			)
			wantStatus(t, got, statusOK)

			rec, err := s.rn.Mem.Record(t.Context(), s.call, s.cl)
			if err != nil {
				t.Fatal(err)
			}

			s.rn.Rec.Reset()

			hold := s.rn.Faults.Hold(vfs.OpDisconnect)
			done := make(chan error, 1)

			go func() {
				done <- rt.run(t)
			}()

			select {
			case <-hold.Reached():
			case <-time.After(10 * time.Second):
				t.Fatal("the repeat sent no Disconnect")
			}

			later, err := s.rn.Mem.AddSession(t.Context(), s.call, s.cl, rec.Adapter, rec.Adapter)
			if err != nil {
				t.Fatal(err)
			}

			if later.Reach.Gen == rec.Reach.Gen {
				t.Fatalf("the later entry kept the Gen %d", rec.Reach.Gen)
			}

			s.h.Stopped = func() bool {
				return tc.stopped
			}

			hold.Release()

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("the repeat answered %v, want nil", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the repeat did not end")
			}

			var sent []vfs.SessionEnd

			for _, m := range s.rn.Rec.Calls() {
				if m.Op == vfs.OpDisconnect {
					sent = append(sent, m.End)
				}
			}

			if len(sent) != tc.want {
				t.Fatalf("the service saw %+v, want %d Disconnects", sent, tc.want)
			}

			if tc.want == 2 && sent[1].Gen != later.Reach.Gen {
				t.Errorf(
					"the second Disconnect is at Gen %d, want %d",
					sent[1].Gen,
					later.Reach.Gen,
				)
			}
		})
	}
}

// A repeat the retrier's Stop cut is not a refusal: the service's answer to a
// cancelled call is returned to the retrier, which drops it, and the log holds
// no line saying the end of a session failed.
func TestDestroySessionRepeatCutByStopIsNotLogged(t *testing.T) {
	s := newSeqNode(t, 1, false)
	rt := new(retrier)
	s.h.Retry = rt.Retry

	var logged bytes.Buffer

	s.h.Log = slog.New(slog.NewTextHandler(&logged, nil))
	b := s.bound(t, s.sess)

	s.rn.Faults.Fail(vfs.OpDisconnect, &vfs.Delay{Cause: vfs.DelayResources})

	got := s.member(
		t,
		opDestroySession,
		s.lone(s.call, b),
		destroyArgs(s.sess.ID, false),
		disconnects,
	)
	wantStatus(t, got, statusOK)

	s.rn.Faults.Fail(vfs.OpDisconnect, context.Canceled)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := rt.runIn(t, ctx); err == nil {
		t.Error("a repeat the retrier cut answered nil, want the error so it is not taken for done")
	}

	if logged.Len() != 0 {
		t.Errorf("the log holds %q, want nothing", logged.String())
	}
}
