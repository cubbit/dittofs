package transformtest

import (
	"bytes"
	"cmp"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"

	"lukechampine.com/blake3"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// RFC 5's labels and contexts, written here from the RFC's text rather than
// read from the file, so a script that drifts from the text fails as a hand
// edit of the file does.
const (
	chainContext = "dittofs transform chain id v1"
	keyCheck     = "dittofs key check v1"
	chunkSalt    = "dittofs chunk salt v2"
	chunkKey     = "dittofs chunk key v2"
	chunkNonce   = "dittofs chunk nonce v2"
	keysObject   = "dittofs keys object v1"
)

// same fails t naming field when got is not want.
func same(t *testing.T, field string, got, want []byte) {
	t.Helper()

	if !bytes.Equal(got, want) {
		t.Errorf("%s: recomputed %x, file holds %x", field, got, want)
	}
}

// differs fails t naming the variant when it gives the vector's own value,
// so the vector could not tell the variant's bug from the rule.
func differs(t *testing.T, variant string, got, vector []byte) {
	t.Helper()

	if bytes.Equal(got, vector) {
		t.Errorf("%s gives the vector's own value %x, want another", variant, got)
	}
}

// prefixed is a joined field of RFC 5 Appendix B.1: its length, then its
// bytes. width and order are the rule's, 4 bytes big-endian, except in the
// wrong variants.
func prefixed(dst, field []byte, width int, order binary.AppendByteOrder) []byte {
	if width == 2 {
		dst = order.AppendUint16(dst, uint16(len(field)))
	} else {
		dst = order.AppendUint32(dst, uint32(len(field)))
	}

	return append(dst, field...)
}

func be4(dst, field []byte) []byte { return prefixed(dst, field, 4, binary.BigEndian) }

func hmacSHA256(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)

	return m.Sum(nil)
}

// chainEncoding is how encodeChain lays out the encoded chain: RFC 5 §2.8's
// table when zero, and each field a wrong variant the vectors must tell apart.
type chainEncoding struct {
	width    int                    // a length prefix's width: 4, or 2
	order    binary.AppendByteOrder // big-endian, or little-endian
	reversed bool                   // the materials in the reverse of kind-then-ID order
	byID     bool                   // the materials sorted by ID alone
	flipped  bool                   // the first material's fingerprint with one bit flipped
}

// encodeChain is RFC 5 §2.8's encoded chain of c's inputs, with each
// fingerprint computed from its material.
func encodeChain(c Chain, e chainEncoding) []byte {
	if e.width == 0 {
		e.width, e.order = 4, binary.BigEndian
	}

	out := []byte{byte(len(c.Transforms))}

	for _, tr := range c.Transforms {
		out = binary.BigEndian.AppendUint16(out, uint16(tr.ID))
		out = append(out, tr.Version)
		out = prefixed(out, tr.LengthKey, e.width, e.order)

		ms := slices.Clone(tr.Materials)
		slices.SortFunc(ms, func(a, b ChainMaterial) int {
			if e.byID {
				return strings.Compare(a.ID, b.ID)
			}

			return cmp.Or(strings.Compare(a.Kind, b.Kind), strings.Compare(a.ID, b.ID))
		})

		if e.reversed {
			slices.Reverse(ms)
		}

		out = append(out, byte(len(ms)))

		for i, m := range ms {
			fp := hmacSHA256(m.Material, []byte(keyCheck))
			if e.flipped && i == 0 {
				fp[0] ^= 1
			}

			out = prefixed(out, []byte(m.Kind), e.width, e.order)
			out = prefixed(out, []byte(m.ID), e.width, e.order)
			out = append(out, fp...)
		}
	}

	return out
}

// chainID is BLAKE3's key-derivation mode under RFC 5 §2.8's context.
func chainID(encoded []byte) []byte {
	out := make([]byte, 32)
	blake3.DeriveKey(out, chainContext, encoded)

	return out
}

// derivations is RFC 5 Appendix B.1's chunk derivations, with infoPrefixed
// the wrong variant that length-prefixes each HKDF info.
type derivations struct {
	saltKey, salt, chunkKey, nonceKey []byte
}

func derive(t *testing.T, dataKey, hash []byte, infoPrefixed bool) derivations {
	t.Helper()

	key := func(salt []byte, label string) []byte {
		info := label
		if infoPrefixed {
			info = string(be4(nil, []byte(label)))
		}

		k, err := hkdf.Key(sha256.New, dataKey, salt, info, 32)
		if err != nil {
			t.Fatalf("HKDF under %q: %v", label, err)
		}

		return k
	}

	var d derivations
	d.saltKey = key(nil, chunkSalt) // crypto/hkdf takes no salt as 32 zero bytes
	d.salt = hmacSHA256(d.saltKey, hash)
	d.chunkKey = key(d.salt, chunkKey)
	d.nonceKey = key(d.salt, chunkNonce)

	return d
}

// chunkAAD is Appendix B.1's chunk AAD.
func chunkAAD(c Chunk) []byte {
	aad := binary.BigEndian.AppendUint16(nil, uint16(c.TransformID))
	aad = append(aad, c.Version)
	aad = be4(aad, []byte(c.DataKeyID))

	return be4(aad, c.PlaintextHash[:])
}

// keyed is the first 32 bytes of BLAKE3's keyed mode under key, whose first
// 12 are a chunk's nonce.
func keyed(key, input []byte) []byte {
	h := blake3.New(32, key)
	_, _ = h.Write(input) // a Hasher's Write never fails

	return h.Sum(nil)
}

func gcmSeal(t *testing.T, key, nonce, plain, aad []byte) []byte {
	t.Helper()

	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("AES-256 under a %d-byte key: %v", len(key), err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("GCM: %v", err)
	}

	return gcm.Seal(nil, nonce, plain, aad)
}

// Every vector equals its recomputation in Go from its inputs and RFC 5's
// tables, as LoadVectors hands them to the checks that read them.
func TestVectorsRecompute(t *testing.T) {
	prof.Watch(t, prof.Options{})

	v := LoadVectors(t)

	t.Run("chains", func(t *testing.T) {
		// Encryption (Appendix B) has no length-affecting setting; zstd
		// (Appendix A) keys its level as one signed byte, here 3.
		encrypt := func(materials ...string) string {
			return strings.Join(append([]string{"0x0010 v1 []"}, materials...), " ")
		}
		zstd3 := "0x0001 v1 [03]"

		for _, c := range []struct {
			field string
			chain Chain
			want  []string // per transform: ID, version, length key, then kind/ID of each material in file order
		}{
			{"chains.empty", v.EmptyChain, nil},
			{"chains.encrypt", v.EncryptChain, []string{encrypt("data-key/d1")}},
			{"chains.compress_then_encrypt", v.CompressEncryptChain, []string{zstd3, encrypt("data-key/d2", "chunk-id-key/z1")}},
		} {
			var got []string

			for _, tr := range c.chain.Transforms {
				s := fmt.Sprintf("%#04x v%d [%x]", uint16(tr.ID), tr.Version, tr.LengthKey)
				for _, m := range tr.Materials {
					s += " " + m.Kind + "/" + m.ID
				}

				got = append(got, s)
			}

			if !slices.Equal(got, c.want) {
				t.Errorf("%s: transforms %q, want %q", c.field, got, c.want)
			}

			enc := encodeChain(c.chain, chainEncoding{})
			same(t, c.field+".encoded", enc, c.chain.Encoded)
			same(t, c.field+".id", chainID(enc), c.chain.ID[:])
		}
	})

	t.Run("envelopes", func(t *testing.T) {
		var counts []int

		for i, e := range v.Envelopes {
			body := []byte{1, byte(len(e.IDs))}
			for _, id := range e.IDs {
				body = binary.BigEndian.AppendUint16(body, uint16(id))
			}

			same(t, fmt.Sprintf("envelopes[%d].body", i), append(body, e.Payload...), e.Body)
			counts = append(counts, len(e.IDs))
		}

		if !slices.Equal(counts, []int{0, 1, 3}) {
			t.Errorf("envelopes list %v transform IDs, want 0, 1 and 3", counts)
		}
	})

	t.Run("chunk", func(t *testing.T) {
		c := v.Chunk
		if c.TransformID != 0x0010 || c.Version != 1 {
			t.Errorf("chunk: transform %#04x version %d, want encryption's 0x0010 version 1", c.TransformID, c.Version)
		}

		d := derive(t, c.DataKey, c.PlaintextHash[:], false)
		same(t, "chunk.salt_key", d.saltKey, c.SaltKey[:])
		same(t, "chunk.salt", d.salt, c.Salt[:])
		same(t, "chunk.chunk_key", d.chunkKey, c.ChunkKey[:])
		same(t, "chunk.nonce_key", d.nonceKey, c.NonceKey[:])

		aad := chunkAAD(c)
		same(t, "chunk.aad", aad, c.AAD)

		in := be4(be4(nil, aad), c.Input)
		same(t, "chunk.nonce_input", in, c.NonceInput)

		nonce := keyed(d.nonceKey, in)[:12]
		same(t, "chunk.nonce", nonce, c.Nonce[:])

		body := append([]byte{c.Version, byte(len(c.DataKeyID))}, c.DataKeyID...)
		body = append(body, nonce...)
		same(t, "chunk.body", append(body, gcmSeal(t, d.chunkKey, nonce, c.Input, aad)...), c.Body)
	})

	t.Run("fingerprint", func(t *testing.T) {
		same(t, "fingerprint.fingerprint", hmacSHA256(v.FingerprintMaterial, []byte(keyCheck)), v.Fingerprint[:])
	})

	t.Run("key wrap", func(t *testing.T) {
		w := v.KeyWrap

		aad := be4(be4(be4(nil, w.Namespace[:]), []byte(w.Kind)), []byte(w.KeyID))
		same(t, "key_wrap.aad", aad, w.AAD)

		wrap := append(w.Nonce[:], gcmSeal(t, w.MasterKey, w.Nonce[:], w.Key, aad)...)
		stored := append([]byte{0x01}, binary.BigEndian.AppendUint16(nil, uint16(len(w.MasterKeyID)))...)
		stored = append(stored, w.MasterKeyID...)
		stored = be4(stored, wrap)
		same(t, "key_wrap.stored_wrap", stored, w.StoredWrap)
	})

	t.Run("keys", func(t *testing.T) {
		k := v.Keys

		key, err := hkdf.Key(sha256.New, k.ExportKey, k.Namespace[:], keysObject, 32)
		if err != nil {
			t.Fatalf("HKDF under %q: %v", keysObject, err)
		}

		same(t, "keys.keys_key", key, k.KeysKey[:])

		digest := sha256.Sum256(k.Records)
		in := be4(nil, k.Namespace[:])
		in = binary.BigEndian.AppendUint64(in, k.Sequence)
		in = be4(in, []byte(k.ExportKeyID))
		in = be4(in, digest[:])
		same(t, "keys.mac", hmacSHA256(key, in), k.MAC[:])
	})
}

// Each wrong encoding of the chain RFC 5 §2.8 names gives another chain ID
// than the vector, so the vector catches a chain ID computed that way.
func TestChainIDWrongVariants(t *testing.T) {
	prof.Watch(t, prof.Options{})

	c := LoadVectors(t).CompressEncryptChain

	for _, w := range []struct {
		variant string
		enc     chainEncoding
	}{
		{"materials in reverse kind-then-ID order", chainEncoding{reversed: true}},
		{"materials sorted by ID alone", chainEncoding{byID: true}},
		{"one fingerprint bit flipped", chainEncoding{flipped: true}},
		{"2-byte length prefixes", chainEncoding{width: 2, order: binary.BigEndian}},
		{"little-endian length prefixes", chainEncoding{width: 4, order: binary.LittleEndian}},
	} {
		differs(t, w.variant, chainID(encodeChain(c, w.enc)), c.ID[:])
	}
}

// Each wrong derivation of the nonce or a key RFC 5 Appendix B.1 rules out
// gives another value than the vector.
func TestChunkWrongVariants(t *testing.T) {
	prof.Watch(t, prof.Options{})

	c := LoadVectors(t).Chunk

	unkeyed := blake3.Sum256(c.NonceInput)

	// BLAKE3's key-derivation mode, the one the chain ID uses, mistaken for
	// the keyed one: the nonce label as context, over the nonce key and the
	// input.
	derived := make([]byte, 32)
	blake3.DeriveKey(derived, chunkNonce, append(c.NonceKey[:], c.NonceInput...))

	for _, w := range []struct {
		variant string
		got     []byte
	}{
		{"an HMAC-SHA256 nonce", hmacSHA256(c.NonceKey[:], c.NonceInput)[:12]},
		{"an unkeyed BLAKE3 nonce", unkeyed[:12]},
		{"a key-derivation BLAKE3 nonce", derived[:12]},
		{"the output's last 12 bytes", keyed(c.NonceKey[:], c.NonceInput)[20:]},
	} {
		differs(t, w.variant, w.got, c.Nonce[:])
	}

	p := derive(t, c.DataKey, c.PlaintextHash[:], true)
	differs(t, "the salt key under a prefixed info", p.saltKey, c.SaltKey[:])
	differs(t, "the chunk key under a prefixed info", p.chunkKey, c.ChunkKey[:])
	differs(t, "the nonce key under a prefixed info", p.nonceKey, c.NonceKey[:])
}

// LoadVectors refuses a value whose length differs from RFC 5 Appendix B.1's
// table, naming the field: a key or a nonce cut short, and a body or a stored
// wrap whose tag is.
func TestLoadVectorsRefusesWrongLengths(t *testing.T) {
	prof.Watch(t, prof.Options{})

	v := LoadVectors(t)
	body, stored := hex.EncodeToString(v.Chunk.Body), hex.EncodeToString(v.KeyWrap.StoredWrap)

	for _, c := range []struct {
		key, value string
		keep       int // the bytes left of the value
		want       string
	}{
		{"data_key", hex.EncodeToString(v.Chunk.DataKey), 16, "chunk.data_key is 16 bytes, want 32"},
		{"nonce", hex.EncodeToString(v.Chunk.Nonce[:]), 11, "chunk.nonce is 11 bytes, want 12"},
		{"key", hex.EncodeToString(v.KeyWrap.Key), 16, "key_wrap.key is 16 bytes, want 32"},
		{"body", body, len(v.Chunk.Body) - 1, fmt.Sprintf("chunk.body is %d bytes, want %d", len(v.Chunk.Body)-1, len(v.Chunk.Body))},
		{"stored_wrap", stored, len(v.KeyWrap.StoredWrap) - 1, fmt.Sprintf("key_wrap.stored_wrap is %d bytes, want %d", len(v.KeyWrap.StoredWrap)-1, len(v.KeyWrap.StoredWrap))},
	} {
		short := c.value[:2*c.keep]

		from := fmt.Sprintf("%q: %q", c.key, c.value)
		raw := strings.Replace(string(vectorsJSON), from, fmt.Sprintf("%q: %q", c.key, short), 1)

		if raw == string(vectorsJSON) {
			t.Fatalf("the file holds no %s", from)
		}

		if _, err := parseVectors([]byte(raw)); err == nil || err.Error() != c.want {
			t.Errorf("%s cut short: parseVectors returned %v, want %q", c.key, err, c.want)
		}
	}
}

// Memory's fingerprint of a vector's material is the vector's fingerprint, so
// the fingerprint a chain ID encodes is the one RFC 5 §2.5 defines.
func TestMemoryFingerprintMatchesVector(t *testing.T) {
	prof.Watch(t, prof.Options{})

	v := LoadVectors(t)
	m := keystest.NewMemory()

	got := m.Give(entity.NamespaceID{}, "data-key", "fp", v.FingerprintMaterial).Fingerprint
	if got != v.Fingerprint {
		t.Errorf("Memory.Give fingerprint = %x, vector %x", got, v.Fingerprint)
	}
}
