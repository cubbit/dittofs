package v3

import (
	"bytes"
	"encoding/hex"
	"net/netip"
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

// knfsd's captured CREATE call decodes to its directory's handle, the name
// nfs3-file and an UNCHECKED createhow3 setting mode 0644 and size 0, and
// the reply's handle, the new file's attributes and the directory's wcc_data
// encode to the reply's bytes past the RPC header and status (frames 39 and
// 40 of the nfs3 reference capture): CREATE3resok laid out as the reference
// server lays it, the directory's before present, which this server drops.
func TestCreateAgainstKnfsd(t *testing.T) {
	b := args(t, "knfsd-nfs3-nfs3-create-call")
	var a create3Args
	if n, err := a.DecodeWire(b, wire.VersNFS3); err != nil || n != len(b) {
		t.Fatalf("the captured call decoded %d of %d bytes: %v", n, len(b), err)
	}
	want := create3Args{
		Where: diropargs3{Dir: nfsFH3{Data: []byte{1, 0, 1, 0, 0x92, 0x10, 0, 0}}, Name: []byte("nfs3-file")},
		How:   createhow3{Mode: createUnchecked, Unchecked: sattr3{Mode: &setUint32{Value: 0o644}, Size: &setUint64{Value: 0}}},
	}
	if !reflect.DeepEqual(a, want) {
		t.Errorf("the captured call decoded as %+v, want %+v", a, want)
	}
	file := vfs.File{
		Type: vfs.TypeRegular, Mode: 0o644, Nlink: 1, Share: knfsdDir.Share, Number: 0x83,
		Access: time.Unix(0x6b0700f3, 0x0f1d27ca),
		Modify: time.Unix(0x6b0700f3, 0x0f1d27ca),
		Change: time.Unix(0x6b0700f3, 0x0f1d27ca),
	}
	dir := knfsdDir
	dir.Size = 0x17
	dir.Modify = time.Unix(0x6b0700f3, 0x0f1d27ca)
	dir.Change = dir.Modify
	fa, da := newFattr3(file, 0, 0), newFattr3(dir, 0, 0)
	res := diropres3{
		Ok: &diropres3Ok{Obj: &nfsFH3{Data: []byte{1, 0, 1, 0x81, 0x92, 0x10, 0, 0, 0x83, 0, 0, 0, 0, 0, 0, 0, 0x45, 0x22, 0xf9, 0x2a}}, ObjAttributes: &fa},
		DirWcc: wccData{
			Before: &wccAttr{Size: 6, Mtime: time3(knfsdDir.Modify), Ctime: time3(knfsdDir.Change)},
			After:  &da,
		},
	}
	var out resources.Buf
	if err := res.EncodeWire(wire.VersNFS3, &out); err != nil {
		t.Fatal(err)
	}
	if reply := vector(t, "knfsd-nfs3-nfs3-create-reply")[28:]; !bytes.Equal(out.B, reply) {
		t.Errorf("the reply encodes to\n%x\nknfsd answered\n%x", out.B, reply)
	}
}

// The create vectors written from RFC 1813 decode to what they were written
// with, every byte taken: an EXCLUSIVE CREATE's verifier, a MKDIR's mode, a
// SYMLINK's target and a MKNOD's character device numbers; a createmode3
// past EXCLUSIVE decodes to no value, so the call is GARBAGE_ARGS.
func TestCreateVectors(t *testing.T) {
	dir := nfsFH3{Data: []byte{1, 0, 1, 0, 0x92, 0x10, 0, 0}}
	for _, c := range []struct {
		name      string
		got, want codec
	}{
		{"rfc-nfs3-create-call", &create3Args{}, &create3Args{
			Where: diropargs3{Dir: dir, Name: []byte("nfs3-excl")},
			How:   createhow3{Mode: createExclusive, Verf: [8]byte{1, 2, 3, 4, 5, 6, 7, 8}},
		}},
		{"rfc-nfs3-mkdir-call", &mkdir3Args{}, &mkdir3Args{
			Where: diropargs3{Dir: dir, Name: []byte("nfs3-dir")}, Attributes: sattr3{Mode: &setUint32{Value: 0o755}},
		}},
		{"rfc-nfs3-symlink-call", &symlink3Args{}, &symlink3Args{
			Where: diropargs3{Dir: dir, Name: []byte("nfs3-link")}, Symlink: symlinkdata3{SymlinkData: []byte("nfs3-file")},
		}},
		{"rfc-nfs3-mknod-call", &mknod3Args{}, &mknod3Args{
			Where: diropargs3{Dir: dir, Name: []byte("nfs3-chr")},
			What:  mknoddata3{Type: nf3Chr, Chr: devicedata3{DevAttributes: sattr3{Mode: &setUint32{Value: 0o600}}, Spec: specdata3{Specdata1: 7, Specdata2: 9}}},
		}},
	} {
		b := args(t, c.name)
		if n, err := c.got.DecodeWire(b, wire.VersNFS3); err != nil || n != len(b) {
			t.Errorf("%s decoded %d of %d bytes: %v", c.name, n, len(b), err)
			continue
		}
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s decoded as %+v, want %+v", c.name, c.got, c.want)
		}
	}
	bad := bytes.Clone(args(t, "rfc-nfs3-create-call"))
	bad[len(bad)-8-1] = 3 // the createmode3, ahead of the verifier
	if _, err := new(create3Args).DecodeWire(bad, wire.VersNFS3); err == nil {
		t.Errorf("a createmode3 of 3 decoded")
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

// knfsdFile is the File behind knfsd's captured READ and WRITE replies
// (frames 52 and 42 of the nfs3 reference capture): a regular file, mode
// 644, one link, uid and gid 0, 6 bytes in a 4 KiB block, fsid 0x1092,
// fileid 0x83, and its three times.
func knfsdFile(atime time.Time) vfs.File {
	return vfs.File{
		Type: vfs.TypeRegular, Mode: 0o644, Nlink: 1, Size: 6, Charged: 0x1000,
		Share:  vfs.ShareID{14: 0x10, 15: 0x92},
		Number: 0x83,
		Access: atime,
		Modify: time.Unix(0x6b0700f3, 0x0f29cd55),
		Change: time.Unix(0x6b0700f3, 0x0f29cd55),
	}
}

// knfsd's captured READ call decodes to its handle, offset 0 and count 4096,
// every byte taken; its reply's bytes past the RPC header and status are
// READ3resok with its post_op_attr, 6 bytes, eof and "hello\n" lent as a
// segment and padded, as the reference server lays them out.
func TestReadAgainstKnfsd(t *testing.T) {
	b := args(t, "knfsd-nfs3-nfs3-read-call")
	var a read3Args
	if n, err := a.DecodeWire(b, wire.VersNFS3); err != nil || n != len(b) {
		t.Fatalf("the captured call decoded %d of %d bytes: %v", n, len(b), err)
	}
	if a.Offset != 0 || a.Count != 4096 || len(a.File.Data) != 20 {
		t.Errorf("the captured call decoded as offset %d, count %d, a %d-byte handle; want 0, 4096, 20", a.Offset, a.Count, len(a.File.Data))
	}
	attrs := newFattr3(knfsdFile(time.Unix(0x6b0700f3, 0x33f30435)), 0, 0)
	res := read3Res{FileAttributes: &attrs, Ok: &read3ResOk{Count: 6, EOF: true, Data: &resources.Buf{B: []byte("hello\n")}}}
	var out resources.Buf
	if err := res.EncodeWire(wire.VersNFS3, &out); err != nil {
		t.Fatal(err)
	}
	reply := vector(t, "knfsd-nfs3-nfs3-read-reply")[28:] // xid, REPLY, accepted, AUTH_NONE verifier, SUCCESS, NFS3_OK
	if got := bytes.Join(out.AppendBuffers(nil), nil); !bytes.Equal(got, reply) {
		t.Errorf("the READ reply encodes to\n%x\nknfsd answered\n%x", got, reply)
	}
}

// knfsd's captured WRITE call decodes to offset 0, count 6, FILE_SYNC and
// its 6 bytes; its reply's bytes are WRITE3resok with no before, the file
// after, count 6, FILE_SYNC and the verifier.
func TestWriteAgainstKnfsd(t *testing.T) {
	b := args(t, "knfsd-nfs3-nfs3-write-call")
	var a write3Args
	if n, err := a.DecodeWire(b, wire.VersNFS3); err != nil || n != len(b) {
		t.Fatalf("the captured call decoded %d of %d bytes: %v", n, len(b), err)
	}
	if a.Offset != 0 || a.Count != 6 || a.Stable.How != fileSync || string(a.Data) != "hello\n" {
		t.Errorf("the captured call decoded as offset %d, count %d, stable %d, data %q; want 0, 6, FILE_SYNC, hello", a.Offset, a.Count, a.Stable.How, a.Data)
	}
	after := newFattr3(knfsdFile(time.Unix(0x6b0700f3, 0x0f1d27ca)), 0, 0)
	res := write3Res{FileWcc: wccData{After: &after}, Ok: &write3ResOk{Count: 6, Committed: stableHow{How: fileSync}, Verf: [8]byte{0x49, 0xac, 0x1d, 0x43, 0xe7, 0x17, 0x01, 0x9c}}}
	var out resources.Buf
	if err := res.EncodeWire(wire.VersNFS3, &out); err != nil {
		t.Fatal(err)
	}
	if reply := vector(t, "knfsd-nfs3-nfs3-write-reply")[28:]; !bytes.Equal(out.B, reply) {
		t.Errorf("the WRITE reply encodes to\n%x\nknfsd answered\n%x", out.B, reply)
	}
	bad := bytes.Clone(b)
	at := 4 + 20 + 8 + 4 // the handle, offset and count: stable_how
	bad[at+3] = 3
	if _, err := new(write3Args).DecodeWire(bad, wire.VersNFS3); err == nil {
		t.Errorf("a stable_how of 3 decoded")
	}
}

// The COMMIT vector written from RFC 1813 decodes to its handle, offset and
// count, and a reply encodes as wcc_data and the verifier.
func TestCommitVector(t *testing.T) {
	b := args(t, "rfc-nfs3-commit-call")
	var a commit3Args
	if n, err := a.DecodeWire(b, wire.VersNFS3); err != nil || n != len(b) {
		t.Fatalf("the vector decoded %d of %d bytes: %v", n, len(b), err)
	}
	want := commit3Args{File: nfsFH3{Data: []byte{1, 0, 1, 0, 0x92, 0x10, 0, 0}}, Offset: 8192, Count: 4096}
	if !reflect.DeepEqual(a, want) {
		t.Errorf("the vector decoded as %+v, want %+v", a, want)
	}
	var out resources.Buf
	res := commit3Res{Ok: &commit3ResOk{Verf: [8]byte{1, 2, 3, 4, 5, 6, 7, 8}}}
	if err := res.EncodeWire(wire.VersNFS3, &out); err != nil {
		t.Fatal(err)
	}
	if want := []byte{0, 0, 0, 0, 0, 0, 0, 0, 1, 2, 3, 4, 5, 6, 7, 8}; !bytes.Equal(out.B, want) {
		t.Errorf("a COMMIT reply encodes to %x, want %x", out.B, want)
	}
}

// READ's and WRITE's arguments decode, and their replies encode into a
// pooled reply with room, READ's data lent as its segment, with no
// allocation (RFC 20 section 6.10).
func TestReadWriteCodecAllocatesNothing(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the allocation count says nothing under the detector")
	}
	for _, c := range []struct {
		name string
		call string
		args interface {
			DecodeWire([]byte, uint32) (int, error)
		}
	}{
		{"READ", "knfsd-nfs3-nfs3-read-call", new(read3Args)},
		{"WRITE", "knfsd-nfs3-nfs3-write-call", new(write3Args)},
	} {
		b := args(t, c.call)
		if n := testing.AllocsPerRun(100, func() { _, _ = c.args.DecodeWire(b, wire.VersNFS3) }); n != 0 {
			t.Errorf("%s's decode allocates %v times, want 0", c.name, n)
		}
	}
	attrs := newFattr3(knfsdFile(time.Unix(0x6b0700f3, 0)), 0, 0)
	seg := &resources.Buf{B: []byte("hello\n")}
	pool := resources.NewBufPool(resources.NewWaitBudget("allocs", 1<<30))
	for _, c := range []struct {
		name string
		res  interface {
			EncodeWire(uint32, *resources.Buf) error
		}
	}{
		{"READ", &read3Res{FileAttributes: &attrs, Ok: &read3ResOk{Count: 6, EOF: true, Data: seg}}},
		{"WRITE", &write3Res{FileWcc: wccData{After: &attrs}, Ok: &write3ResOk{Count: 6, Committed: stableHow{How: fileSync}}}},
	} {
		round := func() {
			out, _ := pool.TryGet(netip.Addr{}, 256)
			_ = c.res.EncodeWire(wire.VersNFS3, out)
			out.Release()
		}
		for range 3 {
			round() // warm the pool and the reply's lists of parts
		}
		if n := testing.AllocsPerRun(100, round); n != 0 {
			t.Errorf("%s's encode allocates %v times, want 0", c.name, n)
		}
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
		// A lent segment (READ's data) is read through the reply's parts,
		// and given back, so the value compares as it decoded.
		enc := bytes.Join(out.AppendBuffers(nil), nil)
		out.Release()
		again := codecTypes()[pick].(codec)
		if m, err := again.DecodeWire(enc, wire.VersNFS3); err != nil || m != len(enc) || !reflect.DeepEqual(again, got) {
			t.Fatalf("%T: %+v encodes to %x, which reads back as %+v (%d of %d bytes, %v)", got, got, enc, again, m, len(enc), err)
		}
	})
}

// knfsd's captured REMOVE call decodes to its directory's handle and the
// name nfs3-file, and the directory's wcc_data encodes to the reply's bytes
// past the RPC header and status (frames 59 and 60 of the nfs3 reference
// capture): REMOVE3resok laid out as the reference server lays it, the
// directory's before present, which this server drops.
func TestRemoveAgainstKnfsd(t *testing.T) {
	b := args(t, "knfsd-nfs3-nfs3-remove-call")
	var a remove3Args
	if n, err := a.DecodeWire(b, wire.VersNFS3); err != nil || n != len(b) {
		t.Fatalf("the captured call decoded %d of %d bytes: %v", n, len(b), err)
	}
	want := remove3Args{Object: diropargs3{Dir: nfsFH3{Data: []byte{1, 0, 1, 0, 0x92, 0x10, 0, 0}}, Name: []byte("nfs3-file")}}
	if !reflect.DeepEqual(a, want) {
		t.Errorf("the captured call decoded as %+v, want %+v", a, want)
	}
	before := time.Unix(0x6b0700f3, 0x0f1d27ca)
	dir := knfsdDir
	dir.Access = time.Unix(0x6b0700f3, 0x34300d17)
	dir.Modify = time.Unix(0x6b0700f3, 0x348b9a6a)
	dir.Change = dir.Modify
	da := newFattr3(dir, 0, 0)
	res := remove3Res{DirWcc: wccData{Before: &wccAttr{Size: 0x17, Mtime: time3(before), Ctime: time3(before)}, After: &da}}
	var out resources.Buf
	if err := res.EncodeWire(wire.VersNFS3, &out); err != nil {
		t.Fatal(err)
	}
	if reply := vector(t, "knfsd-nfs3-nfs3-remove-reply")[28:]; !bytes.Equal(out.B, reply) {
		t.Errorf("the reply encodes to\n%x\nknfsd answered\n%x", out.B, reply)
	}
}

// The RMDIR, RENAME and LINK vectors written from RFC 1813 decode to what
// they were written with, every byte taken: RENAME's two names in order, and
// LINK's file ahead of its directory.
func TestRemoveVectors(t *testing.T) {
	dir := nfsFH3{Data: []byte{1, 0, 1, 0, 0x92, 0x10, 0, 0}}
	for _, c := range []struct {
		name      string
		got, want codec
	}{
		{"rfc-nfs3-rmdir-call", &remove3Args{}, &remove3Args{Object: diropargs3{Dir: dir, Name: []byte("nfs3-dir")}}},
		{"rfc-nfs3-rename-call", &rename3Args{}, &rename3Args{
			From: diropargs3{Dir: dir, Name: []byte("nfs3-file")}, To: diropargs3{Dir: dir, Name: []byte("nfs3-moved")},
		}},
		{"rfc-nfs3-link-call", &link3Args{}, &link3Args{
			File: nfsFH3{Data: []byte{1, 0, 1, 0, 0x92, 0x10, 0, 1}}, Link: diropargs3{Dir: dir, Name: []byte("nfs3-hard")},
		}},
	} {
		b := args(t, c.name)
		if n, err := c.got.DecodeWire(b, wire.VersNFS3); err != nil || n != len(b) {
			t.Errorf("%s decoded %d of %d bytes: %v", c.name, n, len(b), err)
			continue
		}
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s decoded as %+v, want %+v", c.name, c.got, c.want)
		}
	}
}

// knfsd's captured READDIRPLUS call decodes to its directory's handle, a
// listing from the start under a zero verifier, and dircount and maxcount of
// 64 KiB; the reply, built field by field from the capture, encodes to its
// bytes past the RPC header and status (frames 55 and 56 of the nfs3
// reference capture): dirlistplus3's linked list, an entry with its
// attributes and handle, one with neither, and one with both, then eof.
func TestReaddirplusAgainstKnfsd(t *testing.T) {
	b := args(t, "knfsd-nfs3-nfs3-readdirplus-call")
	var a readdirplus3Args
	if n, err := a.DecodeWire(b, wire.VersNFS3); err != nil || n != len(b) {
		t.Fatalf("the captured call decoded %d of %d bytes: %v", n, len(b), err)
	}
	want := readdirplus3Args{Dir: nfsFH3{Data: []byte{1, 0, 1, 0, 0x92, 0x10, 0, 0}}, Dircount: 1 << 16, Maxcount: 1 << 16}
	if !reflect.DeepEqual(a, want) {
		t.Errorf("the captured call decoded as %+v, want %+v", a, want)
	}
	dir := fattr3{Type: 2, Mode: 0o1777, Nlink: 2, Size: 0x17, FSID: 0x1092, FileID: 0x80,
		Atime: nfstime3{0x6b0700f3, 0x34300d17}, Mtime: nfstime3{0x6b0700f3, 0x0f1d27ca}, Ctime: nfstime3{0x6b0700f3, 0x0f1d27ca}}
	file := fattr3{Type: 1, Mode: 0o644, Nlink: 1, Size: 6, Used: 0x1000, FSID: 0x1092, FileID: 0x83,
		Atime: nfstime3{0x6b0700f3, 0x33f30435}, Mtime: nfstime3{0x6b0700f3, 0x0f29cd55}, Ctime: nfstime3{0x6b0700f3, 0x0f29cd55}}
	res := readdirplus3Res{DirAttributes: &dir, Ok: &readdirplus3ResOk{EOF: true, Entries: []entryplus3{
		{FileID: 0x80, Name: []byte("."), Cookie: 0x0a, NameAttributes: &dir, NameHandle: &nfsFH3{Data: []byte{1, 0, 1, 0, 0x92, 0x10, 0, 0}}},
		{FileID: 0x80, Name: []byte(".."), Cookie: 0x0c},
		{FileID: 0x83, Name: []byte("nfs3-file"), Cookie: 0x200, NameAttributes: &file,
			NameHandle: &nfsFH3{Data: []byte{1, 0, 1, 0x81, 0x92, 0x10, 0, 0, 0x83, 0, 0, 0, 0, 0, 0, 0, 0x45, 0x22, 0xf9, 0x2a}}},
	}}}
	var out resources.Buf
	if err := res.EncodeWire(wire.VersNFS3, &out); err != nil {
		t.Fatal(err)
	}
	if reply := vector(t, "knfsd-nfs3-nfs3-readdirplus-reply")[28:]; !bytes.Equal(out.B, reply) {
		t.Errorf("the reply encodes to\n%x\nknfsd answered\n%x", out.B, reply)
	}
}

// The READDIR vector written from RFC 1813 decodes to what it was written
// with, every byte taken.
func TestReaddirVector(t *testing.T) {
	b := args(t, "rfc-nfs3-readdir-call")
	var a readdir3Args
	if n, err := a.DecodeWire(b, wire.VersNFS3); err != nil || n != len(b) {
		t.Fatalf("the call decoded %d of %d bytes: %v", n, len(b), err)
	}
	if want := (readdir3Args{Dir: nfsFH3{Data: []byte{1, 0, 1, 0, 0x92, 0x10, 0, 0}}, Count: 4096}); !reflect.DeepEqual(a, want) {
		t.Errorf("the call decoded as %+v, want %+v", a, want)
	}
}
