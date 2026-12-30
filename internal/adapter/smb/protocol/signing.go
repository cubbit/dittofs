package protocol

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"sync"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

// SessionKey is the key a sign-in agrees with its client, which the keys of the
// session, or of the channel it binds, derive from. It is a secret of the
// node's memory (RFC 22 §4.1), so it prints and logs as redacted, and is held
// by pointer, so that a struct printed whole shows an address in its place.
type SessionKey struct{ key *[aes256]byte }

// The lengths of an AES-128 key, which every signing key has, and of an AES-256
// one.
const (
	aes128 = 16
	aes256 = 32
)

// NewSessionKey is the session key of a sign-in whose mechanism agreed key, of
// at most 32 bytes: no Kerberos encryption type's is longer, and NTLM's is 16.
// A shorter one ends in zeros, which MS-SMB2 3.3.1.8 asks for below 16 bytes and
// which HMAC, the one use of a longer one, takes for the key itself.
func NewSessionKey(key []byte) SessionKey {
	k := new([aes256]byte)
	copy(k[:], key)
	return SessionKey{k}
}

// Format prints k as redacted, whatever the verb.
func (SessionKey) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redacted) }

// LogValue logs k as redacted.
func (SessionKey) LogValue() slog.Value { return slog.StringValue(redacted) }

// Signer signs a session's messages on a connection that negotiated n, whose
// algorithm it uses. preauth is what the signing key derives from on 3.1.1: the
// session's hash or, for a channel bound to the session, the binding's own.
func (k SessionKey) Signer(n *Negotiated, preauth Preauth) *Signer {
	return newSigner(n.Caps.Signing, k.signing(n.dialect, preauth))
}

// signing is the key that signs on dialect: the session key's first 16 bytes on
// 2.1, and one derived from them after it (MS-SMB2 3.3.5.5.3).
func (k SessionKey) signing(dialect uint16, preauth Preauth) []byte {
	switch {
	case dialect < wire.Dialect300:
		return k.key[:aes128]
	case dialect < wire.Dialect311:
		return derive(k.key[:aes128], "SMB2AESCMAC\x00", []byte("SmbSign\x00"), aes128)
	default:
		return derive(k.key[:aes128], "SMBSigningKey\x00", preauth.bytes(), aes128)
	}
}

// encryption is the keys n's cipher encrypts a session's messages with, the
// server's and the client's. An AES-256 one derives from the whole session key,
// where every other takes its first 16 bytes (MS-SMB2 3.3.5.5.3).
func (k SessionKey) encryption(n *Negotiated, preauth Preauth) (server, client []byte) {
	secret, size := k.key[:aes128], aes128
	if n.Caps.Encryption == CipherAES256CCM || n.Caps.Encryption == CipherAES256GCM {
		secret, size = k.key[:], aes256
	}
	if n.dialect < wire.Dialect311 {
		return derive(secret, "SMB2AESCCM\x00", []byte("ServerOut\x00"), size),
			derive(secret, "SMB2AESCCM\x00", []byte("ServerIn \x00"), size)
	}
	return derive(secret, "SMBS2CCipherKey\x00", preauth.bytes(), size),
		derive(secret, "SMBC2SCipherKey\x00", preauth.bytes(), size)
}

// derive is the key of size bytes that secret gives for a label and a context:
// SP800-108's derivation in counter mode over HMAC-SHA256, whose counter and
// length are 32 bits and whose first block holds the longest key (MS-SMB2
// 3.1.4.2). The label includes its terminating zero, which is not the zero that
// parts it from the context.
func derive(secret []byte, label string, context []byte, size int) []byte {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte{0, 0, 0, 1})
	h.Write([]byte(label))
	h.Write([]byte{0})
	h.Write(context)
	const byteBits = 8
	h.Write(binary.BigEndian.AppendUint32(nil, uint32(byteBits*size))) //nolint:gosec // 128 or 256
	return h.Sum(nil)[:size]
}

// Signer signs what one end of a connection sends in one session on it, the
// server but for Client's, and checks what the other signed there (MS-SMB2 3.1.4.1,
// 3.1.5.1). It never
// changes and is safe for concurrent use. Like the keys it holds, it prints and
// logs as redacted.
type Signer struct {
	// sum writes the signature of msg, whose own signature field is zero, to
	// the start of w.out.
	sum       func(w *work, msg []byte, sender byte)
	free      sync.Pool // of *work
	own, peer byte      // who signs with it, and whose messages it checks
}

// An AES-GMAC nonce is the message ID, then four bytes whose first holds the bits
// below (MS-SMB2 3.1.4.1).
const (
	gmacNonceID   = 8
	gmacNonceBits = 4
	gmacNonce     = gmacNonceID + gmacNonceBits
)

// work is what one signature is computed in, kept for the next, so signing
// allocates nothing.
type work struct {
	hmac  hash.Hash // HMAC-SHA256's; nil under another algorithm
	nonce [gmacNonce]byte
	out   [sha256.Size]byte
}

// The bits past the message ID of an AES-GMAC nonce: who sent the message, and
// whether it is a CANCEL, which carries the message ID of another request
// (MS-SMB2 3.1.4.1).
const (
	senderClient byte = 0
	senderServer byte = 1
	nonceCancel  byte = 2
)

// newSigner is alg under key.
func newSigner(alg SigningAlg, key []byte) *Signer {
	s := &Signer{own: senderServer, peer: senderClient}
	s.free.New = func() any { return new(work) }
	if alg == SigningHMACSHA256 {
		s.free.New = func() any { return &work{hmac: hmac.New(sha256.New, key)} }
		s.sum = func(w *work, msg []byte, _ byte) {
			w.hmac.Reset()
			w.hmac.Write(msg)
			w.hmac.Sum(w.out[:0])
		}
		return s
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err) // never: the key is 16 bytes
	}
	if alg == SigningAESCMAC {
		s.sum = cmac(block)
		return s
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		panic(err) // never: AES's blocks are 16 bytes
	}
	// AES-GMAC is AES-GCM with nothing to encrypt (RFC 4543).
	s.sum = func(w *work, msg []byte, sender byte) {
		h := (*wire.Header)(msg)
		binary.LittleEndian.PutUint64(w.nonce[:], h.MessageID())
		w.nonce[gmacNonceID] = sender
		if h.Command() == wire.CommandCancel {
			w.nonce[gmacNonceID] |= nonceCancel
		}
		gcm.Seal(w.out[:0], w.nonce[:], nil, msg)
	}
	return s
}

// cmac is AES-CMAC (RFC 4493), which the standard library lacks.
//
// ponytail: a block at a time through cipher.Block, about AES's speed without
// its parallel rounds. AES-CMAC chains its blocks, so no library does much
// better. It signs for a client that offers no AES-GMAC.
func cmac(block cipher.Block) func(*work, []byte, byte) {
	const (
		padBit = 0x80 // the one bit that pads a short last block, zeros after it
		half   = aes.BlockSize / 2
	)
	var whole, cut [aes.BlockSize]byte // the subkeys K1 and K2
	block.Encrypt(whole[:], whole[:])
	double(&whole)
	cut = whole
	double(&cut)
	return func(w *work, msg []byte, _ byte) {
		x := w.out[:aes.BlockSize]
		clear(x)
		for len(msg) > aes.BlockSize {
			// Two words, since a call of subtle.XORBytes costs more than so few bytes.
			le := binary.LittleEndian
			le.PutUint64(x, le.Uint64(x)^le.Uint64(msg))
			le.PutUint64(x[half:], le.Uint64(x[half:])^le.Uint64(msg[half:]))
			block.Encrypt(x, x)
			msg = msg[aes.BlockSize:]
		}
		subtle.XORBytes(x, x, msg)
		if len(msg) == aes.BlockSize {
			subtle.XORBytes(x, x, whole[:])
		} else {
			x[len(msg)] ^= padBit
			subtle.XORBytes(x, x, cut[:])
		}
		block.Encrypt(x, x)
	}
}

// double is b times x in the field AES-CMAC's subkeys are made in (RFC 4493
// section 2.3).
func double(b *[aes.BlockSize]byte) {
	const (
		half    = aes.BlockSize / 2
		topBit  = 63
		reduced = 0x87 // what a bit shifted out of the block comes back as
	)
	hi, lo := binary.BigEndian.Uint64(b[:]), binary.BigEndian.Uint64(b[half:])
	binary.BigEndian.PutUint64(b[:], hi<<1|lo>>topBit)
	binary.BigEndian.PutUint64(b[half:], lo<<1^hi>>topBit*reduced)
}

// Client is the client's end of s, for a client the tests write: it signs what the
// session's client sends and checks what the server signed.
func (s *Signer) Client() *Signer {
	c := &Signer{sum: s.sum, own: s.peer, peer: s.own}
	c.free.New = s.free.New
	return c
}

// Sign marks msg, one message from its SMB2 header to the last byte of its
// padding, as signed, and signs it.
func (s *Signer) Sign(msg []byte) {
	h := (*wire.Header)(msg)
	h.SetSigned()
	*h.Signature() = s.signature(msg, s.own)
}

// Check reports whether msg, one message from its SMB2 header to the last byte
// of its padding, carries the signature the other end owes it.
func (s *Signer) Check(msg []byte) bool {
	got := *(*wire.Header)(msg).Signature()
	want := s.signature(msg, s.peer)
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}

// signature is msg's signature from sender, computed over zeros where the
// signature lies. It leaves msg as it was, which nothing else may read
// meanwhile.
func (s *Signer) signature(msg []byte, sender byte) (sig [wire.SignatureLen]byte) {
	field := (*wire.Header)(msg).Signature()
	was := *field
	clear(field[:])
	w := s.free.Get().(*work)
	s.sum(w, msg, sender)
	copy(sig[:], w.out[:])
	s.free.Put(w)
	*field = was
	return sig
}

// Format prints s as redacted, whatever the verb.
func (*Signer) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redacted) }

// LogValue logs s as redacted.
func (*Signer) LogValue() slog.Value { return slog.StringValue(redacted) }
