package nlm

import (
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The refusals NLM's translations name: each wire value maps to a neutral
// value or to one of these, never to a default (RFC 21 section 11).
var (
	errFBig         = errors.New("nlm: a range past the last byte, 2^64-1")
	errOwnerTooLong = errors.New("nlm: an owner handle past 1,020 bytes")
	errShareMode    = errors.New("nlm: a share mode or access outside fsh4_mode or fsh4_access")
	errNoShareOwner = errors.New("nlm: a share reservation with an empty owner handle")
)

// maxOH is the longest oh an owner's Name holds beside its svid: RFC 14 caps
// an owner's Name at wire.MaxClientName bytes, the svid's one XDR unit among
// them. ownerSvid's MaxWire is not a constant, so a test compares the two.
const maxOH = wire.MaxClientName - wire.XDRUnit

// owner is the lock owner of svid and oh: its Name svid big-endian, then oh,
// its locks merging and splitting as every NFS lock owner's do (RFC 21
// section 11.4). The Client is the caller's to set, once it has connected
// the host.
//
// decision: an oh past 1,020 bytes is refused, answered NLM4_FAILED, never
// truncated, since a truncated owner would be another owner's or merge two.
// The Name is held only with volatile locks, so its layout may change with no
// migration. Overturned if a client is seen sending an oh that long.
func owner(svid uint32, oh []byte) (vfs.LockOwner, error) {
	if len(oh) > maxOH {
		return vfs.LockOwner{}, errOwnerTooLong
	}
	out := resources.Buf{B: make([]byte, 0, (*ownerSvid)(nil).MaxWire(wire.VersNLM4)+len(oh))}
	if err := (&ownerSvid{Svid: svid}).EncodeWire(wire.VersNLM4, &out); err != nil {
		return vfs.LockOwner{}, err
	}
	return vfs.LockOwner{Name: append(out.B, oh...)}, nil
}

// holder is owner's inverse, the svid and oh an nlm4_holder reports for a
// lock owner, svid 0 and an empty oh for one that is no NLM owner.
func holder(o vfs.LockOwner) (svid uint32, oh []byte) {
	var s ownerSvid
	n, err := s.DecodeWire(o.Name, wire.VersNLM4)
	if err != nil {
		return 0, []byte{}
	}
	return s.Svid, o.Name[n:]
}

// lockRange is the byte range of an NLM offset and length: a length of 0
// reaches the last byte, 2^64-1, and is never computed as offset plus
// length; any other range's last byte is offset + length - 1, which past
// 2^64-1 is NLM4_FBIG, never wrapped (RFC 14 section 2.3, RFC 1813 section
// 6.1.4).
func lockRange(off, n uint64) (vfs.ByteRange, error) {
	if n == 0 {
		return vfs.ByteRange{Offset: off, Length: ^uint64(0)}, nil
	}
	if n-1 > ^uint64(0)-off {
		return vfs.ByteRange{}, errFBig
	}
	return vfs.ByteRange{Offset: off, Length: n}, nil
}

// lockReq is the lock request of a decoded nlm4_lockargs: one range, shared
// or exclusive, owned by its svid and oh, a reclaim where reclaim is set, and
// waiting for a callback where block is set and wait, the procedure's leave
// to wait, allows it. Its owner's Client is the caller's to set.
func lockReq(a *nlm4LockArgs, wait bool) (vfs.LockReq, error) {
	o, err := owner(a.Lock.Svid, a.Lock.OH)
	if err != nil {
		return vfs.LockReq{}, err
	}
	r, err := lockRange(a.Lock.Offset, a.Lock.Length)
	if err != nil {
		return vfs.LockReq{}, err
	}
	w := vfs.WaitNone
	if a.Block && wait {
		w = vfs.WaitCallback
	}
	return vfs.LockReq{
		Ranges:  []vfs.LockRange{{ByteRange: r, Exclusive: a.Exclusive}},
		Wait:    w,
		Reclaim: a.Reclaim,
		Owner:   o,
	}, nil
}

// The access mask's read-data and write-data rights, the bits RFC 7's
// access mask gives them, which pkg/vfs passes through as its Access.
const (
	readData  vfs.Access = 0x1
	writeData vfs.Access = 0x2
)

// shareMode is the Access and Deny of a share reservation's fsh4_access and
// fsh4_mode: read data and write data each way, and never delete, which NLM
// cannot name (RFC 21 section 11.4). A value outside either set is refused,
// never read as the bits that fit.
//
// decision: fsa_NONE is an open asking no access, so a SHARE of it holds no
// deny mode, whatever fsh4_mode names: the service's open asking no data
// access takes part in no share check, either way, as SMB's attribute-only
// opens do, and NLM's open is that open. A DOS deny-only share so keeps no
// one out. Overturned if a client is seen relying on one to, then by reading
// fsa_NONE with a deny mode as read access.
func shareMode(mode, access uint32) (acc, deny vfs.Access, err error) {
	bits := [4]vfs.Access{0, readData, writeData, readData | writeData}
	if mode > fsmDRW || access > fsaRW {
		return 0, 0, errShareMode
	}
	return bits[access], bits[mode], nil
}

// boot is a client record's Boot for an NLM host's NSM state number, as
// bootState lays it out. bootState's MaxWire is not a constant, so a test
// compares it to the Boot's length.
func boot(state uint32) (b [len(vfs.ClientInfo{}.Boot)]byte) {
	var out resources.Buf
	_ = (&bootState{State: state}).EncodeWire(wire.VersNLM4, &out) // two words: nothing to refuse
	return [len(b)]byte(out.B)
}
