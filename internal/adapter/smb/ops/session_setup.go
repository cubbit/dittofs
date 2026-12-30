package ops

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// flagBinding is SMB2_SESSION_FLAG_BINDING, of a request (MS-SMB2 2.2.5).
const flagBinding = 0x01

// The SessionFlags of a response (MS-SMB2 2.2.6).
const (
	flagIsGuest = 0x0001
	flagIsNull  = 0x0002
)

// sessionSetupBound is the most a SESSION_SETUP's reply takes.
func sessionSetupBound(*core.Request, *sessionSetupRequest, int) (int, bool) {
	return sessionSetupLen + gss.MaxReply, true
}

// sessionSetupLen is the length of a sessionSetupResponse before its token.
const sessionSetupLen = 8

// sessionSetup runs one leg of a client's sign-in (MS-SMB2 3.3.5.5, RFC 22 §4.1).
// The first starts a session, whose ID the reply names, and the last sets it up,
// under the identity SignIn established and in its client's record, and ends the
// session the client had before it, where it names one of the same user's. A sign-in
// that fails leaves no session, and is never made a guest's or an anonymous one. A
// leg on a session that is set up already is signInAnew's.
func (h *Handlers) sessionSetup(ctx context.Context, r *core.Request, a sessionSetupRequest) (sessionSetupResponse, error) {
	st := r.State.(*protocol.State)
	switch {
	case a.Flags&flagBinding != 0:
		return sessionSetupResponse{}, fmt.Errorf("%w: a SESSION_SETUP that binds a session", core.ErrNotSupported)
	case st.Session != nil:
		return h.signInAnew(ctx, r, st, a)
	}
	on := st.Conn.Sessions
	s, token, c, err := on.SignIn(ctx, st.SessionID(), h.mechanism(r, nil), a.SecurityBuffer)
	switch {
	case errors.Is(err, core.ErrNoSession), errors.Is(err, protocol.ErrTooManySessions), errors.Is(err, gss.ErrTooManyExchanges):
		return sessionSetupResponse{}, err
	case err != nil:
		// The cause goes on as text alone: one that is a delay would have the
		// request answered as put off, and a client that failed to sign in is told
		// no more than that.
		return sessionSetupResponse{}, fmt.Errorf("%w: %v", vfs.ErrLogonFailure, err)
	case c == nil:
		st.Made(s.ID, nil)
		st.OwnBody = true // which carries the token of the leg to come
		return sessionSetupResponse{SecurityBuffer: token}, errMoreProcessing
	}

	s.Kind, s.Proof = proven(c)
	held, n := protocol.Held{Session: s}, st.Conn.Negotiated.Load()
	if s.Kind == protocol.SessionAuthenticated {
		key := protocol.NewSessionKey(c.Keys.Session)
		held.Signer, held.Sealer = key.Signer(n, st.Preauth()), key.Sealer(n, st.Preauth())
	}
	if s.Kind != protocol.SessionNull { // which opens no file, so it has no client
		call := r.Call
		call.Identity.Proof, call.Identity.Evidence = c.Proof, c.Evidence
		if s.Client, err = h.Clients.Join(ctx, call, s, n.Client.GUID); err != nil {
			_ = on.End(ctx, s.ID, false) // one in setup has nothing at the service, so this waits for nothing
			if s.Kind == protocol.SessionAuthenticated {
				h.VFS.Keyless(ctx, s.Proof.Refused(r.Conn.Remote())) // since SignIn's own record says ok
			}
			return sessionSetupResponse{}, fmt.Errorf("%w: %v", errNoRecord, err)
		}
	}
	if a.PreviousSessionID != 0 {
		on.EndPrevious(ctx, a.PreviousSessionID, s)
	}
	if !on.SetUp(held) {
		h.Clients.End(context.WithoutCancel(ctx), s, false)
		return sessionSetupResponse{}, core.ErrNoSession
	}
	st.Made(s.ID, held.Signer)
	r.Conn.Established()
	h.recordKeyless(ctx, r, s, true)
	return sessionSetupResponse{SessionFlags: sessionFlags[s.Kind], SecurityBuffer: token}, nil
}

// signInAnew runs one leg of a sign-in on the session st's request runs on, which
// renews the proof of who it is (RFC 22 §4.1, RFC 18 §3.8). The last leg puts the
// identity it established in the place of the session's, for every request that
// starts after it, and leaves the session its keys, its trees and its opens. It must
// be the same user's, or a guest's or an anonymous one as the session is. Any other,
// and one that fails, ends the session as a LOGOFF does, so that no session outlives
// a failed proof.
//
// decision: a leg there is no room to hold for the next, or for the groups the last
// one names, leaves the session as it was, since no proof failed. Overturned if RFC 22 has a busy server end the
// sessions it cannot renew.
func (h *Handlers) signInAnew(ctx context.Context, r *core.Request, st *protocol.State, a sessionSetupRequest) (sessionSetupResponse, error) {
	on, s := st.Conn.Sessions, *st.Session
	token, c, err := on.SignInAnew(ctx, s.ID, h.mechanism(r, &s.Proof.Evidence), a.SecurityBuffer)
	switch {
	case errors.Is(err, gss.ErrTooManyExchanges):
		return sessionSetupResponse{}, err
	case err != nil: // whose cause goes on as text alone, as sessionSetup's does
		err = fmt.Errorf("%w: %v", vfs.ErrLogonFailure, err)
	case c == nil:
		st.OwnBody = true // the token, as a first sign-in's
		return sessionSetupResponse{SecurityBuffer: token}, errMoreProcessing
	default:
		kind, user := s.Kind, s.Proof.Evidence.Principal
		s.Kind, s.Proof = proven(c)
		same := s.Kind == kind && s.Proof.Evidence.Principal == user
		h.recordKeyless(ctx, r, &s, same)
		if !same {
			err = fmt.Errorf("%w: a session signed in anew as another user", vfs.ErrAccess)
		}
	}
	if err != nil {
		_ = on.End(ctx, s.ID, true) // which fails only where it has ended already
		return sessionSetupResponse{}, err
	}
	if err := on.Renew(&s); err != nil {
		return sessionSetupResponse{}, err
	}
	st.Session = &s
	if a.PreviousSessionID != 0 {
		on.EndPrevious(ctx, a.PreviousSessionID, &s)
	}
	return sessionSetupResponse{SessionFlags: sessionFlags[s.Kind], SecurityBuffer: token}, nil
}

// mechanism makes the server's side of a sign-in by r's client. current is what the
// session it renews has proven, nil for a new one.
func (h *Handlers) mechanism(r *core.Request, current *vfs.Evidence) func() gss.Mechanism {
	return func() gss.Mechanism {
		return gss.SPNEGO(h.VFS, vfs.SignInStep{
			Service: vfs.ServiceCIFS, Transport: vfs.TransportSMB, Client: r.Conn.Remote(), Context: current,
		}, rand.Reader)
	}
}

// proven is the kind of the session that a sign-in established c for, and c without
// its keys, which nothing needs once the session has its own.
func proven(c *gss.Context) (protocol.SessionKind, *gss.Context) {
	kind := protocol.SessionAuthenticated
	switch {
	case c.Proof != vfs.ProofNone:
	case c.Guest != "":
		kind = protocol.SessionGuest
	default:
		kind = protocol.SessionNull
	}
	return kind, &gss.Context{Evidence: c.Evidence, Proof: c.Proof, Guest: c.Guest}
}

// sessionFlags is the SessionFlags that tell a client the kind of its session.
var sessionFlags = map[protocol.SessionKind]uint16{
	protocol.SessionGuest: flagIsGuest,
	protocol.SessionNull:  flagIsNull,
}

// recordKeyless records a finished sign-in of s where SignIn's own record does not say
// how it ended (RFC 18 §3.6): one that proved no user, since it made no SignIn, as s's
// kind if it was accepted; and one that proved a user and was refused all the same. One
// that fails before it is finished is on the mechanism's record.
func (h *Handlers) recordKeyless(ctx context.Context, r *core.Request, s *protocol.Session, accepted bool) {
	k := vfs.KeylessSetup{Outcome: vfs.KeylessInvalid, Client: r.Conn.Remote()}
	switch {
	case s.Kind == protocol.SessionAuthenticated && accepted:
		return
	case s.Kind == protocol.SessionAuthenticated:
		k = s.Proof.Refused(k.Client)
	case !accepted:
		k.Proof = vfs.ProofSecret // NTLM's, which alone makes a guest or an anonymous one
	case s.Kind == protocol.SessionGuest:
		k.Outcome, k.Name = vfs.KeylessGuest, s.Proof.Guest
	default:
		k.Outcome = vfs.KeylessAnonymous
	}
	h.VFS.Keyless(ctx, k)
}

// sessionSetupRequest is MS-SMB2 2.2.5's SESSION_SETUP request. Its security
// buffer is one token of the sign-in, of any length its two-byte field can say.
type sessionSetupRequest struct {
	_                 uint16 `smb2:"size=25"`
	Flags             uint8
	SecurityMode      uint8
	Capabilities      uint32
	_                 uint32 // Channel
	_                 uint16 `smb2:"name=SecurityBufferOffset"`
	_                 uint16 `smb2:"name=SecurityBufferLength"`
	PreviousSessionID uint64
	SecurityBuffer    []byte `smb2:"offset=SecurityBufferOffset,len=SecurityBufferLength,max=65535"`
}

// sessionSetupResponse is MS-SMB2 2.2.6's SESSION_SETUP response, whose token
// may be empty.
type sessionSetupResponse struct {
	_              uint16 `smb2:"size=9,empty"`
	SessionFlags   uint16
	_              uint16 `smb2:"name=SecurityBufferOffset"`
	_              uint16 `smb2:"name=SecurityBufferLength"`
	SecurityBuffer []byte `smb2:"offset=SecurityBufferOffset,len=SecurityBufferLength,max=65535"`
}
