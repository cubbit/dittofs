package provider

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"fmt"
	"io"
	"sync/atomic"

	"github.com/cubbit/dittofs/internal/keyfile"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// custody is where a provider's master key lives and what it does with it: a
// key file, whose key the provider holds, or a key service, which holds the
// key and wraps and unwraps for the provider (RFC 5 Appendix B.1).
type custody interface {
	// kind is the provider kind of the stored wraps the custody writes.
	kind() byte
	// wrap wraps each key of in under the master key's primary version,
	// returning each one's stored wrap in order.
	wrap(ctx context.Context, in ...sealIn) ([][]byte, error)
	// unwrap opens stored, one of the custody's stored wraps, under its
	// associated data aad.
	unwrap(ctx context.Context, stored, aad []byte) ([]byte, error)
	// primary reads the master key's primary version, as the
	// version-qualified master-key ID a wrap made now would record.
	primary(ctx context.Context) ([]byte, error)
	// state reads the state of the master key masterKeyID names: nil when
	// it is active, keys.ErrMaterialDestroyed or keys.ErrMaterialUnavailable
	// when the custody answers another state, and an error wrapping neither
	// when the read gets no answer, so the caller keeps the state it last
	// read.
	state(ctx context.Context, masterKeyID []byte) error
	// owns reports whether masterKeyID names a master key of this custody,
	// one it unwraps and reads the state of: every decision on whose key a
	// record is, a rotation's, the check's and Status's, asks it.
	owns(masterKeyID []byte) bool
}

// fileCustody is the key-file custody: the master keys read from the store
// configuration's key file and its retired key files, held in this process.
// It wraps under the key file's key and unwraps under whichever held key a
// stored wrap names.
type fileCustody struct {
	records KeyRecords
	rand    io.Reader
	storage []StorageKey // the node's storage keys, which no key file may hold

	keys atomic.Pointer[keySet]
}

// keySet is the master keys a key-file custody holds at one time: cur, the
// key file's, and every key held, cur included, by ID.
type keySet struct {
	cur  *fileKey
	held map[[16]byte]*fileKey
}

// fileKey is one key-file master key: its ID, the AEAD holding the key, which
// never leaves this process, its fingerprint, which an escrow pass must name,
// the file it was read from and the KDF cost that file records, which an
// escrow copy must match.
type fileKey struct {
	id   [16]byte
	aead cipher.AEAD
	fp   [32]byte
	file string
	cost keyfile.Cost
}

// newFileKey is the master key `key`, named id and read from file.
func newFileKey(id [16]byte, key []byte, file string) (*fileKey, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("provider: master key %x: %w", id, err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("provider: master key %x: %w", id, err)
	}
	return &fileKey{id: id, aead: aead, fp: fingerprint(key), file: file}, nil
}

// current is the key file's master key, under which every wrap is made.
func (k *fileCustody) current() *fileKey { return k.keys.Load().cur }

// holds reports whether masterKeyID names a key the custody holds.
func (k *fileCustody) holds(masterKeyID []byte) bool {
	_, ok := k.held(masterKeyID)
	return ok
}

// held is the key masterKeyID names, read from one load of the held keys, and
// whether the custody holds it.
func (k *fileCustody) held(masterKeyID []byte) (*fileKey, bool) {
	if len(masterKeyID) != 16 {
		return nil, false
	}
	mk, ok := k.keys.Load().held[[16]byte(masterKeyID)]
	return mk, ok
}

func (*fileCustody) kind() byte { return kindKeyFile }

// primary is the key file's master key ID: a key file has no other version.
func (k *fileCustody) primary(context.Context) ([]byte, error) {
	return bytes.Clone(k.current().id[:]), nil
}

// owns reports whether masterKeyID names a key a held key file holds.
func (k *fileCustody) owns(masterKeyID []byte) bool { return k.holds(masterKeyID) }

// state is nil for a master key the custody holds, which is active while the
// provider holds it, and unavailable for any other ID.
func (k *fileCustody) state(_ context.Context, masterKeyID []byte) error {
	if !k.holds(masterKeyID) {
		return fmt.Errorf("provider: master key %x is not one the key files hold: %w", masterKeyID, keys.ErrMaterialUnavailable)
	}
	return nil
}
