// Package nfswire holds the XDR writer and reader the wire-diff scripts build
// their calls' arguments with and read the few result fields they chase (a
// file handle, a client ID, a session ID, a stateid), and the runner and the
// registry the scripts run through. Only the argument and result bodies are
// hand-built, sharing no codec with the server the scripts check (RFC 20
// section 5.4); the RPC envelope and the record marking around them come from
// nfsclient, over the adapter's wire package, as RFC 20 section 8.2 allows. A
// script drives the protocol itself, sending exactly the bytes its bytes say.
package nfswire

import (
	"encoding/binary"
	"errors"
)

// XDR's widths, named for the fields they serve (RFC 4506 section 4.5: every
// field's byte count is a multiple of the unit, with zero fill; section 4.4:
// an unsigned int's four bytes, big-endian; section 4.10: a variable-length
// opaque's counted length).
//
// decision: the widths are declared here, not taken from the adapter's wire
// package where the numbers rule would put them, because TestImports refuses
// internal/adapter/nfs/wire in this package: the argument and result bodies
// share no codec with the server they check.
const (
	xdrUnit  = 4 // the four-byte width every field pads to
	lenWord  = 4 // an unsigned int's bytes: a length, a status, an enum
	xdrHyper = 8 // an unsigned hyper's bytes (RFC 4506 section 4.6)
)

// padToUnit is n rounded up to XDR's four-byte width.
func padToUnit(n int) int {
	return (n + xdrUnit - 1) &^ (xdrUnit - 1)
}

// errShort is a read cut short: fewer bytes behind a field's length than its
// length says, or fewer than a word needs. A peer's length is data, never a
// promise about the bytes behind it, so a reader that trusts it reads past
// the buffer.
var errShort = errors.New("nfswire: the bytes end inside the field")

// Writer appends XDR: unsigned 32 and 64-bit integers, fixed and variable
// opaques with their zero padding, and strings (RFC 4506). A script builds
// each call's arguments with it, by hand, rather than sharing the server's
// codec.
type Writer struct{ b []byte }

// Uint32 appends v as XDR's unsigned int (RFC 4506 section 4.4): big-endian,
// four bytes. It is also the bool, the enum and the length word.
func (w *Writer) Uint32(v uint32) {
	w.b = binary.BigEndian.AppendUint32(w.b, v)
}

// Uint64 appends v as XDR's unsigned hyper (RFC 4506 section 4.6): big-endian,
// eight bytes.
func (w *Writer) Uint64(v uint64) {
	w.b = binary.BigEndian.AppendUint64(w.b, v)
}

// Fixed appends p as fixed-length opaque data (RFC 4506 section 4.9): p's
// bytes then, when they end off the unit, enough zero fill to reach it. The
// width is the caller's, so a fixed opaque that over-declares its length is
// a fault of the script that names it.
func (w *Writer) Fixed(p []byte) {
	w.b = append(w.b, p...)
	w.b = append(w.b, make([]byte, padToUnit(len(p))-len(p))...)
}

// Opaque appends p as variable-length opaque data (RFC 4506 section 4.10):
// its length, the bytes, and the same zero fill.
func (w *Writer) Opaque(p []byte) {
	w.Uint32(uint32(len(p)))
	w.Fixed(p)
}

// String appends s as an XDR string (RFC 4506 section 4.11), whose encoding
// is a variable-length opaque's.
func (w *Writer) String(s string) {
	w.Opaque([]byte(s))
}

// Bytes is everything written so far.
func (w *Writer) Bytes() []byte {
	return w.b
}

// Reader reads XDR out of a reply's accepted body, bounds-checked: every read
// whose length or padding runs past the bytes ends in an error, and a length
// larger than the bytes left is refused before anything is read, whatever the
// peer says.
type Reader struct {
	b   []byte
	off int
}

// NewReader reads XDR out of b, from its start.
func NewReader(b []byte) *Reader {
	return &Reader{b: b}
}

// Len is the bytes left.
func (r *Reader) Len() int {
	return len(r.b) - r.off
}

// Uint32 reads XDR's unsigned int (RFC 4506 section 4.4).
func (r *Reader) Uint32() (uint32, error) {
	if r.Len() < lenWord {
		return 0, errShort
	}

	v := binary.BigEndian.Uint32(r.b[r.off:])
	r.off += lenWord

	return v, nil
}

// Uint64 reads XDR's unsigned hyper (RFC 4506 section 4.6).
func (r *Reader) Uint64() (uint64, error) {
	if r.Len() < xdrHyper {
		return 0, errShort
	}

	v := binary.BigEndian.Uint64(r.b[r.off:])
	r.off += xdrHyper

	return v, nil
}

// Fixed reads n bytes of fixed-length opaque data with its padding (RFC 4506
// section 4.9): n, and enough zero fill behind it to reach the unit. What it
// returns aliases the reader's bytes, and the padding is left unread. A
// negative n, as a length word of 2^31 or more becomes on a 32-bit int, is
// refused like a length past the bytes.
func (r *Reader) Fixed(n int) ([]byte, error) {
	padded := padToUnit(n)
	if n < 0 || padded < n || r.Len() < padded {
		return nil, errShort
	}

	at := r.off
	r.off += padded

	return r.b[at : at+n], nil
}

// Opaque reads variable-length opaque data (RFC 4506 section 4.10): its
// counted length, the bytes, and their padding.
func (r *Reader) Opaque() ([]byte, error) {
	n, err := r.Uint32()
	if err != nil {
		return nil, err
	}

	return r.Fixed(int(n))
}
