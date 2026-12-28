package gss

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// maxToken is the longest token a mechanism decodes: what SESSION_SETUP's
// two-byte SecurityBufferLength can say (MS-SMB2 2.2.5).
const maxToken = 1<<16 - 1

// NTLM is the NTLM mechanism's acceptor, of two legs. It answers the client's
// NEGOTIATE with a CHALLENGE it makes itself: eight bytes read from challenge,
// crypto/rand's Reader outside tests, and the server's names, asked of svc for
// each one. The AUTHENTICATE that comes back goes to svc.SignIn with step's
// Client and the bytes of all three messages, which SignIn checks: NTLMv1 and
// LM responses are its to refuse. A null and a guest sign-in prove nothing and
// make no SignIn: their context is keyless, with NTLM turned off too.
func NTLM(svc vfs.Service, step vfs.SignInStep, challenge io.Reader) Mechanism {
	return &ntlm{svc: svc, step: step, rand: challenge}
}

type ntlm struct {
	svc  vfs.Service
	step vfs.SignInStep // its Challenge is the CHALLENGE's, once sent
	rand io.Reader
	over bool // no token is due: the last leg ran, or one failed

	// The two messages before the AUTHENTICATE, which its MIC covers, exactly
	// as they crossed the wire. negotiate is a copy, since a token's buffer is
	// its connection's again once Step returns.
	negotiate, challenge []byte
	ctx                  *Context
	marksMIC             bool // the client the context names marks its MICs
}

// Step takes the NEGOTIATE, then the AUTHENTICATE. Every error is
// ErrLogonFailure beside its cause, as Kerberos's Step has it, and ends the
// exchange with no Context: a message it cannot read is ErrInvalid, and an
// error of ServerNames, SignIn or the challenge's source is wrapped as it is.
func (n *ntlm) Step(ctx context.Context, in []byte) ([]byte, bool, error) {
	if n.over {
		return nil, false, ntlmFailure(errors.New("a token after the last"))
	}
	n.over = true
	if len(in) > maxToken {
		return nil, false, ntlmFailure(fmt.Errorf("%w: a token of %d bytes", vfs.ErrInvalid, len(in)))
	}
	if n.challenge == nil {
		out, err := n.offer(ctx, in)
		if err != nil {
			return nil, false, ntlmFailure(err)
		}
		n.over = false
		return out, false, nil
	}
	a, lm, err := decodeAuthenticate(in)
	if err != nil {
		return nil, false, ntlmFailure(fmt.Errorf("%w: %w", vfs.ErrInvalid, err))
	}
	a.Negotiate, a.Challenge = n.negotiate, n.challenge
	if n.ctx, err = n.accept(ctx, a, lm); err != nil {
		return nil, false, ntlmFailure(err)
	}
	return nil, true, nil
}

// accept is the context of the AUTHENTICATE a, whose LM response is lm. It
// tells a null and a guest sign-in from every other as RFC 22 §4.1 does, and
// every other but one is SignIn's to answer: a response with no user name,
// refused here and recorded, since SignIn never sees it. Whoever sets a null
// or a guest session up records it.
//
// decision: guest with an empty password never reaches SignIn, so an account of
// that name with no password is only ever a guest session. RFC 22 §4.1 has the
// reasons and what overturns it.
func (n *ntlm) accept(ctx context.Context, a *vfs.NTLMAuthenticate, lm []byte) (*Context, error) {
	switch {
	case a.User == "" && len(a.NTResponse) == 0 && (len(lm) == 0 || len(lm) == 1 && lm[0] == 0): // MS-NLMP 3.2.5.1.2
		return &Context{}, nil
	case a.User == "":
		n.svc.Keyless(ctx, vfs.KeylessSetup{Outcome: vfs.KeylessInvalid, Client: n.step.Client})
		return nil, errors.New("a response with no user name")
	case isGuest(a.User) && (len(a.NTResponse) == 0 || provesNoPassword(a, n.step.Challenge)):
		return &Context{Guest: a.User}, nil
	}
	step := n.step
	step.NTLM = a
	res, err := n.svc.SignIn(ctx, step)
	if err != nil {
		return nil, err
	}
	// decision: MsvAvFlags is read once SignIn has accepted the response, so
	// the bytes are the client's own and no one on the path can clear the mark.
	// Overturned if SignIn ever answers the flags it read.
	n.marksMIC = marksMIC(a.NTResponse)
	c := &Context{Evidence: res.Identity.Evidence, Proof: vfs.ProofSecret, Keys: res.Keys}
	c.MIC, c.VerifyMIC = ntlmMICs(res.Keys.Session, a.Flags)
	return c, nil
}

// isGuest reports whether user is "guest", ASCII case ignored. EqualFold also
// folds the long s to an s, but that one takes two bytes.
func isGuest(user string) bool {
	return len(user) == len("guest") && strings.EqualFold(user, "guest")
}

// noPassword is the NT hash of the empty password, MD4 of no bytes: public, so
// checking a response against it gives the adapter no secret.
var noPassword = [md5.Size]byte{0x31, 0xd6, 0xcf, 0xe0, 0xd1, 0x6a, 0xe9, 0x31, 0xb7, 0x3c, 0x59, 0xd7, 0xe0, 0xc0, 0x89, 0xc0}

// provesNoPassword reports whether a's NT response is the NTLMv2 response of
// the empty password to challenge, for a guest's name and the domain as sent
// (MS-NLMP 3.3.2).
//
// decision: a proof with no client blob after it is accepted when it matches,
// though MS-NLMP 2.2.2.8 gives every NTLMv2 response one and SignIn refuses a
// response without: an empty response gets the same guest session, so refusing
// this one would keep nobody out. Overturned if a guest session ever depends on
// what the blob holds.
func provesNoPassword(a *vfs.NTLMAuthenticate, challenge [8]byte) bool {
	if len(a.NTResponse) < md5.Size {
		return false
	}
	proof, blob := a.NTResponse[:md5.Size], a.NTResponse[md5.Size:]
	key := hmacMD5(noPassword[:], utf16LE(strings.ToUpper(a.User)+a.Domain))
	return hmac.Equal(proof, hmacMD5(key, challenge[:], blob))
}

func hmacMD5(key []byte, parts ...[]byte) []byte {
	m := hmac.New(md5.New, key)
	for _, p := range parts {
		m.Write(p)
	}
	return m.Sum(nil)
}

// offer is the CHALLENGE that answers the NEGOTIATE in, and keeps both.
func (n *ntlm) offer(ctx context.Context, in []byte) ([]byte, error) {
	flags, err := decodeNegotiate(in)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", vfs.ErrInvalid, err)
	}
	names, err := n.svc.ServerNames(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(n.rand, n.step.Challenge[:]); err != nil {
		return nil, fmt.Errorf("a challenge: %w", err)
	}
	n.negotiate = bytes.Clone(in)
	n.challenge = encodeChallenge(flags, n.step.Challenge, names, time.Now())
	return n.challenge, nil
}

func (n *ntlm) Context() *Context { return n.ctx }

// Size is the two messages it keeps for the MIC.
func (n *ntlm) Size() int64 { return int64(len(n.negotiate) + len(n.challenge)) }

// ntlmFailure is err as the one failure an exchange answers.
func ntlmFailure(err error) error {
	return fmt.Errorf("%w: gss: ntlm: %w", vfs.ErrLogonFailure, err)
}
