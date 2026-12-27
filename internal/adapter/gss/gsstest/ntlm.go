package gsstest

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/rc4"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/jcmturner/gokrb5/v8/crypto/rfc4757"

	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The NegotiateFlags the initiator offers, as a Windows client's NEGOTIATE for
// SMB does less the OEM character set and the LM key: Unicode, a target name,
// signing, NTLM, always sign, extended session security, a version, 128-bit,
// key exchange and 56-bit (MS-NLMP 2.2.2.5).
const ntlmOffer uint32 = 0x00000001 | 0x00000004 | 0x00000010 | 0x00000200 | 0x00008000 |
	0x00080000 | 0x02000000 | 0x20000000 | 0x40000000 | 0x80000000

// The widths of what a client reads and writes (MS-NLMP 2.2.1, 2.2.2.1,
// 2.2.2.7), and where a CHALLENGE's fixed fields lie (2.2.1.2).
const (
	ntlmSignatureLen       = 8
	ntlmTypeLen            = 4
	ntlmBufferOffset       = 2 + 2 // after a payload's Len and MaxLen
	ntlmFieldLen           = ntlmBufferOffset + 4
	ntlmFlagsLen           = 4
	ntlmChallengeLen       = 8 // the server's, and the client's
	ntlmReservedLen        = 8
	ntlmVersionLen         = 8
	ntlmTimeLen            = 8
	ntlmLMLen              = 24 // an LMv2 response
	ntlmSessionKeyLen      = 16
	ntlmPairLen            = 2 + 2 // an AV pair's AvId and AvLen
	ntlmBlobEndLen         = 4     // the zeros after a client's AV pairs
	ntlmAuthenticateFields = 6     // the payloads an AUTHENTICATE points to

	ntlmTargetNameAt = ntlmSignatureLen + ntlmTypeLen
	ntlmFlagsAt      = ntlmTargetNameAt + ntlmFieldLen
	ntlmNonceAt      = ntlmFlagsAt + ntlmFlagsLen
	ntlmTargetInfoAt = ntlmNonceAt + ntlmChallengeLen + ntlmReservedLen
	ntlmVersionAt    = ntlmTargetInfoAt + ntlmFieldLen
	ntlmChallengeEnd = ntlmVersionAt + ntlmVersionLen

	// The fixed fields of an AUTHENTICATE, its MIC left out (2.2.1.3).
	ntlmAuthenticateLen = ntlmSignatureLen + ntlmTypeLen + ntlmAuthenticateFields*ntlmFieldLen + ntlmFlagsLen + ntlmVersionLen
)

// NTLMInitiator is the NTLM mechanism's initiator for one user's password. Its
// first Step, on no token, answers the NEGOTIATE; its second takes the
// CHALLENGE, answers the AUTHENTICATE and is done.
//
// decision: it reads and writes the messages and computes NTLMv2 with code of
// its own, not gss's or identity's, so neither can pass because its client
// shares the mistake. Overturned if a client library in Go is found that a test
// can corrupt a message of.
type NTLMInitiator struct {
	// Edit, when set, changes the finished AUTHENTICATE, its MIC computed,
	// before it is sent: a client that is broken, or an attacker on the path.
	Edit func(*NTLMAuthenticate)
	// NoMIC has it send and mark no MIC though the CHALLENGE has a time, as
	// clients older than MS-NLMP's MIC do.
	NoMIC bool

	user, password, domain string
	workstation            string
	rand                   io.Reader // its client challenge, then its session key

	sent      bool
	negotiate []byte
	ctx       *gss.Context
}

// NTLM is the initiator of user's sign-in with password, which is ASCII,
// naming domain as a client's user does; empty names none.
func NTLM(user, password, domain string) *NTLMInitiator {
	return &NTLMInitiator{user: user, password: password, domain: domain, workstation: "CLIENT", rand: rand.Reader}
}

// Step answers the NEGOTIATE to the first call and the AUTHENTICATE of the
// CHALLENGE in to the second. With a time in the CHALLENGE it marks a MIC in
// MsvAvFlags and sends one, and no LM response, as MS-NLMP 3.1.5.1.2 has it.
func (i *NTLMInitiator) Step(_ context.Context, in []byte) ([]byte, bool, error) {
	switch {
	case !i.sent:
		i.sent = true
		i.negotiate = ntlmMessage(1)
		i.negotiate = binary.LittleEndian.AppendUint32(i.negotiate, ntlmOffer)
		i.negotiate = append(i.negotiate, make([]byte, 2*ntlmFieldLen)...) // no domain and no workstation
		i.negotiate = append(i.negotiate, ntlmClientVersion[:]...)
		return i.negotiate, false, nil
	case i.ctx != nil:
		return nil, false, errors.New("gsstest: a token after the AUTHENTICATE")
	}
	c, err := ParseNTLMChallenge(in)
	if err != nil {
		return nil, false, err
	}
	secret := make([]byte, ntlmChallengeLen+ntlmSessionKeyLen)
	if _, err := io.ReadFull(i.rand, secret); err != nil {
		return nil, false, err
	}
	clientChallenge, session := secret[:ntlmChallengeLen], secret[ntlmChallengeLen:]

	stamp, marks := c.Pairs[7]
	if !marks {
		stamp = make([]byte, ntlmTimeLen)
	}
	marks = marks && !i.NoMIC
	blob := append([]byte{1, 1, 0, 0, 0, 0, 0, 0}, stamp...)
	blob = append(blob, clientChallenge...)
	blob = append(blob, 0, 0, 0, 0)
	blob = append(blob, c.info[:len(c.info)-ntlmPairLen]...) // all but MsvAvEOL
	if marks {
		blob = append(blob, 6, 0, 4, 0, 2, 0, 0, 0) // MsvAvFlags: a MIC is present
	}
	blob = append(blob, make([]byte, ntlmPairLen+ntlmBlobEndLen)...) // MsvAvEOL, then the zeros

	hash, err := rfc4757.StringToKey(i.password) // the NT hash is RC4-HMAC's key (RFC 4757 §2)
	if err != nil {
		return nil, false, err
	}
	key := hmacMD5(hash, utf16LE(strings.ToUpper(i.user)+i.domain))
	proof := hmacMD5(key, c.Nonce[:], blob)
	wrapped := make([]byte, len(session))
	rc, err := rc4.NewCipher(hmacMD5(key, proof))
	if err != nil {
		return nil, false, err
	}
	rc.XORKeyStream(wrapped, session)

	a := &NTLMAuthenticate{
		LM: make([]byte, ntlmLMLen), NT: append(proof, blob...), SessionKey: wrapped,
		Domain: i.domain, User: i.user, Workstation: i.workstation,
		// What the CHALLENGE chose, without its target's type or OEM.
		Flags: c.Flags&^0x00030002 | 0x00000004,
	}
	if marks {
		a.MIC = make([]byte, md5.Size)
		a.MIC = hmacMD5(session, i.negotiate, in, a.Bytes())
	} else {
		a.LM = append(hmacMD5(key, c.Nonce[:], clientChallenge), clientChallenge...)
	}
	if i.Edit != nil {
		i.Edit(a)
	}
	i.ctx = &gss.Context{
		Keys: vfs.Keys{Session: session},
		MIC: func(msg ...[]byte) ([]byte, error) {
			return ntlmSignature(session, "client-to-server", string(bytes.Join(msg, nil)))
		},
		VerifyMIC: func(msg, tok []byte) error {
			want, err := ntlmSignature(session, "server-to-client", string(msg))
			if err == nil && !bytes.Equal(tok, want) {
				err = fmt.Errorf("gsstest: an NTLM signature %x, want %x", tok, want)
			}
			return err
		},
	}
	return a.Bytes(), true, nil
}

// ntlmSignature is the first signature of msg one side makes, the way it sends
// (MS-NLMP 3.4.4.2), with the flags ntlmOffer asks for.
func ntlmSignature(session []byte, way, msg string) ([]byte, error) {
	sign := md5.Sum([]byte(string(session) + "session key to " + way + " signing key magic constant\x00"))
	seal := md5.Sum([]byte(string(session) + "session key to " + way + " sealing key magic constant\x00"))
	c, err := rc4.NewCipher(seal[:])
	if err != nil {
		return nil, err
	}
	const versionLen, checksumLen, sequenceLen = 4, 8, 4 // MS-NLMP 2.2.2.9.2
	sealed := make([]byte, checksumLen)
	c.XORKeyStream(sealed, hmacMD5(sign[:], make([]byte, sequenceLen), []byte(msg))[:checksumLen])
	return slices.Concat(binary.LittleEndian.AppendUint32(make([]byte, 0, versionLen), 1), sealed, make([]byte, sequenceLen)), nil
}

// Context is the initiator's context once it has answered the CHALLENGE: the
// session key, and the two operations of a mechListMIC. The acceptor's answer
// comes in its protocol's reply.
func (i *NTLMInitiator) Context() *gss.Context { return i.ctx }

// NTLMChallenge is a CHALLENGE as a client reads it (MS-NLMP 2.2.1.2).
type NTLMChallenge struct {
	Flags      uint32
	Nonce      [ntlmChallengeLen]byte
	TargetName string
	Version    [ntlmVersionLen]byte
	Pairs      map[uint16][]byte // the AV pairs by their id, MsvAvEOL left out
	info       []byte
}

// Name is the UTF-16 value of the AV pair id, empty when there is none.
func (c *NTLMChallenge) Name(id uint16) string { return fromUTF16LE(c.Pairs[id]) }

// Time is the CHALLENGE's MsvAvTimestamp, a FILETIME, the zero Time when it has
// none.
func (c *NTLMChallenge) Time() time.Time {
	v := c.Pairs[7]
	if len(v) != ntlmTimeLen {
		return time.Time{}
	}
	since1601 := time.Date(1601, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	units := int64(binary.LittleEndian.Uint64(v)) //nolint:gosec // 100 ns each, for 29,000 years
	return time.Unix(since1601+units/1e7, units%1e7*100)
}

// ParseNTLMChallenge reads msg, and refuses one a client cannot use: a field
// past its end, an AV pair twice, or a list MsvAvEOL does not end.
func ParseNTLMChallenge(msg []byte) (*NTLMChallenge, error) {
	if len(msg) < ntlmChallengeEnd || !bytes.HasPrefix(msg, ntlmMessage(2)) {
		return nil, errors.New("gsstest: not a CHALLENGE")
	}
	target, err := payload(msg, ntlmTargetNameAt)
	if err != nil {
		return nil, err
	}
	info, err := payload(msg, ntlmTargetInfoAt)
	if err != nil {
		return nil, err
	}
	c := &NTLMChallenge{Flags: binary.LittleEndian.Uint32(msg[ntlmFlagsAt:]), Nonce: [ntlmChallengeLen]byte(msg[ntlmNonceAt:]),
		TargetName: fromUTF16LE(target), Version: [ntlmVersionLen]byte(msg[ntlmVersionAt:]), Pairs: map[uint16][]byte{}, info: info}
	for b := info; ; {
		if len(b) < ntlmPairLen {
			return nil, errors.New("gsstest: the AV pairs do not end in MsvAvEOL")
		}
		id, n := binary.LittleEndian.Uint16(b), int(binary.LittleEndian.Uint16(b[2:]))
		if b = b[ntlmPairLen:]; n > len(b) {
			return nil, fmt.Errorf("gsstest: AV pair %d runs past the list", id)
		}
		if id == 0 {
			if n != 0 || len(b) != 0 {
				return nil, errors.New("gsstest: MsvAvEOL is not empty or not last")
			}
			return c, nil
		}
		if _, twice := c.Pairs[id]; twice {
			return nil, fmt.Errorf("gsstest: AV pair %d twice", id)
		}
		c.Pairs[id], b = b[:n], b[n:]
	}
}

// NTLMAuthenticate is an AUTHENTICATE's fields (MS-NLMP 2.2.1.3).
type NTLMAuthenticate struct {
	LM, NT, SessionKey        []byte
	Domain, User, Workstation string
	Flags                     uint32
	MIC                       []byte // nil for a message with no room for one
}

// Bytes is the message, its payload in the order of MS-NLMP 4.2.4.3's example:
// the names, the responses, the session key.
func (a *NTLMAuthenticate) Bytes() []byte {
	fields := [][]byte{utf16LE(a.Domain), utf16LE(a.User), utf16LE(a.Workstation), a.LM, a.NT, a.SessionKey}
	at := ntlmAuthenticateLen + len(a.MIC)
	where := make([][]byte, len(fields))
	for n, f := range fields {
		size := uint16(len(f)) //nolint:gosec // a test's few hundred bytes
		where[n] = binary.LittleEndian.AppendUint16(nil, size)
		where[n] = binary.LittleEndian.AppendUint16(where[n], size)
		where[n] = binary.LittleEndian.AppendUint32(where[n], uint32(at)) //nolint:gosec // as above
		at += len(f)
	}
	b := ntlmMessage(3)
	for _, n := range []int{3, 4, 0, 1, 2, 5} { // the header's order: LM, NT, the names, the key
		b = append(b, where[n]...)
	}
	b = binary.LittleEndian.AppendUint32(b, a.Flags)
	b = append(b, ntlmClientVersion[:]...)
	b = append(b, a.MIC...)
	return append(b, slices.Concat(fields...)...)
}

// ntlmClientVersion is the VERSION of MS-NLMP 4.2.4.3's AUTHENTICATE.
var ntlmClientVersion = [ntlmVersionLen]byte{0x05, 0x01, 0x28, 0x0a, 0, 0, 0, 0x0f}

// ntlmMessage is the signature and type every message of type kind begins with.
func ntlmMessage(kind byte) []byte { return append([]byte("NTLMSSP\x00"), kind, 0, 0, 0) }

// payload is what the fields at offset at of msg point to.
func payload(msg []byte, at int) ([]byte, error) {
	n, off := int(binary.LittleEndian.Uint16(msg[at:])), int(binary.LittleEndian.Uint32(msg[at+ntlmBufferOffset:]))
	if off > len(msg) || n > len(msg)-off {
		return nil, fmt.Errorf("gsstest: a field of %d bytes at %d in a message of %d", n, off, len(msg))
	}
	return msg[off : off+n], nil
}

func hmacMD5(key []byte, parts ...[]byte) []byte {
	m := hmac.New(md5.New, key)
	for _, p := range parts {
		m.Write(p)
	}
	return m.Sum(nil)
}

func utf16LE(s string) []byte {
	var b []byte
	for _, u := range utf16.Encode([]rune(s)) {
		b = binary.LittleEndian.AppendUint16(b, u)
	}
	return b
}

func fromUTF16LE(b []byte) string {
	var u []uint16
	for ; len(b) >= 2; b = b[2:] {
		u = append(u, binary.LittleEndian.Uint16(b))
	}
	return string(utf16.Decode(u))
}
