package wire_test

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/resources"
)

// xr is the second decoder's cursor: RFC 4506's encodings read by hand, from
// the specification, sharing no code with the generator or wire's runtime. A
// read that does not fit sets bad, and every read after it returns zero. held
// marks a value decoded for its caller to refuse, which no encoder writes.
type xr struct {
	b    []byte
	at   int
	bad  bool
	held bool
}

// next is the next n bytes, which with their padding to a multiple of four
// must lie inside b (RFC 4506 sections 4.9, 4.10).
func (r *xr) next(n int) []byte {
	padded := (n + 3) / 4 * 4
	if r.bad || padded > len(r.b)-r.at {
		r.bad = true
		return nil
	}
	p := r.b[r.at : r.at+n : r.at+n]
	r.at += padded
	return p
}

func (r *xr) word() uint32 {
	p := r.next(4)
	if p == nil {
		return 0
	}
	return uint32(p[0])<<24 | uint32(p[1])<<16 | uint32(p[2])<<8 | uint32(p[3])
}

func (r *xr) hyper() uint64 { return uint64(r.word())<<32 | uint64(r.word()) }

// flag is a bool: 0 or 1, and nothing else (RFC 4506 section 4.4).
func (r *xr) flag() bool {
	switch r.word() {
	case 0:
		return false
	case 1:
		return true
	}
	r.bad = true
	return false
}

// opaque is a variable-length opaque of at most max bytes.
func (r *xr) opaque(max int) []byte {
	n := r.word()
	if r.bad || int64(n) > int64(max) {
		r.bad = true
		return nil
	}
	return r.next(int(n))
}

// count is a variable-length array's count, at most max.
func (r *xr) count(max int) int {
	n := r.word()
	if r.bad || int64(n) > int64(max) {
		r.bad = true
		return 0
	}
	return int(n)
}

// The second decoder of each struct, written from its XDR definition.

func readStateID(r *xr) StateID {
	s := StateID{Seqid: r.word()}
	copy(s.Other[:], r.next(12))
	return s
}

func readSetClientIDArgs(r *xr, _ uint32) SetClientIDArgs {
	var a SetClientIDArgs
	copy(a.Client.Verifier[:], r.next(8))
	a.Client.ID = r.opaque(1024)
	a.Callback.Program = r.word()
	a.Callback.Location.NetID = string(r.opaque(16))
	a.Callback.Location.Addr = string(r.opaque(64))
	a.CallbackIdent = r.word()
	return a
}

func readSetattrArgs(r *xr, _ uint32) SetattrArgs {
	var a SetattrArgs
	a.StateID = readStateID(r)
	for i, n := 0, r.count(4); i < n && !r.bad; i++ {
		a.Attrs.Mask = append(a.Attrs.Mask, r.word())
	}
	a.Attrs.List = r.opaque(4096)
	return a
}

func readACL(r *xr, _ uint32) ACL {
	var a ACL
	for i, n := 0, r.count(65536); i < n && !r.bad; i++ {
		var e ACE
		e.Type = r.word()
		e.Flag = r.word()
		e.AccessMask = r.word()
		e.Who = string(r.opaque(1024))
		a.ACEs = append(a.ACEs, e)
	}
	return a
}

// readOpenClaim reads open_claim4: CLAIM_FH, CLAIM_DELEG_CUR_FH and
// CLAIM_DELEG_PREV_FH exist from minor version 1 (RFC 8881 section 18.16.1).
func readOpenClaim(r *xr, v uint32) OpenClaim {
	c := OpenClaim{Claim: OpenClaimType(r.word())}
	if r.bad {
		return c
	}
	switch c.Claim {
	case 0:
		c.File = string(r.opaque(255))
	case 1:
		c.DelegateType = r.word()
	case 2:
		c.DelegateCur.StateID = readStateID(r)
		c.DelegateCur.File = string(r.opaque(255))
	case 3:
		c.FileDelegatePrev = string(r.opaque(255))
	case 4, 6:
		r.bad = r.bad || v < 1
	case 5:
		r.bad = r.bad || v < 1
		if !r.bad {
			c.DelegateStateID = readStateID(r)
		}
	default:
		r.bad = true
	}
	return c
}

// readSetTime reads settime4, whose discriminant is a time_how4: 0 or 1, and
// nothing else (RFC 4506 section 4.3).
func readSetTime(r *xr, _ uint32) SetTime {
	s := SetTime{How: r.word()}
	switch s.How {
	case 0:
	case 1:
		s.Time = readNFSTime(r)
	default:
		r.bad = true
	}
	return s
}

func readNFSTime(r *xr) NFSTime {
	return NFSTime{Seconds: int64(r.hyper()), NSeconds: r.word()}
}

// readBitmap reads a bitmap4, a uint32<> of at most eight words here, whole
// (RFC 8881 section 3.2).
func readBitmap(r *xr) [8]uint32 {
	var m [8]uint32
	for i, n := 0, r.count(8); i < n && !r.bad; i++ {
		m[i] = r.word()
	}
	return m
}

// readAttrRequest reads GETATTR4args' bitmap4 of at most eight words into
// three, dropping the words past them.
func readAttrRequest(r *xr, _ uint32) AttrRequest {
	var a AttrRequest
	for i, n := 0, r.count(8); i < n && !r.bad; i++ {
		if w := r.word(); i < 3 {
			a.Request[i] = w
		}
	}
	return a
}

// attrKnown reports whether Attrs has a field for attribute n at minor
// version v.
func attrKnown(n int, v uint32) bool {
	switch n {
	case 0, 1, 2, 3, 4, 5, 6, 8, 10, 12, 13, 16, 17, 20, 33, 35, 36, 45, 47, 48, 52, 53, 54, 55:
		return true
	case 75:
		return v >= 1
	}
	return false
}

// readAttrs reads fattr4 by hand (RFC 8881 section 3.3.7): the attrmask, of
// at most eight words, and attr_vals, an opaque. A mask naming an attribute
// Attrs has no field for at v, or any past the third word, is held as Attrs
// with unserved set alone, no attribute read. Otherwise, from attr_vals
// alone, for each bit set from bit 0 up, bit n mod 32 of word n / 32 for
// attribute n, it reads the attribute that bit numbers (RFC 8881 sections 5.6
// and 5.7), refusing any byte left after the last.
func readAttrs(r *xr, v uint32) Attrs {
	var a Attrs
	var past uint32
	for i, n := 0, r.count(8); i < n && !r.bad; i++ {
		if w := r.word(); i < 3 {
			a.Mask[i] = w
		} else {
			past |= w
		}
	}
	l := &xr{b: r.opaque(1 << 31)}
	if r.bad {
		return a
	}
	r.held = past != 0
	for n := range 96 {
		r.held = r.held || a.Mask[n/32]&(1<<(n%32)) != 0 && !attrKnown(n, v)
	}
	if r.held {
		return Attrs{unserved: true}
	}
	for n := 0; n < 96 && !l.bad; n++ {
		if a.Mask[n/32]&(1<<(n%32)) == 0 {
			continue
		}
		switch n {
		case 0:
			a.SupportedAttrs = readBitmap(l)
		case 1:
			a.Type = l.word()
		case 2:
			a.FHExpireType = l.word()
		case 3:
			a.Change = l.hyper()
		case 4:
			a.Size = l.hyper()
		case 5:
			a.LinkSupport = l.flag()
		case 6:
			a.SymlinkSupport = l.flag()
		case 8:
			a.FSID = FSID{Major: l.hyper(), Minor: l.hyper()}
		case 10:
			a.LeaseTime = l.word()
		case 12:
			a.ACL = readACL(l, v)
		case 13:
			a.ACLSupport = l.word()
		case 16:
			a.CaseInsensitive = l.flag()
		case 17:
			a.CasePreserving = l.flag()
		case 20:
			a.FileID = l.hyper()
		case 33:
			a.Mode = l.word()
		case 35:
			a.NumLinks = l.word()
		case 36:
			a.Owner = l.opaque(1024)
		case 45:
			a.SpaceUsed = l.hyper()
		case 47:
			a.TimeAccess = readNFSTime(l)
		case 48:
			a.TimeAccessSet = readSetTime(l, v)
		case 52:
			a.TimeMetadata = readNFSTime(l)
		case 53:
			a.TimeModify = readNFSTime(l)
		case 54:
			a.TimeModifySet = readSetTime(l, v)
		case 55:
			a.MountedOnFileID = l.hyper()
		case 75:
			a.SuppattrExclcreat = readBitmap(l)
		}
	}
	r.bad = l.bad || l.at != len(l.b)
	return a
}

func readPostOpFH(r *xr, _ uint32) PostOpFH {
	var p PostOpFH
	if r.flag() {
		p.Handle = &FH3{Data: r.opaque(64)}
	}
	return p
}

func readWrite4Args(r *xr, _ uint32) Write4Args {
	var w Write4Args
	w.StateID = readStateID(r)
	w.Offset = r.hyper()
	w.Stable = StableHow(r.word())
	w.Data = r.opaque(1 << 20)
	return w
}

func readSample(r *xr, v uint32) Sample {
	var s Sample
	for i := range s.Words {
		s.Words[i] = r.word()
	}
	s.Flag = r.flag()
	s.Name = string(r.opaque(8))
	for i, n := 0, r.count(3); i < n && !r.bad; i++ {
		s.Mask = append(s.Mask, r.word())
	}
	if v >= 1 {
		s.Extra = r.hyper()
	}
	return s
}

// generated is what the generator writes for T.
type generated[T any] interface {
	*T
	DecodeWire(b []byte, v uint32) (int, error)
	EncodeWire(v uint32, out *resources.Buf) error
	MaxWire(v uint32) int
}

// against checks T's generated decoder against its second decoder on b at v:
// both accept or both refuse, and the accepted reads the same bytes into the
// same value, which, unless the second decoder held it for its caller to
// refuse, encodes, within MaxWire, to bytes the second decoder reads back to
// that value (RFC 20 section 5.4).
func against[T any, P generated[T]](hand func(*xr, uint32) T) func(*testing.T, []byte, uint32) {
	return func(t *testing.T, b []byte, v uint32) {
		var got T
		n, err := P(&got).DecodeWire(b, v)
		r := &xr{b: b}
		want := hand(r, v)
		if (err == nil) == r.bad {
			t.Fatalf("%T at %d: the generated decoder says %v, the second decoder bad %v", got, v, err, r.bad)
		}
		if err != nil {
			return
		}
		if n != r.at || !reflect.DeepEqual(got, want) {
			t.Fatalf("%T at %d: the generated decoder read %d bytes into\n  %+v\nthe second %d into\n  %+v", got, v, n, got, r.at, want)
		}
		if r.held {
			return
		}
		var out resources.Buf
		if err := P(&got).EncodeWire(v, &out); err != nil {
			t.Fatalf("%T at %d: a decoded value does not encode: %v", got, v, err)
		}
		var flat []byte
		for _, part := range out.AppendBuffers(nil) {
			flat = append(flat, part...)
		}
		if max := P(&got).MaxWire(v); len(flat) > max {
			t.Fatalf("%T at %d: encoded to %d bytes, past MaxWire's %d", got, v, len(flat), max)
		}
		// A value that attached a segment borrows it: give it back, so the
		// fuzz seeds do not stack up.
		out.Release()
		r = &xr{b: flat}
		if again := hand(r, v); r.bad || r.at != len(flat) || !reflect.DeepEqual(again, got) {
			t.Fatalf("%T at %d: its encoding reads back as\n  %+v\nnot\n  %+v", got, v, again, got)
		}
	}
}

// targets are FuzzCodec's structs, the first byte of an input naming one.
var targets = []func(*testing.T, []byte, uint32){
	against[SetClientIDArgs](readSetClientIDArgs),
	against[SetattrArgs](readSetattrArgs),
	against[ACL](readACL),
	against[OpenClaim](readOpenClaim),
	against[SetTime](readSetTime),
	against[PostOpFH](readPostOpFH),
	against[Write4Args](readWrite4Args),
	against[Sample](readSample),
	against[Segmented](readSegmented),
	against[Attrs](readAttrs),
	against[AttrRequest](readAttrRequest),
	against[Exports](readExports),
}

// readExports reads MOUNT's exports by hand (RFC 1813 Appendix I): while a
// TRUE flag precedes it, an exportnode, its dirpath and its groupnode chain,
// each chain ended by FALSE (RFC 4506 section 4.19), at most four nodes of
// at most three groups each, as the test's tags bound them.
func readExports(r *xr, _ uint32) Exports {
	var e Exports
	for n := 0; r.flag(); n++ {
		if n == 4 {
			r.bad = true
			return e
		}
		node := ExportNode{Dir: string(r.opaque(1024))}
		for g := 0; r.flag(); g++ {
			if g == 3 {
				r.bad = true
				return e
			}
			node.Groups = append(node.Groups, GroupNode{Name: string(r.opaque(255))})
		}
		e.Nodes = append(e.Nodes, node)
	}
	return e
}

// readSegmented reads a READ reply's shape by hand: an eof, and the data's
// opaque as the record's bytes, held as a segment does (RFC 4506 section
// 4.9; RFC 20 section 5.3).
func readSegmented(r *xr, v uint32) Segmented {
	var s Segmented
	switch eof := r.word(); eof {
	case 0:
	case 1:
		s.EOF = true
	default:
		r.bad = true
		return s
	}
	n := r.word()
	if n > 1<<20 {
		r.bad = true
		return s
	}
	s.Data = &resources.Buf{B: r.next(int(n))}
	return s
}

// FuzzCodec decodes an input's bytes past its first two as the struct its
// first names, at the minor version its second names, with the generated
// decoder and the second decoder, and fails on any disagreement, a panic, or a
// decoded value that does not encode back (RFC 20 section 5.4). Seeded with
// every golden vector and the capture's calls; for Exports with a chain one
// node, and one group, past its bounds; and for Attrs and AttrRequest with
// every 4-byte-aligned tail of knfsd's captured GETATTR and SETATTR calls and
// replies, at their minor version, and of codec-setattr-args, so each fattr4
// and bitmap4 they carry starts a seed.
func FuzzCodec(f *testing.F) {
	kinds := map[reflect.Type]byte{}
	for i, c := range []any{SetClientIDArgs{}, SetattrArgs{}, ACL{}, OpenClaim{}, SetTime{}, PostOpFH{}, Write4Args{}, Sample{}, Segmented{}, Attrs{}, AttrRequest{}, Exports{}} {
		kinds[reflect.TypeOf(c)] = byte(i)
	}
	for _, c := range vectors(f) {
		f.Add(append([]byte{kinds[reflect.TypeOf(c.want).Elem()], byte(c.v)}, readGolden(f, c.name)...))
	}
	for _, name := range []string{"nfsv4-compound-call", "nfsv4-null-call", "mount-v3-null-call"} {
		for i := range targets {
			f.Add(append([]byte{byte(i), 0}, readGolden(f, name)...))
		}
	}
	// Exports one node, and one group, past their bounds: a list's limit is
	// where a chain bug both halves share shows.
	node := []byte{0, 0, 0, 1, 0, 0, 0, 1, '/', 0, 0, 0}
	group := []byte{0, 0, 0, 1, 0, 0, 0, 1, 'g', 0, 0, 0}
	end := []byte{0, 0, 0, 0}
	f.Add(slices.Concat([]byte{kinds[reflect.TypeOf(Exports{})], 0}, node, end, node, end, node, end, node, end, node, end, end))
	f.Add(slices.Concat([]byte{kinds[reflect.TypeOf(Exports{})], 0}, node, group, group, group, group, end, end))
	captures, err := filepath.Glob("testdata/golden/knfsd-nfs4-nfs4?-*etattr*.hex")
	if err != nil || len(captures) == 0 {
		f.Fatalf("no GETATTR or SETATTR capture found: %v", err)
	}
	for _, path := range append(captures, "testdata/golden/codec-setattr-args.hex") {
		v := byte(0)
		if minor, ok := strings.CutPrefix(filepath.Base(path), "knfsd-nfs4-nfs4"); ok {
			v = minor[0] - '0'
		}
		b := readGoldenFile(f, path)
		for at := 0; at < len(b); at += 4 {
			f.Add(append([]byte{kinds[reflect.TypeOf(Attrs{})], v}, b[at:]...))
			f.Add(append([]byte{kinds[reflect.TypeOf(AttrRequest{})], v}, b[at:]...))
		}
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) < 2 {
			return
		}
		targets[int(in[0])%len(targets)](t, in[2:], uint32(in[1]%3))
	})
}
