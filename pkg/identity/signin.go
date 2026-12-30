package identity

import (
	"context"
	"net/netip"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// Authenticator verifies one handshake round, says what the server is called
// and records the sign-ins it had no part in. Its methods are the same shape as
// vfs.Principals' of those names, so the filesystem passes them through.
//
// Before it returns, SignIn binds what it verified to one principal and sets
// Evidence.Principal; every call on that security context then acts as that
// principal, never mapping the name again. Every error it returns is one of
// vfserr.ErrLogonFailure, for a wrong credential or an account that cannot
// sign in; vfserr.ErrInvalid, for a malformed message; or
// vfserr.ErrUnavailable, for an answer that could not be decided. None of them may become a guest or
// anonymous session.
type Authenticator interface {
	SignIn(ctx context.Context, step SignInStep) (SignInResult, error)
	// ServerNames is what an NTLM CHALLENGE says the server is called, and
	// whether a NEGOTIATE names Kerberos. It is ErrUnavailable while no
	// settings are applied.
	//
	// decision: a caller reads them for each message and keeps none. A
	// settings change, a join, a leave and a change of its keytab change them
	// while the server runs, and a client's response names the computer it was
	// told, which a domain controller may refuse once it is not the machine
	// account's. Overturned if loading the State and reading the host's name
	// shows in a profile.
	ServerNames(ctx context.Context) (ServerNames, error)
	// Keyless records an SMB session setup that SignIn's own record doesn't
	// tell the end of: one the adapter answered or refused without it, and one
	// refused after it. So every sign-in is on one record. It decides nothing.
	Keyless(ctx context.Context, k KeylessSetup)
}

// KeylessSetup is an SMB session setup that left no session with a key: one the
// adapter answered or refused without SignIn, or refused after it.
type KeylessSetup struct {
	Outcome KeylessOutcome
	Name    string // a guest's user name as presented, or the name SignIn gave the user of a KeylessRefused one; empty otherwise
	Client  netip.Addr

	// Proof is what the mechanism agreed on proves a user by. ProofNone is a
	// setup refused before one was agreed on, and a null or a guest session,
	// which NTLM alone makes.
	Proof     ProofKind
	Principal entity.Principal // whom SignIn accepted, of a KeylessRefused one alone
}

// KeylessOutcome is what such a setup was answered.
type KeylessOutcome uint8

const (
	KeylessInvalid     KeylessOutcome = iota // refused without SignIn: a token that can't be read, no mechanism in common, a response with no user name, or a re-authentication that would change the session's kind
	KeylessAnonymous                         // an anonymous (null) session
	KeylessGuest                             // a guest session
	KeylessRefused                           // refused after SignIn accepted its user, as for a mechanism list that wasn't proved
	KeylessUnavailable                       // refused without SignIn, since the server can't judge it: Kerberos alone was offered and no key is held for a cifs service name
)

// ServerNames are the installation's own names: the settings' and the
// directory's from one applied state, the host's as it is at the call.
type ServerNames struct {
	Computer    string // the NetBIOS name, which a join makes the machine account's
	Domain      string // the directory's NetBIOS domain when joined, else Computer
	DNSComputer string // the host's name as its operating system reports it, without a trailing dot, or Computer in lower case when it reports none
	DNSDomain   string // the directory's realm in lower case when joined, else the host name's own domain, empty when it has none
	Joined      bool   // the installation is joined to its directory's domain
	Kerberos    bool   // a key is held for a cifs service name, so an SMB client's ticket can be checked
}

// SignInStep is one verification round: an AP-REQ for Service, or a decoded
// NTLM AUTHENTICATE with the challenge the adapter sent. NTLM's NEGOTIATE and
// CHALLENGE never reach identity: the adapter answers them and passes the
// challenge here.
type SignInStep struct {
	Kerberos  []byte            // an AP-REQ
	Service   Service           // the keytab service name a ticket is for
	Transport Transport         // the protocol the step arrived over, which the adapter sets
	NTLM      *NTLMAuthenticate // or an NTLM response to Challenge
	Challenge [8]byte
	Client    netip.Addr
	Context   *Evidence // the context's current evidence, on a re-authentication; nil otherwise
}

// Service is the keytab service name a ticket is for.
type Service uint8

const (
	ServiceNFS Service = iota + 1
	ServiceCIFS
	ServiceHost
)

// Transport is the file protocol a sign-in step arrived over. A Kerberos
// step's client-address rule applies over SMB, whatever service name its
// ticket is for, so the step names its transport apart from its Service.
type Transport uint8

const (
	TransportNFS Transport = iota + 1
	TransportSMB
)

// NTLMAuthenticate is the decoded AUTHENTICATE message the adapter's NTLM
// mechanism hands over, with the three messages' bytes kept exactly as sent
// so the MIC can be checked. It carries no decoded MIC or MsvAvFlags: identity
// reads the flags from NTResponse, which the proof authenticates, and the MIC
// from Raw, so the adapter has no unauthenticated copy to gate on.
type NTLMAuthenticate struct {
	User, Domain, Workstation       string
	NTResponse, EncryptedSessionKey []byte
	Flags                           uint32 // NegotiateFlags
	Negotiate, Challenge, Raw       []byte // the wire bytes of NEGOTIATE, CHALLENGE and this AUTHENTICATE
}

// SignInResult is an Identity with proof kind ProofSecret (NTLM) or
// ProofTicket (Kerberos) and protection ProtectionNone, which the adapter
// raises per request as its protocol's signing or sealing allows, and the
// Keys beside it, never in it.
type SignInResult struct {
	Identity Identity
	Keys     Keys
}

// Keys is what the adapter's mechanism needs for the AP-REP and for signing
// and encryption. It is never copied into an Identity. Session is the context
// key: for NTLM the exported session key; for Kerberos the acceptor's subkey
// (Subkey) when the AP-REP sends one, else the authenticator's subkey, else
// the ticket's session key, kept whole, since SMB takes its first 16 bytes or
// all 32 by the cipher. APRep is empty when the AP-REQ did not ask for mutual
// authentication, which an AP-REP answers.
type Keys struct{ Session, Subkey, APRep []byte }
