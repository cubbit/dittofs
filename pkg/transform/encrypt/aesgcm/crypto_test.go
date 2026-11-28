package aesgcm

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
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

// The cases of each kind the filtered file holds, so a filter or a parse
// that drops any cannot pass.
const (
	wantValid   = 39
	wantInvalid = 27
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
		NumberOfTests int `json:"numberOfTests"`
		TestGroups    []struct {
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
				if i := written(dst); i >= 0 {
					t.Errorf("%s: a failed open left byte %#02x at %d of dst", name, dst[i], i)
				}
			default:
				t.Fatalf("%s: result %q, neither valid nor invalid", name, c.Result)
			}
		}
	}
	if valid != wantValid || invalid != wantInvalid || valid+invalid != f.NumberOfTests {
		t.Errorf("ran %d valid and %d invalid cases, want %d and %d, of the file's %d", valid, invalid, wantValid, wantInvalid, f.NumberOfTests)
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

// written is the offset of the first byte of buf's whole capacity, filled
// with marker before a failed open, that is neither marker nor the zero
// crypto/cipher clears its output to, or -1: any other byte is what the open
// wrote and left.
func written(buf []byte) int {
	for i, b := range buf[:cap(buf)] {
		if b != marker && b != 0 {
			return i
		}
	}
	return -1
}

// encoded is one body Encode wrote, with what it was written under.
type encoded struct {
	mem   *keystest.Memory
	tr    transform.Transform
	hash  [32]byte
	plain []byte
	body  []byte
}

// encodeOne encodes plain under hash and a fresh data key of content key.
func encodeOne(t *testing.T, key []byte, hash [32]byte, plain []byte) encoded {
	t.Helper()
	mem := keystest.NewMemory()
	pin := mem.Give(testNS, keys.KindDataKey, "d", key)
	tr := build(t, mem)
	enc, err := tr.Encode(t.Context(), testNS, []keys.MaterialID{pin}, nil, hash, plain)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return encoded{mem, tr, hash, plain, enc.Body}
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
	if i := written(dst); i >= 0 {
		t.Errorf("a failed tag left byte %#02x at %d of dst", dst[i], i)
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
	for _, s := range []encoded{a, b} {
		if out, err := s.tr.Decode(t.Context(), testNS, nil, hash, s.body, testMax, s.mem); err != nil || !bytes.Equal(out, s.plain) {
			t.Errorf("Decode of %q = %q, %v", s.plain, out, err)
		}
	}
	head := 2 + len("d") // version, key ID length, key ID (RFC 5 Appendix B.1)
	if na, nb := a.body[head:head+nonceLen], b.body[head:head+nonceLen]; bytes.Equal(na, nb) {
		t.Errorf("two inputs under one hash and data key got one nonce %x", na)
	}
	ct := func(s encoded) []byte { return s.body[head+nonceLen : len(s.body)-tagLen] }
	if bytes.Equal(xor(ct(a), ct(b)), xor(a.plain, b.plain)) {
		t.Error("the XOR of the two ciphertexts is the XOR of the two inputs: one keystream sealed both")
	}
}

func xor(a, b []byte) []byte {
	out := make([]byte, len(a))
	subtle.XORBytes(out, a, b)
	return out
}

// TestSaltsAndKeys: two chunks under one data key get two salts; one chunk
// under two data keys gets two chunk keys, two nonce keys and two bodies. A
// derivation that reaches the data key only through the salt still passes;
// the chunk vectors pin each derivation's exact inputs.
func TestSaltsAndKeys(t *testing.T) {
	prof.Watch(t, prof.Options{})

	k := (*[32]byte)(bytes.Repeat([]byte{0x33}, 32))
	if s1, s2 := salt(saltKey(k), [32]byte{3}), salt(saltKey(k), [32]byte{4}); s1 == s2 {
		t.Errorf("two chunk hashes under one data key got one salt %x", s1)
	}

	plain, hash := []byte("one chunk under two data keys"), [32]byte{5}
	k1, k2 := bytes.Repeat([]byte{0x44}, 32), bytes.Repeat([]byte{0x55}, 32)
	ck1, nk1 := derive((*[32]byte)(k1), hash)
	ck2, nk2 := derive((*[32]byte)(k2), hash)
	if ck1 == ck2 || nk1 == nk2 {
		t.Errorf("one chunk under two data keys: chunk keys %x and %x, nonce keys %x and %x; want both pairs to differ", ck1, ck2, nk1, nk2)
	}
	a := encodeOne(t, k1, hash, plain)
	b := encodeOne(t, k2, hash, plain)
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
	// Binary, so no run of it is a word an error spells anyway.
	sum := sha256.Sum256([]byte("the planted data key"))
	planted := sum[:]
	other := entity.NamespaceID{0: 0x0e}
	f := &failing{Memory: keystest.NewMemory()}
	pin := f.Give(testNS, keys.KindDataKey, "d", planted)
	chunkID := f.Give(testNS, keys.KindChunkIDKey, "c", planted)
	foreignNS := f.Give(other, keys.KindDataKey, "d", planted)
	long := f.Give(testNS, keys.KindDataKey, strings.Repeat("x", 256), planted)
	short := f.Give(testNS, keys.KindDataKey, "short", planted[:16])
	almost := f.Give(testNS, keys.KindDataKey, "almost", planted[:31])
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
	for _, m := range [][]keys.MaterialID{nil, {chunkID}, {foreignNS}, {pin, pin}, {long}, {short}, {almost}} {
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

	// A body naming a key the provider holds at the wrong length.
	for _, id := range []string{"short", "almost"} {
		wrong := slices.Clone(enc.Body)
		wrong = append(append([]byte{version, byte(len(id))}, id...), wrong[2+len("d"):]...)
		_, err := tr.Decode(ctx, testNS, nil, hash, wrong, testMax, f)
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

	k := (*[32]byte)(planted)
	sk := saltKey(k)
	secrets := [][]byte{planted, sk[:]}
	for _, h := range [][32]byte{hash, {7}} {
		s := salt(sk, h)
		ck, nk := derive(k, h)
		secrets = append(secrets, s[:], ck[:], nk[:])
	}
	for _, err := range errs {
		msg := err.Error()
		for _, sec := range secrets {
			if form, at := leaked(msg, sec); at >= 0 {
				t.Errorf("error %q holds key material %x, %s, at byte %d", msg, sec, form, at)
			}
		}
	}
}

// leakWindow is the shortest run of a secret's bytes, or of one of its
// printed forms, that leaked counts as a leak: a part of a key is a leak.
const leakWindow = 8

// leaked is the first printed form of sec, and the offset in msg, of a
// leakWindow-long run of that form msg holds, or -1: the raw bytes, hex in
// both cases, base64 in its four encodings, and Go's %d, %v, %q and %x.
func leaked(msg string, sec []byte) (string, int) {
	h := hex.EncodeToString(sec)
	for _, f := range []struct{ name, s string }{
		{"raw", string(sec)},
		{"hex", h},
		{"upper-case hex", strings.ToUpper(h)},
		{"base64", base64.StdEncoding.EncodeToString(sec)},
		{"unpadded base64", base64.RawStdEncoding.EncodeToString(sec)},
		{"URL base64", base64.URLEncoding.EncodeToString(sec)},
		{"unpadded URL base64", base64.RawURLEncoding.EncodeToString(sec)},
		{"%d", fmt.Sprintf("%d", sec)},
		{"%q", strconv.Quote(string(sec))},
		{"% x", fmt.Sprintf("% x", sec)},
	} {
		for i := 0; i+leakWindow <= len(f.s); i++ {
			if at := strings.Index(msg, f.s[i:i+leakWindow]); at >= 0 {
				return f.name, at
			}
		}
	}
	return "", -1
}
