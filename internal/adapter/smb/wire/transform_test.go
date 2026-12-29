package wire

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"testing"
)

// sealedWrite is the reply to a WRITE as Windows encrypted it with AES-128-GCM:
// its transform header, then the message (Microsoft's "SMB 3.1.1 encryption in
// Windows 10").
const sealedWrite = "fd534d42" + "acbe1cb7ed343adf1725ef144d90d4b0" + "e06831dd2e8eb7b40000000000000000" +
	"50000000" + "0000" + "0100" + "2500000000100000" +
	"26bbbf949983a6c1c796559d0f2c510cb651d1f7b6ac8ded32a2a0b8f2d793a8" +
	"15c6f6b848d69767a215841a42d400ae6ddb5f0b44173a014973321fdd7950da" +
	"6179159b82e03c9e18a050ff0ea1c967"

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A transform header is read where it lies, and written as Windows writes one.
// Catches a field read or written at another's offset, and additional data that
// does not start at the nonce.
func TestATransformHeaderIsReadAndWrittenInPlace(t *testing.T) {
	msg := unhex(t, sealedWrite)
	h, err := DecodeTransform(msg)
	if err != nil {
		t.Fatal(err)
	}
	if h.SessionID() != 0x100000000025 {
		t.Errorf("SessionID = %#x, want 0x100000000025", h.SessionID())
	}
	for _, f := range []struct {
		name     string
		got      []byte
		from, to int
	}{
		{"Signature", h.Signature()[:], 4, 20},
		{"Nonce", h.Nonce(), 20, 36},
		{"Authenticated", h.Authenticated(), 20, 52},
	} {
		if !bytes.Equal(f.got, msg[f.from:f.to]) || &f.got[0] != &msg[f.from] {
			t.Errorf("%s = %x, want the message's bytes %d to %d in place, %x", f.name, f.got, f.from, f.to, msg[f.from:f.to])
		}
	}
	w := Transform(bytes.Repeat([]byte{0xff}, TransformLen))
	w.Set(len(msg)-TransformLen, 0x100000000025)
	if got := w.Signature(); *got != ([16]byte{}) || !bytes.Equal(w.Nonce(), make([]byte, 16)) {
		t.Errorf("Set leaves the signature %x and the nonce %x, want zeros", *got, w.Nonce())
	}
	copy(w.Signature()[:], h.Signature()[:])
	copy(w.Nonce(), h.Nonce())
	if !bytes.Equal(w[:], msg[:TransformLen]) {
		t.Errorf("a header written as Windows' is\n%x, want\n%x", w[:], msg[:TransformLen])
	}
}

// A transform header that cannot be one of an encrypted message is refused, and
// so its connection closes (MS-SMB2 3.3.5.2.1.1).
func TestDecodeTransformRefuses(t *testing.T) {
	whole := unhex(t, sealedWrite)
	patched := func(at int, v ...byte) []byte {
		b := bytes.Clone(whole)
		copy(b[at:], v)
		return b
	}
	for name, msg := range map[string][]byte{
		"no message after it":                 whole[:TransformLen],
		"no message after it, and says so":    patched(36, 0, 0, 0, 0)[:TransformLen],
		"cut short":                           whole[:TransformLen-1],
		"nothing":                             nil,
		"SMB2's protocol ID":                  patched(0, 0xfe),
		"Flags 0":                             patched(42, 0),
		"Flags 0x0101":                        patched(43, 1),
		"a message a byte shorter than it is": patched(36, 0x4f),
		"a message a byte longer than it is":  patched(36, 0x51),
		"a message of 4 GiB more":             patched(39, 0xff),
	} {
		if h, err := DecodeTransform(msg); h != nil || !errors.Is(err, ErrUnaddressable) {
			t.Errorf("%s: DecodeTransform = %v, %v; want no header and ErrUnaddressable", name, h, err)
		}
	}
	if IsTransform(patched(0, 0xfe)) || IsTransform(whole[:3]) || !IsTransform(whole[:4]) {
		t.Error("IsTransform does not go by the protocol ID alone")
	}
}

// FuzzTransform decodes a transform header from any bytes. The oracle is its own
// reading of them: a header is returned exactly for one that counts the bytes
// after it, in place, so no forged length is ever trusted.
func FuzzTransform(f *testing.F) {
	whole := unhex(f, sealedWrite)
	f.Add(whole)
	f.Add(whole[:TransformLen])
	f.Add(whole[:TransformLen+1])
	long := bytes.Clone(whole)
	binary.LittleEndian.PutUint32(long[36:], 0xffffffff)
	f.Add(long)
	f.Fuzz(func(t *testing.T, msg []byte) {
		h, err := DecodeTransform(msg)
		ok := len(msg) > 52 && string(msg[:4]) == "\xfdSMB" && msg[42] == 1 && msg[43] == 0 &&
			uint64(binary.LittleEndian.Uint32(msg[36:])) == uint64(len(msg)-52)
		if (err == nil) != ok || (h != nil) != ok {
			t.Fatalf("DecodeTransform(%x) = %v, %v; want a header: %v", msg, h != nil, err, ok)
		}
		if ok && (&h[0] != &msg[0] || h.SessionID() != binary.LittleEndian.Uint64(msg[44:])) {
			t.Fatalf("DecodeTransform(%x) is not a view of it, or reads session %#x", msg, h.SessionID())
		}
	})
}
