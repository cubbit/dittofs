package gss

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"time"
	"unicode/utf16"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// The three NTLMSSP messages (MS-NLMP 2.2.1): NEGOTIATE and AUTHENTICATE as
// the acceptor reads them, and CHALLENGE as it writes it.

var ntlmSignature = []byte("NTLMSSP\x00")

const (
	ntlmNegotiate    uint32 = 1
	ntlmChallenge    uint32 = 2
	ntlmAuthenticate uint32 = 3
)

// The NegotiateFlags the acceptor reads or sets (MS-NLMP 2.2.2.5).
const (
	ntlmUnicode             uint32 = 0x00000001
	ntlmRequestTarget       uint32 = 0x00000004
	ntlmSign                uint32 = 0x00000010
	ntlmSeal                uint32 = 0x00000020
	ntlmNTLM                uint32 = 0x00000200
	ntlmDomainSupplied      uint32 = 0x00001000
	ntlmWorkstationSupplied uint32 = 0x00002000
	ntlmAlwaysSign          uint32 = 0x00008000
	ntlmTargetDomain        uint32 = 0x00010000
	ntlmTargetServer        uint32 = 0x00020000
	ntlmExtendedSecurity    uint32 = 0x00080000
	ntlmTargetInfo          uint32 = 0x00800000
	ntlmVersion             uint32 = 0x02000000
	ntlm128                 uint32 = 0x20000000
	ntlmKeyExchange         uint32 = 0x40000000
	ntlm56                  uint32 = 0x80000000
)

// ntlmSupported are the flags a CHALLENGE answers when the client asks for
// them, and ntlmAlways those every CHALLENGE carries (MS-NLMP 3.2.5.1.1).
// Nothing here seals, since SMB 3 encrypts with its own keys, but the flag is
// answered as MS-NLMP 2.2.2.5 has it: Samba's client asks for it when it must
// encrypt, and refuses a CHALLENGE without it. Linux refuses one without the
// 128-bit flag it asked for.
const (
	ntlmSupported = ntlmSign | ntlmSeal | ntlmExtendedSecurity | ntlmVersion | ntlm128 | ntlmKeyExchange | ntlm56
	ntlmAlways    = ntlmUnicode | ntlmRequestTarget | ntlmNTLM | ntlmAlwaysSign | ntlmTargetInfo
)

// The AV pairs of a CHALLENGE's TargetInfo (MS-NLMP 2.2.2.1).
const (
	avEOL             uint16 = 0
	avNbComputerName  uint16 = 1
	avNbDomainName    uint16 = 2
	avDNSComputerName uint16 = 3
	avDNSDomainName   uint16 = 4
	avFlags           uint16 = 6 // the client's alone
	avTimestamp       uint16 = 7
)

// avFlagMIC marks, in MsvAvFlags, that the client sends a MIC.
const avFlagMIC uint32 = 0x00000002

// The widths of the messages' fixed fields (MS-NLMP 2.2.1).
const (
	ntlmSignatureLen = 8
	ntlmTypeLen      = 4 // MessageType
	ntlmFlagsLen     = 4 // NegotiateFlags
	ntlmNonceLen     = 8 // ServerChallenge
	ntlmReservedLen  = 8
	ntlmVersionLen   = 8

	// What points to a payload: its Len, MaxLen and BufferOffset.
	ntlmBufferOffset = 2 + 2
	ntlmFieldLen     = ntlmBufferOffset + 4
)

// Where the fields the acceptor reads lie, and the size of each message's
// fixed fields, in the order of MS-NLMP 2.2.1.1 to 2.2.1.3. The optional
// Version of NEGOTIATE and AUTHENTICATE and the latter's MIC are left out.
const (
	ntlmHeaderLen = ntlmSignatureLen + ntlmTypeLen

	negotiateFlags       = ntlmHeaderLen
	negotiateDomain      = negotiateFlags + ntlmFlagsLen
	negotiateWorkstation = negotiateDomain + ntlmFieldLen
	ntlmNegotiateSize    = negotiateWorkstation + ntlmFieldLen

	// TargetName, NegotiateFlags, ServerChallenge, Reserved, TargetInfo and
	// Version.
	ntlmChallengeSize = ntlmHeaderLen + ntlmFieldLen + ntlmFlagsLen + ntlmNonceLen + ntlmReservedLen + ntlmFieldLen + ntlmVersionLen

	authenticateLM          = ntlmHeaderLen
	authenticateNT          = authenticateLM + ntlmFieldLen
	authenticateDomain      = authenticateNT + ntlmFieldLen
	authenticateUser        = authenticateDomain + ntlmFieldLen
	authenticateWorkstation = authenticateUser + ntlmFieldLen
	authenticateSessionKey  = authenticateWorkstation + ntlmFieldLen
	authenticateFlags       = authenticateSessionKey + ntlmFieldLen
	ntlmAuthenticateSize    = authenticateFlags + ntlmFlagsLen
)

// ntlmVersionInfo is the VERSION a CHALLENGE carries when it is negotiated
// (MS-NLMP 2.2.2.10): 6.1, build 0, NTLMSSP revision 15, as Samba's servers
// say. It is for debugging only, but Windows refuses a zero one.
var ntlmVersionInfo = [ntlmVersionLen]byte{0: 6, 1: 1, 7: 15}

// A FILETIME counts filetimeTicks since 1601; filetimeEpoch is 1 January 1970.
const (
	filetimeTick  = 100 * time.Nanosecond
	filetimeEpoch = 116444736000000000
)

// decodeNegotiate is the flags of the NEGOTIATE msg. The names it may carry
// are not read, only held to the message's bounds when the flags say they are
// there; MS-NLMP 2.2.1.1 has their fields ignored otherwise.
//
// decision: a client that does not offer Unicode is refused, though MS-NLMP
// lets a server answer in the OEM character set. An SMB 2 client names its
// files in UTF-16, so it has Unicode, and a user name in an unnamed code page
// could be read as another's. Overturned if such a client is shown.
func decodeNegotiate(msg []byte) (flags uint32, err error) {
	if err := ntlmMessage(msg, ntlmNegotiate, ntlmNegotiateSize); err != nil {
		return 0, err
	}
	flags = binary.LittleEndian.Uint32(msg[negotiateFlags:])
	if flags&ntlmUnicode == 0 {
		return 0, errors.New("a NEGOTIATE without Unicode")
	}
	if flags&ntlmDomainSupplied != 0 {
		if _, err := ntlmField(msg, negotiateDomain); err != nil {
			return 0, err
		}
	}
	if flags&ntlmWorkstationSupplied != 0 {
		if _, err := ntlmField(msg, negotiateWorkstation); err != nil {
			return 0, err
		}
	}
	return flags, nil
}

// marksMIC reports whether an NTLMv2 response marks a MIC in the AV pairs its
// client sent back, which follow the proof and the client challenge's fixed
// fields (MS-NLMP 2.2.2.1, 2.2.2.7, 2.2.2.8).
func marksMIC(response []byte) bool {
	const (
		proof     = 16
		versions  = 1 + 1 + 2 + 4 // RespType, HiRespType, Reserved1, Reserved2
		timestamp = 8
		challenge = 8 // ChallengeFromClient
		reserved  = 4 // Reserved3
		pairs     = proof + versions + timestamp + challenge + reserved

		avID   = 2 // AvId, then AvLen
		avHead = avID + 2
	)
	if len(response) < pairs {
		return false
	}
	for b := response[pairs:]; len(b) >= avHead; {
		id, n := binary.LittleEndian.Uint16(b), int(binary.LittleEndian.Uint16(b[avID:]))
		if b = b[avHead:]; id == avEOL || n > len(b) {
			return false
		}
		if id == avFlags && n == 4 && binary.LittleEndian.Uint32(b)&avFlagMIC != 0 {
			return true
		}
		b = b[n:]
	}
	return false
}

// encodeChallenge is the CHALLENGE that answers a NEGOTIATE of flags asked:
// the nonce, the server's names n, and the time now, without which a client
// sends no MIC (MS-NLMP 3.1.5.1.2).
//
// decision: a joined server with no NetBIOS domain name answers all the same,
// naming an empty target. Such a join is the join's to refuse, and here it
// fails closed: CORP\alice names no domain it knows and is refused, while the
// server's own users still sign in. Overturned if a client is shown to refuse
// an empty target.
func encodeChallenge(asked uint32, nonce [ntlmNonceLen]byte, n vfs.ServerNames, now time.Time) []byte {
	flags := asked&ntlmSupported | ntlmAlways
	if n.Joined {
		flags |= ntlmTargetDomain
	} else {
		flags |= ntlmTargetServer
	}
	target := utf16LE(n.Domain)
	var info []byte
	info = appendAV(info, avNbComputerName, utf16LE(n.Computer))
	info = appendAV(info, avNbDomainName, target)
	info = appendAV(info, avDNSComputerName, utf16LE(n.DNSComputer))
	if n.DNSDomain != "" {
		info = appendAV(info, avDNSDomainName, utf16LE(n.DNSDomain))
	}
	ft := uint64(now.UnixNano()/int64(filetimeTick) + filetimeEpoch) //nolint:gosec // the clock is past 1601
	info = appendAV(info, avTimestamp, binary.LittleEndian.AppendUint64(nil, ft))
	info = appendAV(info, avEOL, nil)

	b := make([]byte, 0, ntlmChallengeSize+len(target)+len(info))
	b = append(b, ntlmSignature...)
	b = binary.LittleEndian.AppendUint32(b, ntlmChallenge)
	b = appendNTLMField(b, target, ntlmChallengeSize)
	b = binary.LittleEndian.AppendUint32(b, flags)
	b = append(b, nonce[:]...)
	b = append(b, make([]byte, ntlmReservedLen)...)
	b = appendNTLMField(b, info, ntlmChallengeSize+len(target))
	var version [ntlmVersionLen]byte
	if flags&ntlmVersion != 0 {
		version = ntlmVersionInfo
	}
	b = append(b, version[:]...)
	b = append(b, target...)
	return append(b, info...)
}

// decodeAuthenticate is the AUTHENTICATE msg and its LM response lm, which
// proves no sign-in and only tells an anonymous one. The responses and Raw are
// slices of msg; the names are UTF-16, the only character set a CHALLENGE
// answers.
func decodeAuthenticate(msg []byte) (a *vfs.NTLMAuthenticate, lm []byte, err error) {
	if err := ntlmMessage(msg, ntlmAuthenticate, ntlmAuthenticateSize); err != nil {
		return nil, nil, err
	}
	a = &vfs.NTLMAuthenticate{Flags: binary.LittleEndian.Uint32(msg[authenticateFlags:]), Raw: msg}
	var domain, user, workstation []byte
	for _, f := range []struct {
		at   int
		into *[]byte
	}{
		{authenticateLM, &lm},
		{authenticateNT, &a.NTResponse},
		{authenticateDomain, &domain},
		{authenticateUser, &user},
		{authenticateWorkstation, &workstation},
		{authenticateSessionKey, &a.EncryptedSessionKey},
	} {
		if *f.into, err = ntlmField(msg, f.at); err != nil {
			return nil, nil, err
		}
	}
	for _, f := range []struct {
		from []byte
		into *string
	}{{domain, &a.Domain}, {user, &a.User}, {workstation, &a.Workstation}} {
		if len(f.from)%2 != 0 {
			return nil, nil, fmt.Errorf("a UTF-16 name of %d bytes", len(f.from))
		}
		*f.into = fromUTF16LE(f.from)
	}
	return a, lm, nil
}

// ntlmMessage wants msg to be an NTLMSSP message of type kind with at least
// size bytes of fixed fields.
func ntlmMessage(msg []byte, kind uint32, size int) error {
	if len(msg) < size || !bytes.HasPrefix(msg, ntlmSignature) {
		return errors.New("not an NTLMSSP message, or one cut short")
	}
	if got := binary.LittleEndian.Uint32(msg[ntlmSignatureLen:]); got != kind {
		return fmt.Errorf("an NTLMSSP message of type %d, want %d", got, kind)
	}
	return nil
}

// ntlmField is the payload the fields at offset at of msg point to: a length,
// the length allotted, which is ignored, and an offset from msg's start. An
// empty one's offset is not read.
func ntlmField(msg []byte, at int) ([]byte, error) {
	n := uint64(binary.LittleEndian.Uint16(msg[at:]))
	off := uint64(binary.LittleEndian.Uint32(msg[at+ntlmBufferOffset:]))
	if n == 0 {
		return nil, nil
	}
	if off+n > uint64(len(msg)) {
		return nil, fmt.Errorf("a field of %d bytes at %d in a message of %d", n, off, len(msg))
	}
	return msg[off : off+n : off+n], nil
}

// appendNTLMField appends the fields that point to v, which lies at offset at.
func appendNTLMField(b, v []byte, at int) []byte {
	n := uint16(len(v)) //nolint:gosec // the server's names, a few hundred bytes
	b = binary.LittleEndian.AppendUint16(b, n)
	b = binary.LittleEndian.AppendUint16(b, n)
	return binary.LittleEndian.AppendUint32(b, uint32(at)) //nolint:gosec // as above
}

// appendAV appends the AV pair id of value v.
func appendAV(b []byte, id uint16, v []byte) []byte {
	b = binary.LittleEndian.AppendUint16(b, id)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(v))) //nolint:gosec // one of the server's names
	return append(b, v...)
}

func utf16LE(s string) []byte {
	units := utf16.Encode([]rune(s))
	b := make([]byte, 0, 2*len(units))
	for _, u := range units {
		b = binary.LittleEndian.AppendUint16(b, u)
	}
	return b
}

func fromUTF16LE(b []byte) string {
	units := make([]uint16, len(b)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(b[2*i:])
	}
	return string(utf16.Decode(units))
}
