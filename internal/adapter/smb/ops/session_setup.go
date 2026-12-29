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

// maxServerToken is the most a server's token takes: an NTLM CHALLENGE of the
// longest names a host has, some 1300 bytes, or a Kerberos AP-REP.
const maxServerToken = 4 << 10

// sessionSetupBound is the most a SESSION_SETUP's reply takes.
func sessionSetupBound(*core.Request, *sessionSetupRequest, int) (int, bool) {
	return sessionSetupLen + maxServerToken, true
}

// sessionSetupLen is the length of a sessionSetupResponse before its token.
const sessionSetupLen = 8

// sessionSetup runs one leg of a client's sign-in (MS-SMB2 3.3.5.5, RFC 22 §4.1).
// The first starts a session, whose ID the reply names, and the last sets it up,
// under the identity SignIn established and in its client's record, and ends the
// session the client had before it, where it names one of the same user's. A sign-in
// that fails leaves no session, and is never made a guest's or an anonymous one.
func (h *Handlers) sessionSetup(ctx context.Context, r *core.Request, a sessionSetupRequest) (sessionSetupResponse, error) {
	st := r.State.(*protocol.State)
	if a.Flags&flagBinding != 0 || st.Session != nil {
		return sessionSetupResponse{}, fmt.Errorf("%w: a SESSION_SETUP of a session that is set up", core.ErrNotSupported)
	}
	client := r.Conn.Remote()
	on := st.Conn.Sessions
	s, token, c, err := on.SignIn(ctx, st.SessionID(), func() gss.Mechanism {
		return gss.SPNEGO(h.VFS, vfs.SignInStep{Service: vfs.ServiceCIFS, Transport: vfs.TransportSMB, Client: client}, rand.Reader)
	}, a.SecurityBuffer)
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

	// The context without its keys: nothing needs them past this.
	s.Proof = &gss.Context{Evidence: c.Evidence, Proof: c.Proof, Guest: c.Guest}
	held, n := protocol.Held{Session: s}, st.Conn.Negotiated.Load()
	var flags uint16
	var keyless vfs.KeylessOutcome
	switch {
	case c.Proof != vfs.ProofNone:
		s.Kind = protocol.SessionAuthenticated
		key := protocol.NewSessionKey(c.Keys.Session)
		held.Signer, held.Sealer = key.Signer(n, st.Preauth()), key.Sealer(n, st.Preauth())
	case c.Guest != "":
		s.Kind, flags, keyless = protocol.SessionGuest, flagIsGuest, vfs.KeylessGuest
	default:
		s.Kind, flags, keyless = protocol.SessionNull, flagIsNull, vfs.KeylessAnonymous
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
	if c.Proof == vfs.ProofNone { // which made no SignIn, that would have recorded it
		h.VFS.Keyless(ctx, vfs.KeylessSetup{Outcome: keyless, Name: c.Guest, Client: client})
	}
	return sessionSetupResponse{SessionFlags: flags, SecurityBuffer: token}, nil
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
