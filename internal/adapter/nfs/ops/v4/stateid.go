package v4

import (
	"context"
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
// the all-ones stateid where data changes, or a type its place does not take,
// anything but an open in LOCK's open_to_lock_owner4: NFS4ERR_BAD_STATEID,
// refused before any call (RFC 8881 sections 8.2.3 and 8.2.4, RFC 21 section
// 5.2).
var errBadStateid = errors.New("nfs4: a stateid that names no state")

// The special stateids, each matched by its seqid and other together (RFC
// 8881 section 8.2.3): the anonymous stateid, all zeros; the bypass stateid,
// all ones; NFSv4.1's current stateid, other zero and seqid one; and the
// invalid stateid, other zero and seqid all ones, which names nothing.
var (
	anonymousStateid = stateid4{}
	bypassStateid    = stateid4{Seqid: math.MaxUint32, Other: [12]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}}
	currentStateid   = stateid4{Seqid: 1}
	invalidStateid   = stateid4{Seqid: math.MaxUint32}
)

// openRef is the reference s names on r's current filehandle, for an
// operation that changes the file's data where changesData, a WRITE or a
// SETATTR of size, and for one that does not otherwise. From NFSv4.1 the
// current stateid stands for the one r's state holds, the stateid a member
// before it returned, with its seqid zeroed, so that it names the state at
// its current seqid whatever another compound made of it (held). Every other
// stateid is read as stateRef reads it.
func openRef(r *core.Request, s stateid4, changesData bool) (vfs.OpenRef, error) {
	s, err := held(r, s, false)
	if err != nil {
		return vfs.OpenRef{}, err
	}
	return stateRef(s, r.State.(*protocol.State).Cur.FH, changesData)
}

// openedRef is the open s names on r's current filehandle, for CLOSE,
// OPEN_DOWNGRADE and OPEN_CONFIRM, which act on an open itself: from NFSv4.1
// the current stateid stands for the one r's state holds with its seqid
// kept, as RFC 8881 section 8.2.3 substitutes it for CLOSE and
// OPEN_DOWNGRADE, so the open is judged at the seqid the member before
// returned. It is namedRef with the seqid kept.
func openedRef(r *core.Request, s stateid4) (vfs.OpenRef, error) {
	return namedRef(r, s, true)
}

// namedRef is the state s names on r's current filehandle, for an operation
// that acts on an open or a lock state itself, CLOSE, OPEN_DOWNGRADE,
// OPEN_CONFIRM, LOCK and LOCKU: the current stateid stands for the one r's
// state holds as held reads it, its seqid zeroed unless keepSeq; the anonymous
// and bypass stateids, which name no open, are errBadStateid, as is any
// stateid stateRef refuses. Whether the state the codec reads is an open or a
// lock state, held, stale or bad, is the service's to answer, but where the
// operation takes one type alone, as LOCK's new lock owner takes an open
// (lock).
func namedRef(r *core.Request, s stateid4, keepSeq bool) (vfs.OpenRef, error) {
	s, err := held(r, s, keepSeq)
	if err != nil {
		return vfs.OpenRef{}, err
	}
	if s == anonymousStateid || s == bypassStateid {
		return vfs.OpenRef{}, errBadStateid
	}
	return stateRef(s, r.State.(*protocol.State).Cur.FH, false)
}

// held is s, or from NFSv4.1, where s is the current stateid, the one r's
// state holds, its seqid zeroed unless keepSeq. It is errBadStateid where
// none is set or the one held is a special stateid: an all-zeros other, the
// anonymous or the invalid stateid's, is refused here, before zeroing would
// turn it into the anonymous stateid, and an all-ones other, the bypass
// stateid's, by its type tag, as stateRef refuses any (RFC 8881 section
// 8.2.3, RFC 21 section 5.2).
func held(r *core.Request, s stateid4, keepSeq bool) (stateid4, error) {
	if s != currentStateid || r.Version < from41.First {
		return s, nil
	}
	cur := r.State.(*protocol.State).Cur
	h := stateid4(cur.Stateid)
	if !cur.HasStateid || h.Other == anonymousStateid.Other {
		return stateid4{}, errBadStateid
	}
	if !keepSeq {
		h.Seqid = 0
	}
	return h, nil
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

// byHolder is the Resolve of an operation that presents a stateid and names
// no client: over NFSv4.0, which has no session, it marks the call to be
// judged as the holder of the state the stateid names, leaving the call's
// client to be set only from an owner a request names, so after an OPEN in
// the same COMPOUND the call is that OPEN's client's (RFC 21 section 5.2 rule
// 4, RFC 17 section 3.0); from NFSv4.1 the session's client is the call's.
func byHolder[A any](r *core.Request, _ *A) error {
	if r.Version < from41.First {
		r.Call.ByHolder = true
	}
	return nil
}

// ownerSeqs is the Seqs of a request its owner numbered seqid: the number
// over NFSv4.0, none from NFSv4.1, whose server ignores it (RFC 8881
// sections 18.2.3 and 18.18.3).
func ownerSeqs(v core.Version, seqid *uint32) vfs.Seqs {
	if v >= from41.First {
		return vfs.Seqs{}
	}
	return vfs.Seqs{Owner: seqid}
}

// refuseRef40 is refuse40 for an NFSv4.0 request presenting the reference
// ref, whose state names the owner q numbers: err, once Refuse has advanced
// that owner for it, or Refuse's own refusal in its place.
func (h *Handlers) refuseRef40(ctx context.Context, c vfs.Call, ref vfs.OpenRef, q vfs.Seqs, err error) error {
	if rerr := h.VFS.Refuse(ctx, c, ref, vfs.LockOwner{}, q, vfs.RefusedInvalid); rerr != nil {
		return rerr
	}
	return err
}

// revoked40 is err, the answer of r's call through ref, once over NFSv4.0 a
// revoke by an administrator has freed ref on its holder's behalf: NFSv4.0
// has no FREE_STATEID, so the stateid is answered NFS4ERR_ADMIN_REVOKED once
// and its next use NFS4ERR_BAD_STATEID (RFC 21 section 5.1). The FreeState
// is outside the one-call rule (RFC 20 section 4.3). It names the call's own
// client, so it is judged as the call that met the revoke was: by the holder
// where the call names no client, an operation naming only a stateid, and as
// the client it names otherwise, a LOCK's new lock owner's or an OPEN's
// before it in the COMPOUND. A call judged as another client than the holder
// meets NotYours, never the revoke, so it frees nothing of another client's.
// An anonymous reference names no state, so nothing is freed for it.
//
// decision: a FreeState that fails is not answered, the client told the
// revoke as the call met it; its next use of the stateid meets the revoke
// again and is freed then. Overturned if a client is seen answered
// NFS4ERR_ADMIN_REVOKED again for a stateid it was told was revoked.
func (h *Handlers) revoked40(ctx context.Context, r *core.Request, ref vfs.OpenRef, err error) error {
	if r.Version < from41.First && ref.Kind != vfs.RefAnonymous && errors.Is(err, &vfs.StateError{Kind: vfs.StateRevoked, Admin: true}) {
		_ = h.VFS.FreeState(ctx, r.Call, r.Call.Client, ref.State)
	}
	return err
}
