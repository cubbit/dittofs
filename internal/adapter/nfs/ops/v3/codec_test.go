package v3

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/internal/prof"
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

// knfsd's captured LOOKUP call decodes to its directory's 8-byte handle and
// the name nfs3-file, and the reply's object handle and both files' attributes
// encode to the reply's bytes past the RPC header and status (frames 45 and
// 46 of the nfs3 reference capture): LOOKUP3resok laid out as the reference
// server lays it, its directory attributes present, which this server leaves
// absent.
func TestLookupAgainstKnfsd(t *testing.T) {
	b := args(t, "knfsd-nfs3-nfs3-lookup-call")
	var a lookup3Args
	if n, err := a.DecodeWire(b, wire.VersNFS3); err != nil || n != len(b) {
		t.Fatalf("the captured call decoded %d of %d bytes: %v", n, len(b), err)
	}
	if want := []byte{1, 0, 1, 0, 0x92, 0x10, 0, 0}; !bytes.Equal(a.What.Dir.Data, want) || string(a.What.Name) != "nfs3-file" {
		t.Errorf("the captured call decoded as %x, %q; want %x, nfs3-file", a.What.Dir.Data, a.What.Name, want)
	}
	file := vfs.File{
		Type: vfs.TypeRegular, Mode: 0o644, Nlink: 1, Size: 6, Charged: 0x1000,
		Share: knfsdDir.Share, Number: 0x83,
		Access: time.Unix(0x6b0700f3, 0x0f1d27ca),
		Modify: time.Unix(0x6b0700f3, 0x0f29cd55),
		Change: time.Unix(0x6b0700f3, 0x0f29cd55),
	}
	dir := knfsdDir
	dir.Size = 0x17
	dir.Modify = time.Unix(0x6b0700f3, 0x0f1d27ca)
	dir.Change = dir.Modify
	fa, da := newFattr3(file, 0, 0), newFattr3(dir, 0, 0)
	res := lookup3Res{
		Ok:            &lookup3ResOk{Object: nfsFH3{Data: []byte{1, 0, 1, 0x81, 0x92, 0x10, 0, 0, 0x83, 0, 0, 0, 0, 0, 0, 0, 0x45, 0x22, 0xf9, 0x2a}}, ObjAttributes: &fa},
		DirAttributes: &da,
	}
	var out resources.Buf
	if err := res.EncodeWire(wire.VersNFS3, &out); err != nil {
		t.Fatal(err)
	}
	if reply := vector(t, "knfsd-nfs3-nfs3-lookup-reply")[28:]; !bytes.Equal(out.B, reply) {
		t.Errorf("the reply encodes to\n%x\nknfsd answered\n%x", out.B, reply)
	}
}

// knfsd's captured ACCESS call decodes to its handle and the five bits a
// client asks of a directory, and the reply, the directory's attributes and
// every bit granted, encodes to knfsd's bytes (frames 35 and 36): ACCESS3resok
// laid out as the reference server lays it, its attributes present, which
// this server leaves absent.
func TestAccessAgainstKnfsd(t *testing.T) {
	b := args(t, "knfsd-nfs3-nfs3-access-call")
	var a access3Args
	if n, err := a.DecodeWire(b, wire.VersNFS3); err != nil || n != len(b) {
		t.Fatalf("the captured call decoded %d of %d bytes: %v", n, len(b), err)
	}
	if want := []byte{1, 0, 1, 0, 0x92, 0x10, 0, 0}; !bytes.Equal(a.Object.Data, want) || a.Access != 0x1f {
		t.Errorf("the captured call decoded as %x, %#x; want %x, 0x1f", a.Object.Data, a.Access, want)
	}
	fa := newFattr3(knfsdDir, 0, 0)
	res := access3Res{ObjAttributes: &fa, Ok: &access3ResOk{Access: 0x1f}}
	var out resources.Buf
	if err := res.EncodeWire(wire.VersNFS3, &out); err != nil {
		t.Fatal(err)
	}
	if reply := vector(t, "knfsd-nfs3-nfs3-access-reply")[28:]; !bytes.Equal(out.B, reply) {
		t.Errorf("the reply encodes to\n%x\nknfsd answered\n%x", out.B, reply)
	}
}

// The READLINK vector written from RFC 1813 decodes to its handle, every byte
// taken.
func TestReadlinkVector(t *testing.T) {
	b := args(t, "rfc-nfs3-readlink-call")
	var a readlink3Args
	if n, err := a.DecodeWire(b, wire.VersNFS3); err != nil || n != len(b) {
		t.Fatalf("the vector decoded %d of %d bytes: %v", n, len(b), err)
	}
	if want := []byte{1, 0, 1, 0, 0x92, 0x10, 0, 1}; !bytes.Equal(a.Symlink.Data, want) {
		t.Errorf("the vector decoded as %x, want %x", a.Symlink.Data, want)
	}
}

// The SETATTR vector written from RFC 1813 decodes to each arm it sets: a
// mode, the access time to the server's, the modify time to the client's,
// and the guard; a time_how past SET_TO_CLIENT_TIME decodes to no value, so
// the call is GARBAGE_ARGS, never a default.
func TestSetattrVector(t *testing.T) {
	b := args(t, "rfc-nfs3-setattr-call")
	var a setattr3Args
	if n, err := a.DecodeWire(b, wire.VersNFS3); err != nil || n != len(b) {
		t.Fatalf("the vector decoded %d of %d bytes: %v", n, len(b), err)
	}
	want := setattr3Args{
		Object: nfsFH3{Data: []byte{1, 0, 1, 0, 0x92, 0x10, 0, 0}},
		NewAttributes: sattr3{
			Mode:  &setUint32{Value: 0o644},
			Atime: setTime{How: setToServerTime},
			Mtime: setTime{How: setToClientTime, Time: nfstime3{Seconds: 0x6b0700f3, Nseconds: 0x077f99f8}},
		},
		Guard: &nfstime3{Seconds: 0x6b0700f3, Nseconds: 0x07d798dc},
	}
	if !reflect.DeepEqual(a, want) {
		t.Errorf("the vector decoded as %+v, want %+v", a, want)
	}
	bad := bytes.Clone(b)
	at := 4 + 8 + 4 + 4 + 4 + 4 + 4 // the handle, mode's arm, uid, gid and size absent: the atime's time_how
	bad[at+3] = 3
	if _, err := new(setattr3Args).DecodeWire(bad, wire.VersNFS3); err == nil {
		t.Errorf("a time_how of 3 decoded")
	}
}

// GETATTR's arguments decode, and its reply encodes into a buffer with room,
// with no allocation (RFC 20 section 6.10).
func TestGetattrCodecAllocatesNothing(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the allocation count says nothing under the detector")
	}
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

// codec is what the generator writes for each struct codecTypes lists.
type codec interface {
	DecodeWire(b []byte, v uint32) (int, error)
	EncodeWire(v uint32, out *resources.Buf) error
}

// FuzzCodec decodes an input's bytes past its first as the struct its first
// picks among every struct the generator wrote a codec for: what decodes
// takes no more than the bytes, and re-encodes to bytes that decode, whole,
// to the same value (RFC 20 section 5.4). Seeded with every golden file for
// every struct, each also past its RPC call header where it is a call. A
// round trip alone passes where encoder and decoder share a bug: the
// runtime is held to a second decoder by wire's own FuzzCodec, and these
// structs' bytes by the golden vectors above.
func FuzzCodec(f *testing.F) {
	kinds := len(codecTypes())
	files, err := filepath.Glob("../../wire/testdata/golden/*.hex")
	if err != nil || len(files) == 0 {
		f.Fatalf("no golden file found: %v", err)
	}
	for _, name := range files {
		b := vector(f, strings.TrimSuffix(filepath.Base(name), ".hex"))
		if c, err := wire.ParseCall(b); err == nil {
			b = c.Args()
		}
		for i := range kinds {
			f.Add(append([]byte{byte(i)}, b...))
		}
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) < 1 {
			return
		}
		pick, b := int(in[0])%kinds, in[1:]
		got := codecTypes()[pick].(codec)
		n, err := got.DecodeWire(b, wire.VersNFS3)
		if err != nil {
			return
		}
		if n < 0 || n > len(b) {
			t.Fatalf("%T: took %d bytes of %d", got, n, len(b))
		}
		out := &resources.Buf{}
		if err := got.EncodeWire(wire.VersNFS3, out); err != nil {
			t.Fatalf("%T: a decoded value does not encode: %v", got, err)
		}
		again := codecTypes()[pick].(codec)
		if m, err := again.DecodeWire(out.B, wire.VersNFS3); err != nil || m != len(out.B) || !reflect.DeepEqual(again, got) {
			t.Fatalf("%T: %+v encodes to %x, which reads back as %+v (%d of %d bytes, %v)", got, got, out.B, again, m, len(out.B), err)
		}
	})
}
