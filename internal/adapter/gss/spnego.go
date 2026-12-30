package gss

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// The mechanisms' OIDs in DER, tag and length included, beside krb5OID:
// SPNEGO's own, 1.3.6.1.5.5.2; the Kerberos one that Windows 2000 truncated and
// Windows still offers first, 1.2.840.48018.1.2.2 (MS-SPNG 3.1.5.2); and
// NTLM's, 1.3.6.1.4.1.311.2.2.10.
var (
	spnegoOID    = []byte{0x06, 0x06, 0x2b, 0x06, 0x01, 0x05, 0x05, 0x02}
	krb5LegacyID = []byte{0x06, 0x09, 0x2a, 0x86, 0x48, 0x82, 0xf7, 0x12, 0x01, 0x02, 0x02}
	ntlmOID      = []byte{0x06, 0x0a, 0x2b, 0x06, 0x01, 0x04, 0x01, 0x82, 0x37, 0x02, 0x02, 0x0a}
)

// The negState of a NegTokenResp (RFC 4178 §4.2.2).
const (
	negCompleted  byte = 0
	negIncomplete byte = 1
	negRequestMIC byte = 3
)

// The DER tags of a negotiation token. derContext is [0], constructed: a
// choice's or a field's own is its number more.
const (
	derOctets     byte = 0x04
	derOID        byte = 0x06
	derEnumerated byte = 0x0a
	derString     byte = 0x1b // GeneralString
	derSequence   byte = 0x30
	derContext    byte = 0xa0
	derManyOctets byte = 0x1f // a tag whose number is in the octets after it
)

const derTagLen = 1 // of every tag but one of derManyOctets

// negHint is the text every server's list carries for clients to ignore
// (MS-SPNG 2.2.1).
const negHint = "not_defined_in_RFC4178@please_ignore"

// Mechanisms is the token a server opens a sign-in with, before any client's: a
// NegTokenInit2 (MS-SPNG 2.2.1) that names the mechanisms SPNEGO has, Kerberos
// under both its OIDs and first, when kerberos says it can check a ticket, and
// NTLM. It binds neither side: the client offers a list of its own.
func Mechanisms(kerberos bool) []byte {
	list := ntlmOID
	if kerberos {
		list = slices.Concat(krb5LegacyID, krb5OID, ntlmOID)
	}
	b := appendDER(nil, derContext, appendDER(nil, derSequence, list))
	hint := appendDER(nil, derContext, appendDER(nil, derString, []byte(negHint)))
	b = appendDER(b, derContext+3, appendDER(nil, derSequence, hint))
	b = appendDER(nil, derContext, appendDER(nil, derSequence, b))
	return appendDER(nil, tagInitialContextToken, slices.Concat(spnegoOID, b))
}

// SPNEGO is the acceptor that agrees on Kerberos or NTLM with the client, as
// RFC 4178 has it with MS-SPNG's changes, and delegates the sign-in to it with
// the same arguments as NTLM. It takes the first mechanism of the client's list
// that it has. A client that sends NTLM's messages with no SPNEGO around them is
// answered the same way.
//
// decision: Kerberos is a mechanism the server has while it holds a key for a
// cifs service name, which is read before the first answer, the only one that
// names a mechanism (RFC 4178 §4.2.2). With none, NTLM is chosen in its place if
// the client offered it, and must then prove the list. Nothing SignIn answers is
// followed by another mechanism. Overturned if a server with no key must refuse
// NTLM to a client that offered Kerberos.
//
// The mechanism list is protected as RFC 22 §4.1 has it, by a MIC under the
// session's key. It is required when the mechanism chosen is not the first
// offered, and when an NTLM client marks that it sends MICs. One the client
// sends must verify, required or not, and gets the server's own back.
//
// decision: NTLM with no SPNEGO around it has no list to prove, and is taken
// whether or not the server has Kerberos, since the Linux client sends NTLM so.
// RFC 22 §4.1 has the reasons and what overturns it.
func SPNEGO(svc vfs.Service, step vfs.SignInStep, challenge io.Reader) Mechanism {
	return &spnego{svc: &asked{Service: svc}, step: step, rand: challenge}
}

// asked is a Service that notes whether SignIn was called, whose own record then
// says how the attempt ended.
type asked struct {
	vfs.Service
	signIn bool
}

func (a *asked) SignIn(ctx context.Context, step vfs.SignInStep) (vfs.SignInResult, error) {
	a.signIn = true
	return a.Service.SignIn(ctx, step)
}

type spnego struct {
	svc  *asked
	step vfs.SignInStep
	rand io.Reader
	over bool // no token is due: the last leg ran, or one failed

	mech  Mechanism     // the one chosen, nil before the first token
	proof vfs.ProofKind // what mech proves a user by, or what Kerberos would, had the server a key for it
	bare  bool          // the client speaks NTLM with no SPNEGO around it
	list  []byte        // the client's MechTypeList as sent, a copy, which the MIC covers
	need  bool          // the client's MIC is required, whatever the mechanism says
	ours  bool          // mech is done and the server's MIC sent: the client's is due
	ctx   *Context
}

// Step takes the client's next token. Every error is ErrLogonFailure beside its
// cause, as the mechanisms' own are, and ends the exchange with no Context. One
// that SignIn's own record doesn't tell is recorded here.
func (s *spnego) Step(ctx context.Context, in []byte) ([]byte, bool, error) {
	if s.over {
		return nil, false, spnegoFailure(errors.New("a token after the last"))
	}
	s.over = true
	out, done, err := s.next(ctx, in)
	if err != nil {
		s.record(ctx, err)
		return nil, false, spnegoFailure(err)
	}
	if s.over = done; done {
		s.ctx = s.mech.Context()
	}
	return out, done, nil
}

// record tells of an exchange that ended in err (RFC 18 §3.6), if SignIn's own
// record doesn't: that one says ok of a user it accepted, and nothing of an
// exchange that never came to it.
func (s *spnego) record(ctx context.Context, err error) {
	k := vfs.KeylessSetup{Outcome: vfs.KeylessInvalid, Client: s.step.Client, Proof: s.proof}
	switch {
	case s.mech != nil && s.mech.Context() != nil: // a null or a guest one ends the exchange, so no error follows it
		k = s.mech.Context().Refused(s.step.Client)
	case s.svc.signIn:
		return
	case errors.Is(err, vfs.ErrUnavailable):
		k.Outcome = vfs.KeylessUnavailable
	}
	s.svc.Keyless(ctx, k)
}

// next is Step on a token that is due, inside SPNEGO or bare.
func (s *spnego) next(ctx context.Context, in []byte) ([]byte, bool, error) {
	if len(in) > maxToken {
		return nil, false, fmt.Errorf("%w: a token of %d bytes", vfs.ErrInvalid, len(in))
	}
	if s.mech == nil && bytes.HasPrefix(in, ntlmSignature) {
		s.mech, s.proof, s.bare = NTLM(s.svc, s.step, s.rand), vfs.ProofSecret, true
	}
	if s.bare {
		return s.mech.Step(ctx, in)
	}
	return s.leg(ctx, in)
}

// leg is Step inside SPNEGO: the answer to the negotiation token in.
func (s *spnego) leg(ctx context.Context, in []byte) ([]byte, bool, error) {
	first := s.mech == nil
	t, err := decodeNegToken(in, first)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", vfs.ErrInvalid, err)
	}
	var chosen, out []byte // chosen is the mechanism's OID, which the first answer alone names
	if first {
		s.list = bytes.Clone(t.mechs)
		names, err := s.svc.ServerNames(ctx)
		if err != nil {
			return nil, false, fmt.Errorf("whether a key is held for Kerberos: %w", err)
		}
		if chosen, err = s.choose(names); err != nil {
			return nil, false, err
		}
	}
	// The first token is for the client's first mechanism, if there is one: a
	// client whose second is chosen sends another.
	done := s.ours
	if !done && (!first || !s.need && len(t.token) > 0) {
		if out, done, err = s.mech.Step(ctx, t.token); err != nil {
			return nil, false, err
		}
	}
	if !done {
		if t.mic != nil {
			return nil, false, errors.New("a mechListMIC before there is a key")
		}
		state := negIncomplete
		if first && s.need {
			state = negRequestMIC
		}
		return encodeNegTokenResp(state, chosen, out, nil), false, nil
	}

	c := s.mech.Context()
	if c.Proof == vfs.ProofNone { // a null or a guest session has no key to make or check a MIC with
		return encodeNegTokenResp(negCompleted, chosen, out, nil), true, nil
	}
	n, isNTLM := s.mech.(*ntlm)
	need := s.need || isNTLM && n.marksMIC
	switch {
	case t.mic == nil && need && (isNTLM || s.ours): // it was due with NTLM's last message, or after the server's own
		return nil, false, errors.New("no mechListMIC")
	case t.mic != nil && c.VerifyMIC == nil:
		return nil, false, errors.New("a mechListMIC in a context that signs nothing")
	case t.mic != nil:
		if err := c.VerifyMIC(s.list, t.mic); err != nil {
			return nil, false, fmt.Errorf("the mechListMIC: %w", err)
		}
	}
	var mic []byte
	if (need || t.mic != nil) && !s.ours {
		if mic, err = c.MIC(s.list); err != nil {
			return nil, false, err
		}
	}
	if need && t.mic == nil {
		s.ours = true
		return encodeNegTokenResp(negIncomplete, chosen, out, mic), false, nil
	}
	return encodeNegTokenResp(negCompleted, chosen, out, mic), true, nil
}

// choose takes the first mechanism of the client's list that the server names has,
// and answers its OID as the client wrote it: a Windows client refuses the other of
// Kerberos's two (MS-SPNG 3.2.5). One that is not the first offered needs the
// client's MIC. With none, the error is ErrUnavailable for a client that offered
// Kerberos, which a key would let in.
func (s *spnego) choose(names vfs.ServerNames) ([]byte, error) {
	keyless := false // the client offered Kerberos, which the server has no key for
	list, err := derWhole(s.list, derSequence)
	for i := 0; err == nil && len(list) > 0; i++ {
		var rest []byte
		if _, rest, err = derValue(list, derOID); err != nil {
			break
		}
		oid := list[:len(list)-len(rest)]
		list = rest
		isKerberos := bytes.Equal(oid, krb5OID) || bytes.Equal(oid, krb5LegacyID)
		switch {
		case isKerberos && names.Kerberos:
			s.mech, s.proof = Kerberos(s.svc, s.step), vfs.ProofTicket
		case isKerberos:
			keyless = true
			continue
		case bytes.Equal(oid, ntlmOID):
			s.mech, s.proof = NTLM(s.svc, s.step, s.rand), vfs.ProofSecret
		default:
			continue
		}
		s.need = i > 0
		return oid, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: the mechanism list: %w", vfs.ErrInvalid, err)
	}
	if keyless {
		s.proof = vfs.ProofTicket
		return nil, fmt.Errorf("%w: kerberos: no key for a cifs service name", vfs.ErrUnavailable)
	}
	return nil, errors.New("no mechanism the server has")
}

func (s *spnego) Context() *Context { return s.ctx }

// Size is the list, what the mechanism keeps, and its context, which it has while
// only the client's MIC is due.
func (s *spnego) Size() int64 {
	n := int64(len(s.list))
	if s.mech != nil {
		n += s.mech.Size() + s.mech.Context().size()
	}
	return n
}

// spnegoFailure is err as the one failure an exchange answers; a mechanism's own
// already is.
func spnegoFailure(err error) error {
	if errors.Is(err, vfs.ErrLogonFailure) {
		return err
	}
	return fmt.Errorf("%w: gss: spnego: %w", vfs.ErrLogonFailure, err)
}

// negToken is what the acceptor reads of a negotiation token (RFC 4178 §4.2),
// each field a slice of the message.
type negToken struct {
	mechs []byte // the first token's MechTypeList, tag and length included
	token []byte // the mechanism's own, empty when there is none
	mic   []byte // the mechListMIC, nil when there is none
}

// decodeNegToken is the negotiation token msg: the client's first, a NegTokenInit
// in RFC 2743 §3.1's framing, or a later one, a NegTokenResp with none. What a
// client says of its own state, its flags and any field added since RFC 4178 are
// not read. A field twice or out of order is refused.
func decodeNegToken(msg []byte, first bool) (t negToken, err error) {
	choice := derContext + 1
	if first {
		choice = derContext
		if msg, err = derWhole(msg, tagInitialContextToken); err != nil {
			return negToken{}, err
		}
		var ok bool
		if msg, ok = bytes.CutPrefix(msg, spnegoOID); !ok {
			return negToken{}, errors.New("not SPNEGO's OID")
		}
	}
	if msg, err = derWhole(msg, choice); err != nil {
		return negToken{}, err
	}
	if msg, err = derWhole(msg, derSequence); err != nil {
		return negToken{}, err
	}
	for last := byte(0); len(msg) > 0; {
		tag := msg[0]
		if tag <= last || tag&derManyOctets == derManyOctets {
			return negToken{}, fmt.Errorf("the field of tag %#02x is out of order", tag)
		}
		var field []byte
		if field, msg, err = derValue(msg, tag); err != nil {
			return negToken{}, err
		}
		switch {
		case tag == derContext && first:
			t.mechs = field
		case tag == derContext+2:
			t.token, err = derWhole(field, derOctets)
		case tag == derContext+3:
			t.mic, err = derWhole(field, derOctets)
		}
		if err != nil {
			return negToken{}, err
		}
		last = tag
	}
	if first && t.mechs == nil {
		return negToken{}, errors.New("no mechanism list")
	}
	return t, nil
}

// encodeNegTokenResp is the server's token: its state, and the mechanism's OID,
// its token and the mechListMIC, each left out when nil.
func encodeNegTokenResp(state byte, mech, token, mic []byte) []byte {
	b := appendDER(nil, derContext, appendDER(nil, derEnumerated, []byte{state}))
	if mech != nil {
		b = appendDER(b, derContext+1, mech)
	}
	if token != nil {
		b = appendDER(b, derContext+2, appendDER(nil, derOctets, token))
	}
	if mic != nil {
		b = appendDER(b, derContext+3, appendDER(nil, derOctets, mic))
	}
	return appendDER(nil, derContext+1, appendDER(nil, derSequence, b))
}

// derValue is the content of b's first element, whose tag must be tag, and what
// follows it.
func derValue(b []byte, tag byte) (value, rest []byte, err error) {
	if len(b) == 0 || b[0] != tag {
		return nil, nil, fmt.Errorf("no element of tag %#02x", tag)
	}
	n, l, err := derLength(b[derTagLen:])
	if err != nil {
		return nil, nil, err
	}
	if b = b[derTagLen+l:]; n > uint64(len(b)) {
		return nil, nil, fmt.Errorf("an element of %d bytes, %d follow", n, len(b))
	}
	return b[:n:n], b[n:], nil
}

// derWhole is derValue of an element nothing follows.
func derWhole(b []byte, tag byte) ([]byte, error) {
	value, rest, err := derValue(b, tag)
	if err == nil && len(rest) > 0 {
		return nil, fmt.Errorf("%d bytes after the element of tag %#02x", len(rest), tag)
	}
	return value, err
}

func appendDER(dst []byte, tag byte, value []byte) []byte {
	return append(appendDERLength(append(dst, tag), len(value)), value...)
}
