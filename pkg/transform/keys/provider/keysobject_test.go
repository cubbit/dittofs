package provider

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// The fixture's inputs. testdata/keys-object-v1.bin was written from them by
// testdata/keys-object-v1.py, an independent implementation working from RFC
// 5 Appendix B.1's keys key and keys MAC and the object's layout alone, which
// also printed wantKeysKey and wantKeysMAC.
var (
	fixtureNS        = entity.NamespaceID{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	fixtureExportKey = func() []byte {
		k := make([]byte, 32)
		for i := range k {
			k[i] = byte(0x20 + i)
		}
		return k
	}()
	fixtureObject = keysObject{
		ns:          fixtureNS,
		seq:         7,
		exportKeyID: []byte("export-1"),
		rows: []Row{
			{Kind: "chunk-id-key", ID: "c1", State: "current", Record: bytes.Repeat([]byte{1}, 40)},
			{Kind: "data-key", ID: "d1", State: "retired", Record: bytes.Repeat([]byte{2}, 60)},
			{Kind: "data-key", ID: "d2", State: "current", Record: bytes.Repeat([]byte{3}, 60)},
			{Kind: "export-key", ID: "export-1", State: "current", Record: bytes.Repeat([]byte{4}, 60)},
		},
	}
)

// ponytail: the keys key and MAC are pinned here, from the fixture's
// generator. Read them from RFC 5's golden vector file through
// transformtest.LoadVectors once it carries the keys MAC, so one vector
// serves every implementation.
const (
	wantKeysKey = "205ac371d668e0693673b59c87ec087061fdbe7503bdf93464a006d9a7b7a3b6" // gitleaks:allow, a test vector, not a secret
	wantKeysMAC = "1325d06713c4ce38652ada2ee9195c0c673186b41df8a6ce0637ff3b3e6014b3" // gitleaks:allow, a test vector, not a secret
)

func readKeysObjectFixture(tb testing.TB) []byte {
	tb.Helper()

	b, err := os.ReadFile("testdata/keys-object-v1.bin")
	if err != nil {
		tb.Fatal(err)
	}

	return b
}

// The keys key and MAC of the vector's inputs equal the independent
// implementation's, so a joined field laid out apart from Appendix B.1 (a
// missing length prefix, a 4-byte sequence, a hash of other bytes) fails.
func TestKeysKeyAndMACMatchTheVector(t *testing.T) {
	prof.Watch(t, prof.Options{})

	key, err := keysKey(fixtureExportKey, fixtureNS)
	if err != nil {
		t.Fatal(err)
	}

	if got := hex.EncodeToString(key); got != wantKeysKey {
		t.Errorf("keys key %s, want %s", got, wantKeysKey)
	}

	records, err := encodeRecords(fixtureObject)
	if err != nil {
		t.Fatal(err)
	}

	mac, err := keysMAC(fixtureExportKey, fixtureNS, fixtureObject.seq, fixtureObject.exportKeyID, records)
	if err != nil {
		t.Fatal(err)
	}

	if got := hex.EncodeToString(mac); got != wantKeysMAC {
		t.Errorf("keys MAC %s, want %s", got, wantKeysMAC)
	}
}

// The fixture decodes to its known fields, and those fields, given in any
// order, encode to the fixture's bytes, so a layout change that would strand
// every object already written fails.
func TestKeysObjectFixtureBothWays(t *testing.T) {
	prof.Watch(t, prof.Options{})

	fixture := readKeysObjectFixture(t)

	got, err := decodeKeysObject(fixture, fixtureNS, fixtureObject.exportKeyID, fixtureExportKey)
	if err != nil {
		t.Fatalf("decode of the fixture: %v", err)
	}

	if !reflect.DeepEqual(got, fixtureObject) {
		t.Errorf("the fixture decodes to %+v, want %+v", got, fixtureObject)
	}

	shuffled := fixtureObject
	shuffled.rows = []Row{fixtureObject.rows[3], fixtureObject.rows[2], fixtureObject.rows[0], fixtureObject.rows[1]}

	enc, err := encodeKeysObject(shuffled, fixtureExportKey)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(enc, fixture) {
		t.Errorf("the fixture's fields encode to\n%x\nwant\n%x", enc, fixture)
	}
}

// recordsAt is where the fixture's records field starts: after its version,
// namespace, sequence and export key ID.
var recordsAt = 1 + 4 + 16 + 8 + 4 + len(fixtureObject.exportKeyID)

// withRows is the fixture with its records field replaced by rows' bytes in
// the order given, and its MAC kept.
func withRows(fixture []byte, rows ...Row) []byte {
	b := binary.BigEndian.AppendUint64(bytes.Clone(fixture[:recordsAt]), uint64(len(rows)))
	for _, r := range rows {
		b = lenPrefixed(lenPrefixed(lenPrefixed(lenPrefixed(b, []byte(r.Kind)), []byte(r.ID)), []byte(r.State)), r.Record)
	}

	return append(b, fixture[len(fixture)-keysMACLen:]...)
}

// One row's bytes changed, the sequence or the export key ID changed, under
// the fixture's MAC, and two rows swapped: the MAC fails, so a MAC over less than
// the records and the fields before them, or over the records as a set,
// fails.
func TestKeysMACCoversEveryRecordInOrder(t *testing.T) {
	prof.Watch(t, prof.Options{})

	fixture := readKeysObjectFixture(t)
	r := fixtureObject.rows

	changed := r[1]
	changed.Record = append(bytes.Clone(changed.Record[:59]), 0xff)

	seq := bytes.Clone(fixture)
	seq[1+4+16+7]++

	// The export key's row is renamed with it, so the row check passes and
	// only the MAC can refuse it.
	exportKeyID := bytes.Clone(fixture)
	exportKeyID[recordsAt-1]++
	renamed := r[3]
	renamed.ID = "export-2"
	exportKeyID = withRows(exportKeyID, r[0], r[1], r[2], renamed)

	for name, b := range map[string][]byte{
		"one row's record changed":    withRows(fixture, r[0], changed, r[2], r[3]),
		"the sequence changed":        seq,
		"the export key's ID changed": exportKeyID,
	} {
		if _, err := decodeKeysObject(b, fixtureNS, fixtureObject.exportKeyID, fixtureExportKey); err == nil || !strings.Contains(err.Error(), "keys MAC does not verify") {
			t.Errorf("%s: decode error %v, want the keys MAC refused", name, err)
		}
	}

	// The decoder refuses swapped rows by their order before their MAC, so
	// the MAC over them is checked apart.
	swapped := withRows(fixture, r[0], r[2], r[1], r[3])

	mac, err := keysMAC(fixtureExportKey, fixtureNS, fixtureObject.seq, fixtureObject.exportKeyID, swapped[recordsAt:len(swapped)-keysMACLen])
	if err != nil {
		t.Fatal(err)
	}

	if hex.EncodeToString(mac) == wantKeysMAC {
		t.Errorf("two rows swapped: keys MAC %x, want one other than the fixture's", mac)
	}
}

// An object one byte over 256 KiB is refused by the encoder, naming the
// namespace and the record count, and one at the bound is not, so a bound
// left to the store fails.
func TestKeysObjectBound(t *testing.T) {
	prof.Watch(t, prof.Options{})

	o := keysObject{ns: fixtureNS, seq: 1, exportKeyID: []byte("export-1"), rows: []Row{{Kind: "export-key", ID: "export-1", State: "current"}}}

	empty, err := encodeKeysObject(o, fixtureExportKey)
	if err != nil {
		t.Fatal(err)
	}

	o.rows[0].Record = make([]byte, maxKeysObject-len(empty))
	if b, err := encodeKeysObject(o, fixtureExportKey); err != nil || len(b) != maxKeysObject {
		t.Fatalf("an object of exactly %d bytes: %d bytes, error %v, want it encoded", maxKeysObject, len(b), err)
	}

	o.rows[0].Record = make([]byte, maxKeysObject-len(empty)+1)

	_, err = encodeKeysObject(o, fixtureExportKey)
	if !errors.Is(err, errKeysObjectTooLarge) {
		t.Fatalf("an object of %d bytes: error %v, want %v", maxKeysObject+1, err, errKeysObjectTooLarge)
	}

	for _, want := range []string{fixtureNS.String(), "1 records"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal %q does not name %q", err, want)
		}
	}
}

// Two records of one kind and ID are refused by the encoder, which would
// otherwise write one set of records as two byte strings.
func TestEncodeKeysObjectRefusesARepeatedRow(t *testing.T) {
	prof.Watch(t, prof.Options{})

	o := fixtureObject
	o.rows = append([]Row{{Kind: "data-key", ID: "d1", State: "current"}}, fixtureObject.rows...)

	if _, err := encodeKeysObject(o, fixtureExportKey); !errors.Is(err, errKeysObjectInvalid) || !strings.Contains(err.Error(), `kind "data-key" and ID "d1"`) {
		t.Errorf("error %v, want the repeated data-key d1 refused", err)
	}
}

// Every refusal of the decoder, each for its own reason.
func TestDecodeKeysObjectRefuses(t *testing.T) {
	prof.Watch(t, prof.Options{})

	fixture := readKeysObjectFixture(t)
	r := fixtureObject.rows
	mutate := func(f func(b []byte) []byte) []byte { return f(bytes.Clone(fixture)) }

	// An object naming an export key ID other than the verifying key's.
	other := fixtureObject
	other.exportKeyID = []byte("export-2")
	other.rows = append(slices.Clone(r[:3]), Row{Kind: "export-key", ID: "export-2", State: "current"})
	otherID, err := encodeKeysObject(other, fixtureExportKey)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		b         []byte
		ns        entity.NamespaceID
		exportKey []byte
		want      string
	}{
		{"an unknown version", mutate(func(b []byte) []byte { b[0] = 2; return b }), fixtureNS, fixtureExportKey, "unknown version 2"},
		{"another namespace", fixture, entity.NamespaceID{15}, fixtureExportKey, "written for another namespace"},
		{"a length past the end", fixture[:len(fixture)-keysMACLen-1], fixtureNS, fixtureExportKey, "runs past the end"},
		{"a length into the MAC", fixture[:len(fixture)-1], fixtureNS, fixtureExportKey, "runs past the end"},
		{"a record count past the end", mutate(func(b []byte) []byte {
			binary.BigEndian.PutUint64(b[recordsAt:], 1<<63)
			return b
		}), fixtureNS, fixtureExportKey, "runs past the end"},
		{"trailing bytes", append(bytes.Clone(fixture[:len(fixture)-keysMACLen]), append([]byte{0}, fixture[len(fixture)-keysMACLen:]...)...), fixtureNS, fixtureExportKey, "1 trailing bytes"},
		{"shorter than a MAC", fixture[:keysMACLen], fixtureNS, fixtureExportKey, "shorter than its version and MAC"},
		{"past the bound", make([]byte, maxKeysObject+1), fixtureNS, fixtureExportKey, "more than"},
		{"a MAC that does not verify", mutate(func(b []byte) []byte { b[len(b)-1] ^= 1; return b }), fixtureNS, fixtureExportKey, "keys MAC does not verify"},
		{"another export key", fixture, fixtureNS, make([]byte, 32), "keys MAC does not verify"},
		{"another export key ID than the verifying key's", otherID, fixtureNS, fixtureExportKey, "the one it was verified under"},
		{"rows out of order", withRows(fixture, r[0], r[2], r[1], r[3]), fixtureNS, fixtureExportKey, "row 2 out of order or repeated"},
		{"a row repeated", withRows(fixture, r[0], r[1], r[1], r[3]), fixtureNS, fixtureExportKey, "row 2 out of order or repeated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeKeysObject(tc.b, tc.ns, fixtureObject.exportKeyID, tc.exportKey)
			if !errors.Is(err, errKeysObjectInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want %v naming %q", err, errKeysObjectInvalid, tc.want)
			}
		})
	}
}

// An export key that is missing or not 32 bytes is refused by both the
// decoder and the encoder, so no object is authenticated under a key anyone
// can compute.
func TestKeysObjectRefusesAnExportKeyOfTheWrongLength(t *testing.T) {
	prof.Watch(t, prof.Options{})

	fixture := readKeysObjectFixture(t)

	for _, key := range [][]byte{nil, {}, make([]byte, 31), make([]byte, 33)} {
		if _, err := decodeKeysObject(fixture, fixtureNS, fixtureObject.exportKeyID, key); err == nil || !strings.Contains(err.Error(), "want 32") {
			t.Errorf("decode under a %d-byte export key: error %v, want the key refused", len(key), err)
		}

		if _, err := encodeKeysObject(fixtureObject, key); err == nil || !strings.Contains(err.Error(), "want 32") {
			t.Errorf("encode under a %d-byte export key: error %v, want the key refused", len(key), err)
		}
	}
}

// The decoder never panics on any bytes and never reads past its buffer: the
// body's capacity ends at the MAC, so a length read past it panics here. What
// it parses verifies exactly when the bytes end with the keys MAC of the
// parsed fields, re-encodes to the same bytes up to the MAC, and those decode,
// under the MAC the encoder gave them, to the same value.
func FuzzKeysObject(f *testing.F) {
	fixture := readKeysObjectFixture(f)
	f.Add(fixture)

	empty, err := encodeKeysObject(keysObject{ns: fixtureNS, exportKeyID: []byte("export-1"), rows: []Row{{Kind: "export-key", ID: "export-1", State: "current"}}}, fixtureExportKey)
	if err != nil {
		f.Fatal(err)
	}

	f.Add(empty)

	other, err := encodeKeysObject(keysObject{ns: fixtureNS, exportKeyID: []byte("export-2"), rows: []Row{{Kind: "export-key", ID: "export-2", State: "current"}}}, fixtureExportKey)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(other)
	f.Add(fixture[:len(fixture)-keysMACLen-1])
	f.Add(fixture[:len(fixture)-1])

	past := bytes.Clone(fixture)
	binary.BigEndian.PutUint32(past[1:], 1<<31)
	f.Add(past)

	f.Fuzz(func(t *testing.T, b []byte) {
		o, records, err := parseKeysObject(b, fixtureNS)
		if err != nil {
			if _, derr := decodeKeysObject(b, fixtureNS, fixtureObject.exportKeyID, fixtureExportKey); derr == nil {
				t.Fatalf("decoded bytes that do not parse: %v", err)
			}

			return
		}

		mac, err := keysMAC(fixtureExportKey, fixtureNS, o.seq, o.exportKeyID, records)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := decodeKeysObject(b, fixtureNS, o.exportKeyID, fixtureExportKey); (err == nil) != bytes.Equal(b[len(b)-keysMACLen:], mac) {
			t.Fatalf("decode error %v, with the bytes' MAC equal to the keys MAC %v", err, bytes.Equal(b[len(b)-keysMACLen:], mac))
		}

		enc, err := encodeKeysObject(o, fixtureExportKey)
		if err != nil {
			t.Fatalf("a parsed object does not encode: %v", err)
		}

		if !bytes.Equal(enc[:len(enc)-keysMACLen], b[:len(b)-keysMACLen]) {
			t.Fatalf("re-encoded as\n%x\nfrom\n%x", enc, b)
		}

		// Under the fixture's ID, a decode verifies only bytes naming it.
		macOK := bytes.Equal(b[len(b)-keysMACLen:], mac)
		if _, err := decodeKeysObject(b, fixtureNS, fixtureObject.exportKeyID, fixtureExportKey); (err == nil) != (macOK && bytes.Equal(o.exportKeyID, fixtureObject.exportKeyID)) {
			t.Fatalf("decode under ID %q of an object naming %q, MAC verifying %v: error %v", fixtureObject.exportKeyID, o.exportKeyID, macOK, err)
		}

		again, err := decodeKeysObject(enc, fixtureNS, o.exportKeyID, fixtureExportKey)
		if err != nil {
			t.Fatalf("the re-encoded object does not decode: %v", err)
		}

		if !reflect.DeepEqual(again, o) {
			t.Fatalf("the re-encoded object decodes to %+v, want %+v", again, o)
		}
	})
}

// The encoder refuses an export key ID that names no current or retiring
// export-key row of the object, which a recovery import holding only the
// object could never authenticate, and the decoder refuses such bytes too.
// A stale ID written as valid-looking bytes fails here.
func TestKeysObjectNamesItsExportKeyRow(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, tc := range []struct {
		name string
		id   string
		ok   bool
	}{
		{"the current export key", "export-1", true},
		{"an ID naming no row", "names-no-row", false},
		{"a retired export key", "export-0", false},
		{"a retiring export key", "export-r", true},
		{"a data key's ID", "d1", false},
		{"an empty ID, though a row has it", "", false},
	} {
		o := keysObject{ns: fixtureNS, seq: 1, exportKeyID: []byte(tc.id), rows: []Row{
			{Kind: "export-key", ID: "", State: "current"},
			{Kind: "export-key", ID: "export-0", State: "retired"},
			{Kind: "export-key", ID: "export-1", State: "current"},
			{Kind: "export-key", ID: "export-r", State: "retiring"},
			{Kind: "data-key", ID: "d1", State: "current"},
		}}
		_, err := encodeKeysObject(o, fixtureExportKey)
		if tc.ok != (err == nil) {
			t.Errorf("encode naming %s: error %v, want ok %v", tc.name, err, tc.ok)
		}
	}

	// Bytes naming no row, as another writer could put them, decode refused,
	// the long ID they name cut in the error, which a log carries.
	long := bytes.Repeat([]byte{0xab}, 4096)
	o := keysObject{ns: fixtureNS, seq: 1, exportKeyID: long, rows: []Row{{Kind: "data-key", ID: "d1", State: "current"}}}
	records, err := encodeRecords(o)
	if err != nil {
		t.Fatal(err)
	}
	mac, err := keysMAC(fixtureExportKey, o.ns, o.seq, o.exportKeyID, records)
	if err != nil {
		t.Fatal(err)
	}
	b := lenPrefixed([]byte{keysObjectVersion}, o.ns[:])
	b = binary.BigEndian.AppendUint64(b, o.seq)
	b = append(append(lenPrefixed(b, o.exportKeyID), records...), mac...)
	if _, err := decodeKeysObject(b, fixtureNS, fixtureObject.exportKeyID, fixtureExportKey); err == nil || !strings.Contains(err.Error(), "names no current or retiring export-key row") {
		t.Errorf("decode of an object naming no export-key row: error %v, want it refused", err)
	} else if n := len(err.Error()); n > 1024 {
		t.Errorf("decode of an object naming a %d-byte export key ID: an error of %d bytes, want the ID cut", len(long), n)
	}
}

// The decoded export key ID is the caller's own: changing the input bytes
// after the decode leaves it as decoded. An ID sliced from the input fails
// here.
func TestKeysObjectDecodeOwnsTheExportKeyID(t *testing.T) {
	prof.Watch(t, prof.Options{})

	b := readKeysObjectFixture(t)
	o, err := decodeKeysObject(b, fixtureNS, fixtureObject.exportKeyID, fixtureExportKey)
	if err != nil {
		t.Fatal(err)
	}
	clear(b)
	if string(o.exportKeyID) != "export-1" {
		t.Errorf("export key ID after the input was cleared = %q, want %q", o.exportKeyID, "export-1")
	}
}

// A parse error names the object's own byte offset, the version byte
// counted: a 33-byte input, its version and a MAC, misses the namespace's
// length at byte 1. An offset into the body alone fails here.
func TestKeysObjectErrorOffsetIsTheObjects(t *testing.T) {
	prof.Watch(t, prof.Options{})

	b := append([]byte{keysObjectVersion}, make([]byte, keysMACLen)...)
	if _, _, err := parseKeysObject(b, fixtureNS); err == nil || !strings.Contains(err.Error(), "at byte 1 ") {
		t.Errorf("parse of a version and a MAC alone: error %v, want one naming byte 1", err)
	}
}
