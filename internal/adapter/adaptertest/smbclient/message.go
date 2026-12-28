package smbclient

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

// The SMB2 header's fields, by offset (MS-SMB2 2.2.1.1, 2.2.1.2), and its length,
// which StructureSize states.
const (
	offStructureSize = 4
	offCharge        = 6
	offStatus        = 8 // a request's ChannelSequence
	offCommand       = 12
	offCredits       = 14
	offFlags         = 16
	offNext          = 20
	offID            = 24
	offAsync         = 32
	offTree          = 36
	offSession       = 40
	headerLen        = 64

	// chainAlign is what the start of each message of a chain is a multiple of.
	chainAlign = 8
)

const protocolID = "\xfeSMB"

// Request is one SMB2 request, every field sent as the test sets it. Its zero
// fields are sent as zeros.
type Request struct {
	Command uint16
	Flags   uint32
	Charge  uint16 // CreditCharge
	Channel uint16 // ChannelSequence, on 3.x
	Credits uint16 // CreditRequest
	ID      uint64 // MessageId
	Async   uint64 // AsyncId, sent in Tree's place under wire.FlagAsyncCommand
	Tree    uint32
	Session uint64
	Body    []byte
}

// Encode is rs chained in one message, none signed: each but the last is padded to
// 8 bytes and names the start of the next.
func Encode(rs ...Request) []byte {
	var msg []byte
	for i, r := range rs {
		at := len(msg)
		msg = append(msg, make([]byte, headerLen)...)
		h := msg[at:]
		copy(h, protocolID)
		binary.LittleEndian.PutUint16(h[offStructureSize:], headerLen)
		binary.LittleEndian.PutUint16(h[offCharge:], r.Charge)
		binary.LittleEndian.PutUint16(h[offStatus:], r.Channel)
		binary.LittleEndian.PutUint16(h[offCommand:], r.Command)
		binary.LittleEndian.PutUint16(h[offCredits:], r.Credits)
		binary.LittleEndian.PutUint32(h[offFlags:], r.Flags)
		binary.LittleEndian.PutUint64(h[offID:], r.ID)
		if r.Flags&wire.FlagAsyncCommand != 0 {
			binary.LittleEndian.PutUint64(h[offAsync:], r.Async)
		} else {
			binary.LittleEndian.PutUint32(h[offTree:], r.Tree)
		}
		binary.LittleEndian.PutUint64(h[offSession:], r.Session)
		msg = append(msg, r.Body...)
		if i < len(rs)-1 {
			msg = append(msg, make([]byte, -len(msg)&(chainAlign-1))...)
			binary.LittleEndian.PutUint32(msg[at+offNext:], uint32(len(msg)-at)) //nolint:gosec // a test's message
		}
	}
	return msg
}

// Message is one message the server sent: a reply, an interim one included, or a
// notification no request asked for.
type Message struct {
	Status  uint32
	Command uint16
	Credits uint16 // CreditResponse
	Flags   uint32
	ID      uint64
	Async   uint64 // the async form's AsyncId; 0 in the sync form
	Tree    uint32 // the sync form's TreeId; 0 in the async form
	Session uint64
	Sealed  bool   // it came encrypted
	Raw     []byte // the whole of it, from its header to the next one's or the record's end
	Body    []byte // Raw past its header
}

// Decode is the messages chained in rec, a record that is not encrypted.
func Decode(rec []byte) ([]Message, error) {
	var ms []Message
	for {
		if len(rec) < headerLen || string(rec[:len(protocolID)]) != protocolID {
			return nil, fmt.Errorf("smbclient: no SMB2 header opens message %d of a record", len(ms)+1)
		}
		raw, next := rec, int(binary.LittleEndian.Uint32(rec[offNext:]))
		if next != 0 {
			if next < headerLen || next%chainAlign != 0 || next > len(rec) {
				return nil, fmt.Errorf("smbclient: message %d of a record is %d bytes from the next, with %d left", len(ms)+1, next, len(rec))
			}
			raw = rec[:next:next]
		}
		m := Message{
			Status:  binary.LittleEndian.Uint32(raw[offStatus:]),
			Command: binary.LittleEndian.Uint16(raw[offCommand:]),
			Credits: binary.LittleEndian.Uint16(raw[offCredits:]),
			Flags:   binary.LittleEndian.Uint32(raw[offFlags:]),
			ID:      binary.LittleEndian.Uint64(raw[offID:]),
			Session: binary.LittleEndian.Uint64(raw[offSession:]),
			Raw:     raw,
			Body:    raw[headerLen:],
		}
		if m.Flags&wire.FlagAsyncCommand != 0 {
			m.Async = binary.LittleEndian.Uint64(raw[offAsync:])
		} else {
			m.Tree = binary.LittleEndian.Uint32(raw[offTree:])
		}
		ms = append(ms, m)
		if next == 0 {
			return ms, nil
		}
		rec = rec[next:]
	}
}

// Offer is what a client's NEGOTIATE says it can do (MS-SMB2 2.2.3).
type Offer struct {
	GUID         [16]byte // ClientGuid
	Dialects     []uint16
	Capabilities uint32
	// Ciphers and Signing are what its encryption and signing contexts name, in its
	// order of preference; none: no such context. A client sends contexts only where
	// it offers 3.1.1.
	Ciphers []protocol.Cipher
	Signing []protocol.SigningAlg
}

// The fields of a NEGOTIATE request's body and of its response's, by offset
// (MS-SMB2 2.2.3, 2.2.4).
const (
	negotiateDialects     = 2 // DialectCount
	negotiateSecurityMode = 4
	negotiateCapabilities = 8
	negotiateGUID         = 12
	negotiateContexts     = 28 // NegotiateContextOffset
	negotiateCount        = 32 // NegotiateContextCount
	negotiateLen          = 36

	negotiatedDialect      = 4
	negotiatedCount        = 6 // NegotiateContextCount
	negotiatedCapabilities = 24
	negotiatedContexts     = 60 // NegotiateContextOffset
	negotiatedLen          = 64
)

// The negotiate contexts, by ContextType (MS-SMB2 2.2.3.1), the length of what
// precedes each one's data, and the offset in a cipher's or a signing algorithm's of
// the first it names.
const (
	contextPreauth    = 1
	contextEncryption = 2
	contextSigning    = 8
	contextHeaderLen  = 8
	contextFirst      = 2
)

// Request is o as a NEGOTIATE that asks for credits.
func (o Offer) Request(credits uint16) Request {
	b := make([]byte, negotiateLen)
	binary.LittleEndian.PutUint16(b, negotiateLen)                                // StructureSize
	binary.LittleEndian.PutUint16(b[negotiateDialects:], uint16(len(o.Dialects))) //nolint:gosec // a handful
	b[negotiateSecurityMode] = 1                                                  // signing enabled
	binary.LittleEndian.PutUint32(b[negotiateCapabilities:], o.Capabilities)
	copy(b[negotiateGUID:], o.GUID[:])
	on311 := false
	for _, d := range o.Dialects {
		b = binary.LittleEndian.AppendUint16(b, d)
		on311 = on311 || d == wire.Dialect311
	}
	if !on311 {
		return Request{Command: wire.CommandNegotiate, Credits: credits, Body: b}
	}
	var count uint16
	context := func(kind uint16, data []byte) {
		b = append(b, make([]byte, -len(b)&(chainAlign-1))...)
		if count++; count == 1 {
			binary.LittleEndian.PutUint32(b[negotiateContexts:], uint32(headerLen+len(b))) //nolint:gosec // a few hundred bytes
		}
		b = binary.LittleEndian.AppendUint16(b, kind)
		b = binary.LittleEndian.AppendUint16(b, uint16(len(data))) //nolint:gosec // a few bytes
		b = append(append(b, 0, 0, 0, 0), data...)
	}
	const oneHash, saltLen, sha512 = 1, 32, 1
	context(contextPreauth, append([]byte{oneHash, 0, saltLen, 0, sha512, 0}, make([]byte, saltLen)...))
	if len(o.Ciphers) > 0 {
		context(contextEncryption, named(o.Ciphers))
	}
	if len(o.Signing) > 0 {
		context(contextSigning, named(o.Signing))
	}
	binary.LittleEndian.PutUint16(b[negotiateCount:], count)
	return Request{Command: wire.CommandNegotiate, Credits: credits, Body: b}
}

// named is a context's data that names ids.
func named[T ~uint8](ids []T) []byte {
	b := binary.LittleEndian.AppendUint16(nil, uint16(len(ids))) //nolint:gosec // a handful
	for _, id := range ids {
		b = binary.LittleEndian.AppendUint16(b, uint16(id))
	}
	return b
}

var errNegotiated = errors.New("smbclient: a NEGOTIATE response whose fields lie outside it")

// settled is what m, the success a NEGOTIATE was answered, says the connection
// uses. It is read from the reply alone, so a server that says one thing and does
// another is found out by the first message the client cannot check.
func settled(m Message) (*protocol.Negotiated, error) {
	if len(m.Body) < negotiatedLen {
		return nil, errNegotiated
	}
	dialect := binary.LittleEndian.Uint16(m.Body[negotiatedDialect:])
	client := protocol.Client{Capabilities: binary.LittleEndian.Uint32(m.Body[negotiatedCapabilities:])}
	if dialect != wire.Dialect311 {
		return protocol.NewNegotiated(dialect, client, nil, nil), nil
	}
	var ciphers []protocol.Cipher
	var signing []protocol.SigningAlg
	at := int(binary.LittleEndian.Uint32(m.Body[negotiatedContexts:]))
	for range binary.LittleEndian.Uint16(m.Body[negotiatedCount:]) {
		at += -at & (chainAlign - 1)
		if at > len(m.Raw)-contextHeaderLen {
			return nil, errNegotiated
		}
		kind, data := binary.LittleEndian.Uint16(m.Raw[at:]), m.Raw[at+contextHeaderLen:]
		n := int(binary.LittleEndian.Uint16(m.Raw[at+2:]))
		if n > len(data) || n < contextFirst+2 {
			return nil, errNegotiated
		}
		switch first := binary.LittleEndian.Uint16(data[contextFirst:]); kind {
		case contextEncryption:
			ciphers = append(ciphers, protocol.Cipher(first)) //nolint:gosec // one the server took of the client's
		case contextSigning:
			signing = append(signing, protocol.SigningAlg(first)) //nolint:gosec // one the server took of the client's
		}
		at += contextHeaderLen + n
	}
	return protocol.NewNegotiated(dialect, client, ciphers, signing), nil
}
