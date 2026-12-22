package codec

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// The fixtures under testdata/v<version>/ are written by
// pkg/carver/internal/carvetest/gen_vectors.py (run it with `uv run` from the
// repository root), an implementation of RFC 4 §3.2's layout this package
// does not share, so a layout change that the encoder and the parser make
// together fails here even though their round trip still agrees. Each
// version's directory holds a block with its inputs (block.bin, block.json)
// and headers alone with their fields (header.bin, concatenated, and
// header.json, a list in the same order).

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
		t.Fatalf("reading fixture: %v", err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("decoding %s: %v", path, err)
	}
}

// readBin is the fixture file at path.
func readBin(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	return b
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
	Index      []struct{ Offset, Length int64 }
}

// goldenHeader is a fixture header's fields, from header.json.
type goldenHeader struct {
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

// goldenRig is a codec under the empty chain whose chunk-ID function and name
// are keyed by the fixture's chunk-ID key and scope, writing its version.
func goldenRig(t *testing.T, in goldenBlock) *rig {
	t.Helper()
	key, scope := [32]byte(unhex(t, in.ChunkIDKey)), [16]byte(unhex(t, in.Scope))
	return newRig(t, nil, nil, func(c *Config) {
		c.ChunkID = func(plain []byte) [32]byte { return chunkIDUnder(key, plain) }
		c.Name = func(nonce [16]byte, chain [32]byte, ids [][32]byte) remote.Name {
			return nameUnder(scope, nonce, chain, ids)
		}
		// The empty chain's block record holds an empty census.
		c.Census = func(context.Context, remote.Name) ([]transform.Encoded, error) { return nil, nil }
		c.Version = in.Version
	})
}

// Every version's fixtures: its block decodes through Get, whole and by each
// chunk's range, to its chunks, and encoding its inputs gives its bytes and
// ranges exactly; each of its headers parses to its fields and re-encodes to
// its bytes (RFC 4 §3.5: readers accept every version that may still be stored).
func TestEveryGoldenFixtureDecodesAndReencodes(t *testing.T) {
	dirs, err := filepath.Glob(filepath.Join("testdata", "v[0-9]*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) == 0 {
		t.Fatal("no fixture under testdata/v<version>/")
	}
	for _, dir := range dirs {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			t.Run("block", func(t *testing.T) { goldenBlockRows(t, dir) })
			t.Run("header", func(t *testing.T) { goldenHeaderRows(t, dir) })
		})
	}
}

func goldenBlockRows(t *testing.T, dir string) {
	var in goldenBlock
	readJSON(t, filepath.Join(dir, "block.json"), &in)
	block := readBin(t, filepath.Join(dir, "block.bin"))
	// The encode row's skip trusts block.json's version, so it must be the
	// block's own version byte and the directory's.
	if len(block) <= len(marker) || in.Version != block[len(marker)] || fmt.Sprintf("v%d", in.Version) != filepath.Base(dir) {
		t.Fatalf("block.json version %d, want the block's version byte and the directory %s's", in.Version, filepath.Base(dir))
	}
	if len(in.IDs) != len(in.Chunks) || len(in.Index) != len(in.Chunks) {
		t.Fatalf("block.json: %d chunks, %d IDs and %d index entries, want one of each per chunk", len(in.Chunks), len(in.IDs), len(in.Index))
	}
	name := remote.Name(unhex(t, in.Name))
	cs := make([]remote.Chunk, len(in.Chunks))
	ranges := make([]remote.ChunkRange, len(in.Chunks))
	for i, c := range in.Chunks {
		cs[i] = remote.Chunk{Hash: [32]byte(unhex(t, in.IDs[i])), Bytes: unhex(t, c)}
		ranges[i] = remote.ChunkRange{Hash: cs[i].Hash, Range: remote.Range{Off: in.Index[i].Offset, Len: in.Index[i].Length}}
	}

	t.Run("decode", func(t *testing.T) {
		r := goldenRig(t, in)
		if err := r.mem.Put(t.Context(), name, bytes.NewReader(block), int64(len(block)), nil); err != nil {
			t.Fatalf("storing the golden block: %v", err)
		}
		reads := []struct {
			what string
			want []remote.ChunkRange
			exp  []remote.Chunk
		}{{"whole", nil, cs}}
		for i, cr := range ranges {
			reads = append(reads, struct {
				what string
				want []remote.ChunkRange
				exp  []remote.Chunk
			}{fmt.Sprintf("range of chunk %d", i), []remote.ChunkRange{cr}, cs[i : i+1]})
		}
		for _, rd := range reads {
			what, exp := rd.what, rd.exp
			var got []remote.Chunk
			for c, err := range r.s.Get(t.Context(), name, rd.want, remote.Meter{}) {
				if err != nil {
					t.Fatalf("Get, %s, of the golden block: %v", what, err)
				}
				got = append(got, remote.Chunk{Hash: c.Hash, Bytes: bytes.Clone(c.Bytes)})
			}
			if len(got) != len(exp) {
				t.Fatalf("Get, %s, yielded %d chunks, want %d", what, len(got), len(exp))
			}
			for i := range exp {
				if got[i].Hash != exp[i].Hash || !bytes.Equal(got[i].Bytes, exp[i].Bytes) {
					t.Errorf("Get, %s, chunk %d: got hash %x and %d bytes, want the fixture's %x and %d bytes", what, i, got[i].Hash, len(got[i].Bytes), exp[i].Hash, len(exp[i].Bytes))
				}
			}
		}
	})

	t.Run("encode", func(t *testing.T) {
		r := goldenRig(t, in)
		if !writeVersion(in.Version, r.s.known) {
			t.Skipf("format version %d is read, not written, by this binary", in.Version)
		}
		pin := r.pin(t)
		if id := pin.ID(); hex.EncodeToString(id[:]) != in.ChainID {
			t.Fatalf("the empty chain's ID %x, want the fixture's %s", id, in.ChainID)
		}
		put := r.s.NewPut(name, [16]byte(unhex(t, in.Nonce)), pin, seq(cs))
		if err := put.Attempt(t.Context(), remote.Meter{}); err != nil {
			t.Fatalf("Attempt of the golden inputs: %v", err)
		}
		if got := r.object(t, name); !bytes.Equal(got, block) {
			t.Errorf("encoded block differs from the golden one:\n got %x\nwant %x", got, block)
		}
		if got, _ := put.Stored(); !slices.Equal(got, ranges) {
			t.Errorf("Stored ranges %v, want the golden index %v", got, ranges)
		}
	})
}

func goldenHeaderRows(t *testing.T, dir string) {
	var wants []goldenHeader
	readJSON(t, filepath.Join(dir, "header.json"), &wants)
	if len(wants) == 0 {
		t.Fatal("header.json lists no header")
	}
	// Split header.bin at each header's declared length, so each row parses
	// its own bytes.
	rest := readBin(t, filepath.Join(dir, "header.bin"))
	raws := make([][]byte, len(wants))
	for i := range wants {
		if len(rest) < fixedLen {
			t.Fatalf("header.bin ends %d bytes into header %d, before its fixed part", len(rest), i)
		}
		n := min(int(binary.LittleEndian.Uint32(rest[5:9])), len(rest))
		raws[i], rest = rest[:n], rest[n:]
	}
	if len(rest) != 0 {
		t.Errorf("header.bin holds %d bytes past its %d headers", len(rest), len(wants))
	}
	for i, want := range wants {
		t.Run(fmt.Sprint(i), func(t *testing.T) { goldenHeaderRow(t, raws[i], want) })
	}
}

// goldenHeaderRow parses raw, one header, and checks it against want.
func goldenHeaderRow(t *testing.T, raw []byte, want goldenHeader) {
	h, err := parseHeader(bytes.NewReader(raw), makeBuf)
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

	// The put's census, built from the entries in reverse, writes the same
	// bytes: it orders by transform ID, version, kind, ID and fingerprint, and
	// writes an entry with no material as the fixture does.
	s := &Store{cfg: Config{Namespace: testNS}}
	var encs []transform.Encoded
	for _, w := range slices.Backward(want.Census) {
		e := transform.Encoded{ID: transform.ID(w.Transform), Applied: true, Version: w.Version}
		if w.Kind != "" {
			e.Material = []keys.MaterialID{{Namespace: testNS, Kind: w.Kind, ID: string(unhex(t, w.ID)), Fingerprint: [32]byte(unhex(t, w.Fingerprint))}}
		}
		encs = append(encs, e)
	}
	census, err := s.censusOf(encs)
	if err != nil {
		t.Fatalf("censusOf of the golden census: %v", err)
	}
	put := *h
	put.census = census
	if got := encodeHeader(nil, &put); !bytes.Equal(got, raw) {
		t.Errorf("header with the put's census differs from the golden one:\n got %x\nwant %x", got, raw)
	}
}
