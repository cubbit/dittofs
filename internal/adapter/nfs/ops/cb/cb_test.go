package cb

import (
	"bytes"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

// golden is the bytes of wire's golden file name, its comments and spacing
// dropped.
func golden(t testing.TB, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("../../wire/testdata/golden/" + name + ".hex")
	if err != nil {
		t.Fatal(err)
	}
	var digits strings.Builder
	for line := range strings.SplitSeq(string(data), "\n") {
		line, _, _ = strings.Cut(line, "#")
		digits.WriteString(strings.Join(strings.Fields(line), ""))
	}
	b, err := hex.DecodeString(digits.String())
	if err != nil {
		t.Fatalf("golden %s: %v", name, err)
	}
	return b
}

// unhex is the bytes of the hex digits s.
func unhex(s string) []byte {
	b, _ := hex.DecodeString(s)
	return b
}

// The callback program number the Linux client names in CREATE_SESSION, and
// knfsd's sessions in its two captures.
const (
	linuxCallback = 0x40000000
	session41     = "e1ff066b46e707010500000000000000"
	session42     = "e1ff066b48e707010600000000000000"
	sessionRFC    = "0102030405060708090a0b0c0d0e0f10"
)

// goldenCB is each CB_COMPOUND golden pair, its call's arguments and its
// reply's results as the generated structs hold them, read off the bytes by
// hand.
var goldenCB = []struct {
	name string
	args CompoundArgs
	res  CompoundRes
}{
	{
		// knfsd's CB_RECALL of a read delegation, from the nfs41 capture.
		"knfsd-nfs4-nfs41-cb-cbsequence-cbrecall",
		CompoundArgs{Minor: 1, Ops: []Argop{
			{Op: OpSequence, Sequence: SequenceArgs{
				SessionID: [16]byte(unhex(session41)), SequenceID: 1, HighestSlot: 15,
			}},
			{Op: OpRecall, Recall: RecallArgs{
				Stateid: Stateid{Seqid: 1, Other: [12]byte(unhex("e1ff066b46e7070102000000"))},
				FH:      unhex("0100018192100000840000000000000037de2360"),
			}},
		}},
		CompoundRes{Res: []Resop{
			{Op: OpSequence, Sequence: SequenceRes{Ok: SequenceResOk{
				SessionID: [16]byte(unhex(session41)), SequenceID: 1, HighestSlot: 15, TargetHighest: 15,
			}}},
			{Op: OpRecall},
		}},
	},
	{
		// knfsd's CB_RECALL_ANY of read and write delegations, keeping none,
		// from the nfs42 capture.
		"knfsd-nfs4-nfs42-cb-cbsequence-cbrecallany",
		CompoundArgs{Minor: 2, Ops: []Argop{
			{Op: OpSequence, Sequence: SequenceArgs{
				SessionID: [16]byte(unhex(session42)), SequenceID: 1, HighestSlot: 15,
			}},
			{Op: OpRecallAny, RecallAny: RecallAnyArgs{TypeMask: [1]uint32{3}}},
		}},
		CompoundRes{Res: []Resop{
			{Op: OpSequence, Sequence: SequenceRes{Ok: SequenceResOk{
				SessionID: [16]byte(unhex(session42)), SequenceID: 1, HighestSlot: 15, TargetHighest: 15,
			}}},
			{Op: OpRecallAny},
		}},
	},
	{
		// RFC 8881 section 20.6's CB_RECALL_ANY, keeping 2048, by hand.
		"rfc-cb-recall-any",
		CompoundArgs{Minor: 1, Ops: []Argop{
			{Op: OpSequence, Sequence: SequenceArgs{SessionID: [16]byte(unhex(sessionRFC)), SequenceID: 1}},
			{Op: OpRecallAny, RecallAny: RecallAnyArgs{Keep: 2048, TypeMask: [1]uint32{3}}},
		}},
		CompoundRes{Res: []Resop{
			{Op: OpSequence, Sequence: SequenceRes{Ok: SequenceResOk{SessionID: [16]byte(unhex(sessionRFC)), SequenceID: 1}}},
			{Op: OpRecallAny},
		}},
	},
}

// Each golden CB_COMPOUND call names the callback program's version and
// CB_COMPOUND, the generated structs holding its arguments as read off the
// bytes by hand encode to those bytes, and the bytes decode, every one taken,
// to a value that encodes back to them; its reply is an accepted success whose
// results do the same. A field out of its place in a struct, or an arm under
// the wrong operation, fails here.
func TestGoldenCompounds(t *testing.T) {
	for _, tc := range goldenCB {
		t.Run(tc.name, func(t *testing.T) {
			c, err := wire.ParseCall(golden(t, tc.name+"-call"))
			if err != nil {
				t.Fatal(err)
			}
			if c.Program() != linuxCallback || c.Version() != Vers || c.Procedure() != ProcCompound {
				t.Fatalf("call to program %#x version %d procedure %d, want %#x %d %d",
					c.Program(), c.Version(), c.Procedure(), linuxCallback, Vers, ProcCompound)
			}
			var a CompoundArgs
			roundTrip(t, "CB_COMPOUND4args", c.Args(), &a, &tc.args)

			rep, err := wire.ParseReply(golden(t, tc.name+"-reply"))
			if err != nil {
				t.Fatal(err)
			}
			if rep.Denied || rep.Stat != wire.AcceptSuccess || rep.XID != c.XID() {
				t.Fatalf("reply %+v, want an accepted success to XID %#x", rep, c.XID())
			}
			var r CompoundRes
			roundTrip(t, "CB_COMPOUND4res", rep.Body, &r, &tc.res)
		})
	}
}

// roundTrip wants want, the value read off b by hand, to encode to b, and b
// to decode into got, every byte taken, and encode back to b.
func roundTrip(t *testing.T, what string, b []byte, got, want codec) {
	t.Helper()
	out := &resources.Buf{}
	if err := want.EncodeWire(1, out); err != nil || !bytes.Equal(out.B, b) {
		t.Errorf("%s: %+v encodes to %x (%v), want %x", what, want, out.B, err, b)
	}
	n, err := got.DecodeWire(b, 1)
	if err != nil || n != len(b) {
		t.Fatalf("%s: decoded %d of %d bytes, %v", what, n, len(b), err)
	}
	out = &resources.Buf{}
	if err := got.EncodeWire(1, out); err != nil || !bytes.Equal(out.B, b) {
		t.Errorf("%s: %x decodes as %+v, which encodes to %x (%v)", what, b, got, out.B, err)
	}
}
