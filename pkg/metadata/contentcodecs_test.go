package metadata

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
)

var (
	nsid  = entity.NamespaceID{0: 0xD0, 15: 0x01}
	hash  = entity.ChunkHash{0: 0xAB, 31: 0x01}
	bname = entity.BlockName{0: 0xBC, 31: 0x02}
)

func v16(n uint64) string { return strings.Repeat("0", 16) + hexU64(n) }
func hexU64(n uint64) string {
	b := make([]byte, 8)
	for i := 7; i >= 0; i-- {
		b[i] = byte(n)
		n >>= 8
	}
	return hex.EncodeToString(b)
}

func contentCodecCases() []codecCase {
	t0 := time.Unix(1_800_000_000, 0).UTC()
	ref := entity.ChunkRef{File: fid, Offset: 4096, Length: 1 << 20, Chunk: hash, Skip: 512,
		Oldest: entity.VersionOf(1), Newest: entity.VersionOf(2), Born: 3, NSGen: 1}
	rm := entity.Removal{Version: entity.VersionOf(4), Extent: entity.ExtentOf(3<<20, 4<<20),
		Kind: entity.RemoveClone, Cut: 2, Cursor: 3 << 20, OvSpan: 5, HoleCredit: true, Charge: -7, Shard: 2,
		Clone: &entity.CloneSpec{SrcShare: sid, Src: fid, SrcOff: 0, DstOff: 3 << 20, Len: 1 << 20, AsOf: entity.VersionOf(9)}}
	release := entity.Removal{Version: entity.VersionOf(8), Extent: entity.ExtentOf(0, entity.EndOfFile),
		Kind: entity.RemoveRelease, Done: true, FileVersion: entity.VersionOf(6), Shard: 5}
	blk := entity.Block{Name: bname, State: entity.BlockRetired, NotBefore: t0, MarkedAt: t0.Add(time.Second), Live: 0, Dead: 10, DeadAt: t0,
		Size: 4 << 20, Generation: 1, Carried: []entity.Carried{{Hash: hash, Length: 100}}}
	fp := [32]byte{0: 0xF1, 31: 0x01}
	encoded := blk
	encoded.Encodings = []entity.Encoding{
		{Transform: 2, Version: 1, Applied: true, Material: []entity.MaterialRef{{Kind: "data-key", ID: "k1", Fingerprint: fp}}},
		{Transform: 1, Version: 3},
	}
	keyed := censusEntry{
		transform: 2,
		version:   1,
		material: entity.MaterialRef{
			Kind:        "data-key",
			ID:          "k1",
			Fingerprint: fp,
		},
	}
	plain := censusEntry{
		transform: 1,
		version:   3,
	}
	censusCreated := censusDelta{entries: []censusEntry{keyed, plain}}
	censusPruned := censusDelta{
		pruned:  true,
		entries: []censusEntry{plain},
	}
	return []codecCase{
		{"ref", ref, encodeRef(ref),
			"01" + hex.EncodeToString(hash[:]) + "00000001" + hexU64(512) + hexU64(1<<20) + v16(1) + v16(2) + hexU64(3),
			func(b []byte) (any, error) { return decodeRef(fid, 4096, b) }},
		{"hole", hole{entity.ExtentOf(10, 20), entity.VersionOf(5), 7, false}, encodeHole(hole{entity.ExtentOf(10, 20), entity.VersionOf(5), 7, false}),
			"02" + hexU64(20) + v16(5) + hexU64(7) + "00",
			func(b []byte) (any, error) { return decodeHole(10, b) }},
		// A hole as written before lost runs were recorded: v1, no lost byte.
		{"hole before lost runs", hole{entity.ExtentOf(10, 20), entity.VersionOf(5), 7, false},
			mustHex("01" + hexU64(20) + v16(5) + hexU64(7)), "01" + hexU64(20) + v16(5) + hexU64(7),
			func(b []byte) (any, error) { return decodeHole(10, b) }},
		{"lost run", hole{entity.ExtentOf(10, 20), entity.VersionOf(5), 7, true}, encodeHole(hole{entity.ExtentOf(10, 20), entity.VersionOf(5), 7, true}),
			"02" + hexU64(20) + v16(5) + hexU64(7) + "01",
			func(b []byte) (any, error) { return decodeHole(10, b) }},
		{"overwrite", overwrite{Extent: entity.ExtentOf(1<<20, 2<<20), Version: entity.VersionOf(3), Born: 1},
			encodeOverwrite(overwrite{Extent: entity.ExtentOf(1<<20, 2<<20), Version: entity.VersionOf(3), Born: 1}),
			"01" + hexU64(2<<20) + v16(3) + hexU64(1),
			func(b []byte) (any, error) { return decodeOverwrite(1<<20, b) }},
		{"removal", rm, encodeRemoval(rm),
			"01" + hexU64(3<<20) + hexU64(4<<20) + "04" + hexU64(2) + hexU64(3<<20) + "00" +
				hexU64(5) + "01" + "fffffffffffffff9" + hexU64(2) + "01" +
				hex.EncodeToString(sid[:]) + hex.EncodeToString(fid[:]) + hexU64(0) + hexU64(3<<20) + hexU64(1<<20) + v16(9),
			func(b []byte) (any, error) { return decodeRemoval(entity.VersionOf(4), b) }},
		{"release removal", release, encodeRemoval(release),
			"01" + hexU64(0) + hexU64(uint64(entity.EndOfFile)) + "03" + hexU64(0) + hexU64(0) + "01" + hexU64(0) + "00" + hexU64(0) + v16(6) + hexU64(5) + "00",
			func(b []byte) (any, error) { return decodeRemoval(entity.VersionOf(8), b) }},
		{"fence", fence{Shard: 0, Epoch: 7}, encodeFence(fence{Epoch: 7}), "01" + hexU64(0) + hexU64(7),
			func(b []byte) (any, error) { return decodeFence(b) }},
		{"namespaces", shareNamespaces{Namespaces: []entity.NamespaceGen{{Generation: 1, Namespace: nsid}}, Write: 1},
			encodeNamespaces(shareNamespaces{Namespaces: []entity.NamespaceGen{{Generation: 1, Namespace: nsid}}, Write: 1}),
			"01" + "01" + "00000001" + hex.EncodeToString(nsid[:]) + "00000001",
			func(b []byte) (any, error) { return decodeNamespaces(b) }},
		{"chunk", chunkRecord{Chunk: entity.Chunk{Hash: hash, Block: bname, Position: 64, Length: 100, Refcount: 2}, Stamp: 9},
			encodeChunk(chunkRecord{Chunk: entity.Chunk{Hash: hash, Block: bname, Position: 64, Length: 100, Refcount: 2}, Stamp: 9}),
			"01" + hex.EncodeToString(bname[:]) + hexU64(64) + hexU64(100) + hexU64(2) + hexU64(9),
			func(b []byte) (any, error) { return decodeChunk(hash, b) }},
		{"block", blk, encodeBlock(blk),
			"01" + "01" + hexU64(1_800_000_000) + "00000000" + hexU64(1_800_000_001) + "00000000" + hexU64(0) + hexU64(10) + hexU64(1_800_000_000) + "00000000" +
				hexU64(4<<20) + "01" + "01" + hex.EncodeToString(hash[:]) + hexU64(100),
			func(b []byte) (any, error) { return decodeBlock(bname, b) }},
		{"block with encodings", encoded, encodeBlock(encoded),
			"02" + "01" + hexU64(1_800_000_000) + "00000000" + hexU64(1_800_000_001) + "00000000" + hexU64(0) + hexU64(10) + hexU64(1_800_000_000) + "00000000" +
				hexU64(4<<20) + "01" + "01" + hex.EncodeToString(hash[:]) + hexU64(100) +
				"02" + "0002" + "01" + "01" + "01" + "08" + hex.EncodeToString([]byte("data-key")) + "02" + hex.EncodeToString([]byte("k1")) + hex.EncodeToString(fp[:]) +
				"0001" + "03" + "00" + "00",
			func(b []byte) (any, error) { return decodeBlock(bname, b) }},
		{"intent", Intent{Domain: DomainShard, ID: 0, Epoch: 41, NodeEpoch: 3}, encodeIntent(Intent{Domain: DomainShard, Epoch: 41, NodeEpoch: 3}),
			"01" + "01" + hexU64(0) + hexU64(41) + strings.Repeat("00", 16) + hexU64(3),
			func(b []byte) (any, error) { return decodeIntent(b) }},
		{
			"census delta",
			censusCreated,
			encodeCensusDelta(censusCreated),
			"01" + "00" + "02" +
				"0002" + "01" + "08" + hex.EncodeToString([]byte("data-key")) +
				"02" + hex.EncodeToString([]byte("k1")) + hex.EncodeToString(fp[:]) +
				"0001" + "03" + "00" + "00" + strings.Repeat("00", 32),
			func(b []byte) (any, error) { return decodeCensusDelta(b) },
		},
		{
			"census delta of a prune",
			censusPruned,
			encodeCensusDelta(censusPruned),
			"01" + "01" + "01" + "0001" + "03" + "00" + "00" + strings.Repeat("00", 32),
			func(b []byte) (any, error) { return decodeCensusDelta(b) },
		},
		{
			"census total",
			int64(3),
			encodeCensusTotal(3),
			"01" + hexU64(3),
			func(b []byte) (any, error) { return decodeCensusTotal(b) },
		},
		{
			"census total below zero",
			int64(-1),
			encodeCensusTotal(-1),
			"01" + "ffffffffffffffff",
			func(b []byte) (any, error) { return decodeCensusTotal(b) },
		},
	}
}

// unknownVersion is a value version no content codec has reached.
const unknownVersion = 0xff

func TestContentCodecs(t *testing.T) {
	for _, c := range contentCodecCases() {
		t.Run(c.name, func(t *testing.T) {
			if got := hex.EncodeToString(c.enc); got != c.golden {
				t.Errorf("encoding\n got %s\nwant %s", got, c.golden)
			}
			got, err := c.dec(c.enc)
			if err != nil || !reflect.DeepEqual(got, c.value) {
				t.Fatalf("round trip:\n got %+v, %v\nwant %+v", got, err, c.value)
			}
			if _, err := c.dec(append([]byte{unknownVersion}, c.enc[1:]...)); !errors.Is(err, codec.ErrVersion) {
				t.Errorf("unknown version: %v", err)
			}
			if _, err := c.dec(append(c.enc, 0)); !errors.Is(err, codec.ErrTrailing) {
				t.Errorf("trailing byte: %v", err)
			}
			for n := range len(c.enc) {
				if _, err := c.dec(c.enc[:n]); err == nil {
					t.Errorf("truncated to %d bytes: decoded", n)
				}
			}
		})
	}
}

// A delta no writer makes is refused: one of no entry, one of more entries
// than a block may name, and one that names an entry twice, which would count
// its block twice under that entry, or take two off for one prune.
func TestCensusDeltaRefused(t *testing.T) {
	many := make([]censusEntry, maxCensusEntries+1)
	for i := range many {
		many[i].transform = uint16(i)
	}

	first, last := many[0], many[maxCensusEntries-1]

	for _, c := range []struct {
		name    string
		entries []censusEntry
	}{
		{"no entry", nil},
		{"too many entries", many},
		{"an entry twice in a row", []censusEntry{first, first}},
		{
			"an entry twice, others between",
			append(many[:maxCensusEntries-1:maxCensusEntries-1], first),
		},
		{"the last two the same", append(many[1:maxCensusEntries:maxCensusEntries], last)},
	} {
		for _, pruned := range []bool{false, true} {
			d, err := decodeCensusDelta(encodeCensusDelta(censusDelta{
				pruned:  pruned,
				entries: c.entries,
			}))
			if !errors.Is(err, errMalformed) {
				t.Errorf(
					"%s, pruned %v: decoded %+v, %v, want %v",
					c.name,
					pruned,
					d,
					err,
					errMalformed,
				)
			}
		}
	}

	whole := censusDelta{entries: many[:maxCensusEntries]}

	d, err := decodeCensusDelta(encodeCensusDelta(whole))
	if err != nil || !reflect.DeepEqual(d, whole) {
		t.Errorf("%d distinct entries: decoded %+v, %v", maxCensusEntries, d, err)
	}
}

// A version with its epoch set does not decode in this format.
func TestEpochRefused(t *testing.T) {
	v := entity.VersionOf(3)
	v[0] = 1
	b := encodeOverwrite(overwrite{Extent: entity.ExtentOf(0, 1), Version: v})
	if _, err := decodeOverwrite(0, b); !errors.Is(err, errMalformed) {
		t.Fatalf("epoch decoded: %v", err)
	}
}

func TestContentKeyGolden(t *testing.T) {
	s, f, n := hex.EncodeToString(sid[:]), hex.EncodeToString(fid[:]), hex.EncodeToString(nsid[:])
	h, b := hex.EncodeToString(hash[:]), hex.EncodeToString(bname[:])
	for _, c := range []struct {
		name string
		key  []byte
		want string
	}{
		{"hole", holeKey(sid, fid, 7), "01" + s + f + "06" + hexU64(7)},
		{"overwrite", overwriteKey(sid, fid, 7), "01" + s + f + "08" + hexU64(7)},
		{"removal", removalKey(sid, fid, entity.VersionOf(7)), "01" + s + f + "07" + v16(7)},
		{"ref", refKey(sid, fid, 7), "01" + s + f + "09" + hexU64(7)},
		{
			"history ref", historyRefKey(sid, fid, 7, 9),
			"01" + s + f + "0a09" + hexU64(7) + hexU64(9),
		},
		{"existence fence", existenceFenceKey(sid, fid), "01" + s + f + "0b"},
		{"offload fence", offloadFenceKey(sid, fid), "01" + s + f + "0c"},
		{"namespaces", namespacesKey(sid), "02" + s + "03"},
		{"chunk", chunkKey(nsid, hash), "10" + n + h},
		{"reverse", reverseKey(nsid, hash, sid, fid, 7, 0), "11" + n + h + s + f + hexU64(7) + hexU64(0)},
		{"block", blockKey(nsid, bname), "12" + n + b},
		{"retired", retiredKey(nsid, time.Unix(0, 5), bname), "13" + n + hexU64(5) + b},
		{"deleted", deletedKey(nsid, bname), "14" + n + b},
		{"intent", intentKey(nsid, bname), "16" + n + b},
		{"gc pause", gcPauseKey(nsid), "17" + n + "0106"},
		{
			"census delta", censusDeltaKey(nsid, [32]byte{0: 0xEE, 31: 1}),
			"17" + n + "0cee" + strings.Repeat("00", 30) + "01",
		},
		{
			"census total", censusTotalKey(nsid, censusEntry{
				transform: 2,
				version:   1,
				material: entity.MaterialRef{
					Kind:        "k",
					ID:          "a\x00b",
					Fingerprint: [32]byte{31: 7},
				},
			}),
			"17" + n + "0d" + "0002" + "01" + "6b0001" + "6100ff620001" +
				strings.Repeat("00", 31) + "07",
		},
	} {
		if got := hex.EncodeToString(c.key); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

// A clone's spec that is not its extent's or reads outside any file, and a
// cursor outside the extent, are records no writer makes. Run, they would copy
// the wrong bytes or bring removed ones back, so each is refused as a record
// of the file's own that does not decode.
func TestDecodeRemovalRefusesWhatNoWriterRecords(t *testing.T) {
	for _, c := range damagedRemovals() {
		m, err := decodeRemoval(c.removal.Version, encodeRemoval(c.removal))
		if !undecodableRecord(err) {
			t.Errorf("%s: decoded as %+v, %v, want an undecodable file record", c.name, m, err)
		}
	}
}

// The largest source range and a cursor at either end of the extent are
// records a writer makes, so they decode: refusing one would strand its file.
func TestDecodeRemovalAcceptsTheEdges(t *testing.T) {
	atStart := fuzzRemovals()[3]
	atStart.Cursor = atStart.Extent.Offset
	atStart.Clone.SrcOff = entity.EndOfFile - atStart.Clone.Len
	atEnd := fuzzRemovals()[3]
	atEnd.Cursor, atEnd.Done = atEnd.Extent.End(), true

	for name, want := range map[string]entity.Removal{
		"cursor at the start, source to the largest offset": atStart,
		"cursor at the end": atEnd,
	} {
		got, err := decodeRemoval(want.Version, encodeRemoval(want))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: decoded as %+v, %v, want %+v", name, got, err, want)
		}
	}
}

// RFC 8 §2.5: while serving, a removal that does not decode wedges only its
// own file. A clone whose source offset is damaged is refused before it copies
// anything, its record is left for a repair, and another file's removal
// finishes.
func TestADamagedRemovalStopsOnlyItsFile(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	src, dst, other := f.file(0), f.file(0), f.file(0)
	f.exist(src, write(1, 0, 4*mib))
	f.exist(other, write(1, 0, 4*mib))
	f.clone(f.cloneOp(src, dst, 0, mib, mib, 5))
	f.remove(other, dealloc(5, mib, mib))

	m := f.removals(dst)[0]
	m.Clone.SrcOff = -1
	key, damaged := removalKey(f.share, dst, m.Version), encodeRemoval(m)

	if err := f.s.kv.Update(ctx, func(tx kv.Txn) error {
		return tx.Set(key, damaged)
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := f.s.Content().Resume(ctx, f.share, dst, m.Version); !undecodableRecord(err) {
		t.Errorf("Resume over the damaged clone = %v, want an undecodable file record", err)
	}

	if err := f.s.kv.View(ctx, func(r kv.Reader) error {
		got, err := r.Get(key)
		if err == nil && !bytes.Equal(got, damaged) {
			t.Errorf("the damaged record is now %x, want it left as %x", got, damaged)
		}

		return err
	}); err != nil {
		t.Fatal(err)
	}

	f.resume(other)

	if rs := f.removals(other); len(rs) != 1 || !rs[0].Done {
		t.Errorf("the other file's removals %+v, want its punch done", rs)
	}
}
