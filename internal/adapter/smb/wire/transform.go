package wire

import (
	"encoding/binary"
	"fmt"
)

// The TRANSFORM_HEADER's fields, by offset (MS-SMB2 2.2.41). Its ProtocolId is
// at 0, and its Reserved, at 40, is 0.
const (
	offTransformSignature = 4
	offTransformNonce     = 20
	offTransformSize      = 36 // OriginalMessageSize
	offTransformFlags     = 42 // Flags, EncryptionAlgorithm before 3.1.1
	offTransformSession   = 44
)

// encrypted is the one value of a transform header's Flags: the message is
// encrypted, or, before 3.1.1, encrypted with AES-128-CCM.
const encrypted = 0x0001

// The refusals of a transform header, each of which closes its connection
// unanswered (MS-SMB2 3.3.5.2.1.1).
var (
	errTransformShort = fmt.Errorf("%w: a transform header with no message after it", ErrUnaddressable)
	errTransformFlags = fmt.Errorf("%w: a transform header whose Flags are not 1", ErrUnaddressable)
	errTransformSize  = fmt.Errorf("%w: a transform header that counts another length than its message's", ErrUnaddressable)
)

// Transform is the TRANSFORM_HEADER in front of an encrypted message, read and
// written in place.
type Transform [TransformLen]byte

// IsTransform reports whether a transform header opens msg.
func IsTransform(msg []byte) bool {
	return len(msg) >= offTransformSignature && binary.LittleEndian.Uint32(msg) == protocolTransform
}

// DecodeTransform returns the transform header that opens msg, as a view of its
// bytes. It refuses one with no message after it, one whose Flags say anything
// but encrypted, and one whose OriginalMessageSize is not the length of the
// message, which none of the ciphers changes.
func DecodeTransform(msg []byte) (*Transform, error) {
	if !IsTransform(msg) || len(msg) <= TransformLen {
		return nil, errTransformShort
	}
	t := (*Transform)(msg)
	if binary.LittleEndian.Uint16(t[offTransformFlags:]) != encrypted {
		return nil, errTransformFlags
	}
	if uint64(binary.LittleEndian.Uint32(t[offTransformSize:])) != uint64(len(msg)-TransformLen) { //nolint:gosec // longer than TransformLen, checked above
		return nil, errTransformSize
	}
	return t, nil
}

// Set writes t as the header of an encrypted message of size bytes in session,
// with a zero signature and nonce for the cipher to fill.
func (t *Transform) Set(size int, session uint64) {
	*t = Transform{}
	binary.LittleEndian.PutUint32(t[:], protocolTransform)
	binary.LittleEndian.PutUint32(t[offTransformSize:], uint32(size)) //nolint:gosec // at most MaxRecord
	binary.LittleEndian.PutUint16(t[offTransformFlags:], encrypted)
	binary.LittleEndian.PutUint64(t[offTransformSession:], session)
}

// Signature is the message's authentication tag, in place.
func (t *Transform) Signature() *[SignatureLen]byte {
	return (*[SignatureLen]byte)(t[offTransformSignature:])
}

// Nonce is the header's Nonce, in place: the cipher's own in its first 11 or 12
// bytes, and zeros.
func (t *Transform) Nonce() []byte { return t[offTransformNonce:offTransformSize] }

// Authenticated is what the tag covers beside the message: the header from its
// Nonce on (MS-SMB2 3.1.4.3).
func (t *Transform) Authenticated() []byte { return t[offTransformNonce:] }

// SessionID is the session whose keys encrypt the message.
func (t *Transform) SessionID() uint64 {
	return binary.LittleEndian.Uint64(t[offTransformSession:])
}
