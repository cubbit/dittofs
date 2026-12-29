package protocol

import (
	"crypto/sha512"
	"fmt"
	"io"
	"log/slog"
)

// Preauth is the preauthentication integrity hash of SMB 3.1.1: SHA-512 of the
// hash so far and the next message, the first taken into 64 zero bytes, its
// zero value (MS-SMB2 3.3.5.4, 3.3.5.5.3). A connection's covers its NEGOTIATE
// and the reply. A session's goes on from its connection's over the
// session's own SESSION_SETUPs, and the session's keys derive from it.
//
// It never changes: Add returns another, so a session's is never moved by
// another session's messages. It is a secret of the node's memory (RFC 22
// §4.1), so it prints and logs as redacted, and is held by pointer, so that a
// struct printed whole shows an address in its place.
type Preauth struct{ sum *[sha512.Size]byte }

// Add is p with msg taken in: a whole message, from its SMB2 header to its
// last byte.
func (p Preauth) Add(msg []byte) Preauth {
	if p.sum == nil {
		p.sum = new([sha512.Size]byte)
	}
	h := sha512.New()
	h.Write(p.sum[:])
	h.Write(msg)
	next := new([sha512.Size]byte)
	h.Sum(next[:0])
	return Preauth{next}
}

// bytes is the hash, 64 zeros before any message.
func (p Preauth) bytes() []byte {
	if p.sum == nil {
		return make([]byte, sha512.Size)
	}
	return p.sum[:]
}

const redacted = "[redacted]"

// Format prints p as redacted, whatever the verb.
func (Preauth) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redacted) }

// LogValue logs p as redacted.
func (Preauth) LogValue() slog.Value { return slog.StringValue(redacted) }
