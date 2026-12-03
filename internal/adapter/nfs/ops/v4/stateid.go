package v4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// stateid4 is stateid4 (RFC 8881 section 3.3.12): a sequence ID and the
// server's other field.
type stateid4 struct {
	Seqid uint32
	Other [12]byte
}

// stateidSize is a stateid4's bytes as pkg/vfs's codec reads them: the seqid,
// one XDR unit, big-endian, then other (RFC 21 section 5.2).
const stateidSize = wire.XDRUnit + len(stateid4{}.Other)

// errBadStateid is a stateid that names no state this server could hold: a
// seqid beside an all-zeros or all-ones other that no special stateid has,
// the current stateid where none is set or under NFSv4.0, which has none, a
// type tag no stateid carries, or the all-ones stateid where data changes:
// NFS4ERR_BAD_STATEID, refused before any call (RFC 8881 section 8.2.3, RFC
// 21 section 5.2).
var errBadStateid = errors.New("nfs4: a stateid that names no state")

// The special stateids, each matched by its seqid and other together (RFC
// 8881 section 8.2.3): the anonymous stateid, all zeros; the bypass stateid,
// all ones; and NFSv4.1's current stateid, other zero and seqid one.
var (
	anonymousStateid = stateid4{}
	bypassStateid    = stateid4{Seqid: math.MaxUint32, Other: [12]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}}
	currentStateid   = stateid4{Seqid: 1}
)

// openRef is the reference s names on r's current filehandle, for an
// operation that changes the file's data where changesData, a WRITE or a
// SETATTR of size, and for one that does not otherwise. From NFSv4.1 the
// current stateid stands for the one r's state holds, the stateid a member
// before it returned, and is errBadStateid where none is set (RFC 21 section
// 5.2); every other stateid is read as stateRef reads it.
func openRef(r *core.Request, s stateid4, changesData bool) (vfs.OpenRef, error) {
	cur := r.State.(*protocol.State).Cur
	if s == currentStateid && r.Version >= from41.First {
		if !cur.HasStateid {
			return vfs.OpenRef{}, errBadStateid
		}
		s = stateid4(cur.Stateid)
	}
	return stateRef(s, cur.FH, changesData)
}

// stateRef is the reference s names on h. The anonymous stateid is h's
// anonymous open, and so is the bypass stateid where the operation changes no
// data. Every other is the open, lock state or delegation pkg/vfs's codec
// reads from its bytes, its seqid and grace-instance bits with it, and h the
// handle the service holds its file against; it is errBadStateid where its
// type tag names none of them, as the tag of an all-zeros or all-ones other,
// 0 or 7, does beside any other seqid. Whether the state is held, stale or
// bad, and its seqid current, old or ahead, is the service's to answer, never
// this function's (RFC 21 section 5.2 rules 1 and 3).
func stateRef(s stateid4, h vfs.Handle, changesData bool) (vfs.OpenRef, error) {
	switch s {
	case anonymousStateid:
		return vfs.Anonymous(h), nil
	case bypassStateid:
		// decision: all ones is refused where the operation changes data, a
		// WRITE or a SETATTR of size, though RFC 8881 section 8.2.3 treats it
		// as the anonymous stateid there too: it is the stateid that bypasses
		// share reservations and mandatory locks, so no change of data goes
		// through it. A SETATTR not setting size takes it as anonymous, as RFC
		// 8881 does. Overturned if a client is seen setting size or writing
		// under all ones.
		if changesData {
			return vfs.OpenRef{}, errBadStateid
		}
		return vfs.Anonymous(h), nil
	}
	var b [stateidSize]byte
	binary.BigEndian.PutUint32(b[:wire.XDRUnit], s.Seqid)
	copy(b[wire.XDRUnit:], s.Other[:])
	ref, err := vfs.DecodeStateID(b)
	if err != nil {
		return vfs.OpenRef{}, errBadStateid
	}
	ref.Handle = h
	return ref, nil
}

// setStateid makes fh r's current filehandle, as SetFH does, and the state
// ref names, which a member's service call returned, its current stateid, as
// every operation that returns a stateid does (RFC 8881 section 16.2.3.1.2).
// It answers the stateid4 the member's reply carries: ref spelled by pkg/vfs's
// codec, its seqid ref's Seq. A reference the codec cannot spell, which the
// service never returns, changes nothing and answers the fault.
func setStateid(r *core.Request, fh vfs.Handle, ref vfs.StateRef) (stateid4, error) {
	b, err := vfs.EncodeStateID(ref)
	if err != nil {
		return stateid4{}, fmt.Errorf("nfs4: the service returned a reference no stateid spells: %v", err)
	}
	s := stateid4{Seqid: binary.BigEndian.Uint32(b[:wire.XDRUnit])}
	copy(s.Other[:], b[wire.XDRUnit:])
	protocol.SetFH(r, fh)
	cur := &r.State.(*protocol.State).Cur
	cur.Stateid, cur.HasStateid = protocol.Stateid(s), true
	return s, nil
}
