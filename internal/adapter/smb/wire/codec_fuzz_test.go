package wire_test

import (
	"bytes"
	"reflect"
	"runtime"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/resources"
)

// sr is the second decoder's reader: MS-SMB2 2.2's layouts read by hand, from
// the specification, sharing no code with the generator or wire's runtime. A
// read that does not fit sets bad, and every read after it returns zero.
type sr struct {
	b    []byte
	base int // the position b[0] is at: 64, past the header, for a body; 0 inside it
	at   int // where the next field in order begins
	end  int // past the last byte any field took
	bad  bool
}

// next is the next n bytes in order; nil for none.
func (r *sr) next(n int) []byte {
	if r.bad || n > len(r.b)-r.at {
		r.bad = true
		return nil
	}
	if n == 0 {
		return nil
	}
	p := r.b[r.at : r.at+n : r.at+n]
	r.at += n
	r.end = max(r.end, r.at)
	return p
}

// u reads an n-byte little-endian integer (MS-SMB2 2.2).
func (r *sr) u(n int) uint64 {
	var v uint64
	for i, c := range r.next(n) {
		v |= uint64(c) << (8 * i)
	}
	return v
}

func (r *sr) u8() uint8   { return uint8(r.u(1)) }
func (r *sr) u16() uint16 { return uint16(r.u(2)) }
func (r *sr) u32() uint32 { return uint32(r.u(4)) }
func (r *sr) u64() uint64 { return r.u(8) }

// size reads a StructureSize, which must be want, the body at least least
// bytes: an odd size counts the variable part's first byte, which a request
// carries and a reply need not.
func (r *sr) size(want uint16, least int) {
	if r.u16() != want || len(r.b) < least {
		r.bad = true
	}
}

// located is the n bytes an offset and length pair locate: none when n is 0,
// its offset then unread; else at most limit of them, at an offset a multiple
// of align, past every byte taken before them and inside b.
func (r *sr) located(off, n, limit, align int) []byte {
	if r.bad || n == 0 {
		return nil
	}
	p := off - r.base
	if n > limit || off%align != 0 || p < r.end || p > len(r.b) || n > len(r.b)-p {
		r.bad = true
		return nil
	}
	r.end = max(r.end, p+n)
	return r.b[p : p+n : p+n]
}

// text is b as UTF-16LE: a surrogate pair is its code point, and any other
// surrogate is the three bytes its value would take in UTF-8.
func (r *sr) text(b []byte) string {
	if len(b)%2 == 1 {
		r.bad = true
		return ""
	}
	var s []byte
	for i := 0; i < len(b); i += 2 {
		u := rune(b[i]) | rune(b[i+1])<<8
		if u >= 0xd800 && u < 0xdc00 && i+3 < len(b) {
			if lo := rune(b[i+2]) | rune(b[i+3])<<8; lo >= 0xdc00 && lo < 0xe000 {
				s = append(s, string(0x10000+(u-0xd800)<<10+(lo-0xdc00))...)
				i += 2
				continue
			}
		}
		if u >= 0xd800 && u < 0xe000 {
			s = append(s, 0xed, byte(0xa0|u>>6&0x1f), byte(0x80|u&0x3f))
			continue
		}
		s = append(s, string(u)...)
	}
	return string(s)
}

// inner reads a structure inside this one, b, with read, and takes its
// refusal.
func inner[T any](r *sr, b []byte, read func(*sr) T) T {
	s := &sr{b: b}
	v := read(s)
	r.bad = r.bad || s.bad
	return v
}

// The second decoder of each struct, written from its MS-SMB2 2.2 section.

func readClose(r *sr, _ uint32) CloseRequest { // 2.2.15
	var c CloseRequest
	r.size(24, 24)
	c.Flags = r.u16()
	r.next(4)
	copy(c.FileID[:], r.next(16))
	return c
}

func readEcho(r *sr, _ uint32) EchoRequest { // 2.2.28
	r.size(4, 4)
	r.next(2)
	return EchoRequest{}
}

func readRead(r *sr, _ uint32) ReadResponse { // 2.2.20
	var x ReadResponse
	r.size(17, 17)
	off := int(r.u8())
	r.next(1)
	n := int(r.u32())
	x.DataRemaining = r.u32()
	x.Flags = r.u32()
	x.Data = &resources.Buf{B: r.located(off, n, 8<<20, 1)}
	r.end = max(r.end, 17) // the Buffer's byte its StructureSize counts
	return x
}

func readWrite(r *sr, _ uint32) WriteRequest { // 2.2.21
	var w WriteRequest
	r.size(49, 48) // WRITE's Buffer may be empty
	dataOff, dataLen := int(r.u16()), int(r.u32())
	w.Offset = r.u64()
	copy(w.FileID[:], r.next(16))
	w.Channel = r.u32()
	w.RemainingBytes = r.u32()
	infoOff, infoLen := int(r.u16()), int(r.u16())
	w.Flags = r.u32()
	w.Data = r.located(dataOff, dataLen, 8<<20, 1)
	w.ChannelInfo = r.located(infoOff, infoLen, 1024, 1)
	return w
}

// readCreate reads 2.2.13, its create contexts a chain in which each
// context's Next steps from its first byte to the next one's, a multiple of 8
// inside the chain, and is 0 on the last, which takes the chain's rest
// (2.2.13.2).
func readCreate(r *sr, _ uint32) CreateRequest {
	var c CreateRequest
	r.size(57, 57)
	c.SecurityFlags = r.u8()
	c.RequestedOplockLevel = r.u8()
	c.ImpersonationLevel = r.u32()
	c.SmbCreateFlags = r.u64()
	r.next(8)
	c.DesiredAccess = AccessMask(r.u32())
	c.FileAttributes = r.u32()
	c.ShareAccess = r.u32()
	c.CreateDisposition = r.u32()
	c.CreateOptions = r.u32()
	nameOff, nameLen := int(r.u16()), int(r.u16())
	chainOff, chainLen := int(r.u32()), int(r.u32())
	c.Name = r.text(r.located(nameOff, nameLen, 1024, 1))
	chain := r.located(chainOff, chainLen, 4096, 8)
	for len(chain) > 0 && !r.bad {
		if len(chain) < 4 {
			r.bad = true
			break
		}
		step := int(chain[0]) | int(chain[1])<<8 | int(chain[2])<<16 | int(chain[3])<<24
		ctx := chain
		if step != 0 {
			if step%8 != 0 || step >= len(chain) {
				r.bad = true
				break
			}
			ctx = chain[:step:step]
		}
		c.Contexts = append(c.Contexts, inner(r, ctx, readCreateContext))
		chain = chain[len(ctx):]
	}
	r.end = max(r.end, 57) // the request takes the Buffer's byte its StructureSize counts
	return c
}

// readCreateContext reads 2.2.13.2: its offsets count from its own first
// byte, its data 8-byte aligned and read by its name, DH2Q's (2.2.13.2.11)
// and AlSi's (2.2.13.2.6) into their structs, each exactly its structure's
// size (3.3.5.9), a known name's kept as bytes up to 1024 and refused past
// them, any other's kept as bytes up to 1024 and ignored past them.
func readCreateContext(r *sr) CreateContext {
	var c CreateContext
	r.u32() // Next, which the chain reads
	nameOff, nameLen := int(r.u16()), int(r.u16())
	r.next(2)
	dataOff, dataLen := int(r.u16()), int(r.u32())
	c.Name = r.located(nameOff, nameLen, 16, 1)
	data := r.located(dataOff, dataLen, len(r.b), 8)
	switch string(c.Name) {
	case "DH2Q":
		r.bad = r.bad || len(data) != 32
		c.DurableV2 = inner(r, data, func(d *sr) DurableHandleRequestV2 {
			v := DurableHandleRequestV2{Timeout: d.u32(), Flags: d.u32()}
			d.next(8)
			copy(v.CreateGUID[:], d.next(16))
			return v
		})
	case "AlSi":
		r.bad = r.bad || len(data) != 8
		c.AllocationSize = inner(r, data, func(d *sr) AllocationSize { return AllocationSize{AllocationSize: d.u64()} })
	case "DHnQ", "DHnC", "DH2C", "RqLs", "QFid", "SecD", "ExtA", "TWrp", "MxAc",
		"\x45\xbc\xa6\x6a\xef\xa7\xf7\x4a\x90\x08\xfa\x46\x2e\x14\x4d\x74", // AppInstanceId
		"\xb9\x82\xd0\xb7\x3b\x56\x07\x4f\xa0\x7b\x52\x4a\x81\x16\xa0\x10": // AppInstanceVersion
		r.bad = r.bad || len(data) > 1024
		c.Data = data
	default:
		if len(data) <= 1024 {
			c.Data = data
		}
	}
	return c
}

// negotiateContexts reads 2.2.3.1's contexts: count of them, at most 16, the
// first at offset, a multiple of 8, past every byte taken before them, each
// one after at the next position a multiple of 8.
func negotiateContexts(r *sr, offset, count int) []NegotiateContext {
	if r.bad || count == 0 {
		return nil
	}
	p := offset - r.base
	if count > 16 || offset%8 != 0 || p < r.end || p > len(r.b) {
		r.bad = true
		return nil
	}
	var cs []NegotiateContext
	for range count {
		for (r.base+p)%8 != 0 {
			p++
		}
		if p > len(r.b) {
			r.bad = true
			return cs
		}
		s := &sr{b: r.b[p:]}
		cs = append(cs, readNegotiateContext(s))
		r.bad = r.bad || s.bad
		if r.bad {
			return cs
		}
		p += s.end
		r.end = max(r.end, p)
	}
	return cs
}

// readNegotiateContext reads 2.2.3.1: its data, DataLength bytes, read by its
// type, 1's (2.2.3.1.1) and 2's (2.2.3.1.2) into their structs, the netname
// and signing contexts' (5, 8) kept as bytes up to 1024 and refused past them,
// any other's kept as bytes up to 1024 and ignored past them (3.3.5.4).
func readNegotiateContext(r *sr) NegotiateContext {
	c := NegotiateContext{ContextType: r.u16()}
	n := int(r.u16())
	r.next(4)
	data := r.next(n)
	switch c.ContextType {
	case 1:
		c.Preauth = inner(r, data, func(d *sr) PreauthIntegrityCapabilities {
			var p PreauthIntegrityCapabilities
			algs, salt := int(d.u16()), int(d.u16())
			p.HashAlgorithms = u16s(d, algs, 8)
			if salt > 64 {
				d.bad = true
			}
			p.Salt = d.next(salt)
			return p
		})
	case 2:
		c.Encryption = inner(r, data, func(d *sr) EncryptionCapabilities {
			return EncryptionCapabilities{Ciphers: u16s(d, int(d.u16()), 8)}
		})
	case 5, 8:
		r.bad = r.bad || n > 1024
		c.Data = data
	default:
		if n <= 1024 {
			c.Data = data
		}
	}
	return c
}

// readLock reads 2.2.26, whose StructureSize counts its first element
// (2.2.26.1), there whatever LockCount says; the elements follow each other.
func readLock(r *sr, _ uint32) wire.LockRequest {
	var l wire.LockRequest
	r.size(48, 48)
	count := int(r.u16())
	l.LockSequence = r.u32()
	l.FileIDPersistent = r.u64()
	l.FileIDVolatile = r.u64()
	for i := 0; i < count && !r.bad; i++ {
		l.Locks = append(l.Locks, wire.LockElement{Offset: r.u64(), Length: r.u64(), Flags: r.u32()})
		r.next(4)
	}
	r.end = max(r.end, 48)
	return l
}

func readLockResponse(r *sr, _ uint32) wire.LockResponse { // 2.2.27
	r.size(4, 4)
	r.next(2)
	return wire.LockResponse{}
}

func readNotify(r *sr, _ uint32) wire.ChangeNotifyRequest { // 2.2.35
	r.size(32, 32)
	n := wire.ChangeNotifyRequest{
		Flags: r.u16(), OutputBufferLength: r.u32(),
		FileIDPersistent: r.u64(), FileIDVolatile: r.u64(), CompletionFilter: r.u32(),
	}
	r.next(4)
	return n
}

// readNotifyResponse reads 2.2.36, its entries MS-FSCC 2.7.1's: each one's
// NextEntryOffset steps from its first byte to the next one's, a multiple of
// 4 inside the buffer, and is 0 on the last, which takes the buffer's rest.
func readNotifyResponse(r *sr, _ uint32) wire.ChangeNotifyResponse {
	var n wire.ChangeNotifyResponse
	r.size(9, 8) // a reply's Buffer may be empty
	off, length := int(r.u16()), int(r.u32())
	for b := r.located(off, length, 8<<20, 4); len(b) > 0 && !r.bad; {
		s := &sr{b: b}
		step := int(s.u32())
		if step == 0 {
			step = len(b)
		} else if step%4 != 0 || step >= len(b) {
			s.bad = true
		}
		if !s.bad {
			s.b = b[:step]
			e := wire.FileNotifyInformation{Action: s.u32()}
			name := int(s.u32())
			s.bad = s.bad || name > 65534
			e.FileName = s.text(s.next(name))
			n.Entries = append(n.Entries, e)
			b = b[step:]
		}
		r.bad = s.bad
	}
	return n
}

// readOplockBreak reads 2.2.24.1, 2.2.23.1's and 2.2.25.1's layout too.
func readOplockBreak(r *sr, _ uint32) wire.OplockBreak {
	r.size(24, 24)
	b := wire.OplockBreak{OplockLevel: wire.OplockLevel(r.u8())}
	r.next(1 + 4)
	b.FileIDPersistent, b.FileIDVolatile = r.u64(), r.u64()
	return b
}

func readLeaseBreakNotification(r *sr, _ uint32) wire.LeaseBreakNotification { // 2.2.23.2
	r.size(44, 44)
	b := wire.LeaseBreakNotification{NewEpoch: r.u16(), Flags: wire.LeaseBreakFlags(r.u32())}
	copy(b.LeaseKey[:], r.next(16))
	b.CurrentLeaseState, b.NewLeaseState = wire.LeaseState(r.u32()), wire.LeaseState(r.u32())
	r.next(4 + 4 + 4)
	return b
}

func readLeaseBreakAck(r *sr, _ uint32) wire.LeaseBreakAck { // 2.2.24.2, 2.2.25.2's layout too
	var b wire.LeaseBreakAck
	r.size(36, 36)
	r.next(2 + 4)
	copy(b.LeaseKey[:], r.next(16))
	b.LeaseState = wire.LeaseState(r.u32())
	r.next(8)
	return b
}

// u16s reads n 16-bit integers in order, at most limit of them.
func u16s(r *sr, n, limit int) []uint16 {
	if n > limit {
		r.bad = true
	}
	var s []uint16
	for i := 0; i < n && !r.bad; i++ {
		s = append(s, r.u16())
	}
	return s
}

// readNegotiateRequest reads 2.2.3, whose negotiate contexts are on the wire
// when its dialects hold 3.1.1, their offset and count ClientStartTime,
// ignored, when they do not.
func readNegotiateRequest(r *sr, _ uint32) NegotiateRequest {
	var n NegotiateRequest
	r.size(36, 36)
	dialects := int(r.u16())
	n.SecurityMode = r.u16()
	r.next(2)
	n.Capabilities = r.u32()
	copy(n.ClientGUID[:], r.next(16))
	offset, count := int(r.u32()), int(r.u16())
	r.next(2)
	n.Dialects = u16s(r, dialects, 64)
	if slices.Contains(n.Dialects, 0x311) {
		n.Contexts = negotiateContexts(r, offset, count)
	}
	return n
}

// readNegotiateResponse reads 2.2.4, whose negotiate contexts are on the wire
// from 3.1.1, their count and offset Reserved before it.
func readNegotiateResponse(r *sr, v uint32) NegotiateResponse {
	var n NegotiateResponse
	r.size(65, 64) // a reply's Buffer may be empty
	n.SecurityMode = r.u16()
	n.DialectRevision = r.u16()
	count := int(r.u16())
	copy(n.ServerGUID[:], r.next(16))
	n.Capabilities = r.u32()
	n.MaxTransactSize = r.u32()
	n.MaxReadSize = r.u32()
	n.MaxWriteSize = r.u32()
	n.SystemTime = r.u64()
	n.ServerStartTime = r.u64()
	bufOff, bufLen := int(r.u16()), int(r.u16())
	offset := int(r.u32())
	n.SecurityBuffer = r.located(bufOff, bufLen, 4096, 1)
	if v >= 0x311 {
		n.Contexts = negotiateContexts(r, offset, count)
	}
	return n
}

// The second decoder of each information a client sends: what a SET_INFO
// request's buffer holds, and a FileFullEaInformation query's names.

func readBasic(r *sr, _ uint32) wire.FileBasicInformation { // MS-FSCC 2.4.7
	i := wire.FileBasicInformation{CreationTime: r.u64(), LastAccessTime: r.u64(), LastWriteTime: r.u64(), ChangeTime: r.u64(), FileAttributes: r.u32()}
	r.next(4)
	return i
}

func readRename(r *sr, _ uint32) wire.FileRenameInformation { // MS-FSCC 2.4.42.2
	i := wire.FileRenameInformation{ReplaceIfExists: r.u8()}
	r.next(7)
	i.RootDirectory = r.u64()
	n := int(r.u32())
	r.bad = r.bad || n > pathMax
	i.FileName = r.text(r.next(n))
	return i
}

func readLink(r *sr, v uint32) wire.FileLinkInformation { // MS-FSCC 2.4.28.2, the same layout
	return wire.FileLinkInformation(readRename(r, v))
}

func readDisposition(r *sr, _ uint32) wire.FileDispositionInformation { // MS-FSCC 2.4.11
	return wire.FileDispositionInformation{DeletePending: r.u8()}
}

func readDispositionEx(r *sr, _ uint32) wire.FileDispositionInformationEx { // MS-FSCC 2.4.12
	return wire.FileDispositionInformationEx{Flags: r.u32()}
}

func readPosition(r *sr, _ uint32) wire.FilePositionInformation { // MS-FSCC 2.4.40
	return wire.FilePositionInformation{CurrentByteOffset: r.u64()}
}

func readMode(r *sr, _ uint32) wire.FileModeInformation { // MS-FSCC 2.4.31
	return wire.FileModeInformation{Mode: r.u32()}
}

func readAllocation(r *sr, _ uint32) wire.FileAllocationInformation { // MS-FSCC 2.4.4
	return wire.FileAllocationInformation{AllocationSize: r.u64()}
}

func readEndOfFile(r *sr, _ uint32) wire.FileEndOfFileInformation { // MS-FSCC 2.4.14
	return wire.FileEndOfFileInformation{EndOfFile: r.u64()}
}

// eaEntries reads a list of extended attributes, or of the principals of a query
// for quotas, that fills r's bytes (MS-FSCC 2.4.16, 2.4.41.1): each one's
// NextEntryOffset steps from its first byte to the next one's, a multiple of 4
// inside the list, and is 0 on the last, which takes the list's rest.
func eaEntries[T any](r *sr, read func(*sr) T) []T {
	var es []T
	list := r.next(len(r.b) - r.at)
	for len(list) > 0 && !r.bad {
		if len(list) < 4 {
			r.bad = true
			break
		}
		e := list
		if step := uint32(list[0]) | uint32(list[1])<<8 | uint32(list[2])<<16 | uint32(list[3])<<24; step != 0 {
			if step%4 != 0 || step >= uint32(len(list)) {
				r.bad = true
				break
			}
			e = list[:step:step]
		}
		es = append(es, inner(r, e, read))
		list = list[len(e):]
	}
	return es
}

// eaName reads n bytes and the null after them.
func eaName(r *sr, n int) []byte {
	name := r.next(n)
	if r.u8() != 0 {
		r.bad = true
	}
	return name
}

func readFullEa(r *sr, _ uint32) wire.FileFullEaInformation { // MS-FSCC 2.4.16
	return wire.FileFullEaInformation{EAs: eaEntries(r, func(r *sr) wire.FullEa {
		r.next(4)
		e := wire.FullEa{Flags: r.u8()}
		name, value := int(r.u8()), int(r.u16())
		e.Name = eaName(r, name)
		e.Value = r.next(value)
		return e
	})}
}

func readGetEa(r *sr, _ uint32) wire.FileGetEaInformation { // MS-FSCC 2.4.16.1
	names := eaEntries(r, func(r *sr) wire.GetEa {
		r.next(4)
		return wire.GetEa{Name: eaName(r, int(r.u8()))}
	})
	r.bad = r.bad || len(names) > 1024 // the most a file may hold
	return wire.FileGetEaInformation{Names: names}
}

func readQueryQuota(r *sr, _ uint32) wire.QueryQuotaInfo { // MS-SMB2 2.2.37.1
	q := wire.QueryQuotaInfo{ReturnSingle: r.u8()}
	r.next(3)
	n := int(r.u32())
	r.next(8)
	if n > 8<<20 {
		r.bad = true
	}
	q.SIDs = r.next(n)
	return q
}

func readGetQuota(r *sr, _ uint32) wire.FileGetQuotaInformation { // MS-FSCC 2.4.41.1
	sids := eaEntries(r, func(r *sr) wire.GetQuota {
		r.next(4)
		n := int(r.u32())
		if n > sidMax {
			r.bad = true
		}
		return wire.GetQuota{SID: r.next(n)}
	})
	r.bad = r.bad || len(sids) > 1024 // the most one request may name
	return wire.FileGetQuotaInformation{SIDs: sids}
}

// generated is what the generator writes for T.
type generated[T any] interface {
	*T
	codec
}

// against checks T's generated decoder against its second decoder on b at v:
// both accept or both refuse, and the accepted reads the same bytes into the
// same value, allocating no more than the input's size allows, which encodes,
// within MaxWire, to bytes the second decoder reads back to that value (RFC 20
// section 5.4).
func against[T any, P generated[T]](hand func(*sr, uint32) T) func(*testing.T, []byte, uint32) {
	return func(t *testing.T, b []byte, v uint32) {
		var got T
		n, err := P(&got).DecodeWire(b, v)
		r := &sr{b: b, base: 64}
		want := hand(r, v)
		if (err == nil) == r.bad {
			t.Fatalf("%T at %#x: the generated decoder says %v, the second decoder bad %v", got, v, err, r.bad)
		}
		if !prof.RaceEnabled {
			if a := allocs(func() { _, _ = P(new(T)).DecodeWire(b, v) }); a > 4<<10+16*uint64(len(b)) {
				t.Fatalf("%T at %#x: decoding %d bytes allocates %d", got, v, len(b), a)
			}
		}
		if err != nil {
			return
		}
		if n != r.end || !reflect.DeepEqual(got, want) {
			t.Fatalf("%T at %#x: the generated decoder read %d bytes into\n  %+v\nthe second %d into\n  %+v", got, v, n, got, r.end, want)
		}
		var out resources.Buf
		if err := P(&got).EncodeWire(v, &out); err != nil {
			t.Fatalf("%T at %#x: a decoded value does not encode: %v", got, v, err)
		}
		flat := bytes.Join(out.AppendBuffers(nil), nil)
		out.Release() // gives back a buffer the value lent
		if max := P(&got).MaxWire(v); len(flat) > max {
			t.Fatalf("%T at %#x: encoded to %d bytes, past MaxWire's %d", got, v, len(flat), max)
		}
		r = &sr{b: flat, base: 64}
		if again := hand(r, v); r.bad || r.end != len(flat) || !reflect.DeepEqual(again, got) {
			t.Fatalf("%T at %#x: its encoding reads back as\n  %+v\nnot\n  %+v", got, v, again, got)
		}
	}
}

// allocs is what one call of fn allocates, in bytes: the least of three
// calls, since the count is the process's and the fuzzing engine allocates
// beside the call.
func allocs(fn func()) uint64 {
	least := uint64(1<<64 - 1)
	for range 3 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		fn()
		runtime.ReadMemStats(&after)
		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}
	return least
}

// targets are FuzzCodec's structs, the first byte of an input naming one.
var targets = []func(*testing.T, []byte, uint32){
	against[CloseRequest](readClose),
	against[CreateRequest](readCreate),
	against[NegotiateRequest](readNegotiateRequest),
	against[NegotiateResponse](readNegotiateResponse),
	against[WriteRequest](readWrite),
	against[EchoRequest](readEcho),
	against[wire.FileBasicInformation](readBasic),
	against[wire.FileRenameInformation](readRename),
	against[wire.FileLinkInformation](readLink),
	against[wire.FileDispositionInformation](readDisposition),
	against[wire.FileDispositionInformationEx](readDispositionEx),
	against[wire.FilePositionInformation](readPosition),
	against[wire.FileModeInformation](readMode),
	against[wire.FileAllocationInformation](readAllocation),
	against[wire.FileEndOfFileInformation](readEndOfFile),
	against[wire.FileFullEaInformation](readFullEa),
	against[wire.FileGetEaInformation](readGetEa),
	against[wire.LockRequest](readLock),
	against[wire.LockResponse](readLockResponse),
	against[wire.ChangeNotifyRequest](readNotify),
	against[wire.ChangeNotifyResponse](readNotifyResponse),
	against[wire.OplockBreak](readOplockBreak),
	against[wire.LeaseBreakNotification](readLeaseBreakNotification),
	against[wire.LeaseBreakAck](readLeaseBreakAck),
	against[ReadResponse](readRead),
	against[wire.QueryQuotaInfo](readQueryQuota),
	against[wire.FileGetQuotaInformation](readGetQuota),
}

// dialects are the ones an input's second byte names.
var dialects = []uint32{0x202, 0x210, 0x300, 0x302, 0x311}

// FuzzCodec decodes an input's bytes past its first two as the struct its
// first names, at the dialect its second names, with the generated decoder
// and the second decoder, and fails on any disagreement, a panic, an
// allocation out of proportion to the input, or a decoded value that does not
// encode back (RFC 20 section 5.4). Seeded with every golden vector, those of
// the information a client sends among them, an empty CREATE and the capture's
// frames.
func FuzzCodec(f *testing.F) {
	kinds := map[reflect.Type]byte{}
	for i, c := range []any{CloseRequest{}, CreateRequest{}, NegotiateRequest{}, NegotiateResponse{}, WriteRequest{}, EchoRequest{},
		wire.FileBasicInformation{}, wire.FileRenameInformation{}, wire.FileLinkInformation{}, wire.FileDispositionInformation{},
		wire.FileDispositionInformationEx{}, wire.FilePositionInformation{}, wire.FileModeInformation{}, wire.FileAllocationInformation{},
		wire.FileEndOfFileInformation{}, wire.FileFullEaInformation{}, wire.FileGetEaInformation{},
		wire.LockRequest{}, wire.LockResponse{}, wire.ChangeNotifyRequest{}, wire.ChangeNotifyResponse{},
		wire.OplockBreak{}, wire.LeaseBreakNotification{}, wire.LeaseBreakAck{}, ReadResponse{},
		wire.QueryQuotaInfo{}, wire.FileGetQuotaInformation{}} {
		kinds[reflect.TypeOf(c)] = byte(i)
	}
	for _, c := range append(infoLayouts(), infoCaptures(f)...) {
		if kind, sent := kinds[reflect.TypeOf(c.want).Elem()]; sent {
			f.Add(append([]byte{kind, 4}, c.b...))
		}
	}
	dialect := map[uint32]byte{0x210: 1, 0x311: 4}
	for _, c := range vectors(f) {
		f.Add(append([]byte{kinds[reflect.TypeOf(c.want).Elem()], dialect[c.v]}, golden(f, c.name)...))
	}
	f.Add(append([]byte{kinds[reflect.TypeFor[CreateRequest]()], 4}, patched(golden(f, "create-request")[:57], 110, 0, 0)...)) // an empty CREATE
	f.Add(append([]byte{kinds[reflect.TypeFor[wire.LockRequest]()], 4}, golden(f, "samba-lock-lock-request")...))              // its Reserved not 0
	noLocks := patched(golden(f, "samba-lock-lock-request"), 66, 0, 0)
	f.Add(append([]byte{kinds[reflect.TypeFor[wire.LockRequest]()], 4}, noLocks...))
	readBody := []byte{17, 0, 80, 0, 5, 0, 0, 0, 7, 0, 0, 0, 9, 0, 0, 0, 'h', 'e', 'l', 'l', 'o'}
	f.Add(append([]byte{kinds[reflect.TypeFor[ReadResponse]()], 4}, readBody...))
	f.Add(append([]byte{kinds[reflect.TypeFor[ReadResponse]()], 4}, patched(readBody[:17], 66, 0, 0, 0, 0, 0, 0)...)) // no data
	for _, name := range []string{"negotiate_request", "negotiate_response", "create_request", "create_response"} {
		body := wire.ReadGolden(f, name)[wire.FrameHeaderLen+wire.HeaderLen:]
		for i := range targets {
			f.Add(append([]byte{byte(i), 4}, body...))
		}
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) < 2 {
			return
		}
		targets[int(in[0])%len(targets)](t, in[2:], dialects[int(in[1])%len(dialects)])
	})
}
