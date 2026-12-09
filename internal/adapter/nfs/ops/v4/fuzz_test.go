package v4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"math/bits"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// seeds adds every golden file to f, each as it is and, where it opens with a
// record mark, past it.
func seeds(f *testing.F, add func(b []byte)) {
	files, err := filepath.Glob("../../wire/testdata/golden/*.hex")
	if err != nil || len(files) == 0 {
		f.Fatalf("no golden file found: %v", err)
	}
	for _, name := range files {
		b := golden(f, strings.TrimSuffix(filepath.Base(name), ".hex"))
		add(b)
		if len(b) > 4 {
			add(b[4:])
		}
	}
}

// FuzzCompound holds the COMPOUND row's decoder to the header's parse, an
// independent decoder, for any call wire.ParseCall accepts as a COMPOUND. The
// decoder takes no more than the call's arguments. Where it decodes, it reads
// the header's minor version, and its count is the word after that minor
// version. The head it echoes carries wire.Call.Tag's tag. ILLEGAL's decoder
// takes exactly the bytes the COMPOUND row leaves (RFC 20 section 5.4, RFC 21
// section 11). Where the call is of minor version 1 or more and the header
// reads SEQUENCE's fields, the SEQUENCE row's decoder reads the same ones from
// the bytes after the operation's code (RFC 21 section 3.1).
func FuzzCompound(f *testing.F) {
	seeds(f, func(b []byte) { f.Add(b) })
	f.Add(sequenceSeed(1))
	f.Add(sequenceSeed(0))

	illegal := Table(&Handlers{}).Ops[wire.ProcCompound].Members.Ops[opIllegal]
	f.Fuzz(func(t *testing.T, b []byte) {
		c, err := wire.ParseCall(b)
		if err != nil {
			return
		}
		minor, ok := c.MinorVersion()
		if !ok {
			return
		}
		args := c.Args()
		inv, n, err := decodeCompound(args, core.Version(minor))
		if err != nil {
			return
		}
		var a compoundArgs
		if _, err := a.DecodeWire(args, core.Version(minor)); err != nil || int(a.Minor) != minor {
			t.Fatalf("the COMPOUND row's arguments read a minor version of %d (%v), the header's is %d", a.Minor, err, minor)
		}
		if n < 0 || n > len(args) {
			t.Fatalf("the COMPOUND row took %d bytes of %d", n, len(args))
		}
		tag := c.Tag()
		at := 4 + len(tag) + (4-len(tag)%4)%4 + 4 // the tag's length, the tag padded, the minor version
		if len(args) < at+4 {
			t.Fatalf("the COMPOUND row decoded %d bytes of arguments, which hold no count after the minor version at %d", len(args), at)
		}
		if want := int(binary.BigEndian.Uint32(args[at:])); inv.Count != want {
			t.Fatalf("the COMPOUND row reads a count of %d, the word after the minor version is %d", inv.Count, want)
		}
		out := &resources.Buf{}
		if err := inv.EncodeHead(out, core.Status(wire.NFS4ErrOpIllegal), 3, core.Version(minor)); err != nil {
			t.Fatal(err)
		}
		if want := wire.AppendCompoundStatus(nil, wire.NFS4ErrOpIllegal, tag, 3); !bytes.Equal(out.B, want) {
			t.Fatalf("the head echoes %x, the header's tag gives %x", out.B, want)
		}

		if seq, ok := c.Sequence(); ok {
			// the count and SEQUENCE's code follow the minor version.
			var got sequenceArgs

			k, err := got.DecodeWire(args[at+8:], uint32(minor))
			if err != nil || k != 32 {
				t.Fatalf("the header reads SEQUENCE's fields, the decoder %d bytes (%v)", k, err)
			}

			if got.SessionID != seq.Session || got.SequenceID != seq.SeqID ||
				got.SlotID != seq.Slot || got.HighestSlot != seq.HighestSlot ||
				got.CacheThis != seq.CacheThis {
				t.Fatalf("the header reads %+v, the decoder %+v", seq, got)
			}
		}
		rest := args[n:]
		if _, k, err := illegal.Decode(rest, core.Version(minor)); err != nil || k != len(rest) {
			t.Fatalf("ILLEGAL took %d bytes of %d, %v", k, len(rest), err)
		}
	})
}

// codec is what the generator writes for each struct codecTypes lists.
type codec interface {
	DecodeWire(b []byte, v uint32) (int, error)
	EncodeWire(v uint32, out *resources.Buf) error
}

// FuzzCodec decodes an input's bytes past its first two as the struct its
// first picks among every struct the generator wrote a codec for, at the
// minor version its second names: what decodes takes no more than the bytes,
// and re-encodes to bytes that decode, whole, to the same value, but for a
// fattr naming an attribute not served, alone, in a SETATTR, a VERIFY, a
// CREATE, GETATTR's reply or an OPEN's create, which the decode keeps for the
// handler to refuse and no encoder writes (RFC 20 section 5.4). Seeded with every golden file for every struct. A round trip
// alone passes where encoder and decoder share a bug: the generator's runtime
// is held to a second decoder by wire's own FuzzCodec, and these structs'
// bytes by the golden files the loopback tests compare.
func FuzzCodec(f *testing.F) {
	kinds := len(codecTypes())
	seeds(f, func(b []byte) {
		for i := range kinds {
			f.Add(append([]byte{byte(i), 1}, b...))
		}
	})
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) < 2 {
			return
		}
		pick, v, b := int(in[0])%kinds, uint32(in[1]%3), in[2:]
		got := codecTypes()[pick].(codec)
		n, err := got.DecodeWire(b, v)
		if err != nil {
			return
		}
		if n < 0 || n > len(b) {
			t.Fatalf("%T at %d: took %d bytes of %d", got, v, n, len(b))
		}
		if a := heldAttrs(got); a != nil && a.unsupported() != nil {
			return
		}
		// A READ's data is lent as a segment of its own, retained by the
		// encode, so the value read back is compared with a second decode the
		// encode never touched, and the encoding is every part, as the writer
		// sends them.
		want := codecTypes()[pick].(codec)
		_, _ = want.DecodeWire(b, v)
		out := &resources.Buf{}
		if err := got.EncodeWire(v, out); err != nil {
			t.Fatalf("%T at %d: a decoded value does not encode: %v", got, v, err)
		}
		enc := bytes.Join(out.AppendBuffers(nil), nil)
		again := codecTypes()[pick].(codec)
		if m, err := again.DecodeWire(enc, v); err != nil || m != len(enc) || !reflect.DeepEqual(again, want) {
			t.Fatalf("%T at %d: %+v encodes to %x, which reads back as %+v (%d of %d bytes, %v)", want, v, want, enc, again, m, len(enc), err)
		}
	})
}

// heldAttrs is the fattr4 a decoded struct is or carries, nil where it holds
// none.
func heldAttrs(c codec) *fattr {
	switch v := c.(type) {
	case *fattr:
		return v
	case *setattrArgs:
		return &v.Attrs
	case *getattrResOk:
		return &v.Attrs
	case *verifyArgs:
		return &v.Attrs
	case *createArgs:
		return &v.CreateAttrs
	case *openArgs:
		return heldAttrs(&v.How)
	case *openFlag:
		return heldAttrs(&v.Create)
	case *createHow:
		switch v.Mode {
		case 0:
			return &v.Unchecked
		case 1:
			return &v.Guarded
		}
		return &v.Both.Attrs
	case *creatVerfAtt:
		return &v.Attrs
	}
	return nil
}

// FuzzAttrs decodes an input's bytes past its first as fattr4 at the minor
// version its first names: what decodes takes no more than the bytes and came
// with a mask of at most maxRequestWords words; one naming an attribute not served holds
// unserved alone, no attribute present, and its translation is
// errAttrNotSupp; any other re-encodes to bytes that decode, whole, to the same
// value, and translates as settledAttrs reads it, to a change or to the one
// named refusal its values call for, never to a default (RFC 20 section 5.4,
// RFC 21 sections 11 and 12). Seeded
// with every 4-byte-aligned tail of knfsd's captured GETATTR and SETATTR calls
// and replies, at their minor version, so each fattr4 they carry starts a
// seed, and with masks of nine words and of one word past maxRequestWords.
func FuzzAttrs(f *testing.F) {
	captures, err := filepath.Glob("../../wire/testdata/golden/knfsd-nfs4-nfs4?-*etattr*.hex")
	if err != nil || len(captures) == 0 {
		f.Fatalf("no GETATTR or SETATTR capture found: %v", err)
	}
	for _, path := range captures {
		name := strings.TrimSuffix(filepath.Base(path), ".hex")
		v := name[len("knfsd-nfs4-nfs4")] - '0'
		b := golden(f, name)
		for at := 0; at < len(b); at += 4 {
			f.Add(append([]byte{v}, b[at:]...))
		}
	}
	f.Add(append([]byte{0}, words(9, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)...))
	f.Add(append([]byte{0}, words(append([]uint32{maxRequestWords + 1}, make([]uint32, maxRequestWords+2)...)...)...))
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) < 1 {
			return
		}
		v, b := uint32(in[0]%3), in[1:]
		var a fattr
		n, err := a.DecodeWire(b, v)
		if err != nil {
			return
		}
		if n < 0 || n > len(b) {
			t.Fatalf("at %d: took %d bytes of %d", v, n, len(b))
		}
		if count := binary.BigEndian.Uint32(b); count > maxRequestWords {
			t.Fatalf("at %d: a mask of %d words decoded", v, count)
		}
		if a.unsupported() != nil {
			if !reflect.DeepEqual(a, fattr{unserved: true}) {
				t.Fatalf("at %d: an attribute present beside one not served: %+v", v, a)
			}
			if _, err := a.attrs(); !errors.Is(err, errAttrNotSupp) {
				t.Fatalf("at %d: an attribute not served translates with %v, want errAttrNotSupp", v, err)
			}
			return
		}
		got, err := a.attrs()
		if want, wantErr := settledAttrs(&a); !errors.Is(err, wantErr) || err == nil && !reflect.DeepEqual(got, want) {
			t.Fatalf("at %d: %+v translates to %+v, %v; want %+v, %v", v, a, got, err, want, wantErr)
		}
		out := &resources.Buf{}
		if err := a.EncodeWire(v, out); err != nil {
			t.Fatalf("at %d: a decoded fattr4 does not encode: %v", v, err)
		}
		var again fattr
		if m, err := again.DecodeWire(out.B, v); err != nil || m != len(out.B) || !reflect.DeepEqual(again, a) {
			t.Fatalf("at %d: %+v encodes to %x, which reads back as %+v (%d of %d bytes, %v)", v, a, out.B, again, m, len(out.B), err)
		}
	})
}

// settledAttrs is what a's translation is, read from RFC 8881 rather than
// from attrs: errNotSettable where a names an attribute but size, acl, mode,
// owner, owner_group, time_access_set, time_create, time_modify_set, dacl,
// sacl and mode_set_masked; else errACLTwice for acl with dacl or sacl, and
// errModeTwice for mode with mode_set_masked; else errFBig for a size past
// 2^63 - 1; else ErrInvalid for a time of a billion nanoseconds or more; else
// every attribute set but the owner and group and the ACLs, which Find
// resolves, mode_set_masked's value as the mode and a time_how4 of 0 as the
// server's time.
func settledAttrs(a *fattr) (vfs.Attrs, error) {
	settable := map[int]bool{4: true, 12: true, 33: true, 36: true, 37: true, 48: true, 50: true, 54: true, 58: true, 59: true, 74: true}
	for n := range 96 {
		if a.has(n) && !settable[n] {
			return vfs.Attrs{}, errNotSettable
		}
	}
	if a.has(12) && (a.has(58) || a.has(59)) {
		return vfs.Attrs{}, errACLTwice
	}
	if a.has(33) && a.has(74) {
		return vfs.Attrs{}, errModeTwice
	}
	if a.has(4) && a.Size > math.MaxInt64 {
		return vfs.Attrs{}, errFBig
	}
	bad := func(t nfsTime) bool { return t.NSeconds >= 1_000_000_000 }
	if a.has(50) && bad(a.TimeCreate) || a.has(48) && a.TimeAccessSet.How == 1 && bad(a.TimeAccessSet.Time) ||
		a.has(54) && a.TimeModifySet.How == 1 && bad(a.TimeModifySet.Time) {
		return vfs.Attrs{}, vfs.ErrInvalid
	}
	at := func(t nfsTime) time.Time { return time.Unix(t.Seconds, int64(t.NSeconds)) }
	var want vfs.Attrs
	if a.has(4) {
		want = want.WithSize(int64(a.Size))
	}
	if a.has(33) {
		want = want.WithMode(a.Mode)
	}
	if a.has(74) {
		want = want.WithMode(a.ModeSetMasked.Value)
	}
	if a.has(50) {
		want = want.WithBirth(at(a.TimeCreate))
	}
	switch {
	case a.has(48) && a.TimeAccessSet.How == 0:
		want = want.WithAccessNow()
	case a.has(48):
		want = want.WithAccess(at(a.TimeAccessSet.Time))
	}
	switch {
	case a.has(54) && a.TimeModifySet.How == 0:
		want = want.WithModifyNow()
	case a.has(54):
		want = want.WithModify(at(a.TimeModifySet.Time))
	}
	return want, nil
}

// sequenceSeed is a call of one COMPOUND of minor version minor whose one
// operation is SEQUENCE.
func sequenceSeed(minor uint32) []byte {
	args := words(0, minor, 1, opSequence)
	args = append(args, make([]byte, 16)...)
	args = append(args, words(1, 2, 3, 1)...)

	head := words(1, 0, 2, wire.ProgNFS, wire.VersNFS4, wire.ProcCompound, 0, 0, 0, 0)

	return append(head, args...)
}

// FuzzStateid holds the stateid translation to its two invariants: any
// stateid4 names one reference or is errBadStateid, never another error, and
// is refused only where its type tag names no state or it is the current
// stateid standing for a special one; a reference names what its bytes hold
// by RFC 21 section 5.2's layout, read here by hand, with the current
// filehandle in it, and spells back through pkg/vfs's codec to the same
// seqid and other, the anonymous open only for the anonymous stateid or, where no data
// changes, the bypass one. The bytes past the first stateid, where they hold
// another, are the current stateid a member set, which the current stateid
// names with its seqid zeroed (RFC 8881 section 8.2.3); the minor version
// and whether data changes come from the input too (RFC 21 section 11.6).
func FuzzStateid(f *testing.F) {
	for _, l := range stateidLines(f) {
		var b resources.Buf
		if err := l.s.EncodeWire(0, &b); err != nil {
			f.Fatal(err)
		}
		f.Add(b.B, uint8(0), false)
		f.Add(b.B, uint8(1), true)
		f.Add(b.B[:wire.XDRUnit], uint8(1), false)                          // truncated after the seqid
		f.Add(append(bytes.Clone(b.B), b.B...), uint8(1), false)            // the same stateid set as the current one
		f.Add(append(quote(vfs.StateRef{Seq: 1}), b.B...), uint8(2), false) // the current stateid, this one set
	}
	f.Add(quote(vfs.StateRef{Seq: 1}), uint8(1), false) // the current stateid with none set
	fh := vfs.Handle("the current file")
	kinds := map[byte]vfs.RefKind{byte(vfs.StateOpen): vfs.RefOpened, byte(vfs.StateLock): vfs.RefLocked, byte(vfs.StateGrant): vfs.RefDelegated}
	f.Fuzz(func(t *testing.T, b []byte, minor uint8, changes bool) {
		var s stateid4
		n, err := s.DecodeWire(b, 0)
		if err != nil {
			return
		}
		v := core.Version(minor % (lastMinor + 1))
		st := &protocol.State{Cur: protocol.Current{FH: fh}}
		named, special := s, false
		var cur stateid4
		if _, err := cur.DecodeWire(b[n:], 0); err == nil {
			st.Cur.Stateid, st.Cur.HasStateid = protocol.Stateid(cur), true
			if s == currentStateid && v >= 1 {
				named = stateid4{Other: cur.Other}
				special = cur.Other == anonymousStateid.Other || cur.Other == bypassStateid.Other
			}
		}
		ref, err := openRef(&core.Request{Version: v, State: st}, s, changes)
		if err != nil {
			if err != errBadStateid {
				t.Fatalf("%x at minor %d answered %v, neither a reference nor errBadStateid", b, v, err)
			}
			if !special && (named == anonymousStateid || (named == bypassStateid && !changes) || kinds[named.Other[0]&otherTagMask] != 0) {
				t.Fatalf("%x at minor %d, changes data %v, refused a stateid that names state", b, v, changes)
			}
			return
		}
		if special {
			t.Fatalf("%x at minor %d took the special stateid set as the current one as %+v", b, v, ref)
		}
		if !bytes.Equal(ref.Handle, fh) {
			t.Fatalf("%x names %+v, without the current filehandle", b, ref)
		}
		if ref.Kind == vfs.RefAnonymous {
			if named != anonymousStateid && (named != bypassStateid || changes) {
				t.Fatalf("%x at minor %d, changes data %v, names the anonymous open", b, v, changes)
			}
			return
		}
		o := named.Other
		want := vfs.OpenRef{Kind: kinds[o[0]&otherTagMask], State: vfs.StateRef{
			Type: vfs.StateType(o[0] & otherTagMask), Instance: o[0] >> otherTagBits,
			Shard: vfs.ShardID(binary.BigEndian.Uint32(o[:otherTokenAt]) & (1<<otherShardBits - 1)),
			Token: binary.BigEndian.Uint64(o[otherTokenAt:]), Seq: named.Seqid,
		}, Handle: fh}
		if want.Kind == 0 || !reflect.DeepEqual(ref, want) {
			t.Fatalf("%x names %+v; its bytes hold %+v", b, ref, want)
		}
		if seq, other, err := vfs.EncodeStateID(ref.State); err != nil || (stateid4{Seqid: seq, Other: other}) != named {
			t.Fatalf("%x names %+v, which spells back as %08x %x, %v", b, ref, seq, other, err)
		}
	})
}

// FuzzShareAccess translates any share_access and share_deny at any minor
// version (RFC 21 section 11.6): it answers the access and the deny, or
// errShareMode, never another error; it refuses exactly the pairs the
// protocol does not define, read here from RFC 8881 section 18.16.1 apart
// from the code under test; an access asked holds read data with read
// attributes, write data with write attributes, and nothing else, a deny the
// data rights alone, neither ever delete; and an accepted pair spells back,
// through an inverse written here, to the same deny and to the access word's
// share bits, its want part asking no access. Seeded with each pair of the
// golden file at every minor version.
func FuzzShareAccess(f *testing.F) {
	for _, l := range shareLines(f) {
		for minor := range uint8(lastMinor + 1) {
			f.Add(minor, l.access, l.deny)
		}
	}
	f.Fuzz(func(t *testing.T, minor uint8, access, deny uint32) {
		v := core.Version(minor % (lastMinor + 1))
		asked, denied, err := shareMode(v, access, deny)
		defined := uint32(shareBits)
		if v >= 1 {
			defined |= wantValueMask | wantFlagBits
		}
		valid := access&shareBits != 0 && access&^defined == 0 && access&wantValueMask <= wantValueLast && deny&^shareBits == 0
		if err != nil {
			if err != errShareMode {
				t.Fatalf("minor %d, %#x and %#x: answered %v, neither a translation nor errShareMode", v, access, deny, err)
			}
			if valid {
				t.Fatalf("minor %d, %#x and %#x: refused a pair the protocol defines", v, access, deny)
			}
			return
		}
		if !valid {
			t.Fatalf("minor %d, %#x and %#x: translated a pair the protocol does not define, to %#x and %#x", v, access, deny, asked, denied)
		}
		read, write := asked&vfs.ReadData != 0, asked&vfs.WriteData != 0
		if asked&^(vfs.ReadData|vfs.ReadAttributes|vfs.WriteData|vfs.WriteAttributes) != 0 ||
			read != (asked&vfs.ReadAttributes != 0) || write != (asked&vfs.WriteAttributes != 0) ||
			denied&^(vfs.ReadData|vfs.WriteData) != 0 {
			t.Fatalf("minor %d, %#x and %#x: asks %#x and denies %#x", v, access, deny, asked, denied)
		}
		spell := func(a vfs.Access) uint32 {
			var w uint32
			if a&vfs.ReadData != 0 {
				w |= accessRead
			}
			if a&vfs.WriteData != 0 {
				w |= accessWrite
			}
			return w
		}
		if spell(asked) != access&shareBits || spell(denied) != deny {
			t.Fatalf("minor %d, %#x and %#x: %#x and %#x spell back as %#x and %#x", v, access, deny, asked, denied, spell(asked), spell(denied))
		}
	})
}

// FuzzLockReq translates any LOCK4args at any minor version into the LockReq
// the service is asked (RFC 21 section 11.6): bytes that decode answer a
// request or errLockRange, never another error; the range is refused exactly
// when RFC 8881 section 18.10.3 refuses it, its length 0, or other than all
// ones with a sum past 2^64-1, worked out here with a carry; an accepted LOCK
// is one range, the wire's, its type, reclaim and owner spelled back through
// an inverse written here, a new lock owner under the clientid over NFSv4.0
// and the session's client from NFSv4.1, numbered over NFSv4.0 alone; and
// the request spelled back to wire bytes decodes to the same request. Seeded
// with each line of the golden file, the captured LOCK, a copy of it cut
// inside its length and one whose type is past WRITEW_LT.
func FuzzLockReq(f *testing.F) {
	for _, l := range lockLines(f) {
		f.Add(l.args(), uint8(l.minor))
	}
	captured := golden(f, "knfsd-nfs4-nfs40-lock-call")[captureLockArgs:]
	f.Add(captured, uint8(0))
	f.Add(captured, uint8(1))
	f.Add(captured[:newOwnerAt-wire.XDRUnit], uint8(0))
	f.Add(with(captured, lockTypeAt, typeWriteW+1), uint8(0))
	f.Fuzz(func(t *testing.T, b []byte, minor uint8) {
		v := core.Version(minor % (lastMinor + 1))
		a, req, decoded, err := translated(b, v)
		if !decoded {
			return
		}
		_, carry := bits.Add64(a.Offset, a.Length, 0)
		refused := a.Length == 0 || a.Length != toEnd && carry != 0
		if err != nil {
			if err != errLockRange || !refused {
				t.Fatalf("%x at minor %d answered %v, want a request", b, v, err)
			}
			return
		}
		if refused {
			t.Fatalf("%x at minor %d translated a range RFC 8881 refuses, %#x+%#x", b, v, a.Offset, a.Length)
		}
		typ, reclaim, off, length, owner := spelledBack(req)
		if len(req.Ranges) != 1 || typ != a.Type.Type || reclaim != a.Reclaim || off != a.Offset || length != a.Length || req.Owner.Stack {
			t.Fatalf("%x at minor %d translated to %+v", b, v, req)
		}
		v40 := v < 1
		var client vfs.ClientID
		var want vfs.Seqs
		switch a.Locker.New {
		case 0:
			if !req.StateOwner || req.Owner.Client != 0 || req.Owner.Name != nil {
				t.Fatalf("%x at minor %d: an existing lock owner asked for %+v", b, v, req.Owner)
			}
			if v40 {
				want.Owner = &a.Locker.Exist.LockSeqid
			}
		default:
			client = sessionClient
			if v40 {
				client = vfs.ClientID(a.Locker.Open.LockOwner.ClientID)
				want = vfs.Seqs{Owner: &a.Locker.Open.OpenSeqid, NewOwner: a.Locker.Open.LockSeqid}
			}
			if req.StateOwner || req.Owner.Client != client || !bytes.Equal(owner, a.Locker.Open.LockOwner.Owner) {
				t.Fatalf("%x at minor %d: a new lock owner asked for %+v", b, v, req.Owner)
			}
		}
		if !reflect.DeepEqual(req.Seqs, want) {
			t.Fatalf("%x at minor %d numbered %+v, want %+v", b, v, req.Seqs, want)
		}
		back := lockArgs{Type: lockType{Type: typ}, Reclaim: reclaim, Offset: off, Length: length}
		if req.StateOwner {
			back.Locker.Exist = existLockOwner{LockStateid: a.Locker.Exist.LockStateid}
			if req.Seqs.Owner != nil {
				back.Locker.Exist.LockSeqid = *req.Seqs.Owner
			}
		} else {
			back.Locker.New = 1
			back.Locker.Open = openToLockOwner{OpenStateid: a.Locker.Open.OpenStateid, LockSeqid: req.Seqs.NewOwner,
				LockOwner: stateOwner{ClientID: uint64(req.Owner.Client), Owner: owner}}
			if req.Seqs.Owner != nil {
				back.Locker.Open.OpenSeqid = *req.Seqs.Owner
			}
		}
		var out resources.Buf
		if err := back.EncodeWire(uint32(v), &out); err != nil {
			t.Fatalf("%x at minor %d: %+v spells back to no bytes: %v", b, v, req, err)
		}
		if _, again, _, err := translated(out.B, v); err != nil || !reflect.DeepEqual(again, req) {
			t.Fatalf("%x at minor %d: %+v spells back as %x, which translates to %+v, %v", b, v, req, out.B, again, err)
		}
	})
}
