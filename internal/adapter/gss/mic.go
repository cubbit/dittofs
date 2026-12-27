package gss

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync/atomic"

	"github.com/jcmturner/gokrb5/v8/crypto/common"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// The per-message tokens' header fields (RFC 4121 §4.2.6): TOK_ID, then
// Flags at offFlags and Filler from offFiller; a Wrap token's EC at offEC
// and RRC at offRRC; and SND_SEQ, the sender's 64-bit sequence number, at
// offSeq in both, ending the header at tokHeaderLen. Every filler byte is
// tokFiller.
const (
	offFlags     = tokIDLen
	offFiller    = offFlags + 1
	offEC        = offFiller + 1
	offRRC       = offEC + 2
	offSeq       = offRRC + 2
	tokHeaderLen = offSeq + 8

	tokFiller byte = 0xff
)

// RFC 4121 §4.2.6.1's MIC token: the token ID, a flags byte, filler up to
// SND_SEQ, the sender's sequence number, then the checksum over the message
// followed by those header bytes.
const (
	tokMIC       uint16 = 0x0404
	micHeaderLen        = tokHeaderLen
	micTokenLen         = micHeaderLen + hmacSHA1Size
)

// MICTokenLen is the length of every token MIC makes, the room a protocol
// reserves for the verifier it carries.
const MICTokenLen = micTokenLen

// RFC 4121 §4.2.2's flags.
const (
	flagSentByAcceptor byte = 0x01
	flagSealed         byte = 0x02
	flagAcceptorSubkey byte = 0x04
)

// KerberosContext is a Kerberos context under keys for the side that holds
// it: the acceptor's, or with initiator the initiator's. The side picks the
// key usages and flags its MIC and Wrap tokens carry, and the key usages of
// its peer's.
// keys.Session is the context key, of one of the two types the tokens are
// built for.
//
// decision: the MIC token keeps the layout, key usages and acceptor-subkey
// flag of the per-message code it was lifted from, but not that code's
// gokrb5 checksum calls, which copy the message on every call; the checksum
// is the standard library's HMAC fed the message where it lies, under keys
// gokrb5 derives once here. Overturned if gokrb5 gains a checksum over a
// message in place.
func KerberosContext(ev vfs.Evidence, keys vfs.Keys, initiator bool) (*Context, error) {
	return kerberosContext(ev, keys, initiator, rand.Reader)
}

// kerberosContext is KerberosContext drawing its Wrap tokens' confounders
// from random.
func kerberosContext(ev vfs.Evidence, keys vfs.Keys, initiator bool, random io.Reader) (*Context, error) {
	sendUsage, recvUsage := usageAcceptorSign, usageInitiatorSign
	sealUsage, unsealUsage := usageAcceptorSeal, usageInitiatorSeal
	flags, peer := flagSentByAcceptor, byte(0)
	if initiator {
		sendUsage, recvUsage = recvUsage, sendUsage
		sealUsage, unsealUsage = unsealUsage, sealUsage
		flags, peer = peer, flags
	}
	// RFC 4121 §2: once the acceptor asserts a subkey in the AP-REP, every
	// per-message token, either side's, carries AcceptorSubkey.
	if len(keys.Subkey) > 0 {
		flags |= flagAcceptorSubkey
		peer |= flagAcceptorSubkey
	}
	send, err := newChecksummer(keys.Session, common.GetUsageKc(sendUsage))
	if err != nil {
		return nil, err
	}
	recv, err := newChecksummer(keys.Session, common.GetUsageKc(recvUsage))
	if err != nil {
		return nil, err
	}
	seal, err := newSealer(keys.Session, sealUsage)
	if err != nil {
		return nil, err
	}
	unseal, err := newSealer(keys.Session, unsealUsage)
	if err != nil {
		return nil, err
	}
	m := &tokenKeys{send: send, recv: recv, seal: seal, unseal: unseal, flags: flags, peer: peer, rand: random}
	return &Context{Evidence: ev, Proof: vfs.ProofTicket, Keys: keys, MIC: m.mic, VerifyMIC: m.verify, Wrap: m.wrap, Unwrap: m.unwrap}, nil
}

// tokenKeys is one side's per-message state: its checksum and sealing keys
// for each direction, its flags and the peer's, the source of its
// confounders, and its sent tokens' sequence numbers, one count for MIC and
// Wrap tokens alike.
type tokenKeys struct {
	send, recv   *checksummer
	seal, unseal *sealer
	flags, peer  byte
	rand         io.Reader
	seq          atomic.Uint64
}

// mic is the MIC token of msg's parts joined in order. It reads each part
// where it lies; the token is the one allocation, room for the HMAC's whole
// sum before its truncation.
func (m *tokenKeys) mic(msg ...[]byte) ([]byte, error) {
	tok := appendMICHeader(make([]byte, 0, micHeaderLen+sha1.Size), m.flags, m.seq.Add(1)-1)
	return m.send.appendSumOf(tok, msg, tok), nil
}

// verify checks the peer's MIC token tok over msg: its SentByAcceptor and
// AcceptorSubkey flags are the peer's, as RFC 4121 §4.2.2 has a receiver
// check, and its checksum verifies. A token of this side's own direction is
// refused by both.
//
// decision: the token's sequence number is not checked. RPCSEC_GSS keeps its
// own window over its calls, and its clients ask for no GSS replay or
// sequence detection. Overturned if a client is ever seen asking for either.
func (m *tokenKeys) verify(msg, tok []byte) error {
	flags, _, sum, err := parseMIC(tok)
	if err != nil {
		return err
	}
	if got := flags & (flagSentByAcceptor | flagAcceptorSubkey); got != m.peer {
		return fmt.Errorf("gss: a MIC token flagged %#02x, want the peer's %#02x", got, m.peer)
	}
	var buf [sha1.Size]byte // the HMAC-SHA1 before its truncation
	if !hmac.Equal(m.recv.appendSum(buf[:0], msg, tok[:micHeaderLen]), sum) {
		return errors.New("gss: a MIC token whose checksum does not verify")
	}
	return nil
}

// appendMICHeader appends a MIC token's header to dst.
func appendMICHeader(dst []byte, flags byte, seq uint64) []byte {
	dst = binary.BigEndian.AppendUint16(dst, tokMIC)
	dst = append(dst, flags)
	for range offSeq - offFiller {
		dst = append(dst, tokFiller)
	}
	return binary.BigEndian.AppendUint64(dst, seq)
}

// parseMIC reads a MIC token: its flags, its sequence number and its
// checksum, a slice of tok.
func parseMIC(tok []byte) (flags byte, seq uint64, sum []byte, err error) {
	if len(tok) != micTokenLen {
		return 0, 0, nil, fmt.Errorf("gss: a MIC token of %d bytes, want %d", len(tok), micTokenLen)
	}
	if id := binary.BigEndian.Uint16(tok); id != tokMIC {
		return 0, 0, nil, fmt.Errorf("gss: token ID %#04x, want a MIC token's %#04x", id, tokMIC)
	}
	for _, b := range tok[offFiller:offSeq] {
		if b != tokFiller {
			return 0, 0, nil, errors.New("gss: a MIC token whose filler is not 0xff")
		}
	}
	return tok[offFlags], binary.BigEndian.Uint64(tok[offSeq:]), tok[micHeaderLen:], nil
}
