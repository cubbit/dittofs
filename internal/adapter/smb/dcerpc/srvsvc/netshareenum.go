package srvsvc

import (
	"context"
	"errors"
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// enumLevels are the levels NetShareEnumAll serves, and enumArms those a
// request and a reply hold a pointer for: any other has no arm in their union
// (MS-SRVS 2.2.3.5).
var (
	enumLevels = []uint32{levelName, levelRemark, levelPath, levelFlags}
	enumArms   = []uint32{0, 1, 2, 501, 502, 503}
)

// ndrLong is the width of an NDR long and of a pointer, to which every
// structure and string of a list is aligned.
const ndrLong = 4

// enumEnvelope is the bytes of a reply around its entries: the level twice,
// as a value and as the union's tag, the container's pointer, the count, the
// array's pointer and its count, the total, the resume handle's pointer and
// value, and the status.
const enumEnvelope = 10 * ndrLong

var (
	errTag     = errors.New("srvsvc: a union whose tag is not its level")
	errEntries = errors.New("srvsvc: an enumeration asked with entries in it")
)

type shareEnumRequest struct {
	level     uint32
	preferred uint32 // the most bytes of entries the client would have
	resume    uint32 // the index of the first share wanted
	resumes   bool   // the client sent a resume handle, and takes one back
	room      int    // the longest reply, set by boundShareEnum
}

// DecodeWire reads the arguments up to a level with no arm, past which their
// layout is unknown and nothing is needed to refuse them.
//
// decision: entries sent in the request are refused, though the interface
// lets a client send some: they would mean nothing, and no client is known to.
func (m *shareEnumRequest) DecodeWire(b []byte, _ core.Version) (int, error) {
	r := dcerpc.NewReader(b)
	r.ServerName()
	m.level = r.Uint32()
	if tag := r.Uint32(); r.Err() == nil && tag != m.level {
		return 0, errTag
	}
	if !slices.Contains(enumArms, m.level) {
		return r.Len(), r.Err()
	}
	if r.Pointer() {
		entries := r.Uint32()
		if r.Pointer() {
			entries |= r.Uint32()
		}
		if entries != 0 {
			return 0, errEntries
		}
	}
	m.preferred = r.Uint32()
	if m.resumes = r.Pointer(); m.resumes {
		m.resume = r.Uint32()
	}
	return r.Len(), r.Err()
}

// boundShareEnum gives the list the room its pipe has left.
func boundShareEnum(_ *core.Request, q *shareEnumRequest, room int) (int, bool) {
	q.room = room
	return room, room >= enumEnvelope
}

type shareEnumReply struct {
	level   uint32
	shares  []vfs.ShareInfo
	total   uint32 // the shares from the resume handle on
	resume  uint32
	resumes bool
	status  uint32
}

// EncodeWire writes a refused call's container too, with no entries: it is the
// client's own argument, sent to be filled.
func (m *shareEnumReply) EncodeWire(_ core.Version, out *resources.Buf) error {
	w := dcerpc.NewWriter(out)
	w.Uint32(m.level)
	w.Uint32(m.level)
	if slices.Contains(enumArms, m.level) {
		w.Pointer(true)
		w.Count(len(m.shares))
		w.Pointer(len(m.shares) > 0)
	}
	if len(m.shares) > 0 {
		w.Count(len(m.shares))
		for _, sh := range m.shares {
			writeFields(w, m.level, sh)
		}
		for _, sh := range m.shares {
			writeStrings(w, m.level, sh)
		}
	}
	w.Uint32(m.total)
	w.Pointer(m.resumes)
	if m.resumes {
		w.Uint32(m.resume)
	}
	w.Uint32(m.status)
	return w.Err()
}

func (*shareEnumReply) MaxWire(core.Version) int { return 0 } // unused: boundShareEnum bounds the reply
func (m *shareEnumReply) IsZero() bool {
	return m.shares == nil && m.level|m.total|m.resume|m.status == 0
}

// list is the answer of the service to a Write's first enumeration, which answers
// the others of that Write too, a refusal as much as shares. The next Write asks
// again, so that a change of a share or of its policy shows then. A Write's calls
// are one caller's, so the list is no other's.
//
// decision: its bytes are charged to nobody, where RFC 24 §3.3 charges an
// answer built beside the reply's buffer. It is as long as the installation's
// shares, and a pipe has one at most, while its Write runs. Overturned if a
// service answers a list that a client can make longer.
type list struct {
	asked  bool
	shares []vfs.ShareInfo
	err    error
}

// shareEnumAll lists the shares the caller is listed, from the resume handle
// on, as many as the client and the pipe have room for. The handle is the
// index of the next share, so a share made or removed between two calls may be
// missed or repeated.
//
// decision: a guest is refused levels 2 and 501 as a null session is, having
// proved as little. Overturned by a client that signs in as a guest and needs
// either.
func (s service) shareEnumAll(ctx context.Context, r *core.Request, q shareEnumRequest) (shareEnumReply, error) {
	reply := shareEnumReply{level: q.level, resume: q.resume, resumes: q.resumes}
	switch {
	case !slices.Contains(enumLevels, q.level):
		reply.status = dcerpc.StatusInvalidLevel
		return reply, nil
	case (q.level == levelPath || q.level == levelFlags) && keyless(r.Call):
		reply.status = dcerpc.StatusAccessDenied
		return reply, nil
	}
	all := r.State.(*list)
	if !all.asked {
		all.shares, all.err = s.svc.ListShares(ctx, r.Call, "")
		all.asked = true
	}
	if all.err != nil {
		reply.status = dcerpc.StatusInternalError
		return reply, nil
	}
	left := all.shares[min(int64(q.resume), int64(len(all.shares))):]
	reply.shares = left[:fitting(left, q)]
	reply.total = uint32(len(left)) //nolint:gosec // an installation's shares, far below 1<<32
	switch {
	case len(reply.shares) == len(left):
		reply.resume = 0
	case len(reply.shares) == 0:
		return shareEnumReply{}, core.ErrReplyTooBig // the client can read the replies before it, and ask again
	default:
		reply.resume = q.resume + uint32(len(reply.shares)) //nolint:gosec // at most the shares there are
		reply.status = dcerpc.StatusMoreData
	}
	return reply, nil
}

// fitting is how many of shares fit q's preferred length and its room.
//
// decision: one share is listed however small the preferred length, so a
// client that resumes with the same length always moves on. Overturned by a
// client that needs the length held to.
func fitting(shares []vfs.ShareInfo, q shareEnumRequest) int {
	used := 0
	for i, sh := range shares {
		w := dcerpc.NewWriter(new(resources.Buf)) // which counts
		writeFields(w, q.level, sh)
		writeStrings(w, q.level, sh)
		used += (w.Len() + ndrLong - 1) &^ (ndrLong - 1)
		if used > q.room-enumEnvelope || i > 0 && int64(used) > int64(q.preferred) {
			return i
		}
	}
	return len(shares)
}
