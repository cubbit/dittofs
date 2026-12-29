package protocol

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

// Sealer encrypts what the server sends in one session, and decrypts what the
// session's client sends (MS-SMB2 3.1.4.3, 3.3.5.2.1.1). One serves every
// channel of its session for as long as its keys live, a re-authentication
// included, since it holds the count that keeps a nonce from repeating under the
// server's key (RFC 22 §3.2). It is safe for concurrent use. Like the keys it
// holds, it prints and logs as redacted.
//
// decision: the count starts at a random value and not at 0, since 3.0 and 3.0.2
// derive a session's keys from its session key alone: two sessions given one
// session key encrypt under one key, and counts from 0 would take the same
// nonces. Overturned if a session's nonces come to be drawn from a space no
// other session under its key has.
type Sealer struct {
	server, client cipher.AEAD // by who encrypts with it
	sent           atomic.Uint64
	fill           [nonceFill]byte // what a nonce has past the count; AES-CCM's takes the first 3
}

// Sealer encrypts and decrypts a session's messages on the connections that
// negotiated n, whose cipher it uses; nil where that is none. preauth is the
// session's hash, which its keys derive from on 3.1.1.
func (k SessionKey) Sealer(n *Negotiated, preauth Preauth) *Sealer {
	if n.Caps.Encryption == CipherNone {
		return nil
	}
	server, client := k.encryption(n, preauth)
	return newSealer(n.Caps.Encryption, server, client)
}

// A nonce is the count of the messages encrypted, then the session's own bytes.
const (
	nonceCount = 8
	nonceFill  = 4
)

// newSealer is c under the server's key and the client's.
func newSealer(c Cipher, server, client []byte) *Sealer {
	var first [nonceCount + nonceFill]byte
	_, _ = rand.Read(first[:]) // never fails
	s := &Sealer{server: aead(c, server), client: aead(c, client), fill: [nonceFill]byte(first[nonceCount:])}
	s.sent.Store(binary.LittleEndian.Uint64(first[:]))
	return s
}

// aead is c under key.
func aead(c Cipher, key []byte) cipher.AEAD {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err) // never: the key is 16 or 32 bytes
	}
	if c == CipherAES128CCM || c == CipherAES256CCM {
		return ccm{block}
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		panic(err) // never: AES's blocks are 16 bytes
	}
	return gcm
}

// sealRoom is what Seal adds to a message: the transform header in front, and
// past the message the tag, before it is copied to that header.
const sealRoom = wire.TransformLen + wire.SignatureLen

// Seal encrypts a message of session in place: rec is room for its transform
// header, which Seal writes, and then the message. It reports false, changing
// nothing, where rec's capacity does not hold a tag more.
func (s *Sealer) Seal(rec []byte, session uint64) bool {
	if cap(rec)-len(rec) < wire.SignatureLen {
		return false
	}
	t, msg := (*wire.Transform)(rec), rec[wire.TransformLen:]
	t.Set(len(msg), session)
	nonce := t.Nonce()[:s.server.NonceSize()]
	copy(nonce[nonceCount:], s.fill[:])
	binary.LittleEndian.PutUint64(nonce, s.sent.Add(1))
	sealed := s.server.Seal(msg[:0], nonce, msg, t.Authenticated())
	*t.Signature() = [wire.SignatureLen]byte(sealed[len(msg):])
	return true
}

// Open decrypts rec in place, a message of the session's client behind the
// transform header t that opens rec and that stays as it is. It reports false for
// one its client's key did not encrypt, whose bytes are then spoiled.
func (s *Sealer) Open(rec []byte, t *wire.Transform) bool {
	text := rec[wire.TransformLen:]
	n := s.client.NonceSize()
	if cap(rec)-len(rec) >= wire.SignatureLen {
		_, err := s.client.Open(text[:0], t.Nonce()[:n], append(text, t.Signature()[:]...), t.Authenticated())
		return err == nil
	}
	// The cipher takes the tag past the message, where a record that fills its
	// buffer has no room: the message moves over the header's end for the call.
	was := *t
	moved := rec[wire.TransformLen-wire.SignatureLen:]
	copy(moved, text)
	copy(moved[len(text):], was.Signature()[:])
	_, err := s.client.Open(moved[:0], was.Nonce()[:n], moved, was.Authenticated())
	copy(text, moved[:len(text)])
	*t = was
	return err == nil
}

// Format prints s as redacted, whatever the verb.
func (*Sealer) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redacted) }

// LogValue logs s as redacted.
func (*Sealer) LogValue() slog.Value { return slog.StringValue(redacted) }
