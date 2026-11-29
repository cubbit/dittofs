package aesgcm

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/transform/transformtest"
)

// TestChunkLabelsDistinct checks RFC 5 Appendix B.1's labels pairwise: a
// label reused by another derivation would derive one key for two uses.
func TestChunkLabelsDistinct(t *testing.T) {
	prof.Watch(t, prof.Options{})

	labels := []struct{ use, label string }{
		{"salt key", labelSalt},
		{"chunk key", labelKey},
		{"nonce key", labelNonce},
		// The appendix's other labels, as its table writes them, which other
		// components derive under.
		{"chunking key", "dittofs chunking key v1"},
		{"export frame", "dittofs export frame v1"},
		{"export mac", "dittofs export mac v1"},
		{"export state", "dittofs export state v1"},
		{"export progress", "dittofs export progress v1"},
		{"keys object", "dittofs keys object v1"},
		{"key check", "dittofs key check v1"},
	}
	seen := map[string]string{}
	for _, l := range labels {
		if other, ok := seen[l.label]; ok {
			t.Errorf("label %q derives both the %s and the %s", l.label, other, l.use)
		}
		seen[l.label] = l.use
	}
}

// TestNonceCoversVersion seals one input under one data key and hash with two
// format versions in the AAD: the nonces must differ, or one input under one
// key and nonce with two AADs would give away GCM's authentication key.
func TestNonceCoversVersion(t *testing.T) {
	prof.Watch(t, prof.Options{})

	dataKey := (*[32]byte)(bytes.Repeat([]byte{0x42}, 32))
	var hash [32]byte
	for i := range hash {
		hash[i] = byte(i)
	}
	input := []byte("one input, two format versions")

	nk := nonceKey(dataKey, salt(saltKey(dataKey), hash))
	v1 := nonce(nk, chunkAAD(nil, 1, "dk-1", hash), input)
	v2 := nonce(nk, chunkAAD(nil, 2, "dk-1", hash), input)
	if v1 == v2 {
		t.Errorf("nonce under versions 1 and 2 = %x both, want two nonces", v1)
	}
}

// TestChunkVectors derives every value of RFC 5's chunk vector from its data
// key, plaintext hash, version and input, as Encode and Decode derive them.
func TestChunkVectors(t *testing.T) {
	prof.Watch(t, prof.Options{})

	c := transformtest.LoadVectors(t).Chunk
	if c.TransformID != id {
		t.Fatalf("the chunk vector is for transform %#04x, this one is %#04x", c.TransformID, id)
	}

	dataKey := (*[32]byte)(c.DataKey)
	sk := saltKey(dataKey)
	s := salt(sk, c.PlaintextHash)
	ck := chunkKey(dataKey, s)
	nk := nonceKey(dataKey, s)
	aad := chunkAAD(nil, c.Version, c.DataKeyID, c.PlaintextHash)
	n := nonce(nk, aad, c.Input)

	// The vector is at one version, so it alone would pass an AAD that wrote
	// that version as a constant.
	if other := chunkAAD(nil, c.Version+1, c.DataKeyID, c.PlaintextHash); bytes.Equal(other, c.AAD) {
		t.Errorf("chunk AAD at version %d = the vector's at version %d, want the version byte in it", c.Version+1, c.Version)
	}

	for _, v := range []struct {
		name      string
		got, want []byte
	}{
		{"salt key", sk[:], c.SaltKey[:]},
		{"salt", s[:], c.Salt[:]},
		{"chunk key", ck[:], c.ChunkKey[:]},
		{"nonce key", nk[:], c.NonceKey[:]},
		{"chunk AAD", aad, c.AAD},
		// nonce streams the input after the head; the nonce row holds that
		// to the vector.
		{"chunk nonce head and input", append(nonceHead(aad, len(c.Input)), c.Input...), c.NonceInput},
		{"nonce", n[:], c.Nonce[:]},
	} {
		if !bytes.Equal(v.got, v.want) {
			i := 0
			for i < min(len(v.got), len(v.want)) && v.got[i] == v.want[i] {
				i++
			}
			t.Errorf("%s: %d bytes, vector %d, first differing at byte %d: got %x, vector %x",
				v.name, len(v.got), len(v.want), i, v.got[i:min(i+8, len(v.got))], v.want[i:min(i+8, len(v.want))])
		}
	}
}
