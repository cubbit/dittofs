package codec

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"lukechampine.com/blake3"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/transform"
	_ "github.com/cubbit/dittofs/pkg/transform/compress/lz4" // registers lz4
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// lz4 is the registered fast compressor's name.
const lz4 = "lz4"

// configuration is one transform configuration a store's chain is built
// from: its registered transforms in stage order, over keystest's in-memory
// provider. A namespace encrypts when aes-gcm is among them (newChain).
type configuration struct {
	name  string
	names []string
}

// configurations are every transform configuration the codec runs under,
// the empty chain first: transforms off.
var configurations = []configuration{
	{"empty", nil},
	{"zstd", []string{zstd}},
	{"lz4", []string{lz4}},
	{"aes-gcm", []string{aesGCM}},
	{"zstd and aes-gcm", []string{zstd, aesGCM}},
}

// encrypting is the configurations whose namespace encrypts.
func encrypting() []configuration {
	return slices.DeleteFunc(slices.Clone(configurations), func(c configuration) bool { return !slices.Contains(c.names, aesGCM) })
}

// transformIDs are RFC 5's registered IDs of the transforms the
// configurations name, written out here rather than asked of the chain.
var transformIDs = map[string]uint16{zstd: 0x0001, lz4: 0x0002, aesGCM: 0x0010}

// envelope is RFC 5 §2.4's clear envelope listing the named transforms:
// version 1, a count, then each ID big-endian.
func envelope(names ...string) []byte {
	b := []byte{1, byte(len(names))}
	for _, n := range names {
		b = binary.BigEndian.AppendUint16(b, transformIDs[n])
	}
	return b
}

// decodeFault is a fault wrapper around a real chain, the codec's seam to its
// transforms. Decode passes through while both cues are off. With flip on it
// returns the real chain's output with one byte changed and no error; with
// tooLarge on it decodes under a bound of one byte, so the real aes-gcm
// reports transform.ErrTooLarge and the real chain maps it. Cues are set
// between reads, never during one.
type decodeFault struct {
	transform.Chain
	flip, tooLarge bool
}

func (f *decodeFault) Decode(ctx context.Context, ns entity.NamespaceID, dst []byte, hash [32]byte, body []byte, max int, census []transform.Encoded) ([]byte, error) {
	if f.tooLarge {
		max = 1
	}
	out, err := f.Chain.Decode(ctx, ns, dst, hash, body, max, census)
	if err == nil && f.flip && len(out) > 0 {
		out[len(out)/2] ^= 0x01
	}
	return out, err
}

// newFaultRig is a get rig over aes-gcm whose codec decodes through a
// decodeFault around the rig's real chain, with n chunks put as one block.
func newFaultRig(t *testing.T, n int) (g *getRig, f *decodeFault, cs []remote.Chunk, name remote.Name, reads [][]remote.ChunkRange) {
	t.Helper()
	g = newGetRig(t, []string{aesGCM}, func(c *Config) {
		f = &decodeFault{Chain: c.Chain}
		c.Chain = f
	})
	cs = chunks(n, 500)
	name, ranges := g.put(t, cs)
	reads = [][]remote.ChunkRange{nil, ranges} // the whole block, every range as one run, then each chunk ranged
	for i := range ranges {
		reads = append(reads, ranges[i:i+1])
	}
	return g, f, cs, name, reads
}

// notCorrupt is every sentinel a plain ErrCorrupt must not reach: the other
// store sentinels, ErrMalformed (never re-got, unlike ErrCorrupt), the
// transform errors the codec must not let through, and the key material
// errors the codec returns as themselves, never beside a store sentinel.
var notCorrupt = []error{
	remote.ErrMalformed, remote.ErrNotFound, remote.ErrInvalid, remote.ErrDenied, remote.ErrTransient,
	transform.ErrTooLarge, transform.ErrMalformed,
	keys.ErrMaterialUnavailable, keys.ErrMaterialDestroyed, keys.ErrUnknownMaterial,
}

// transformNames are the texts that name a transform the rigs configure:
// each one's name, aes-gcm's as its errors spell it too, and each one's ID.
var transformNames = []string{aesGCM, "aesgcm", "0x0010", zstd, "0x0001", lz4, "0x0002"}

// namesNoTransform asserts that err, returned above the codec, names no
// configured transform (RFC 5 §2.7).
func namesNoTransform(t *testing.T, what string, err error) {
	t.Helper()
	for _, n := range transformNames {
		if err != nil && strings.Contains(err.Error(), n) {
			t.Errorf("%s: returned %q, which names transform %q, want no transform named above the codec", what, err, n)
		}
	}
}

// failsEveryChunk asserts that a read of want (nil: the whole block of cs)
// yields, per chunk asked and in order, one ErrCorrupt reaching nothing in
// notCorrupt, carrying the chunk's hash and no byte, recorded as one
// verification failure of kind and none verified.
func failsEveryChunk(t *testing.T, g *getRig, name remote.Name, want []remote.ChunkRange, cs []remote.Chunk, kind string) {
	t.Helper()
	var hashes [][32]byte
	for _, c := range cs {
		hashes = append(hashes, c.Hash)
	}
	if want != nil {
		hashes = hashes[:0]
		for _, w := range want {
			hashes = append(hashes, w.Hash)
		}
	}
	verified, before := g.rec.snapshot()
	var got [][32]byte
	for c, err := range g.s.Get(t.Context(), name, want, g.census(name), remote.Meter{}) {
		if err == nil || len(c.Bytes) != 0 {
			t.Errorf("Get(%v): yielded chunk %x with %d bytes and error %v, want no byte and an error", want, c.Hash, len(c.Bytes), err)
		}
		if !errors.Is(err, remote.ErrCorrupt) {
			t.Errorf("Get(%v): yielded %v, want ErrCorrupt", want, err)
		}
		namesNoTransform(t, fmt.Sprintf("Get(%v)", want), err)
		for _, other := range notCorrupt {
			if errors.Is(err, other) {
				t.Errorf("Get(%v): yielded %v, which reaches %v, want plain ErrCorrupt alone", want, err, other)
			}
		}
		got = append(got, c.Hash)
	}
	if !slices.Equal(got, hashes) {
		t.Errorf("Get(%v): failed chunks %x, want one per chunk asked, in order: %x", want, got, hashes)
	}
	v, after := g.rec.snapshot()
	if v != verified {
		t.Errorf("Get(%v): verified count moved from %d to %d, want unmoved", want, verified, v)
	}
	if !slices.Equal(after[len(before):], slices.Repeat([]string{kind}, len(hashes))) {
		t.Errorf("Get(%v): failures recorded %q, want %d of kind %s", want, after[len(before):], len(hashes), kind)
	}
}

// readsBack asserts that a whole-block read yields cs, verified, in order.
func readsBack(t *testing.T, g *getRig, name remote.Name, cs []remote.Chunk) {
	t.Helper()
	r := g.get(t, name, nil)
	if len(r.errs) != 0 || !slices.EqualFunc(r.chunks, cs, func(a, b remote.Chunk) bool { return a.Hash == b.Hash && bytes.Equal(a.Bytes, b.Bytes) }) {
		t.Errorf("cue off: Get yielded %d chunks and errors %v, want the %d chunks put", len(r.chunks), r.errs, len(cs))
	}
}

// A chunk the chain decodes without error to the wrong bytes fails the
// plaintext hash check, whole-block and ranged: ErrCorrupt of kind hash, no
// chunk yielded, the failure counted once per chunk. With the cue off the
// same block reads back.
func TestGetChecksTheHashAfterTheChain(t *testing.T) {
	prof.Watch(t, prof.Options{})
	g, f, cs, name, reads := newFaultRig(t, 3)
	readsBack(t, g, name, cs)
	f.flip = true
	for _, want := range reads {
		failsEveryChunk(t, g, name, want, cs, "hash")
	}
	f.flip = false
	readsBack(t, g, name, cs)
}

// A transform's ErrTooLarge on decode reaches the caller as ErrCorrupt, and
// no transform error is reachable through it, whole-block and ranged.
func TestGetTooLargeIsCorrupt(t *testing.T) {
	prof.Watch(t, prof.Options{})
	g, f, cs, name, reads := newFaultRig(t, 2)
	readsBack(t, g, name, cs)
	f.tooLarge = true
	first := reads[2][0]
	rc, _, err := g.mem.Get(t.Context(), name, first.Range)
	if err != nil {
		t.Fatalf("Get(%x, %+v) from the store: %v", name, first.Range, err)
	}
	body, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("reading the stored body of chunk %x: %v", first.Hash, err)
	}
	if _, err := f.Decode(t.Context(), testNS, nil, first.Hash, body, g.s.cfg.MaxChunk, g.recs.m[name]); !errors.Is(err, transform.ErrTooLarge) {
		t.Fatalf("cue on: decoding chunk %x through the chain gave %v, want transform.ErrTooLarge", first.Hash, err)
	}
	for _, want := range reads {
		failsEveryChunk(t, g, name, want, cs, "malformed")
	}
	if !strings.Contains(g.logs.String(), "0x0010") {
		t.Errorf("the codec's log %q, want the failure's cause naming transform 0x0010", g.logs.String())
	}
}

// compressible is a chunk of size bytes every compressor shrinks, from seed.
func compressible(seed byte, size int) remote.Chunk {
	b := bytes.Repeat([]byte{seed, seed + 1, 0x5a}, size/3+1)[:size]
	return remote.Chunk{Hash: testChunkID(b), Bytes: b}
}

// chunkSets are the blocks the round trip puts, from one seed: a chunk of 1
// byte, one of the chunk maximum, and random sets of 1 to 5 chunks whose
// sizes run from 1 byte to max, random and compressible in turn.
func chunkSets(max int) [][]remote.Chunk {
	rng := rand.New(rand.NewPCG(5, 11))
	sets := [][]remote.Chunk{{random(100, 1)}, {random(101, max)}, {compressible(1, max), random(102, 1)}}
	for s := range 4 {
		cs := make([]remote.Chunk, 1+rng.IntN(5))
		for i := range cs {
			size := 1 + rng.IntN(max)
			if i%2 == 0 {
				cs[i] = random(uint64(1000+10*s+i), size)
			} else {
				cs[i] = compressible(byte(10*s+i), size)
			}
		}
		sets = append(sets, cs)
	}
	return sets
}

// maxChunk sets RFC 2's default chunk maximum of 1 MiB.
func maxChunk(c *Config) { c.MaxChunk = 1 << 20 }

// sameChunks reports whether got holds want's chunks, hash and bytes, in order.
func sameChunks(got, want []remote.Chunk) bool {
	return slices.EqualFunc(got, want, func(a, b remote.Chunk) bool { return a.Hash == b.Hash && bytes.Equal(a.Bytes, b.Bytes) })
}

// Random chunk sets, 1 byte to a chunk maximum of 1 MiB, RFC 2's default,
// read back whole and ranged under every configuration as they were put.
// Every configuration is held to
// the same chunks the empty chain, transforms off, is held to, so a read
// yields the same chunks with transforms on and off.
func TestEveryConfigurationRoundTrips(t *testing.T) {
	warmZstd(t)
	prof.Watch(t, prof.Options{})

	for _, c := range configurations {
		t.Run(c.name, func(t *testing.T) {
			g := newGetRig(t, c.names, maxChunk)
			for i, cs := range chunkSets(g.s.cfg.MaxChunk) {
				name, ranges := g.put(t, cs)
				for _, want := range [][]remote.ChunkRange{nil, ranges} {
					r := g.get(t, name, want)
					if len(r.errs) != 0 || !sameChunks(r.chunks, cs) {
						t.Errorf("set %d, ranged %v: Get yielded %d chunks and %v, want the %d chunks put", i, want != nil, len(r.chunks), r.errs, len(cs))
					}
				}
			}
		})
	}
}

// sends wraps the in-memory store, passing every put through and keeping
// what each one sent: its declared size, its bytes and its checksum.
type sends struct {
	*memory.Store
	got []sent
}

type sent struct {
	size      int64
	body, sum []byte
}

func (s *sends) Put(ctx context.Context, name remote.Name, body io.Reader, size int64, sum []byte) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	s.got = append(s.got, sent{size, b, sum})
	return s.Store.Put(ctx, name, bytes.NewReader(b), size, sum)
}

// undeclared is a fault around a real pin that declares no length, so every
// put under it takes a measuring pass.
type undeclared struct{ transform.Attempt }

func (undeclared) LengthOf(int) (int, bool) { return 0, false }

// stdSum is the standard library's checksum of kind over b, nil for none.
func stdSum(kind remote.Checksum, b []byte) []byte {
	switch kind {
	case remote.ChecksumCRC32C:
		return binary.BigEndian.AppendUint32(nil, crc32.Checksum(b, crc32.MakeTable(crc32.Castagnoli)))
	case remote.ChecksumMD5:
		s := md5.Sum(b)
		return s[:]
	}
	return nil
}

// Under every configuration, one block put through the chain's own pin and
// put again through a pin that declares no length, in each checksum mode,
// sends the same bytes, header included; each put's declared size is the
// bytes it streamed, and its checksum is the standard library's over them.
// Each put takes the measuring passes its lengths and mode call for. Under
// the empty chain and aes-gcm, which declare every length, the chain's pin
// plans its sizes from them in modes None and MD5 (MD5's pass is only its
// sum), so those four cells compare a declared put with a measured one.
//
// decision: a compressor declares no length, so under zstd, lz4, and zstd
// with aes-gcm both puts measure, and the row checks only that the bytes
// agree across checksum modes. The declared path under a compressor is one
// production never takes.
func TestDeclaredAndMeasuredPutsAgree(t *testing.T) {
	warmZstd(t)
	prof.Watch(t, prof.Options{})

	for _, c := range configurations {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.names, nil, nil)
			pin := r.pin(t)
			cs := mixed(4, 3000)
			name := nameOf(pin, cs)
			_, declares := pin.LengthOf(3000)
			var first []byte
			for _, kind := range []remote.Checksum{remote.ChecksumNone, remote.ChecksumCRC32C, remote.ChecksumMD5} {
				st := &sends{Store: memory.New(time.Now, kind)}
				rec := &series{}
				s, err := New(st, r.s.cfg, Deps{Logger: slog.New(slog.DiscardHandler), Recorder: rec, CPU: tokens{&trace{}}})
				if err != nil {
					t.Fatal(err)
				}
				puts := []struct {
					what     string
					pin      transform.Attempt
					measures int
				}{
					{"the chain's pin", pin, map[bool]int{true: 0, false: 1}[declares && kind == remote.ChecksumNone]},
					{"a pin declaring no length", undeclared{pin}, 1},
				}
				for i, p := range puts {
					before := rec.measured()
					if err := s.NewPut(name, testNonce, p.pin, seq(cs)).Attempt(t.Context(), remote.Meter{}); err != nil {
						t.Fatalf("mode %s, %s: Attempt: %v", modeName(kind), p.what, err)
					}
					if got := rec.measured() - before; got != p.measures {
						t.Errorf("mode %s, %s: took %d measuring passes, want %d", modeName(kind), p.what, got, p.measures)
					}
					if len(st.got) != i+1 {
						t.Fatalf("mode %s, %s: the store received %d puts, want %d", modeName(kind), p.what, len(st.got), i+1)
					}
				}
				for i, got := range st.got {
					how := fmt.Sprintf("mode %s, %s", modeName(kind), puts[i].what)
					if got.size != int64(len(got.body)) {
						t.Errorf("%s: declared a size of %d, streamed %d bytes", how, got.size, len(got.body))
					}
					if !bytes.Equal(got.sum, stdSum(kind, got.body)) {
						t.Errorf("%s: sent checksum %x, the standard library's over the bytes is %x", how, got.sum, stdSum(kind, got.body))
					}
					if first == nil {
						first = got.body
					} else if !bytes.Equal(got.body, first) {
						t.Errorf("%s: sent %d bytes that differ from mode None's put through the chain's pin, of %d", how, len(got.body), len(first))
					}
				}
			}
		})
	}
}

// A block decodes after the chain is rebuilt with another configuration,
// whole and ranged, and after the transform it was written under is removed
// from the chain, since a body names its transforms and the chain decodes
// with every registered one. A body without encryption read in a namespace
// that encrypts fails every chunk as malformed instead.
func TestABlockDecodesUnderAnotherConfiguration(t *testing.T) {
	warmZstd(t)
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct {
		wrote, reads []string
		malformed    bool
	}{
		{[]string{zstd}, []string{lz4}, false},
		{[]string{lz4}, nil, false},
		{nil, []string{zstd}, false},
		{[]string{aesGCM}, []string{zstd, aesGCM}, false},
		{[]string{zstd, aesGCM}, []string{aesGCM}, false},
		{nil, []string{aesGCM}, true},
		{[]string{zstd}, []string{zstd, aesGCM}, true},
	} {
		t.Run(fmt.Sprintf("written under %q, read under %q", tc.wrote, tc.reads), func(t *testing.T) {
			g := newGetRig(t, tc.wrote, nil)
			cs := mixed(4, 3000)
			name, ranges := g.put(t, cs)
			if got := len(g.recs.m[name]); got != len(tc.wrote) {
				t.Fatalf("the block's census lists %d transforms, want the %d it was written under", got, len(tc.wrote))
			}
			cfg := g.s.cfg
			cfg.Chain = newChain(t, g.keys, tc.reads...)
			s, err := New(g.st, cfg, Deps{Logger: slog.New(slog.DiscardHandler), Recorder: g.rec, CPU: tokens{&trace{}}})
			if err != nil {
				t.Fatal(err)
			}
			if tc.malformed {
				reader := *g.rig
				reader.s = s
				for _, want := range [][]remote.ChunkRange{nil, ranges} {
					failsEveryChunk(t, &getRig{rig: &reader, recs: g.recs, pin: g.pin}, name, want, cs, "malformed")
				}
				return
			}
			for _, want := range [][]remote.ChunkRange{nil, ranges} {
				if r := collect(s.Get(t.Context(), name, want, g.census(name), remote.Meter{})); len(r.errs) != 0 || !sameChunks(r.chunks, cs) {
					t.Errorf("ranged %v: Get yielded %d chunks and %v, want the %d chunks put", want != nil, len(r.chunks), r.errs, len(cs))
				}
			}
		})
	}
}

// A body naming material the block record's census does not list, planted
// from a block of the same chunks put under other material the provider
// holds, fails as malformed, whole and ranged, and the provider is asked
// nothing.
func TestAPlantedMaterialIsMalformed(t *testing.T) {
	warmZstd(t)
	prof.Watch(t, prof.Options{})

	for _, c := range encrypting() {
		t.Run(c.name, func(t *testing.T) {
			g := newGetRig(t, c.names, nil)
			cs := chunks(2, 500)
			name, ranges := g.put(t, cs)
			g.keys.Give(testNS, keys.KindDataKey, "data-key-2", bytes.Repeat([]byte{7}, 32))
			pin := g.rig.pin(t)
			nonce := [16]byte{0xb0}
			other := testName(nonce, pin.ID(), [][32]byte{cs[0].Hash, cs[1].Hash})
			if err := g.s.NewPut(other, nonce, pin, seq(cs)).Attempt(t.Context(), remote.Meter{}); err != nil {
				t.Fatalf("Attempt under data-key-2: %v", err)
			}
			a, b := g.object(t, name), g.object(t, other)
			ha, err := parseHeader(bytes.NewReader(a), makeBuf)
			if err != nil {
				t.Fatal(err)
			}
			hb, err := parseHeader(bytes.NewReader(b), makeBuf)
			if err != nil {
				t.Fatal(err)
			}
			for i := range ha.index {
				if ha.index[i].length != hb.index[i].length {
					t.Fatalf("body %d is %d bytes under data-key-1 and %d under data-key-2, want equal to plant it", i, ha.index[i].length, hb.index[i].length)
				}
			}
			g.replace(t, name, append(slices.Clone(a[:ha.size()]), b[hb.size():]...))

			calls := g.keys.Calls()
			for _, want := range [][]remote.ChunkRange{nil, ranges, ranges[:1], ranges[1:]} {
				failsEveryChunk(t, g, name, want, cs, "malformed")
			}
			if n := g.keys.Calls() - calls; n != 0 {
				t.Errorf("the reads asked the provider %d times, want none", n)
			}
		})
	}
}

// A census handed to Get that does not list a body's material, none at all
// or the material under another ID, fails every chunk as malformed, whole
// and ranged, and the provider is asked nothing: the census the caller read
// from the block record is the only material a body may name.
func TestACensusWithoutTheMaterialIsMalformed(t *testing.T) {
	warmZstd(t)
	prof.Watch(t, prof.Options{})

	for _, c := range encrypting() {
		for _, tc := range []struct {
			what string
			edit func([]transform.Encoded) []transform.Encoded
		}{
			{"no census", func([]transform.Encoded) []transform.Encoded { return nil }},
			{"another material ID", func(encs []transform.Encoded) []transform.Encoded {
				out := slices.Clone(encs)
				for i := range out {
					out[i].Material = slices.Clone(out[i].Material)
					for j := range out[i].Material {
						out[i].Material[j].ID += "-other"
					}
				}
				return out
			}},
		} {
			t.Run(c.name+", "+tc.what, func(t *testing.T) {
				g := newGetRig(t, c.names, nil)
				cs := chunks(2, 500)
				name, ranges := g.put(t, cs)
				g.recs.m[name] = tc.edit(g.recs.m[name])
				calls := g.keys.Calls()
				for _, want := range [][]remote.ChunkRange{nil, ranges} {
					failsEveryChunk(t, g, name, want, cs, "malformed")
				}
				if n := g.keys.Calls() - calls; n != 0 {
					t.Errorf("the reads asked the provider %d times, want none", n)
				}
			})
		}
	}
}

// A body whose material the provider has destroyed reads as
// keys.ErrMaterialDestroyed under every encrypting configuration, whole and
// ranged: not corruption, and counted as no verification failure.
func TestGetMaterialErrorsAreReturnedAsTheyAre(t *testing.T) {
	warmZstd(t)
	prof.Watch(t, prof.Options{})

	for _, c := range encrypting() {
		t.Run(c.name, func(t *testing.T) {
			g := newGetRig(t, c.names, nil)
			name, ranges := g.put(t, chunks(2, 100))
			id, err := g.keys.Current(t.Context(), testNS, keys.KindDataKey)
			if err != nil {
				t.Fatal(err)
			}
			g.keys.Destroy(id)
			for _, want := range [][]remote.ChunkRange{nil, ranges} {
				r := g.get(t, name, want)
				if len(r.errs) != len(ranges) || len(r.chunks) != 0 {
					t.Fatalf("ranged %v: Get yielded %d chunks and %v, want an error per chunk", want != nil, len(r.chunks), r.errs)
				}
				for _, err := range r.errs {
					if !errors.Is(err, keys.ErrMaterialDestroyed) || errors.Is(err, remote.ErrCorrupt) {
						t.Errorf("ranged %v: %v, want keys.ErrMaterialDestroyed and not ErrCorrupt", want != nil, err)
					}
					for _, other := range notCorrupt {
						if other == keys.ErrMaterialDestroyed {
							continue
						}
						if errors.Is(err, other) {
							t.Errorf("ranged %v: %v reaches %v, want keys.ErrMaterialDestroyed alone", want != nil, err, other)
						}
					}
					namesNoTransform(t, fmt.Sprintf("ranged %v", want != nil), err)
				}
			}
			if _, f := g.rec.snapshot(); len(f) != 0 {
				t.Errorf("failures %q, want none", f)
			}
		})
	}
}

// Material the provider holds but cannot serve, or was never given, is
// keys.ErrMaterialUnavailable under every encrypting configuration, yielded
// once and ending the read, whole and ranged, and counted as no verification
// failure.
func TestGetUnavailableMaterialEndsTheRead(t *testing.T) {
	warmZstd(t)
	prof.Watch(t, prof.Options{})

	for _, c := range encrypting() {
		t.Run(c.name, func(t *testing.T) {
			g := newGetRig(t, c.names, nil)
			cs := chunks(3, 100)
			name, ranges := g.put(t, cs)
			id, err := g.keys.Current(t.Context(), testNS, keys.KindDataKey)
			if err != nil {
				t.Fatal(err)
			}

			unknown := g.s.cfg
			unknown.Chain = newChain(t, keystest.NewMemory(), c.names...)
			other, err := New(g.st, unknown, Deps{Logger: slog.New(slog.DiscardHandler), Recorder: g.rec, CPU: tokens{&trace{}}})
			if err != nil {
				t.Fatal(err)
			}
			g.keys.Replace(id, bytes.Repeat([]byte{8}, 32))

			for _, tc := range []struct {
				what string
				s    *Store
			}{{"unavailable", g.s}, {"never given", other}} {
				for _, want := range [][]remote.ChunkRange{nil, ranges} {
					r := collect(tc.s.Get(t.Context(), name, want, g.census(name), remote.Meter{}))
					if len(r.errs) != 1 || len(r.chunks) != 0 || !errors.Is(r.errs[0], keys.ErrMaterialUnavailable) || errors.Is(r.errs[0], remote.ErrCorrupt) {
						t.Errorf("%s, ranged %v: Get yielded %d chunks and %v, want one keys.ErrMaterialUnavailable and no ErrCorrupt", tc.what, want != nil, len(r.chunks), r.errs)
					} else if r.hashes[0] != cs[0].Hash {
						t.Errorf("%s, ranged %v: the failure carried hash %x, want chunk 0's, which asked for the material", tc.what, want != nil, r.hashes[0])
					}
					for _, err := range r.errs {
						namesNoTransform(t, fmt.Sprintf("%s, ranged %v", tc.what, want != nil), err)
					}
				}
			}
			if _, f := g.rec.snapshot(); len(f) != 0 {
				t.Errorf("failures %q, want none", f)
			}
		})
	}
}

// An encrypting namespace's block holds no unkeyed BLAKE3 hash of a chunk;
// its index's chunk IDs are the keyed IDs, the ones block metadata holds; a
// whole read checks its name with no material, then verifies every chunk
// with it; RFC 5's clear envelope, found by scanning the block, starts every
// body at the index's offset and length; and a read at those ranges
// verifies without reading the header.
func TestAnEncryptingBlockShowsOnlyItsLayout(t *testing.T) {
	warmZstd(t)
	prof.Watch(t, prof.Options{})

	for _, c := range encrypting() {
		t.Run(c.name, func(t *testing.T) {
			g := newGetRig(t, c.names, nil)
			cs := mixed(3, 2000)
			name, ranges := g.put(t, cs)
			obj := g.object(t, name)
			for i, ch := range cs {
				if plain := blake3.Sum256(ch.Bytes); bytes.Contains(obj, plain[:]) {
					t.Errorf("the block holds chunk %d's unkeyed BLAKE3 hash %x", i, plain)
				}
			}
			h, err := parseHeader(bytes.NewReader(obj), makeBuf)
			if err != nil {
				t.Fatal(err)
			}
			for i, e := range h.index {
				if want := testChunkID(cs[i].Bytes); e.id != want || e.id != ranges[i].Hash {
					t.Errorf("index entry %d names chunk %x, want the keyed ID %x, block metadata's %x", i, e.id, want, ranges[i].Hash)
				}
			}

			var starts []int64
			for at := h.size(); at < len(obj); at++ {
				if bytes.HasPrefix(obj[at:], envelope(c.names...)) || bytes.HasPrefix(obj[at:], envelope(aesGCM)) {
					starts = append(starts, int64(at))
				}
			}
			if len(starts) != len(ranges) {
				t.Fatalf("scanning the block found envelopes at %d, want one per body at %+v", starts, ranges)
			}
			for i, at := range starts {
				end := int64(len(obj))
				if i+1 < len(starts) {
					end = starts[i+1]
				}
				got := remote.Range{Off: at, Len: end - at}
				if got != ranges[i].Range || got != (remote.Range{Off: int64(h.index[i].off), Len: int64(h.index[i].length)}) {
					t.Errorf("scanning found body %d at %+v, want the index's %+v", i, got, ranges[i].Range)
				}
			}

			none := keystest.NewMemory()
			bare := g.s.cfg
			bare.Chain = newChain(t, none, c.names...)
			rec := &series{}
			s, err := New(g.st, bare, Deps{Logger: slog.New(slog.DiscardHandler), Recorder: rec, CPU: tokens{&trace{}}})
			if err != nil {
				t.Fatal(err)
			}
			r := collect(s.Get(t.Context(), name, nil, g.census(name), remote.Meter{}))
			if _, f := rec.snapshot(); len(f) != 0 || len(r.errs) != 1 || !errors.Is(r.errs[0], keys.ErrMaterialUnavailable) || r.hashes[0] != cs[0].Hash {
				t.Errorf("with no material: Get yielded %v with hashes %x and failures %q, want the name checked and chunk 0's keys.ErrMaterialUnavailable", r.errs, r.hashes, f)
			}
			// The same bytes under another name, its census recorded, fail
			// the name check with no material asked for.
			moved := remote.Name{0xee}
			g.replace(t, moved, obj)
			g.recs.m[moved] = g.recs.m[name]
			calls := none.Calls()
			r = collect(s.Get(t.Context(), moved, nil, g.census(moved), remote.Meter{}))
			if _, f := rec.snapshot(); !slices.Equal(f, []string{"name"}) || len(r.chunks) != 0 || len(r.errs) != 1 || !errors.Is(r.errs[0], remote.ErrCorrupt) {
				t.Errorf("with no material, under another name: Get yielded %d chunks and %v with failures %q, want one ErrCorrupt of kind name", len(r.chunks), r.errs, f)
			}
			if n := none.Calls() - calls; n != 0 {
				t.Errorf("with no material, under another name: the read asked the provider %d times, want none", n)
			}

			verified, _ := g.rec.snapshot()
			if r := g.get(t, name, nil); len(r.errs) != 0 || !sameChunks(r.chunks, cs) {
				t.Errorf("with the material: Get yielded %d chunks and %v, want the %d chunks put", len(r.chunks), r.errs, len(cs))
			}
			g.st.gets = nil
			if r := g.get(t, name, ranges); len(r.errs) != 0 || !sameChunks(r.chunks, cs) {
				t.Errorf("at the index's ranges: Get yielded %d chunks and %v, want the %d chunks put", len(r.chunks), r.errs, len(cs))
			}
			for _, got := range g.st.gets {
				if got.Off < int64(h.size()) {
					t.Errorf("the ranged read asked the store for %+v, inside the %d-byte header", got, h.size())
				}
			}
			if v, _ := g.rec.snapshot(); v-verified != 2*len(cs) {
				t.Errorf("verified %d chunks over a whole and a ranged read, want %d", v-verified, 2*len(cs))
			}
		})
	}
}
