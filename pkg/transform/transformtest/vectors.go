package transformtest

import (
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform"
)

// vectorsJSON is RFC 5's golden vectors, written by the carver's vector
// script (pkg/carver/internal/carvetest/gen_vectors.py) from RFC 5's tables
// with libraries the Go code does not share.
//
//go:embed testdata/vectors.json
var vectorsJSON []byte

// Vectors is RFC 5's golden vectors with their inputs, so a consumer
// recomputes each one from the same inputs without guessing (RFC 5 §2.8,
// Appendix B.1). Every value has the length Appendix B.1 fixes for it.
type Vectors struct {
	// Labels holds the derivation labels as the script used them.
	Labels Labels

	// The chain IDs of RFC 5 §2.8.
	EmptyChain           Chain // no transform
	EncryptChain         Chain // encryption alone, with one data key
	CompressEncryptChain Chain // zstd at level 3, then encryption with two materials

	// Envelopes of version 1 with 0, 1 and 3 transform IDs (RFC 5 §2.4).
	Envelopes []Envelope

	Chunk       Chunk       // one chunk's derivations and body (Appendix B.1)
	Fingerprint Fingerprint // one material's fingerprint (§2.5)
	KeyWrap     KeyWrap     // one key-file wrap in the stored-wrap layout
	Keys        Keys        // the keys key and one keys MAC
}

// Labels is the ASCII labels RFC 5 derives under.
type Labels struct {
	ChainID    string // the chain ID's BLAKE3 context
	KeyCheck   string // the fingerprint's
	ChunkSalt  string // the salt key's HKDF info
	ChunkKey   string // the chunk key's
	ChunkNonce string // the nonce key's
	KeysObject string // the keys key's
}

// Chain is one chain ID with its inputs.
type Chain struct {
	Transforms []ChainTransform // in stage order
	Encoded    []byte           // the encoded chain of RFC 5 §2.8's table
	ID         [32]byte
}

// ChainTransform is one configured transform of a chain.
type ChainTransform struct {
	ID        transform.ID
	Version   uint8
	LengthKey []byte
	// Materials is in the file's order, which need not be the kind-then-ID
	// order the encoded chain sorts them into.
	Materials []ChainMaterial
}

// ChainMaterial is one current material a transform uses: its content, and
// the fingerprint of that content.
type ChainMaterial struct {
	Kind        string
	ID          string
	Material    []byte // 32 bytes
	Fingerprint [32]byte
}

// Envelope is one body's envelope of version 1 in front of a payload.
type Envelope struct {
	IDs     []transform.ID
	Payload []byte
	Body    []byte // version ‖ count ‖ each ID ‖ payload
}

// Chunk is the encryption transform's derivations for one chunk, and its
// body: its header (version, key ID length, key ID), then the nonce, the
// ciphertext and the tag.
type Chunk struct {
	TransformID   transform.ID
	Version       uint8
	DataKey       []byte // 32 bytes
	DataKeyID     string
	PlaintextHash [32]byte
	Input         []byte // what reaches the encrypt stage

	SaltKey    [32]byte
	Salt       [32]byte
	ChunkKey   [32]byte
	NonceKey   [32]byte
	AAD        []byte
	NonceInput []byte
	Nonce      [12]byte
	Body       []byte
}

// Fingerprint is one material's fingerprint.
type Fingerprint struct {
	Material    []byte // 32 bytes
	Fingerprint [32]byte
}

// KeyWrap is one key-file wrap of a namespace key under a master key, with
// the nonce production draws at random given as an input.
type KeyWrap struct {
	MasterKey   []byte // 32 bytes
	MasterKeyID []byte
	Nonce       [12]byte
	Namespace   entity.NamespaceID
	Kind        string
	KeyID       string
	Key         []byte // 32 bytes
	AAD         []byte // namespace ID ‖ kind ‖ key ID, each with a 4-byte length
	StoredWrap  []byte // the stored-wrap layout around nonce ‖ ciphertext ‖ tag
}

// Keys is the keys key of one namespace and the keys MAC of one version of
// its keys object.
type Keys struct {
	ExportKey   []byte // 32 bytes
	ExportKeyID string
	Namespace   entity.NamespaceID
	Sequence    uint64
	Records     []byte // the key records' bytes, which the MAC covers through their SHA-256
	KeysKey     [32]byte
	MAC         [32]byte
}

// LoadVectors decodes the embedded vectors and fails tb, naming the field,
// on a value that is not hex or not the length RFC 5 Appendix B.1 fixes.
func LoadVectors(tb testing.TB) Vectors {
	tb.Helper()

	v, err := parseVectors(vectorsJSON)
	if err != nil {
		tb.Fatalf("transformtest vectors: %v", err)
	}

	return v
}

// The file's layout: every byte string in hex, kinds and labels in ASCII.
type (
	vectorsFile struct {
		Labels struct {
			ChainID    string `json:"chain_id"`
			KeyCheck   string `json:"key_check"`
			ChunkSalt  string `json:"chunk_salt"`
			ChunkKey   string `json:"chunk_key"`
			ChunkNonce string `json:"chunk_nonce"`
			KeysObject string `json:"keys_object"`
		} `json:"labels"`
		Chains struct {
			Empty           chainFile `json:"empty"`
			Encrypt         chainFile `json:"encrypt"`
			CompressEncrypt chainFile `json:"compress_then_encrypt"`
		} `json:"chains"`
		Envelopes []struct {
			IDs     []uint16 `json:"ids"`
			Payload string   `json:"payload"`
			Body    string   `json:"body"`
		} `json:"envelopes"`
		Chunk struct {
			TransformID   uint16 `json:"transform_id"`
			Version       uint8  `json:"version"`
			DataKey       string `json:"data_key"`
			DataKeyID     string `json:"data_key_id"`
			PlaintextHash string `json:"plaintext_hash"`
			Input         string `json:"input"`
			SaltKey       string `json:"salt_key"`
			Salt          string `json:"salt"`
			ChunkKey      string `json:"chunk_key"`
			NonceKey      string `json:"nonce_key"`
			AAD           string `json:"aad"`
			NonceInput    string `json:"nonce_input"`
			Nonce         string `json:"nonce"`
			Body          string `json:"body"`
		} `json:"chunk"`
		Fingerprint struct {
			Material    string `json:"material"`
			Fingerprint string `json:"fingerprint"`
		} `json:"fingerprint"`
		KeyWrap struct {
			MasterKey   string `json:"master_key"`
			MasterKeyID string `json:"master_key_id"`
			Nonce       string `json:"nonce"`
			Namespace   string `json:"namespace"`
			Kind        string `json:"kind"`
			KeyID       string `json:"key_id"`
			Key         string `json:"key"`
			AAD         string `json:"aad"`
			StoredWrap  string `json:"stored_wrap"`
		} `json:"key_wrap"`
		Keys struct {
			ExportKey   string `json:"export_key"`
			ExportKeyID string `json:"export_key_id"`
			Namespace   string `json:"namespace"`
			Sequence    uint64 `json:"sequence"`
			Records     string `json:"records"`
			KeysKey     string `json:"keys_key"`
			MAC         string `json:"mac"`
		} `json:"keys"`
	}

	chainFile struct {
		Transforms []struct {
			ID        uint16 `json:"id"`
			Version   uint8  `json:"version"`
			LengthKey string `json:"length_key"`
			Materials []struct {
				Kind        string `json:"kind"`
				ID          string `json:"id"`
				Material    string `json:"material"`
				Fingerprint string `json:"fingerprint"`
			} `json:"materials"`
		} `json:"transforms"`
		Encoded string `json:"encoded"`
		ID      string `json:"id"`
	}
)

// keyLen is the length of every key and HKDF output of RFC 5 Appendix B.1.
const keyLen = 32

// parseVectors decodes raw, refusing a value that is not hex or not its
// field's length.
func parseVectors(raw []byte) (Vectors, error) {
	var f vectorsFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return Vectors{}, fmt.Errorf("decoding testdata/vectors.json: %w", err)
	}

	var d decoder

	v := Vectors{
		Labels:               Labels(f.Labels),
		EmptyChain:           d.chain("chains.empty", f.Chains.Empty),
		EncryptChain:         d.chain("chains.encrypt", f.Chains.Encrypt),
		CompressEncryptChain: d.chain("chains.compress_then_encrypt", f.Chains.CompressEncrypt),
	}

	for i, e := range f.Envelopes {
		field := fmt.Sprintf("envelopes[%d]", i)
		env := Envelope{Payload: d.hex(field+".payload", e.Payload), Body: d.hex(field+".body", e.Body)}

		for _, id := range e.IDs {
			env.IDs = append(env.IDs, transform.ID(id))
		}

		v.Envelopes = append(v.Envelopes, env)
	}

	c := f.Chunk
	v.Chunk = Chunk{
		TransformID: transform.ID(c.TransformID),
		Version:     c.Version,
		DataKey:     d.sized("chunk.data_key", c.DataKey, keyLen),
		DataKeyID:   string(d.hex("chunk.data_key_id", c.DataKeyID)),
		Input:       d.hex("chunk.input", c.Input),
		AAD:         d.hex("chunk.aad", c.AAD),
		NonceInput:  d.hex("chunk.nonce_input", c.NonceInput),
		Body:        d.hex("chunk.body", c.Body),
	}
	d.fixed(v.Chunk.PlaintextHash[:], "chunk.plaintext_hash", c.PlaintextHash)
	d.fixed(v.Chunk.SaltKey[:], "chunk.salt_key", c.SaltKey)
	d.fixed(v.Chunk.Salt[:], "chunk.salt", c.Salt)
	d.fixed(v.Chunk.ChunkKey[:], "chunk.chunk_key", c.ChunkKey)
	d.fixed(v.Chunk.NonceKey[:], "chunk.nonce_key", c.NonceKey)
	d.fixed(v.Chunk.Nonce[:], "chunk.nonce", c.Nonce)

	// The header (version, key ID length, key ID), the nonce, the
	// ciphertext, as long as the input, and the 16-byte tag.
	if want := 2 + len(v.Chunk.DataKeyID) + len(v.Chunk.Nonce) + len(v.Chunk.Input) + 16; d.err == nil && len(v.Chunk.Body) != want {
		d.fail(fmt.Errorf("chunk.body is %d bytes, want %d", len(v.Chunk.Body), want))
	}

	v.Fingerprint.Material = d.sized("fingerprint.material", f.Fingerprint.Material, keyLen)
	d.fixed(v.Fingerprint.Fingerprint[:], "fingerprint.fingerprint", f.Fingerprint.Fingerprint)

	w := f.KeyWrap
	v.KeyWrap = KeyWrap{
		MasterKey:   d.sized("key_wrap.master_key", w.MasterKey, keyLen),
		MasterKeyID: d.hex("key_wrap.master_key_id", w.MasterKeyID),
		Kind:        w.Kind,
		KeyID:       string(d.hex("key_wrap.key_id", w.KeyID)),
		Key:         d.sized("key_wrap.key", w.Key, keyLen),
		AAD:         d.hex("key_wrap.aad", w.AAD),
		StoredWrap:  d.hex("key_wrap.stored_wrap", w.StoredWrap),
	}
	d.fixed(v.KeyWrap.Nonce[:], "key_wrap.nonce", w.Nonce)
	d.fixed(v.KeyWrap.Namespace[:], "key_wrap.namespace", w.Namespace)

	k := f.Keys
	v.Keys = Keys{
		ExportKey:   d.sized("keys.export_key", k.ExportKey, keyLen),
		ExportKeyID: string(d.hex("keys.export_key_id", k.ExportKeyID)),
		Sequence:    k.Sequence,
		Records:     d.hex("keys.records", k.Records),
	}
	d.fixed(v.Keys.Namespace[:], "keys.namespace", k.Namespace)
	d.fixed(v.Keys.KeysKey[:], "keys.keys_key", k.KeysKey)
	d.fixed(v.Keys.MAC[:], "keys.mac", k.MAC)

	return v, d.err
}

// decoder keeps the first error of a run of decodes.
type decoder struct{ err error }

func (d *decoder) fail(err error) {
	if d.err == nil {
		d.err = err
	}
}

func (d *decoder) hex(field, s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		d.fail(fmt.Errorf("%s: %w", field, err))
	}

	return b
}

// sized decodes s, refusing it unless it is exactly n bytes.
func (d *decoder) sized(field, s string, n int) []byte {
	b := d.hex(field, s)
	if len(b) != n {
		d.fail(fmt.Errorf("%s is %d bytes, want %d", field, len(b), n))
	}

	return b
}

// fixed decodes s into dst, refusing it unless it is exactly len(dst) bytes.
func (d *decoder) fixed(dst []byte, field, s string) {
	copy(dst, d.sized(field, s, len(dst)))
}

func (d *decoder) chain(field string, f chainFile) Chain {
	c := Chain{Encoded: d.hex(field+".encoded", f.Encoded)}
	d.fixed(c.ID[:], field+".id", f.ID)

	for i, t := range f.Transforms {
		tf := fmt.Sprintf("%s.transforms[%d]", field, i)
		ct := ChainTransform{ID: transform.ID(t.ID), Version: t.Version, LengthKey: d.hex(tf+".length_key", t.LengthKey)}

		for j, m := range t.Materials {
			mf := fmt.Sprintf("%s.materials[%d]", tf, j)
			cm := ChainMaterial{
				Kind:     m.Kind,
				ID:       string(d.hex(mf+".id", m.ID)),
				Material: d.sized(mf+".material", m.Material, keyLen),
			}
			d.fixed(cm.Fingerprint[:], mf+".fingerprint", m.Fingerprint)
			ct.Materials = append(ct.Materials, cm)
		}

		c.Transforms = append(c.Transforms, ct)
	}

	return c
}
