package gss

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
// Client and the bytes of all three messages, which SignIn checks: it computes
// no proof itself, and NTLMv1 and LM responses are SignIn's to refuse.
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
	a, err := decodeAuthenticate(in)
	if err != nil {
		return nil, false, ntlmFailure(fmt.Errorf("%w: %w", vfs.ErrInvalid, err))
	}
	a.Negotiate, a.Challenge = n.negotiate, n.challenge
	step := n.step
	step.NTLM = a
	res, err := n.svc.SignIn(ctx, step)
	if err != nil {
		return nil, false, ntlmFailure(err)
	}
	n.ctx = &Context{Evidence: res.Identity.Evidence, Proof: vfs.ProofSecret, Keys: res.Keys}
	return nil, true, nil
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
