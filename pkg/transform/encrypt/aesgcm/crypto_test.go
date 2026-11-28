package aesgcm

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// wycheproofCase is one case of Wycheproof's AEAD schema, byte strings in hex.
type wycheproofCase struct {
	TcID    int    `json:"tcId"`
	Comment string `json:"comment"`
	Key     string `json:"key"`
	IV      string `json:"iv"`
	AAD     string `json:"aad"`
	Msg     string `json:"msg"`
	CT      string `json:"ct"`
	Tag     string `json:"tag"`
	Result  string `json:"result"`
}

// The fewest cases of each kind the filtered file holds, so a filter or a
// parse that matches nothing cannot pass empty.
const (
	minValid   = 30
	minInvalid = 20
)

// marker fills a dst's capacity before an open that must fail.
const marker = 0xa5

// TestWycheproof drives seal and open, the calls the transform makes once its
// keys are derived, with every Wycheproof AES-GCM case of a 256-bit key,
// 96-bit nonce and 128-bit tag: a valid case seals to its ciphertext and tag
// and opens to its message; an invalid one fails to open and leaves none of
// its message in dst's capacity.
func TestWycheproof(t *testing.T) {
	prof.Watch(t, prof.Options{})

	raw, err := os.ReadFile("testdata/wycheproof/aes_gcm_test.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		TestGroups []struct {
			Tests []wycheproofCase `json:"tests"`
		} `json:"testGroups"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("decoding the Wycheproof file: %v", err)
	}

	valid, invalid := 0, 0
	for _, g := range f.TestGroups {
		for _, c := range g.Tests {
			name := fmt.Sprintf("tcId %d (%s)", c.TcID, c.Comment)
			key, iv, aad, msg, sealed := unhex(t, c.Key), unhex(t, c.IV), unhex(t, c.AAD), unhex(t, c.Msg), unhex(t, c.CT+c.Tag)
			if len(key) != 32 || len(iv) != nonceLen {
				t.Fatalf("%s: a %d-byte key and %d-byte nonce, outside the filter", name, len(key), len(iv))
			}
			switch c.Result {
			case "valid":
				valid++
				if got, err := seal([32]byte(key), nil, iv, msg, aad); err != nil || !bytes.Equal(got, sealed) {
					t.Errorf("%s: seal = %x, %v; want %x", name, got, err, sealed)
				}
				if got, err := open([32]byte(key), nil, iv, sealed, aad); err != nil || !bytes.Equal(got, msg) {
					t.Errorf("%s: open = %x, %v; want %x", name, got, err, msg)
				}
			case "invalid":
				invalid++
				dst := bytes.Repeat([]byte{marker}, len(msg)+64)
				if got, err := open([32]byte(key), dst[:0], iv, sealed, aad); !errors.Is(err, errAuth) || got != nil {
					t.Errorf("%s: open = %x, %v; want errAuth and nothing", name, got, err)
				}
				if w := plainIn(dst, msg); w >= 0 {
					t.Errorf("%s: a failed open left its message's bytes at %d of dst", name, w)
				}
			default:
				t.Fatalf("%s: result %q, neither valid nor invalid", name, c.Result)
			}
		}
	}
	if valid < minValid || invalid < minInvalid {
		t.Errorf("ran %d valid and %d invalid cases, want at least %d and %d", valid, invalid, minValid, minInvalid)
	}
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex %q: %v", s, err)
	}
	return b
}

// window is the length of a plaintext run plainIn looks for.
const window = 8

// plainIn is the offset in buf's whole capacity of the first window of plain
// (all of plain when shorter), or -1. An empty plain is never found.
func plainIn(buf, plain []byte) int {
	if len(plain) == 0 {
		return -1
	}
	all := buf[:cap(buf)]
	for i := 0; i+min(window, len(plain)) <= len(plain); i++ {
		if j := bytes.Index(all, plain[i:i+min(window, len(plain))]); j >= 0 {
			return j
		}
	}
	return -1
}

// sealed is one body Encode wrote, with what it was written under.
type sealed struct {
	mem   *keystest.Memory
	tr    transform.Transform
	pin   keys.MaterialID
	hash  [32]byte
	plain []byte
	body  []byte
}

// encodeOne encodes plain under hash and a fresh data key of content key.
func encodeOne(t *testing.T, key []byte, hash [32]byte, plain []byte) sealed {
	t.Helper()
	mem := keystest.NewMemory()
	pin := mem.Give(testNS, keys.KindDataKey, "d", key)
	tr := build(t, mem)
	enc, err := tr.Encode(t.Context(), testNS, []keys.MaterialID{pin}, nil, hash, plain)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return sealed{mem, tr, pin, hash, plain, enc.Body}
}

// TestTagFailureLeavesNoPlaintext: a real body with a flipped tag byte,
// decoded into a dst of ample capacity, is ErrMalformed, returns nothing and
// leaves none of the plaintext in dst.
func TestTagFailureLeavesNoPlaintext(t *testing.T) {
	prof.Watch(t, prof.Options{})

	s := encodeOne(t, bytes.Repeat([]byte{0x11}, 32), [32]byte{1}, []byte("the plaintext a failed tag must not leave behind"))
	s.body[len(s.body)-1] ^= 0x01
	dst := bytes.Repeat([]byte{marker}, 2*len(s.plain))
	out, err := s.tr.Decode(t.Context(), testNS, dst[:0], s.hash, s.body, testMax, s.mem)
	if !errors.Is(err, transform.ErrMalformed) || out != nil {
		t.Errorf("Decode of a body with a flipped tag = %q, %v; want ErrMalformed and nothing", out, err)
	}
	if w := plainIn(dst, s.plain); w >= 0 {
		t.Errorf("a failed tag left the plaintext's bytes at %d of dst", w)
	}
}

// TestTwoInputsOneHash seals two inputs under one plaintext hash and data
// key, as a chunk declined and then compressed reaches the stage twice: both
// decode, their nonces differ, and the XOR of their ciphertexts is not the
// XOR of their inputs, so they share no keystream.
func TestTwoInputsOneHash(t *testing.T) {
	prof.Watch(t, prof.Options{})

	key, hash := bytes.Repeat([]byte{0x22}, 32), [32]byte{2}
	a := encodeOne(t, key, hash, []byte("the chunk as it reached the encrypt stage, uncompressed"))
	b := encodeOne(t, key, hash, []byte("the same chunk, compressed another way, of equal length"))
	if len(a.plain) != len(b.plain) {
		t.Fatalf("inputs of %d and %d bytes; the XOR check needs one length", len(a.plain), len(b.plain))
	}
	for _, s := range []sealed{a, b} {
		if out, err := s.tr.Decode(t.Context(), testNS, nil, hash, s.body, testMax, s.mem); err != nil || !bytes.Equal(out, s.plain) {
			t.Errorf("Decode of %q = %q, %v", s.plain, out, err)
		}
	}
	head := 2 + len("d")
	if na, nb := a.body[head:head+nonceLen], b.body[head:head+nonceLen]; bytes.Equal(na, nb) {
		t.Errorf("two inputs under one hash and data key got one nonce %x", na)
	}
	ct := func(s sealed) []byte { return s.body[head+nonceLen : len(s.body)-tagLen] }
	if bytes.Equal(xor(ct(a), ct(b)), xor(a.plain, b.plain)) {
		t.Error("the XOR of the two ciphertexts is the XOR of the two inputs: one keystream sealed both")
	}
}

func xor(a, b []byte) []byte {
	out := make([]byte, len(a))
	for i := range a {
		out[i] = a[i] ^ b[i]
	}
	return out
}

// TestSaltsAndKeys: two chunks under one data key get two salts, and one chunk
// under two data keys gets two bodies.
func TestSaltsAndKeys(t *testing.T) {
	prof.Watch(t, prof.Options{})

	k := (*[32]byte)(bytes.Repeat([]byte{0x33}, 32))
	if s1, s2 := salt(saltKey(k), [32]byte{3}), salt(saltKey(k), [32]byte{4}); s1 == s2 {
		t.Errorf("two chunk hashes under one data key got one salt %x", s1)
	}

	plain, hash := []byte("one chunk under two data keys"), [32]byte{5}
	a := encodeOne(t, bytes.Repeat([]byte{0x44}, 32), hash, plain)
	b := encodeOne(t, bytes.Repeat([]byte{0x55}, 32), hash, plain)
	if bytes.Equal(a.body, b.body) {
		t.Errorf("one chunk under two data keys got one body %x", a.body)
	}
}

// TestPlantedKey plants a known data key and searches every error the
// transform returns, from the refusals of Encode and of Decode, for the key's
// bytes and for every key derived from it, raw, in hex, in base64 and as Go
// prints a byte slice.
func TestPlantedKey(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := t.Context()
	planted := []byte("PLANTED-data-key-0123456789abcde")
	other := entity.NamespaceID{0: 0x0e}
	f := &failing{Memory: keystest.NewMemory()}
	pin := f.Give(testNS, keys.KindDataKey, "d", planted)
	chunkID := f.Give(testNS, keys.KindChunkIDKey, "c", planted)
	foreignNS := f.Give(other, keys.KindDataKey, "d", planted)
	long := f.Give(testNS, keys.KindDataKey, strings.Repeat("x", 256), planted)
	tr := build(t, f)
	hash, plain := [32]byte{6}, []byte("a chunk sealed under the planted key")

	var errs []error
	note := func(err error) {
		if err == nil {
			t.Fatal("a call the planted-key row expects to fail succeeded")
		}
		errs = append(errs, err)
	}
	enc, err := tr.Encode(ctx, testNS, []keys.MaterialID{pin}, nil, hash, plain)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	for _, m := range [][]keys.MaterialID{nil, {chunkID}, {foreignNS}, {pin, pin}, {long}} {
		_, err := tr.Encode(ctx, testNS, m, nil, hash, plain)
		note(err)
	}
	flipped := slices.Clone(enc.Body)
	flipped[len(flipped)-1] ^= 0x01
	for _, d := range []struct {
		hash [32]byte
		body []byte
		max  int
	}{
		{hash, flipped, testMax},
		{[32]byte{7}, enc.Body, testMax},
		{hash, enc.Body, len(plain) - 1},
		{hash, malformedHeaders[0].body, testMax},
	} {
		_, err := tr.Decode(ctx, testNS, nil, d.hash, d.body, d.max, f)
		note(err)
	}

	f.err = errors.New("the key service hung up")
	_, err = tr.Encode(ctx, testNS, []keys.MaterialID{pin}, nil, hash, plain)
	note(err)
	_, err = tr.Decode(ctx, testNS, nil, hash, enc.Body, testMax, f)
	note(err)
	f.err = nil

	f.Destroy(pin)
	_, err = tr.Decode(ctx, testNS, nil, hash, enc.Body, testMax, f)
	note(err)
	_, err = tr.Encode(ctx, testNS, []keys.MaterialID{pin}, nil, hash, plain)
	note(err)

	secrets := [][]byte{planted}
	for _, h := range [][32]byte{hash, {7}} {
		k := (*[32]byte)(planted)
		sk := saltKey(k)
		s := salt(sk, h)
		ck, nk := derive(k, h)
		secrets = append(secrets, sk[:], s[:], ck[:], nk[:])
	}
	for _, err := range errs {
		msg := err.Error()
		for _, sec := range secrets {
			for _, form := range []string{string(sec), hex.EncodeToString(sec), strings.ToUpper(hex.EncodeToString(sec)), base64.StdEncoding.EncodeToString(sec), base64.RawURLEncoding.EncodeToString(sec), fmt.Sprintf("%d", sec)} {
				if strings.Contains(msg, form) {
					t.Errorf("error %q holds key material %x", msg, sec)
				}
			}
		}
	}
	if len(errs) < 13 {
		t.Errorf("searched %d errors, want the 13 the row provokes", len(errs))
	}
}
