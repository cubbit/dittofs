package aesgcm

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// name is the transform's registered name, which a configuration's chain and
// require list.
const name = "aes-gcm"

// version is the format version Encode writes.
//
// decision: a body names an algorithm and its format, not a library. A
// library whose bodies differ from this version's fixture is a new format
// version, or a new transform, never a silent swap; the fixture rows decide
// (RFC 5 §5.4).
const version = 1

// The body's layout: version (1 byte), key ID length (1 byte), key ID, nonce,
// then the ciphertext and its tag.
const (
	tagLen   = 16
	maxKeyID = 255
	overhead = 2 + nonceLen + tagLen // a body's bytes beyond its input and key ID
)

func init() {
	chain.Register(id, name, newTransform)
}

// newTransform is the Factory. The encrypt stage has no setting, so any
// setting fails it, and so does a nil provider, which Encode gets its key's
// content from. It reaches no material, so a store holding no data key still
// builds it for decoding.
func newTransform(_ context.Context, settings map[string]any, m keys.Provider) (transform.Transform, error) {
	if len(settings) != 0 {
		return nil, fmt.Errorf("aesgcm: takes no settings, got %q", slices.Sorted(maps.Keys(settings)))
	}
	if m == nil {
		return nil, errors.New("aesgcm: no keys provider")
	}
	return &aesGCM{m: m}, nil
}

// aesGCM is the transform. It holds only the provider it was built with, and
// keeps nothing between calls.
type aesGCM struct {
	m keys.Provider
}

func (*aesGCM) ID() transform.ID       { return id }
func (*aesGCM) Version() uint8         { return version }
func (*aesGCM) Stage() transform.Stage { return transform.StageEncrypt }
func (*aesGCM) Kinds() []string        { return []string{keys.KindDataKey} }

// LengthKey is empty: no setting decides a body's length.
func (*aesGCM) LengthKey() []byte { return nil }

// MaxEncodedLen is exact under one pinned data key, and n + overhead +
// maxKeyID, a 255-byte key ID's body, under any other material.
func (t *aesGCM) MaxEncodedLen(n int, m []keys.MaterialID) int {
	if l, ok := t.LengthOf(n, m); ok {
		return l
	}
	return n + overhead + maxKeyID
}

// LengthOf is n + overhead plus the key ID's length under one data key whose
// ID a header can hold: the transform never declines a chunk. Under any other
// material Encode refuses, so no length is known.
func (*aesGCM) LengthOf(n int, m []keys.MaterialID) (int, bool) {
	if len(m) != 1 || m[0].Kind != keys.KindDataKey || len(m[0].ID) > maxKeyID {
		return 0, false
	}
	return n + overhead + len(m[0].ID), true
}

// Encode seals plain under the chunk key and nonce derived from the pinned
// data key, whose content it gets from the provider it was built with, and
// writes the header, the nonce and the sealed bytes into dst's memory, which
// must not overlap plain. Its errors carry their cause as text only, so no
// library's or provider's error type is reachable through them.
func (t *aesGCM) Encode(ctx context.Context, ns entity.NamespaceID, m []keys.MaterialID, dst []byte, hash [32]byte, plain []byte) (transform.Encoded, error) {
	// decision: material of another kind or namespace, or a key ID no header
	// can hold, is refused here, at its first use, because a Factory is handed
	// no material to refuse at construction (RFC 5 §2.5). Move the refusal
	// into the factory if a factory is ever handed material.
	switch {
	case len(m) != 1:
		return transform.Encoded{}, fmt.Errorf("aesgcm: pinned %d materials, want one %s", len(m), keys.KindDataKey)
	case m[0].Kind != keys.KindDataKey:
		return transform.Encoded{}, fmt.Errorf("aesgcm: pinned material of kind %q, want %s", m[0].Kind, keys.KindDataKey)
	case m[0].Namespace != ns:
		return transform.Encoded{}, fmt.Errorf("aesgcm: pinned a data key of namespace %s to encode in namespace %s", m[0].Namespace, ns)
	case len(m[0].ID) > maxKeyID:
		return transform.Encoded{}, fmt.Errorf("aesgcm: data key ID of %d bytes, over the %d a header holds", len(m[0].ID), maxKeyID)
	}
	key, err := t.m.Get(ctx, m[0])
	defer clear(key) // Get's copy is ours, even beside an error
	if err != nil {
		return transform.Encoded{}, fmt.Errorf("aesgcm: reading data key %q of namespace %s: %s", m[0].ID, ns, err)
	}
	if len(key) != 32 {
		return transform.Encoded{}, fmt.Errorf("aesgcm: data key %q of namespace %s is %d bytes, want 32", m[0].ID, ns, len(key))
	}
	ck, nk := derive((*[32]byte)(key), hash)
	aad := chunkAAD(nil, version, m[0].ID, hash)
	nc := nonce(nk, aad, plain)

	need, _ := t.LengthOf(len(plain), m)
	if cap(dst) < need {
		dst = make([]byte, 0, need)
	}
	// decision: the header holds the data key's ID and the lengths in the
	// clear, and blocks have no header key: every body begins with the same
	// clear envelope and this header, so a scan of a block finds every body's
	// offset and length anyway (RFC 5 Appendix B.5). Add a length-hiding layer
	// over the envelope and this header if lengths must ever be hidden.
	body := append(dst[:0], version, byte(len(m[0].ID)))
	body = append(body, m[0].ID...)
	body = append(body, nc[:]...)
	body, err = seal(ck, body, nc[:], plain, aad)
	if err != nil {
		return transform.Encoded{}, fmt.Errorf("aesgcm: %s", err)
	}

	// decision: Applied is always true, so the chain's count of this
	// transform's applied encodes is encryption_chunks_total (RFC 5 §6,
	// Appendix B.6). Withdraw that definition if encryption ever declines a
	// chunk.
	return transform.Encoded{Body: body, Applied: true, Version: version, Material: m}, nil
}

// Decode opens body under the data key its header names, asked of m by
// namespace, kind and ID, into dst when dst can hold the plaintext and into a
// buffer of exactly its length otherwise; dst must not overlap body. It refuses a malformed header, and
// a plaintext longer than max, before it allocates or asks m. A tag failure
// is transform.ErrMalformed and leaves no plaintext behind.
func (*aesGCM) Decode(ctx context.Context, ns entity.NamespaceID, dst []byte, hash [32]byte, body []byte, max int, m keys.Provider) ([]byte, error) {
	if len(body) < 2 || body[0] != version {
		return nil, fmt.Errorf("%w: aesgcm: not a body of format version %d", transform.ErrMalformed, version)
	}
	head := 2 + int(body[1])
	n := len(body) - head - nonceLen - tagLen
	if n < 0 {
		return nil, fmt.Errorf("%w: aesgcm: a %d-byte body, short of its header, nonce and tag", transform.ErrMalformed, len(body))
	}
	if n > max {
		return nil, fmt.Errorf("%w: aesgcm: a body of %d plaintext bytes, past %d", transform.ErrTooLarge, n, max)
	}
	keyID := string(body[2:head])
	key, err := m.Get(ctx, keys.MaterialID{Namespace: ns, Kind: keys.KindDataKey, ID: keyID})
	defer clear(key) // Get's copy is ours, even beside an error
	if err != nil {
		return nil, materialErr(err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("%w: aesgcm: data key %q of namespace %s is %d bytes, want 32", keys.ErrMaterialUnavailable, keyID, ns, len(key))
	}
	ck, _ := derive((*[32]byte)(key), hash)
	// decision: the nonce is read from the body, not derived again, because
	// the tag authenticates it with the rest, so a recomputation would only
	// add a BLAKE3 pass over every chunk read. Withdraw this if a format
	// version ever stores a nonce the tag does not cover.
	nc := body[head : head+nonceLen]
	if cap(dst) < n {
		dst = make([]byte, 0, n)
	}
	plain, err := open(ck, dst[:0], nc, body[head+nonceLen:], chunkAAD(nil, version, keyID, hash))
	switch {
	case errors.Is(err, errAuth):
		return nil, fmt.Errorf("%w: aesgcm: the tag does not authenticate the body", transform.ErrMalformed)
	case err != nil:
		return nil, fmt.Errorf("%w: aesgcm: %s", keys.ErrMaterialUnavailable, err)
	}
	return plain, nil
}

// derive is the chunk key and nonce key of the chunk hash names, under k.
//
// ponytail: every Encode and Decode derives the salt key, salt, chunk key and
// nonce key again, a few HKDF and HMAC calls and an AES key schedule per
// chunk, and caches nothing, since a cache would be a copy of key material a
// key's removal must erase. Cache by namespace, key ID and fingerprint,
// emptied when material is removed, once a benchmark or a put profile shows
// the derivations.
func derive(k *[32]byte, hash [32]byte) (ck, nk [32]byte) {
	s := salt(saltKey(k), hash)
	return chunkKey(k, s), nonceKey(k, s)
}

// newGCM is AES-256-GCM under key with the standard 12-byte nonce and 16-byte
// tag: the one cipher the transform seals and opens with.
//
// decision: crypto/cipher refuses GCM with a caller's nonce in FIPS 140-only
// mode, and the nonce here is derived, so that mode fails every Encode, and
// every Decode as keys.ErrMaterialUnavailable, a condition of the process
// rather than of the body. Refuse that mode once, where the store is
// configured, if a FIPS 140-only deployment must ever be told so up front.
func newGCM(key [32]byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// seal appends to dst plain sealed under key and nonce, with aad, and its tag.
func seal(key [32]byte, dst, nonce, plain, aad []byte) ([]byte, error) {
	aead, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	return aead.Seal(dst, nonce, plain, aad), nil
}

// errAuth is open's error for sealed bytes the tag does not authenticate.
var errAuth = errors.New("aesgcm: the tag does not authenticate")

// open appends to dst the plaintext of sealed under key and nonce, with aad:
// errAuth when the tag fails, in which case crypto/cipher has cleared what it
// wrote into dst's memory, and newGCM's error when no cipher can be built.
func open(key [32]byte, dst, nonce, sealed, aad []byte) ([]byte, error) {
	aead, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	plain, err := aead.Open(dst, nonce, sealed, aad)
	if err != nil {
		return nil, errAuth
	}
	return plain, nil
}

// materialErr is Decode's error for an error of the provider's Get: the first
// of keys' three material errors, then transform.ErrMalformed, the census
// view's refusal, that err matches under errors.Is, since both views wrap;
// otherwise keys.ErrMaterialUnavailable, since the key could not be read now.
// The material errors come first, so a read failure that also wraps
// ErrMalformed is never reported as corruption. Only the sentinel is wrapped
// and err is carried as text, so no provider's error type crosses Decode.
func materialErr(err error) error {
	for _, s := range []error{keys.ErrUnknownMaterial, keys.ErrMaterialUnavailable, keys.ErrMaterialDestroyed, transform.ErrMalformed} {
		if errors.Is(err, s) {
			return fmt.Errorf("%w: aesgcm: reading the data key: %s", s, err)
		}
	}
	return fmt.Errorf("%w: aesgcm: reading the data key: %s", keys.ErrMaterialUnavailable, err)
}
