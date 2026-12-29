package gsstest

import (
	"bytes"
	"context"
	"encoding/asn1"
	"errors"
	"fmt"
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/gss"
)

// The OIDs a client offers: Kerberos's and the one Windows sends first for it,
// NTLM's, and NEGOEX's, a mechanism the acceptor does not have.
var (
	OIDKerberos       = asn1.ObjectIdentifier{1, 2, 840, 113554, 1, 2, 2}
	OIDLegacyKerberos = asn1.ObjectIdentifier{1, 2, 840, 48018, 1, 2, 2}
	OIDNTLM           = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 311, 2, 2, 10}
	OIDNegoEx         = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 311, 2, 2, 30}

	oidSPNEGO = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 2}
)

// The states an acceptor's NegToken says (RFC 4178 §4.2.2).
const (
	StateCompleted  = 0
	StateIncomplete = 1
	StateRequestMIC = 3
)

// NegToken is a negotiation token's fields (RFC 4178 §4.2).
type NegToken struct {
	Mechs []asn1.ObjectIdentifier // the list, in a client's first token alone
	State int                     // an acceptor's
	Mech  asn1.ObjectIdentifier   // the one the acceptor chose, in its first token alone
	Token []byte                  // the mechanism's own, nil for none
	MIC   []byte                  // the mechListMIC, nil for none
}

type negTokenInit struct {
	MechTypes   []asn1.ObjectIdentifier `asn1:"explicit,tag:0"`
	MechToken   []byte                  `asn1:"explicit,optional,tag:2"`
	MechListMIC []byte                  `asn1:"explicit,optional,tag:3"`
}

type negTokenResp struct {
	ResponseToken []byte `asn1:"explicit,optional,tag:2"`
	MechListMIC   []byte `asn1:"explicit,optional,tag:3"`
}

type acceptorResp struct {
	NegState      asn1.Enumerated       `asn1:"explicit,tag:0"`
	SupportedMech asn1.ObjectIdentifier `asn1:"explicit,optional,tag:1"`
	ResponseToken []byte                `asn1:"explicit,optional,tag:2"`
	MechListMIC   []byte                `asn1:"explicit,optional,tag:3"`
}

// First is the token as a client's first, in RFC 2743 §3.1's framing.
func (t NegToken) First() ([]byte, error) {
	oid, err := asn1.Marshal(oidSPNEGO)
	if err != nil {
		return nil, err
	}
	init, err := asn1.MarshalWithParams(negTokenInit{MechTypes: t.Mechs, MechToken: t.Token, MechListMIC: t.MIC}, "explicit,tag:0")
	if err != nil {
		return nil, err
	}
	return asn1.Marshal(asn1.RawValue{Class: asn1.ClassApplication, IsCompound: true, Bytes: append(oid, init...)})
}

// Later is the token as a client's later one, which says no state, as Samba's
// client leaves it out.
func (t NegToken) Later() ([]byte, error) {
	return asn1.MarshalWithParams(negTokenResp{ResponseToken: t.Token, MechListMIC: t.MIC}, "explicit,tag:1")
}

// ParseNegToken reads an acceptor's token, which must say its state.
func ParseNegToken(b []byte) (NegToken, error) {
	var r acceptorResp
	rest, err := asn1.UnmarshalWithParams(b, &r, "explicit,tag:1")
	if err != nil {
		return NegToken{}, fmt.Errorf("gsstest: an acceptor's token %x: %w", b, err)
	}
	if len(rest) != 0 {
		return NegToken{}, fmt.Errorf("gsstest: %d bytes after an acceptor's token %x", len(rest), b)
	}
	return NegToken{State: int(r.NegState), Mech: r.SupportedMech, Token: r.ResponseToken, MIC: r.MechListMIC}, nil
}

// Initiator is a mechanism as SPNEGO's initiator drives it: KerberosInitiator
// or NTLMInitiator.
type Initiator interface {
	Step(ctx context.Context, in []byte) (out []byte, done bool, err error)
	Context() *gss.Context
}

// Offer is one entry of the client's list. With no Mechanism the client names it
// and has no token for it.
type Offer struct {
	OID       asn1.ObjectIdentifier
	Mechanism Initiator
}

// SPNEGOInitiator is the client that offers a list of mechanisms and follows the
// acceptor's choice. Like Samba's, it sends the mechListMIC whenever it has a
// key to make it with, and checks the acceptor's.
type SPNEGOInitiator struct {
	// Edit, when set, changes each token before it is sent, the MIC made: a
	// client that is broken, or an attacker on the path.
	Edit func(*NegToken)

	offers  []Offer
	list    []byte    // its MechTypeList, which the MICs cover
	mech    Initiator // the one the acceptor chose
	over    bool      // mech is done
	signed  bool      // it sent its MIC
	checked bool      // it checked the acceptor's
	need    bool      // it needs the acceptor's
	ctx     *gss.Context
}

// SPNEGO is the initiator of offers, in the client's order of preference.
func SPNEGO(offers ...Offer) *SPNEGOInitiator { return &SPNEGOInitiator{offers: offers} }

// Step answers its first token to the first call, on no token, and is done once
// the acceptor says it completed. It answers no token then.
func (i *SPNEGOInitiator) Step(ctx context.Context, in []byte) ([]byte, bool, error) {
	if i.list == nil {
		return i.first(ctx)
	}
	r, err := ParseNegToken(in)
	if err != nil {
		return nil, false, err
	}
	var t NegToken
	if i.mech == nil {
		at := slices.IndexFunc(i.offers, func(o Offer) bool { return o.OID.Equal(r.Mech) })
		if at < 0 || i.offers[at].Mechanism == nil {
			return nil, false, fmt.Errorf("gsstest: the acceptor chose %v", r.Mech)
		}
		i.mech, i.need = i.offers[at].Mechanism, r.State == StateRequestMIC
		if len(r.Token) == 0 && r.State != StateCompleted { // it asks for this mechanism's first token
			if t.Token, i.over, err = i.mech.Step(ctx, nil); err != nil {
				return nil, false, err
			}
			return i.send(t, NegToken.Later)
		}
	} else if r.Mech != nil {
		return nil, false, errors.New("gsstest: a mechanism chosen twice")
	}
	if !i.over {
		if t.Token, i.over, err = i.mech.Step(ctx, r.Token); err != nil {
			return nil, false, err
		}
	}
	if r.MIC != nil {
		if !i.over {
			return nil, false, errors.New("gsstest: the acceptor's MIC before there is a key")
		}
		if err := i.mech.Context().VerifyMIC(i.list, r.MIC); err != nil {
			return nil, false, fmt.Errorf("gsstest: the acceptor's MIC: %w", err)
		}
		i.checked = true
	}
	if r.State == StateCompleted {
		if !i.over || i.need && !i.checked {
			return nil, false, errors.New("gsstest: completed with a token or a MIC still due")
		}
		i.ctx = i.mech.Context()
		return nil, true, nil
	}
	if i.over && !i.signed {
		if t.MIC, err = i.mech.Context().MIC(i.list); err != nil {
			return nil, false, err
		}
		i.signed = true
	}
	return i.send(t, NegToken.Later)
}

func (i *SPNEGOInitiator) first(ctx context.Context) ([]byte, bool, error) {
	var t NegToken
	for _, o := range i.offers {
		t.Mechs = append(t.Mechs, o.OID)
	}
	var err error
	if i.list, err = asn1.Marshal(t.Mechs); err != nil {
		return nil, false, err
	}
	if m := i.offers[0].Mechanism; m != nil {
		if t.Token, _, err = m.Step(ctx, nil); err != nil {
			return nil, false, err
		}
	}
	return i.send(t, NegToken.First)
}

func (i *SPNEGOInitiator) send(t NegToken, as func(NegToken) ([]byte, error)) ([]byte, bool, error) {
	t.Token, t.MIC = bytes.Clone(t.Token), bytes.Clone(t.MIC)
	if i.Edit != nil {
		i.Edit(&t)
	}
	out, err := as(t)
	return out, false, err
}

// Context is the chosen mechanism's, once the acceptor completed.
func (i *SPNEGOInitiator) Context() *gss.Context { return i.ctx }
