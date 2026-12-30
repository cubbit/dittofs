package ioctl

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/resources"
)

// codec is what the generator writes for a struct.
type codec interface {
	DecodeWire(b []byte, v uint32) (int, error)
	EncodeWire(v uint32, out *resources.Buf) error
}

// The offsets of an IOCTL's input and output from its header, as the reference
// server and its client lay them out (MS-SMB2 2.2.31, 2.2.32).
const (
	input  = wire.HeaderLen + 56
	output = wire.HeaderLen + 48
)

// vectors is the codec's golden suite, one of each kind for every row Table
// gains: a captured IOCTL's input or output, and the struct its fields make,
// read off its bytes by hand. A clone's requests are written by hand from
// MS-FSCC, since the reference server's captures hold none.
var vectors = []struct {
	code  uint32
	reply bool
	file  string // in wire's golden directory, from the SMB2 header on
	want  codec
	at, n int // where in the input or output the struct lies; zero: all of it
}{
	{0x00140204, false, "samba-ioctl-validatenegotiate-request", &validateRequest{
		Capabilities: 0x7f, GUID: [16]byte{0x46, 0xe7, 0x97, 0x63, 0x79, 0x02, 0x92, 0x44, 0x95, 0x22, 0x6f, 0xa1, 0x36, 0x49, 0x1b, 0xf4},
		SecurityMode: 3, Dialects: []uint16{0x0300, 0x0302},
	}, 0, 0},
	{0x00140204, true, "samba-ioctl-validatenegotiate-reply", &validateResponse{
		Capabilities: 0x4f, GUID: [16]byte{'r', 'e', 'f'}, SecurityMode: 1, Dialect: 0x0302,
	}, 0, 0},
	{0x00140078, true, "samba-ioctl-resumekey-reply", &resumeKeyResponse{Persistent: 0x5b886d52, Volatile: 0x6cff04fc, Mark: [8]byte{0x78, 0, 0x14}}, 0, 0},
	{0x001440F2, false, "samba-ioctl-copychunk-request", &copyHead{Persistent: 0xf7909542, Volatile: 0xdfda2fd0, Mark: [8]byte{0x78, 0, 0x14}, ChunkCount: 1}, 0, copyHeadLen},
	{0x001440F2, false, "samba-ioctl-copychunk-request", &copyChunk{Length: 4096}, copyHeadLen, copyChunkLen},
	{0x001440F2, true, "samba-ioctl-copychunk-reply", &copyResponse{ChunksWritten: 1, TotalBytesWritten: 4096}, 0, 0},
	{0x001480F2, false, "samba-ioctl-copychunk-write-request", &copyHead{Persistent: 0x0828df7c, Volatile: 0x9f8526ce, Mark: [8]byte{0x78, 0, 0x14}, ChunkCount: 1}, 0, copyHeadLen},
	{0x001480F2, false, "samba-ioctl-copychunk-write-request", &copyChunk{Length: 4096}, copyHeadLen, copyChunkLen},
	{0x001480F2, true, "samba-ioctl-copychunk-write-reply", &copyResponse{ChunksWritten: 1, TotalBytesWritten: 4096}, 0, 0},
	{0x00098344, false, "duplicate-extents-request", &cloneRange{
		Persistent: 0x0807060504030201, Volatile: 0x1817161514131211, SourceOffset: 1 << 32, TargetOffset: 2 << 32, ByteCount: 3 << 32,
	}, 0, 0},
	{0x000983E8, false, "duplicate-extents-ex-request", &cloneRangeEx{
		StructureSize: 48, Persistent: 0x0807060504030201, Volatile: 0x1817161514131211, SourceOffset: 1 << 32, TargetOffset: 2 << 32, ByteCount: 3 << 32,
	}, 0, 0},
	{0x000980C8, false, "samba-ioctl-setzerodata-request", &zeroRange{BeyondFinalZero: 4096}, 0, 0},
	{0x000940CF, false, "samba-ioctl-allocatedranges-request", &allocatedRange{}, 0, 0},
	{0x000940CF, true, "allocated-ranges-reply", &allocatedRange{FileOffset: 1 << 32, Length: 128 << 10}, 0, 0},
	{0x0009009C, true, "object-id-reply", &objectIDVector, 0, 0},
	{0x000900C0, true, "object-id-reply", &objectIDVector, 0, 0},
	{0x00144064, true, "no-snapshots-reply", &snapshotList{ArraySize: 2}, 0, 0},
	{0x00110018, false, "pipe-wait-request", &pipeWaitRequest{Timeout: 10_000_000, TimeoutSpecified: 1, Name: "srvsvc"}, 0, 0},
	{0x0011400C, true, "pipe-peek-reply", &peekHead{State: 3, Available: 92}, 0, peekHeadLen},
}

var objectIDVector = objectIDResponse{
	ObjectID:      [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
	BirthVolumeID: [16]byte{0x41, 0x42, 0x43, 0x44, 0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f, 0x50},
	BirthObjectID: [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
}

// noInput is the control codes whose request carries nothing of its own.
var noInput = map[uint32]bool{0x00140078: true, 0x0009009C: true, 0x000900C0: true, 0x00144064: true, 0x0011400C: true}

// noOutput is the control codes whose answer carries nothing of its own.
var noOutput = map[uint32]bool{0x00098344: true, 0x000983E8: true, 0x000980C8: true, 0x00110018: true}

// A validation takes as many dialects as the NEGOTIATE it repeats: were its
// max lower, a client whose NEGOTIATE was taken would be disconnected here.
func TestTheDialectsMaximum(t *testing.T) {
	f, ok := reflect.TypeFor[validateRequest]().FieldByName("Dialects")
	want := fmt.Sprintf("max=%d", wire.MaxDialects)
	if tag := f.Tag.Get("smb2"); !ok || !slices.Contains(strings.Split(tag, ","), want) {
		t.Errorf("validateRequest.Dialects tag = %q, want %s", tag, want)
	}
}

// golden is v's bytes: a captured message past the IOCTL it came in.
func golden(t testing.TB, file string, reply bool) []byte {
	t.Helper()
	data, err := os.ReadFile("../../wire/testdata/golden/" + file + ".hex")
	if err != nil {
		t.Fatal(err)
	}
	var digits strings.Builder
	for line := range strings.Lines(string(data)) {
		line, _, _ = strings.Cut(line, "#")
		digits.WriteString(strings.Join(strings.Fields(line), ""))
	}
	b, err := hex.DecodeString(digits.String())
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	if reply {
		return b[output:]
	}
	return b[input:]
}

// fresh is a zero value of c's struct.
func fresh(c codec) codec { return reflect.New(reflect.TypeOf(c).Elem()).Interface().(codec) }

// Each vector's bytes decode, whole, to its fields, and its fields encode to
// those bytes, no more of an answer than its row's Output (RFC 20 section 5.4).
// Every control code served whose structs are generated has a vector of its input
// and one of its output.
func TestGoldenVectors(t *testing.T) {
	type kind struct {
		code  uint32
		reply bool
	}
	table, have := Table(&Handlers{}), map[kind]bool{}
	for _, v := range vectors {
		have[kind{v.code, v.reply}] = true
		b, got := golden(t, v.file, v.reply), fresh(v.want)
		if v.n != 0 {
			b = b[v.at:][:v.n]
		}
		if n, err := got.DecodeWire(b, 0x0302); err != nil || n != len(b) || !reflect.DeepEqual(got, v.want) {
			t.Errorf("%s decodes to\n%+v (%d of %d bytes, %v)\nwant\n%+v", v.file, got, n, len(b), err, v.want)
		}
		var out resources.Buf
		if err := v.want.EncodeWire(0x0302, &out); err != nil || !bytes.Equal(out.B, b) {
			t.Errorf("%s: its fields encode to\n%x (%v)\nwant\n%x", v.file, out.B, err, b)
		}
		if most := table[v.code].Output; v.reply && len(b) > most {
			t.Errorf("%s: an answer of %d bytes, past the %d its row states", v.file, len(b), most)
		}
	}
	// GET_REPARSE_POINT takes no input and answers wire's Symlink, whose bytes
	// wire's own vectors state.
	// SET_SPARSE takes one byte, read by its handler. PIPE_TRANSCEIVE takes and
	// answers a pipe's own bytes.
	noStruct := map[uint32]bool{0x000900A8: true, 0x000900C4: true, 0x0011C017: true}
	for code, row := range table {
		if row.Names == 0 {
			t.Errorf("control code %#x does not say what it names", code)
		}
		if _, ok := refused[code]; ok || noStruct[code] {
			continue
		}
		if !have[kind{code, false}] && !noInput[code] || !have[kind{code, true}] && !noOutput[code] {
			t.Errorf("control code %#x lacks a golden input or output in vectors", code)
		}
	}
}

// A payload encodes into a warm buffer, and one of fixed fields decodes, at 0
// allocations (RFC 20 section 6.10). A validation's dialects and a pipe's name
// take the one allocation that holds them.
func TestPayloadAllocations(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the allocation count says nothing under the detector")
	}
	out := resources.Buf{B: make([]byte, 0, 256)}
	for _, v := range vectors {
		if n := testing.AllocsPerRun(100, func() {
			out.B = out.B[:0]
			_ = v.want.EncodeWire(0x0302, &out)
		}); n != 0 {
			t.Errorf("%T: its encode allocates %v times, want 0", v.want, n)
		}
		want := 0.0
		switch v.want.(type) {
		case *validateRequest, *pipeWaitRequest:
			want = 1
		}
		b, into := golden(t, v.file, v.reply)[v.at:], fresh(v.want)
		if n := testing.AllocsPerRun(100, func() { _, _ = into.DecodeWire(b, 0x0302) }); n != want {
			t.Errorf("%T: its decode allocates %v times, want %v", v.want, n, want)
		}
	}
}

// FuzzCodec decodes an input's bytes past its first as the struct its first
// picks among the vectors': what decodes takes no more than the bytes, and
// re-encodes to bytes that decode, whole, to the same value (RFC 20 section
// 5.4). Seeded with every vector.
func FuzzCodec(f *testing.F) {
	for i, v := range vectors {
		f.Add(append([]byte{byte(i)}, golden(f, v.file, v.reply)[v.at:]...))
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) < 1 {
			return
		}
		pick, b := vectors[int(in[0])%len(vectors)].want, in[1:]
		got := fresh(pick)
		n, err := got.DecodeWire(b, 0x0302)
		if err != nil {
			return
		}
		if n < 0 || n > len(b) {
			t.Fatalf("%T: took %d bytes of %d", got, n, len(b))
		}
		out := &resources.Buf{}
		if err := got.EncodeWire(0x0302, out); err != nil {
			t.Fatalf("%T: a decoded value does not encode: %v", got, err)
		}
		again := fresh(pick)
		if m, err := again.DecodeWire(out.B, 0x0302); err != nil || m != len(out.B) || !reflect.DeepEqual(again, got) {
			t.Fatalf("%T: %+v encodes to %x, which reads back as %+v (%d of %d bytes, %v)", got, got, out.B, again, m, len(out.B), err)
		}
	})
}
