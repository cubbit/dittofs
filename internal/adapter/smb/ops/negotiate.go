package ops

//go:generate go run ../wire/gen -o codec_gen.go negotiate.go tree_connect.go tree_disconnect.go ioctl.go create.go close.go flush.go read.go write.go queryinfo.go echo.go session_setup.go logoff.go setinfo.go querydir.go

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/adapter/translate"
)

// negotiateRequest is MS-SMB2 2.2.3's NEGOTIATE request, whose negotiate
// contexts are on the wire when its Dialects hold 3.1.1; the eight bytes
// before its dialects are otherwise ClientStartTime, ignored.
type negotiateRequest struct {
	_            uint16 `smb2:"size=36"`
	_            uint16 `smb2:"name=DialectCount"`
	SecurityMode uint16
	_            uint16
	Capabilities uint32
	ClientGUID   [16]byte
	_            uint32             `smb2:"name=NegotiateContextOffset"`
	_            uint16             `smb2:"name=NegotiateContextCount"`
	_            uint16             // Reserved2
	Dialects     []uint16           `smb2:"count=DialectCount,max=64"`
	Contexts     []negotiateContext `smb2:"offset=NegotiateContextOffset,count=NegotiateContextCount,max=16,align=8,chain,if=Dialects:0x311"`
}

// negotiateResponse is MS-SMB2 2.2.4's NEGOTIATE response, whose negotiate
// contexts are on the wire at 3.1.1 alone, their count and offset Reserved
// before it. This server sends three contexts at most, and a reference server's
// reply may hold four.
type negotiateResponse struct {
	_               uint16 `smb2:"size=65,empty"`
	SecurityMode    uint16
	DialectRevision uint16
	_               uint16 `smb2:"name=NegotiateContextCount"`
	ServerGUID      [16]byte
	Capabilities    uint32
	MaxTransactSize uint32
	MaxReadSize     uint32
	MaxWriteSize    uint32
	SystemTime      uint64
	ServerStartTime uint64
	_               uint16             `smb2:"name=SecurityBufferOffset"`
	_               uint16             `smb2:"name=SecurityBufferLength"`
	_               uint32             `smb2:"name=NegotiateContextOffset"`
	SecurityBuffer  []byte             `smb2:"offset=SecurityBufferOffset,len=SecurityBufferLength,max=1024"`
	Contexts        []negotiateContext `smb2:"offset=NegotiateContextOffset,count=NegotiateContextCount,max=4,align=8,chain,since=0x311"`
}

// The types of the negotiate contexts read (MS-SMB2 2.2.3.1).
const (
	contextPreauth       = 1
	contextEncryption    = 2
	contextCompression   = 3
	contextRDMATransform = 7
	contextSigning       = 8
)

// negotiateContext is MS-SMB2 2.2.3.1's SMB2 NEGOTIATE_CONTEXT, its data
// decoded by its type. A context the server does not answer keeps its type
// alone past 1044 bytes of data, and the request is served: a capability not
// offered, a type the server does not know, or a netname, which nothing reads
// (RFC 22 §3.2, §16.4).
//
// decision: a list of algorithms holds at most 8, twice the longest MS-SMB2
// defines, the four ciphers; a salt 1024 bytes, so a preauthentication context
// 1044, which every other may take too; and a request 16 contexts and 64
// dialects. MS-SMB2 sets no limit. A request past one is refused whatever
// dialect it would get, since a client that offers 3.1.1 has its contexts
// decoded before a dialect is chosen. Overturned by a client that sends more.
type negotiateContext struct {
	ContextType uint16 `smb2:"union"`
	_           uint16 `smb2:"name=DataLength"`
	_           uint32
	Preauth     preauthCapabilities    `smb2:"len=DataLength,case=1"`
	Encryption  encryptionCapabilities `smb2:"len=DataLength,case=2"`
	Signing     signingCapabilities    `smb2:"len=DataLength,case=8"`
	Data        []byte                 `smb2:"len=DataLength,max=1044,default"`
}

// preauthCapabilities is MS-SMB2 2.2.3.1.1's
// SMB2_PREAUTH_INTEGRITY_CAPABILITIES.
type preauthCapabilities struct {
	_              uint16   `smb2:"name=HashAlgorithmCount"`
	_              uint16   `smb2:"name=SaltLength"`
	HashAlgorithms []uint16 `smb2:"count=HashAlgorithmCount,max=8"`
	Salt           []byte   `smb2:"len=SaltLength,max=1024"`
}

// encryptionCapabilities is MS-SMB2 2.2.3.1.2's SMB2_ENCRYPTION_CAPABILITIES.
type encryptionCapabilities struct {
	_       uint16   `smb2:"name=CipherCount"`
	Ciphers []uint16 `smb2:"count=CipherCount,max=8"`
}

// signingCapabilities is MS-SMB2 2.2.3.1.7's SMB2_SIGNING_CAPABILITIES.
type signingCapabilities struct {
	_          uint16   `smb2:"name=SigningAlgorithmCount"`
	Algorithms []uint16 `smb2:"count=SigningAlgorithmCount,max=8"`
}

// hashSHA512 is SHA-512, the one hash of the preauthentication integrity
// (MS-SMB2 2.2.3.1.1).
const hashSHA512 = 1

// saltLen is the length of the salt each response carries. MS-SMB2 leaves it
// open, and 32 bytes is what Windows and the reference server send.
const saltLen = 32

// maxTransfer is MaxTransactSize, MaxReadSize and MaxWriteSize (RFC 22 §3.3).
const maxTransfer = 8 << 20

// errNoPreauthOverlap is a 3.1.1 client that offers no hash the server has.
var errNoPreauthOverlap = errors.New("smb: a NEGOTIATE that does not offer SHA-512")

// negotiate chooses the connection's dialect, capabilities and algorithms,
// keeps them on it and answers them (MS-SMB2 3.3.5.4). The router lets one
// NEGOTIATE a connection through, so what it stores is never replaced.
func (h *Handlers) negotiate(ctx context.Context, r *core.Request, a negotiateRequest) (negotiateResponse, error) {
	c := r.State.(*protocol.State).Conn
	if len(a.Dialects) == 0 {
		return negotiateResponse{}, fmt.Errorf("%w: a NEGOTIATE that offers no dialect", core.ErrDecode)
	}
	dialect := c.Highest(a.Dialects)
	if dialect == 0 {
		return negotiateResponse{}, fmt.Errorf("%w: a NEGOTIATE that offers no dialect served", core.ErrNotSupported)
	}
	var o offered
	if dialect == wire.Dialect311 {
		var err error
		if o, err = readContexts(a.Contexts); err != nil {
			return negotiateResponse{}, err
		}
	}
	client := protocol.Client{GUID: a.ClientGUID, SecurityMode: a.SecurityMode, Capabilities: a.Capabilities, Dialects: a.Dialects}
	n := protocol.NewNegotiated(dialect, client, o.ciphers, o.signing)
	res := h.negotiateReply(ctx, dialect, n.Capabilities())
	if dialect == wire.Dialect311 {
		res.Contexts = o.answer(n.Caps)
	}
	c.Negotiated.Store(n)
	return res, nil
}

// multiProtocolRequest is an SMB1 NEGOTIATE naming "SMB 2.???", which the
// header stage read whole: no argument is left.
type multiProtocolRequest struct{}

// DecodeWire takes no byte.
func (*multiProtocolRequest) DecodeWire([]byte, uint32) (int, error) { return 0, nil }

// multiProtocol answers an SMB1 NEGOTIATE naming "SMB 2.???" the wildcard
// revision, which has the client send its SMB2 NEGOTIATE on the same
// connection (MS-SMB2 3.3.5.3.1). It settles nothing.
func (h *Handlers) multiProtocol(ctx context.Context, _ *core.Request, _ multiProtocolRequest) (negotiateResponse, error) {
	return h.negotiateReply(ctx, wire.DialectWildcard, protocol.MultiProtocolCapabilities), nil
}

// negotiateReply is what every NEGOTIATE is answered, whatever its dialect.
//
// decision: ServerGuid is the installation's ID, the same on every node and
// across restarts, where MS-SMB2 3.3.3 draws one at each start: an SMB 3.x
// client disconnects when a server name it knows answers with another GUID
// (MS-SMB2 3.2.5.2), and a client that loses its node reaches another under
// the same name (RFC 22 §3.1). Overturned if a capture shows that Windows
// clients reconnect cleanly once the GUID changes.
//
// decision: its security buffer names the server's mechanisms, as MS-SMB2
// 3.3.5.4 has it. An empty one is legal and leaves the choice to the client, but
// macOS's then sends NTLM alone and never offers Kerberos (RFC 22 §4.1). While
// the service cannot say whether it holds a key, NTLM is named alone. Overturned
// if a client is found that signs in only when nothing is named.
func (h *Handlers) negotiateReply(ctx context.Context, dialect uint16, capabilities uint32) negotiateResponse {
	names, err := h.VFS.ServerNames(ctx)
	return negotiateResponse{
		SecurityMode:    protocol.SecurityMode,
		DialectRevision: dialect,
		ServerGUID:      h.Installation,
		Capabilities:    capabilities,
		MaxTransactSize: maxTransfer,
		MaxReadSize:     maxTransfer,
		MaxWriteSize:    maxTransfer,
		SystemTime:      translate.Filetime(h.Now()),
		SecurityBuffer:  gss.Mechanisms(err == nil && names.Kerberos),
	}
}

// offered is what a 3.1.1 client's negotiate contexts offer.
type offered struct {
	encrypts, signs bool // it sent the context, which the server then answers
	ciphers         []protocol.Cipher
	signing         []protocol.SigningAlg
}

// readContexts reads a 3.1.1 client's negotiate contexts by MS-SMB2 3.3.5.4's
// rules: one preauthentication context, and at most one of each other
// capability, those the server does not offer included; every other context
// is ignored.
func readContexts(cs []negotiateContext) (offered, error) {
	var o offered
	seen := map[uint16]bool{}
	sha512 := false
	for _, c := range cs {
		switch c.ContextType {
		case contextPreauth, contextEncryption, contextCompression, contextRDMATransform, contextSigning:
			if seen[c.ContextType] {
				return offered{}, fmt.Errorf("%w: a NEGOTIATE with two contexts of type %d", core.ErrDecode, c.ContextType)
			}
			seen[c.ContextType] = true
		}
		switch c.ContextType {
		case contextPreauth:
			sha512 = slices.Contains(c.Preauth.HashAlgorithms, hashSHA512)
		case contextEncryption:
			o.encrypts = true
			o.ciphers = named[protocol.Cipher](c.Encryption.Ciphers)
		case contextSigning:
			if len(c.Signing.Algorithms) == 0 {
				return offered{}, fmt.Errorf("%w: a NEGOTIATE whose signing context names no algorithm", core.ErrDecode)
			}
			o.signs = true
			o.signing = named[protocol.SigningAlg](c.Signing.Algorithms)
		}
	}
	if !seen[contextPreauth] {
		return offered{}, fmt.Errorf("%w: a NEGOTIATE of 3.1.1 with no preauthentication context", core.ErrDecode)
	}
	if !sha512 {
		return offered{}, errNoPreauthOverlap
	}
	return o, nil
}

// named is the algorithms ids name, those no byte holds left out: the server
// has none of them.
func named[T ~uint8](ids []uint16) []T {
	out := make([]T, 0, len(ids))
	for _, id := range ids {
		if id <= math.MaxUint8 {
			out = append(out, T(id))
		}
	}
	return out
}

// answer is the response's negotiate contexts: the hash with a salt of its
// own, then the cipher and the signing algorithm chosen, each where the client
// sent its context (MS-SMB2 3.3.5.4). A cipher of 0 says the two share none.
func (o offered) answer(caps protocol.Caps) []negotiateContext {
	salt := make([]byte, saltLen)
	rand.Read(salt)
	cs := []negotiateContext{{ContextType: contextPreauth, Preauth: preauthCapabilities{HashAlgorithms: []uint16{hashSHA512}, Salt: salt}}}
	if o.encrypts {
		cs = append(cs, negotiateContext{ContextType: contextEncryption, Encryption: encryptionCapabilities{Ciphers: []uint16{uint16(caps.Encryption)}}})
	}
	if o.signs {
		cs = append(cs, negotiateContext{ContextType: contextSigning, Signing: signingCapabilities{Algorithms: []uint16{uint16(caps.Signing)}}})
	}
	return cs
}

// negotiateBound is the most a NEGOTIATE's reply takes. The request is routed
// before its connection has a dialect, and its reply encoded once it has, so
// the bound is 3.1.1's, whose contexts no other dialect carries.
func negotiateBound(*core.Request, *negotiateRequest, int) (int, bool) {
	return new(negotiateResponse).MaxWire(wire.Dialect311), true
}
