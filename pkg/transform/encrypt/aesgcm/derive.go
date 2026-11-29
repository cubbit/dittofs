// Package aesgcm is the encryption transform: AES-256-GCM from the standard
// library, under a key derived per chunk from a namespace's data key and a
// nonce derived from the exact bytes it seals.
package aesgcm

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"

	"lukechampine.com/blake3"

	"github.com/cubbit/dittofs/pkg/transform"
)

// id is the transform's ID, which the chunk AAD carries.
const id transform.ID = 0x0010

// The labels of the chunk derivations, each used by one derivation alone.
const (
	labelSalt  = "dittofs chunk salt v2"
	labelKey   = "dittofs chunk key v2"
	labelNonce = "dittofs chunk nonce v2"
)

// nonceLen is the AES-GCM nonce's length.
const nonceLen = 12

// saltKey derives the key the salt is an HMAC under. Its HKDF salt is none,
// which crypto/hkdf takes as 32 zero bytes.
func saltKey(dataKey *[32]byte) [32]byte {
	return hkdf32(dataKey, nil, labelSalt)
}

// salt is the HMAC of the plaintext hash's bytes alone under the salt key.
//
// decision: one chunk under one data key always gets one salt, so its body
// under that key is deterministic, and a reader who can cause a write into the
// namespace can confirm content by comparison. Breaking that needs a per-block
// salt in the chunk key, which every ranged read would then need from
// somewhere other than the body. Mutually untrusting writers belong in
// separate namespaces; add the salt if a deployment must put them in one.
func salt(saltKey [32]byte, hash [32]byte) [32]byte {
	m := hmac.New(sha256.New, saltKey[:])
	m.Write(hash[:])
	return [32]byte(m.Sum(nil))
}

// chunkKey derives the AES-256-GCM key of the chunk the salt belongs to.
func chunkKey(dataKey *[32]byte, salt [32]byte) [32]byte {
	return hkdf32(dataKey, salt[:], labelKey)
}

// nonceKey derives the key of the keyed BLAKE3 hash that gives the nonce.
func nonceKey(dataKey *[32]byte, salt [32]byte) [32]byte {
	return hkdf32(dataKey, salt[:], labelNonce)
}

// hkdf32 is RFC 5869's HKDF-SHA256 with L = 32 and the label's ASCII bytes
// as info, with no prefix and no terminator.
//
// decision: hkdf.Key fails only for an output longer than 255 hashes, or, in
// FIPS 140-only mode, for a secret shorter than 112 bits; L is 32 and the
// secret a 32-byte data key, so neither can happen and an error here is a
// broken library, not a caller's mistake. Return an error if a derivation ever
// takes a secret of another length.
func hkdf32(secret *[32]byte, salt []byte, label string) [32]byte {
	k, err := hkdf.Key(sha256.New, secret[:], salt, label, 32)
	if err != nil {
		panic("aesgcm: HKDF-SHA256 with L = 32 failed: " + err.Error())
	}
	return [32]byte(k)
}

// chunkAAD appends to dst the chunk AAD: the transform ID (2 bytes), the
// format version (1 byte), the data key ID and the plaintext hash, each of
// the last two after its length as 4 bytes. Integers are big-endian. The
// caller bounds the key ID to 255 bytes, the most the body's header records.
func chunkAAD(dst []byte, version byte, keyID string, hash [32]byte) []byte {
	dst = binary.BigEndian.AppendUint16(dst, uint16(id))
	dst = append(dst, version)
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(keyID)))
	dst = append(dst, keyID...)
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(hash)))
	return append(dst, hash[:]...)
}

// nonceHead is the chunk nonce input up to the input itself: the chunk AAD
// after its length, then the input's length. The input follows it, streamed
// into the hash rather than copied. Lengths are 4 bytes, big-endian; the
// caller bounds the input to the chunk maximum, far below 2³² bytes.
func nonceHead(aad []byte, inputLen int) []byte {
	dst := binary.BigEndian.AppendUint32(nil, uint32(len(aad)))
	dst = append(dst, aad...)
	return binary.BigEndian.AppendUint32(dst, uint32(inputLen))
}

// nonce is the first 12 bytes of BLAKE3's keyed mode under the nonce key over
// the chunk nonce input. BLAKE3's output of any length is a prefix of its one
// output stream, so a 12-byte hash is those first 12 bytes. Every BLAKE3 call
// of the transform is here, so a change of library touches this function only.
func nonce(nonceKey [32]byte, aad, input []byte) [nonceLen]byte {
	h := blake3.New(nonceLen, nonceKey[:])
	// A hash's Write never returns an error.
	_, _ = h.Write(nonceHead(aad, len(input)))
	_, _ = h.Write(input)
	return [nonceLen]byte(h.Sum(nil))
}
