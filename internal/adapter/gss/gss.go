// Package gss is the GSS-API mechanisms both adapters drive: each turns a
// peer's tokens into a Context, through the service's SignIn, but for a null or
// a guest session's, which proves nothing. It holds no secret: the keytab, the
// replay cache and every check of a ticket are the authenticator's behind
// SignIn, which no adapter package imports.
package gss

import (
	"context"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// Mechanism is one GSS mechanism. Each Step consumes the peer's token and
// returns the next, until done.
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

	// MIC is RFC 4121 §4.2.6.1's MIC token over msg's parts joined in order,
	// each read where it lies: the RPCSEC_GSS verifier, and krb5i's checksum
	// over a reply whose data is a segment of its own.
	MIC func(msg ...[]byte) ([]byte, error)
	// VerifyMIC checks a peer's MIC token tok over msg: the RPCSEC_GSS
	// verifier and krb5i's checksum a client sends.
	VerifyMIC func(msg, tok []byte) error
	// Wrap is RFC 4121 §4.2.6.2's sealed Wrap token, krb5p's, built in
	// msg's array: the message follows WrapHeadroom reserved bytes, and
	// WrapTailroom more lie within msg's capacity.
	Wrap func(msg []byte) ([]byte, error)
	// Unwrap unseals a peer's Wrap token in place: the message is a slice
	// of tok.
	Unwrap func(tok []byte) ([]byte, error)
}
