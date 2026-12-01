package v4

import (
	"bytes"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
)

// ctlArgs is BACKCHANNEL_CTL4args: the program and each callback_sec_parms4.
func ctlArgs(program uint32, secs ...[]byte) []byte {
	return append(words(program, uint32(len(secs))), slices.Concat(secs...)...)
}

// BACKCHANNEL_CTL replaces how the client is called, its program and its
// credential, with one Connect that registers the callbacks again, and leaves
// the connections bound to the back channel as they were: the first AUTH_SYS
// entry is taken (RFC 8881 section 18.33.3).
func TestBackchannelCtlReplacesTheCallback(t *testing.T) {
	s := newSeqNode(t, 1, false)
	sess, first := backSession(t, s)
	was := bytes.Clone(sess.Back.Cred)

	r := s.named(s.call, new(protocol.Bound), sess)
	got := s.member(
		t,
		opBackchannelCtl,
		r,
		ctlArgs(callbackProgram+7, secSys(2000), secSys(3000)),
		connects,
	)
	wantStatus(t, got, statusOK)

	if sess.Back.Program != callbackProgram+7 {
		t.Errorf(
			"the back channel's program is %#x, want %#x",
			sess.Back.Program,
			callbackProgram+7,
		)
	}

	if bytes.Equal(sess.Back.Cred, was) || len(sess.Back.Cred) == 0 {
		t.Errorf(
			"the back channel's credential is %x, want the new AUTH_SYS one, not %x",
			sess.Back.Cred,
			was,
		)
	}

	if !sess.Back.Has(first.Conn) {
		t.Error("the connection bound to the back channel was dropped")
	}
}

// Parameters the node cannot call under change nothing and make no Connect: a
// list with an RPCSEC_GSS entry in it, alone or beside AUTH_SYS ones, is
// NFS4ERR_NOENT, an empty list NFS4ERR_INVAL, and a session with no back channel NFS4ERR_INVAL.
func TestBackchannelCtlRefusesWhatCannotBeCalled(t *testing.T) {
	s := newSeqNode(t, 1, false)
	sess, first := backSession(t, s)
	was := bytes.Clone(sess.Back.Cred)
	b := new(protocol.Bound)

	for _, c := range []struct {
		name string
		sess *protocol.Session
		args []byte
		want uint32
	}{
		{"gss only", sess, ctlArgs(callbackProgram+7, secGSS()), statusNoEnt},
		{"gss first", sess, ctlArgs(callbackProgram+7, secGSS(), secSys(2000)), statusNoEnt},
		{"gss last", sess, ctlArgs(callbackProgram+7, secSys(2000), secGSS()), statusNoEnt},
		{"empty", sess, ctlArgs(callbackProgram + 7), statusInval},
		{"no back channel", s.sess, ctlArgs(callbackProgram+7, secSys(2000)), statusInval},
	} {
		got := s.member(t, opBackchannelCtl, s.named(s.call, b, c.sess), c.args, refuse)
		if len(got) < headLen || status(got) != c.want {
			t.Errorf("%s: answered %x, want status %d", c.name, got, c.want)
		}
	}

	if sess.Back.Program != callbackProgram || !bytes.Equal(sess.Back.Cred, was) ||
		!sess.Back.Has(first.Conn) {
		t.Errorf("a refusal changed the back channel: %+v", sess.Back)
	}
}

// A session the call names that the node does not hold is NFS4ERR_BADSESSION.
func TestBackchannelCtlOfAnEndedSession(t *testing.T) {
	s := newSeqNode(t, 1, false)
	sess, _ := backSession(t, s)

	s.sessions.End(sess.ID)

	r := s.named(s.call, new(protocol.Bound), sess)
	got := s.member(t, opBackchannelCtl, r, ctlArgs(callbackProgram, secSys(2000)), refuse)

	if len(got) < headLen || status(got) != statusBadSession {
		t.Errorf("answered %x, want status %d", got, statusBadSession)
	}
}
