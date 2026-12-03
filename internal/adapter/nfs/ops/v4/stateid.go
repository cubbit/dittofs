package v4

import (
	"errors"
	"math"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// stateid4 is stateid4 (RFC 8881 section 3.3.12): a sequence ID and the
// server's other field.
type stateid4 struct {
	Seqid uint32
	Other [12]byte
}

// errBadStateid is a stateid that names no state this server could hold: a
// seqid beside an all-zeros or all-ones other that no special stateid has,
// the current stateid where none is set, where the one set is a special
// stateid, or under NFSv4.0, which has none, a type tag no stateid carries,
// or the all-ones stateid where data changes: NFS4ERR_BAD_STATEID, refused
// before any call (RFC 8881 section 8.2.3, RFC 21 section 5.2).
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
// before it returned, with its seqid zeroed, so that it names the state at
// its current seqid whatever another compound made of it. It is
// errBadStateid where none is set or the one held is a special stateid: an
// all-zeros other, the anonymous or the invalid stateid's, is refused here,
// before zeroing would turn it into the anonymous stateid, and an all-ones
// other, the bypass stateid's, by its type tag, as stateRef refuses any (RFC
// 8881 section 8.2.3, RFC 21 section 5.2). CLOSE and OPEN_DOWNGRADE, which
// RFC 8881 exempts from the zeroing, need the substitution without it. Every
// other stateid is read as stateRef reads it.
func openRef(r *core.Request, s stateid4, changesData bool) (vfs.OpenRef, error) {
	cur := r.State.(*protocol.State).Cur
	if s == currentStateid && r.Version >= from41.First {
		held := stateid4(cur.Stateid)
		if !cur.HasStateid || held.Other == anonymousStateid.Other {
			return vfs.OpenRef{}, errBadStateid
		}
		s = stateid4{Other: held.Other}
	}
	return stateRef(s, cur.FH, changesData)
}

// stateRef is the reference s names on h. The anonymous stateid is h's
// anonymous open, and so is the bypass stateid where the operation changes no
// data. Every other is the open, lock state or delegation pkg/vfs's codec
// reads from its seqid and other, its seqid and grace-instance bits with it, and h the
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
	ref, err := vfs.DecodeStateID(s.Seqid, s.Other)
	if err != nil {
		return vfs.OpenRef{}, errBadStateid
	}
	ref.Handle = h
	return ref, nil
}

// errUnspelled is a state the service returned that no stateid this server
// answers spells: the zero StateRef, which pkg/vfs's codec spells as the
// anonymous stateid, or one the codec refuses. It is the server's fault, so
// no row maps it: it is answered NFS4ERR_SERVERFAULT and logged at error
// level, as every error no row maps is (RFC 20 section 4.5).
var errUnspelled = errors.New("nfs4: a returned state no stateid spells")

// setStateid makes h r's current filehandle and the stateid pkg/vfs's codec
// spells for ref, its seqid included, r's current stateid, as every member
// that returns a stateid sets it, and answers that stateid for the reply
// (RFC 8881 section 16.2.3.1.2). It is errUnspelled, nothing set, for the
// zero StateRef and any the codec refuses; a member answering the special
// invalid stateid sets it by a path of its own.
func setStateid(r *core.Request, h vfs.Handle, ref vfs.StateRef) (stateid4, error) {
	if ref == (vfs.StateRef{}) {
		return stateid4{}, errUnspelled
	}
	seq, other, err := vfs.EncodeStateID(ref)
	if err != nil {
		return stateid4{}, errUnspelled
	}
	s := stateid4{Seqid: seq, Other: other}
	protocol.SetFH(r, h)
	cur := &r.State.(*protocol.State).Cur
	cur.Stateid, cur.HasStateid = protocol.Stateid(s), true
	return s, nil
}
