package v3

import (
	"bytes"
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// vector reads one of the wire package's golden records, hex with # comments.
func vector(t testing.TB, name string) []byte {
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

// args is a golden call's arguments, past its RPC header.
func args(t *testing.T, name string) []byte {
	t.Helper()
	c, err := wire.ParseCall(vector(t, name))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return c.Args()
}

// knfsdDir is the File behind knfsd's captured GETATTR reply (frame 28 of
// the nfs3 reference capture): a directory, mode 1777, no subdirectory, uid
// and gid 0, size 6, an fsid of 0x1092, fileid 128, and its three times.
var knfsdDir = vfs.File{
	Type: vfs.TypeDirectory, Mode: 0o1777, Size: 6,
	Share:  vfs.ShareID{14: 0x10, 15: 0x92},
	Number: 0x80,
	Access: time.Unix(0x6b0700f3, 0x077f99f8),
	Modify: time.Unix(0x6b0700f3, 0x077f99f8),
	Change: time.Unix(0x6b0700f3, 0x07d798dc),
}

// knfsd's captured GETATTR call decodes to its 8-byte handle, every byte
// taken, and the File behind its reply encodes to the reply's bytes past the
// RPC header and status: fattr3 laid out as the reference server lays it.
func TestGetattrAgainstKnfsd(t *testing.T) {
	b := args(t, "knfsd-nfs3-nfs3-getattr-call")
	var a getattr3Args
	if n, err := a.DecodeWire(b, wire.VersNFS3); err != nil || n != len(b) {
		t.Fatalf("the captured call decoded %d of %d bytes: %v", n, len(b), err)
	}
	if want := []byte{1, 0, 1, 0, 0x92, 0x10, 0, 0}; !bytes.Equal(a.Object.Data, want) {
		t.Errorf("the captured handle decoded as %x, want %x", a.Object.Data, want)
	}
	reply := vector(t, "knfsd-nfs3-nfs3-getattr-reply")[28:] // xid, REPLY, accepted, AUTH_NONE verifier, SUCCESS, NFS3_OK
	var out resources.Buf
	res := getattr3Res{Ok: &getattr3ResOk{ObjAttributes: newFattr3(knfsdDir, 0, 0)}}
	if err := res.EncodeWire(wire.VersNFS3, &out); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.B, reply) {
		t.Errorf("the File encodes to\n%x\nknfsd answered\n%x", out.B, reply)
	}
}

// GETATTR's arguments decode, and its reply encodes into a buffer with room,
// with no allocation (RFC 20 section 6.10).
func TestGetattrCodecAllocatesNothing(t *testing.T) {
	b := args(t, "knfsd-nfs3-nfs3-getattr-call")
	var a getattr3Args
	if n := testing.AllocsPerRun(100, func() { _, _ = a.DecodeWire(b, wire.VersNFS3) }); n != 0 {
		t.Errorf("GETATTR's decode allocates %v times, want 0", n)
	}
	res := getattr3Res{Ok: &getattr3ResOk{ObjAttributes: newFattr3(knfsdDir, 0, 0)}}
	out := resources.Buf{B: make([]byte, 0, 256)}
	if n := testing.AllocsPerRun(100, func() {
		out.B = out.B[:0]
		_ = res.EncodeWire(wire.VersNFS3, &out)
	}); n != 0 {
		t.Errorf("GETATTR's encode allocates %v times, want 0", n)
	}
}
