package srvsvc

import (
	"bytes"
	"context"
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// statusNoSuchShare is NERR_NetNameNotFound (MS-ERREF 2.2).
const statusNoSuchShare = 2310

// getInfoLevels are the levels NetShareGetInfo serves, and getInfoArms those
// a reply holds a pointer for, null on a failure: any other has no arm in the
// reply's union (MS-SRVS 2.2.3.6).
var (
	getInfoLevels = []uint32{levelName, levelRemark, levelPath, levelFlags, levelFlagsOnly}
	getInfoArms   = []uint32{0, 1, 2, 501, 502, 503, 1004, 1005, 1006, 1501}
)

type shareGetInfoRequest struct {
	name  string
	level uint32
}

func (m *shareGetInfoRequest) DecodeWire(b []byte, _ core.Version) (int, error) {
	r := dcerpc.NewReader(b)
	r.ServerName()
	m.name = r.String()
	m.level = r.Uint32()
	return r.Len(), r.Err()
}

// shareGetInfoReply is the share asked, or why there is none.
type shareGetInfoReply struct {
	level  uint32
	share  *vfs.ShareInfo
	status uint32
}

func (m *shareGetInfoReply) EncodeWire(_ core.Version, out *resources.Buf) error {
	w := dcerpc.NewWriter(out)
	w.Uint32(m.level)
	if slices.Contains(getInfoArms, m.level) {
		w.Pointer(m.share != nil)
	}
	if m.share != nil {
		writeFields(w, m.level, *m.share)
		writeStrings(w, m.level, *m.share)
	}
	w.Uint32(m.status)
	return nil
}

func (*shareGetInfoReply) MaxWire(core.Version) int { return 0 } // unused: the endpoint measures the encoded reply
func (m *shareGetInfoReply) IsZero() bool           { return *m == shareGetInfoReply{} }

// shareGetInfo answers one share of those the caller is listed, so a hidden
// one, or one that refuses the caller, is as unknown as one that does not
// exist.
//
// decision: a guest is refused level 2 as a null session is, having proved as
// little. Overturned by a client that signs in as a guest and needs it.
func (s service) shareGetInfo(ctx context.Context, r *core.Request, q shareGetInfoRequest) (shareGetInfoReply, error) {
	reply := shareGetInfoReply{level: q.level}
	switch {
	case q.name == "":
		reply.status = dcerpc.StatusInvalidParameter
		return reply, nil
	case !slices.Contains(getInfoLevels, q.level):
		reply.status = dcerpc.StatusInvalidLevel
		return reply, nil
	case q.level == levelPath && keyless(r.Call):
		reply.status = dcerpc.StatusAccessDenied
		return reply, nil
	}
	shares, err := s.svc.ListShares(ctx, r.Call)
	if err != nil {
		reply.status = dcerpc.StatusInternalError
		return reply, nil
	}
	name := vfs.FoldUpcase.Fold([]byte(q.name)) // the fold share names are unique under
	i := slices.IndexFunc(shares, func(sh vfs.ShareInfo) bool {
		return bytes.Equal(vfs.FoldUpcase.Fold([]byte(sh.Name)), name)
	})
	if i < 0 {
		reply.status = statusNoSuchShare
		return reply, nil
	}
	reply.share = &shares[i]
	return reply, nil
}
