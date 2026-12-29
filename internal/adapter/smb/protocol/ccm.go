package protocol

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/subtle"
	"encoding/binary"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
)

var _ cipher.AEAD = ccm{}

var errTag = errors.New("smb: a message its key did not encrypt")

// ccmNonce is the length of AES-CCM's nonce in SMB, which leaves 4 bytes for the
// message's length (MS-SMB2 2.2.41).
const ccmNonce = 11

// ccm is AES-CCM (RFC 3610), which the standard library lacks, as SMB uses it: an
// 11-byte nonce, a 16-byte tag, and a transform header's 32 bytes as the
// additional data. Like Go's AES-GCM it takes a message in place and puts the
// tag past it.
//
// ponytail: the tag chains its blocks one at a time through cipher.Block, about
// AES's speed without its parallel rounds, and the message is read twice. No
// library does much better on the chain. It encrypts for a client that offers no
// AES-GCM, or that speaks 3.0 or 3.0.2.
type ccm struct{ block cipher.Block }

func (ccm) NonceSize() int { return ccmNonce }

func (ccm) Overhead() int { return wire.SignatureLen }

func (c ccm) Seal(dst, nonce, text, additional []byte) []byte {
	tag := c.mac(nonce, text, additional)
	out := append(dst, text...)
	stream := c.stream(nonce)
	stream.XORKeyStream(tag, tag)
	stream.XORKeyStream(out[len(dst):], out[len(dst):])
	return append(out, tag...)
}

func (c ccm) Open(dst, nonce, sealed, additional []byte) ([]byte, error) {
	if len(sealed) < wire.SignatureLen {
		return nil, errTag
	}
	end := len(sealed) - wire.SignatureLen
	tag := append([]byte(nil), sealed[end:]...)
	out := append(dst, sealed[:end]...)
	text := out[len(dst):]
	stream := c.stream(nonce)
	stream.XORKeyStream(tag, tag)
	stream.XORKeyStream(text, text)
	if subtle.ConstantTimeCompare(tag, c.mac(nonce, text, additional)) != 1 {
		clear(text)
		return nil, errTag
	}
	return out, nil
}

// The first byte of the block the tag's chain starts at, and of the key
// stream's: the length field's own length less one, and in the first the tag's
// length as half of what it has past two bytes, in three bits, and above them that
// there is additional data (RFC 3610 sections 2.2, 2.3).
const (
	ccmCounter    = aes.BlockSize - ccmFlags - ccmNonce - 1
	ccmTagShift   = 3
	ccmTagField   = (wire.SignatureLen - 2) / 2
	ccmAdditional = 1 << 6
	ccmStart      = ccmAdditional | ccmTagField<<ccmTagShift | ccmCounter
)

// The widths of that first byte, which the nonce follows, and of the length
// additional data begins with (RFC 3610 section 2.2).
const (
	ccmFlags         = 1
	ccmAdditionalLen = 2
)

// stream is the key stream under nonce: its first block hides the tag, and the
// rest the message.
func (c ccm) stream(nonce []byte) cipher.Stream {
	var first [aes.BlockSize]byte
	first[0] = ccmCounter
	copy(first[ccmFlags:], nonce)
	return cipher.NewCTR(c.block, first[:])
}

// mac is the tag of text and additional before the key stream hides it: AES-CBC's
// last block over a start that carries the nonce and text's length, additional
// behind its own length, and text, the last two each padded to a block with
// zeros. additional is 14 to 65,279 bytes.
func (c ccm) mac(nonce, text, additional []byte) []byte {
	x := make([]byte, aes.BlockSize)
	x[0] = ccmStart
	copy(x[ccmFlags:], nonce)
	binary.BigEndian.PutUint32(x[ccmFlags+ccmNonce:], uint32(len(text))) //nolint:gosec // at most wire.MaxRecord
	c.block.Encrypt(x, x)
	subtle.XORBytes(x, x, binary.BigEndian.AppendUint16(nil, uint16(len(additional)))) //nolint:gosec // as above
	n := subtle.XORBytes(x[ccmAdditionalLen:], x[ccmAdditionalLen:], additional)
	c.block.Encrypt(x, x)
	for _, p := range [...][]byte{additional[n:], text} {
		for len(p) > 0 {
			n := subtle.XORBytes(x, x, p)
			c.block.Encrypt(x, x)
			p = p[n:]
		}
	}
	return x
}
