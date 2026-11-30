package codec

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform"
)

// The fixtures under testdata/ are written by the carver's golden-vector
// script, an implementation of RFC 4 §3.2's layout this package does not
// share, so a layout change that the encoder and the parser make together
// fails here even though their round trip still agrees.

// unhex decodes a fixture's hex field.
func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex %q: %v", s, err)
	}
	return b
}

// readJSON decodes the fixture file at path into v.
func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// goldenBlock is a fixture block's inputs, from block.json.
type goldenBlock struct {
	Version    uint8
	ChunkIDKey string `json:"chunk_id_key"`
	Scope      string
	Nonce      string
	ChainID    string `json:"chain_id"`
	Chunks     []string
	IDs        []string
	Name       string
}

// goldenRig is a codec under the empty chain whose chunk-ID function and name
// are keyed by the fixture's chunk-ID key and scope, writing its version.
func goldenRig(t *testing.T, in goldenBlock) *rig {
	key, scope := [32]byte(unhex(t, in.ChunkIDKey)), [16]byte(unhex(t, in.Scope))
	return newRig(t, nil, nil, func(c *Config) {
		c.ChunkID = func(plain []byte) [32]byte { return chunkIDUnder(key, plain) }
		c.Name = func(nonce [16]byte, chain [32]byte, ids [][32]byte) remote.Name {
			return nameUnder(scope, nonce, chain, ids)
		}
		c.Census = func(context.Context, remote.Name) ([]transform.Encoded, error) { return nil, nil }
		c.Version = in.Version
	})
}

// Every stored block fixture decodes through Get to its chunks, and encoding
// its inputs gives its bytes exactly (RFC 4 §3.5: readers accept every
// version that may still be stored).
func TestEveryGoldenBlockDecodesAndItsInputsEncodeToIt(t *testing.T) {
	dirs, err := filepath.Glob(filepath.Join("testdata", "v*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) == 0 {
		t.Fatal("no fixture under testdata/v*")
	}
	for _, dir := range dirs {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			var in goldenBlock
			readJSON(t, filepath.Join(dir, "block.json"), &in)
			block, err := os.ReadFile(filepath.Join(dir, "block.bin"))
			if err != nil {
				t.Fatal(err)
			}
			name := remote.Name(unhex(t, in.Name))
			cs := make([]remote.Chunk, len(in.Chunks))
			for i, c := range in.Chunks {
				cs[i] = remote.Chunk{Hash: [32]byte(unhex(t, in.IDs[i])), Bytes: unhex(t, c)}
			}

			t.Run("decode", func(t *testing.T) {
				r := goldenRig(t, in)
				if err := r.mem.Put(t.Context(), name, bytes.NewReader(block), int64(len(block)), nil); err != nil {
					t.Fatal(err)
				}
				var got []remote.Chunk
				for c, err := range r.s.Get(t.Context(), name, nil, remote.Meter{}) {
					if err != nil {
						t.Fatalf("Get of the golden block: %v", err)
					}
					got = append(got, remote.Chunk{Hash: c.Hash, Bytes: bytes.Clone(c.Bytes)})
				}
				if len(got) != len(cs) {
					t.Fatalf("Get yielded %d chunks, want the fixture's %d", len(got), len(cs))
				}
				for i := range cs {
					if got[i].Hash != cs[i].Hash || !bytes.Equal(got[i].Bytes, cs[i].Bytes) {
						t.Errorf("chunk %d: got hash %x and %d bytes, want the fixture's %x and %d bytes", i, got[i].Hash, len(got[i].Bytes), cs[i].Hash, len(cs[i].Bytes))
					}
				}
			})

			t.Run("encode", func(t *testing.T) {
				r := goldenRig(t, in)
				pin := r.pin(t)
				if id := pin.ID(); hex.EncodeToString(id[:]) != in.ChainID {
					t.Fatalf("the empty chain's ID %x, want the fixture's %s", id, in.ChainID)
				}
				if err := r.s.NewPut(name, [16]byte(unhex(t, in.Nonce)), pin, seq(cs)).Attempt(t.Context(), remote.Meter{}); err != nil {
					t.Fatalf("Attempt of the golden inputs: %v", err)
				}
				if got := r.object(t, name); !bytes.Equal(got, block) {
					t.Errorf("encoded block differs from the golden one:\n got %x\nwant %x", got, block)
				}
			})
		})
	}
}

// The golden header, whose census holds an entry with no material and one
// with material, parses to the fixture's fields and re-encodes to its bytes.
func TestTheGoldenCensusHeaderParsesAndReencodes(t *testing.T) {
	var want struct {
		Version uint8
		Name    string
		Nonce   string
		ChainID string `json:"chain_id"`
		Index   []struct {
			ID             string
			Offset, Length uint32
		}
		Census []struct {
			Transform   uint16
			Version     uint8
			Fingerprint string
			Kind        string
			ID          string
		}
	}
	readJSON(t, filepath.Join("testdata", "v1", "header.json"), &want)
	raw, err := os.ReadFile(filepath.Join("testdata", "v1", "header.bin"))
	if err != nil {
		t.Fatal(err)
	}

	h, err := parseHeader(bytes.NewReader(raw), func(n int) []byte { return make([]byte, n) })
	if err != nil {
		t.Fatalf("parseHeader of the golden header: %v", err)
	}
	if h.version != want.Version || hex.EncodeToString(h.name[:]) != want.Name ||
		hex.EncodeToString(h.nonce[:]) != want.Nonce || hex.EncodeToString(h.chain[:]) != want.ChainID {
		t.Errorf("fixed fields: got version %d, name %x, nonce %x, chain %x; want %d, %s, %s, %s",
			h.version, h.name, h.nonce, h.chain, want.Version, want.Name, want.Nonce, want.ChainID)
	}
	if len(h.index) != len(want.Index) {
		t.Fatalf("index of %d entries, want %d", len(h.index), len(want.Index))
	}
	for i, w := range want.Index {
		g := h.index[i]
		if hex.EncodeToString(g.id[:]) != w.ID || g.off != w.Offset || g.length != w.Length {
			t.Errorf("index entry %d: got %x at %d for %d, want %s at %d for %d", i, g.id, g.off, g.length, w.ID, w.Offset, w.Length)
		}
	}
	if len(h.census) != len(want.Census) {
		t.Fatalf("census of %d entries, want %d", len(h.census), len(want.Census))
	}
	for i, w := range want.Census {
		g := h.census[i]
		if g.transform != w.Transform || g.version != w.Version || hex.EncodeToString(g.fingerprint[:]) != w.Fingerprint ||
			string(g.kind) != w.Kind || hex.EncodeToString(g.id) != w.ID {
			t.Errorf("census entry %d: got transform %#04x v%d, fingerprint %x, kind %q, ID %x; want %#04x v%d, %s, %q, %s",
				i, g.transform, g.version, g.fingerprint, g.kind, g.id, w.Transform, w.Version, w.Fingerprint, w.Kind, w.ID)
		}
	}
	if got := encodeHeader(nil, h); !bytes.Equal(got, raw) {
		t.Errorf("re-encoded header differs from the golden one:\n got %x\nwant %x", got, raw)
	}
}
