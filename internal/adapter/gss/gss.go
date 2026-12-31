// Package gss is the GSS-API mechanisms both adapters drive: each turns a
// peer's tokens into a Context, through the service's SignIn, but for a null or
// a guest session's, which proves nothing. It holds no secret: the keytab, the
// replay cache and every check of a ticket are the authenticator's behind
// SignIn, which no adapter package imports.
package gss

import (
	"context"
	"net/netip"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// MaxReply is the most a Step returns: an NTLM CHALLENGE of the longest names a
// host has, some 1300 bytes, or Kerberos's AP-REP, inside SPNEGO.
const MaxReply = 4 << 10

// Mechanism is one GSS mechanism. Each Step consumes the peer's token and
// returns the next, of at most MaxReply bytes, until done.
type Mechanism interface {
	Step(ctx context.Context, in []byte) (out []byte, done bool, err error)
	Context() *Context // once done; nil before, and after a failed first Step
	// Size is the bytes it keeps while it waits for its next token, read
	// after each Step that is not the last: what Exchanges charges for it.
	Size() int64
}

// Context is what a finished exchange leaves: what it proved, and the keys.
type Context struct {
	Evidence vfs.Evidence
	// Proof is how the exchange proved it: ProofTicket by Kerberos,
	// ProofSecret by NTLM, and ProofNone for a null or a guest session, which
	// has no Evidence and no Keys. Identity answers it.
	Proof vfs.ProofKind
	// Guest is the user name a guest session's client presented. It is empty in
	// every other context, a signed-in user's too, so it tells a guest's from a
	// null session's only once Proof is ProofNone.
	Guest string
	// Keys are what SignIn returned, Session the context key, kept whole.
	// They key the context's per-message tokens and are never copied into an
	// Identity.
	Keys vfs.Keys

	// The per-message operations. Kerberos's context has all four. NTLM's has
	// the first two, for the mechanism list's MIC alone (ntlmMICs), and a null
	// or a guest session's has none.

	// MIC signs msg's parts joined in order, each read where it lies: under
	// Kerberos RFC 4121 §4.2.6.1's MIC token, for the RPCSEC_GSS verifier and
	// for krb5i's checksum over a reply whose data is a segment of its own, and
	// under NTLM MS-NLMP 3.4.4.2's signature.
	MIC func(msg ...[]byte) ([]byte, error)
	// VerifyMIC checks tok, a peer's own such token over msg: the RPCSEC_GSS
	// verifier and krb5i's checksum a client sends, and either mechanism's MIC
	// of the mechanism list.
	VerifyMIC func(msg, tok []byte) error
	// Wrap is RFC 4121 §4.2.6.2's sealed Wrap token, krb5p's, built in
	// msg's array: the message follows WrapHeadroom reserved bytes, and
	// WrapTailroom more lie within msg's capacity.
	Wrap func(msg []byte) ([]byte, error)
	// Unwrap unseals a peer's Wrap token in place: the message is a slice
	// of tok.
	Unwrap func(tok []byte) ([]byte, error)
}

// Refused is the record of a setup refused to client after SignIn accepted c's
// user (RFC 18 §3.6). Whoever refuses it reports it: SPNEGO a mechanism list
// that was not proved, and the protocol what it refuses once the exchange is
// over.
//
// decision: three setups that end after SignIn are not reported: one there is
// no room to hold, one whose client leaves before it is set
// up, and one SignIn answered with no key it can use. The first two refuse
// nothing of the user, who signs in again to have a session, and SignIn never
// does the third. Overturned if an audit must pair each sign-in with a session.
func (c *Context) Refused(client netip.Addr) vfs.KeylessSetup {
	return vfs.KeylessSetup{
		Outcome: vfs.KeylessRefused, Name: c.Evidence.Name, Client: client,
		Principal: c.Evidence.Principal, Proof: c.Proof,
	}
}

// What a context takes in memory: contextCost, itself with the key schedules of
// its per-message operations, rounded up; and each SID of its evidence.
const (
	contextCost      = 4 << 10
	sidCost          = 32 // the SID itself, before its sub-authorities
	subAuthorityCost = 4
)

// size is the bytes c takes, 0 with none: what an exchange that still waits once
// its mechanism is done keeps of it.
func (c *Context) size() int64 {
	if c == nil {
		return 0
	}
	return contextCost + int64(len(c.Keys.Session)+len(c.Keys.Subkey)+len(c.Keys.APRep)) + c.IdentitySize()
}

// IdentitySize is the bytes c takes to say who the client is, its name and its
// SIDs, which a session set up by c keeps for as long as it lasts; 0 with none.
func (c *Context) IdentitySize() int64 {
	if c == nil {
		return 0
	}
	n := len(c.Evidence.Name) + len(c.Guest)
	for _, s := range c.Evidence.SIDs {
		n += sidCost + subAuthorityCost*len(s.SubAuthorities)
	}
	for _, s := range c.Evidence.DenyOnly {
		n += sidCost + subAuthorityCost*len(s.SubAuthorities)
	}
	return int64(n)
}
