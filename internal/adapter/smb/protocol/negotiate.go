package protocol

import (
	"errors"
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
)

// errNegotiated is a NEGOTIATE on a connection that has had one. It is not
// answered and the connection closes (MS-SMB2 3.3.5.3, 3.3.5.4).
var errNegotiated = errors.New("smb: a second NEGOTIATE on the connection")

// OpMultiProtocol is the operation of an SMB1 NEGOTIATE naming "SMB 2.???",
// which its reply answers as an SMB2 NEGOTIATE (MS-SMB2 3.3.5.3.1). SMB2's
// commands are 16 bits, so none is this one.
const OpMultiProtocol = 1 << 16

// The bits of a NEGOTIATE's Capabilities the server sets (MS-SMB2 2.2.3,
// 2.2.4). It serves no DFS, no directory leases and no notifications (RFC 22
// §3.1), so their bits have no name here.
const (
	capLeasing           = 0x00000002
	capLargeMTU          = 0x00000004
	capMultiChannel      = 0x00000008
	capPersistentHandles = 0x00000010
	capEncryption        = 0x00000040
)

// SecurityMode is what the server says of signing to every client,
// SMB2_NEGOTIATE_SIGNING_ENABLED and _REQUIRED: every client signs from session
// setup on (RFC 22 §4.1).
const SecurityMode uint16 = 0x0001 | 0x0002

// The signing algorithms, by the ID a signing context names each with
// (MS-SMB2 2.2.3.1.7).
const (
	SigningHMACSHA256 SigningAlg = 0
	SigningAESCMAC    SigningAlg = 1
	SigningAESGMAC    SigningAlg = 2
)

// The ciphers, by the ID an encryption context names each with (MS-SMB2
// 2.2.3.1.2), and 0, which names none.
const (
	CipherNone      Cipher = 0
	CipherAES128CCM Cipher = 1
	CipherAES128GCM Cipher = 2
	CipherAES256CCM Cipher = 3
	CipherAES256GCM Cipher = 4
)

// The leases a connection grants: on files alone, since directory leases are
// not offered (RFC 22 §6.2).
const (
	LeaseNone LeaseKind = iota
	LeaseFile
)

// The durable handles a connection grants, each kind with those before it
// (RFC 22 §6.4).
const (
	DurableNone       DurableKind = iota
	DurableV1                     // DHnQ
	DurableV2                     // DH2Q
	DurablePersistent             // DH2Q with its persistent flag
)

// The server's order of preference on 3.1.1 (RFC 22 §3.2).
//
// decision: an AES-128 cipher comes before the AES-256 one of its mode, since Linux's
// client derives its signing key at 256 bits once an AES-256 cipher is chosen, where the
// key is of 128, and no mount of its own then passes its first signature. AES-128
// first is also the default of Windows and of Samba. Overturned by a client that must
// have AES-256 and offers both.
var (
	cipherOrder  = []Cipher{CipherAES128GCM, CipherAES256GCM, CipherAES128CCM, CipherAES256CCM}
	signingOrder = []SigningAlg{SigningAESGMAC, SigningAESCMAC}
)

// The dialects served, the highest first, and the name a setting gives each.
var (
	dialectIDs   = []uint16{wire.Dialect311, wire.Dialect302, wire.Dialect300, wire.Dialect210}
	dialectNames = []string{"3.1.1", "3.0.2", "3.0", "2.1"}
)

// NewConn is the state of a connection that negotiates inside r, the
// operator's range. A name r's validation would refuse serves no dialect.
func NewConn(r settings.VersionRange) *Conn {
	first, last := slices.Index(dialectNames, r.Max), slices.Index(dialectNames, r.Min)
	if first < 0 || last < first {
		return &Conn{}
	}
	return &Conn{dialects: dialectIDs[first : last+1]}
}

// Highest is the highest dialect the connection serves among those a client
// offers, in whatever order; 0 where it serves none of them.
func (c *Conn) Highest(offered []uint16) uint16 {
	for _, d := range c.dialects {
		if slices.Contains(offered, d) {
			return d
		}
	}
	return 0
}

// NewNegotiated is what a connection on dialect settles with client: the one
// function from a dialect, the capabilities the client asks and its negotiate
// contexts to Caps (RFC 20 §4.9). ciphers and signing are what the client's
// encryption and signing contexts name, read on 3.1.1 alone.
func NewNegotiated(dialect uint16, client Client, ciphers []Cipher, signing []SigningAlg) *Negotiated {
	n := &Negotiated{Client: client, dialect: dialect}
	n.Caps = Caps{Signing: SigningHMACSHA256, Leases: LeaseFile, Durable: DurableV1, LargeMTU: true}
	if dialect < wire.Dialect300 {
		return n
	}
	n.Caps.Durable = DurableV2
	if client.Capabilities&capPersistentHandles != 0 {
		n.Caps.Durable = DurablePersistent
	}
	n.Caps.Multichannel = client.Capabilities&capMultiChannel != 0
	// AES-CMAC signs 3.0 and 3.0.2, and a 3.1.1 connection whose client names
	// no algorithm the server has (MS-SMB2 3.3.5.4).
	n.Caps.Signing = SigningAESCMAC
	switch {
	case dialect == wire.Dialect311:
		n.Caps.Encryption = preferred(cipherOrder, ciphers, CipherNone)
		n.Caps.Signing = preferred(signingOrder, signing, SigningAESCMAC)
	case client.Capabilities&capEncryption != 0:
		n.Caps.Encryption = CipherAES128CCM
	}
	return n
}

// preferred is the first of order the client offers, and none where it offers
// none of them.
func preferred[T comparable](order, offered []T, none T) T {
	for _, a := range order {
		if slices.Contains(offered, a) {
			return a
		}
	}
	return none
}

// Capabilities is what the NEGOTIATE response advertises: exactly what the
// connection's Caps serve (RFC 22 §3.1). On 3.1.1 the encryption bit stays
// clear, as its ciphers are negotiated by context.
func (n *Negotiated) Capabilities() uint32 {
	bits := MultiProtocolCapabilities
	if n.Caps.Multichannel {
		bits |= capMultiChannel
	}
	if n.Caps.Durable == DurablePersistent {
		bits |= capPersistentHandles
	}
	if n.Caps.Encryption != CipherNone && n.dialect != wire.Dialect311 {
		bits |= capEncryption
	}
	return bits
}

// MultiProtocolCapabilities is what the answer to an SMB1 NEGOTIATE
// advertises, before any dialect is chosen (MS-SMB2 3.3.5.3.1): what every
// dialect served has.
const MultiProtocolCapabilities uint32 = capLeasing | capLargeMTU
