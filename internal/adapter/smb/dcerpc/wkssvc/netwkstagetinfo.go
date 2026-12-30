// Package wkssvc serves the workstation service's one call a client reads a
// server's name and domain with (MS-WKST).
package wkssvc

import (
	"context"
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// opWkstaGetInfo is NetrWkstaGetInfo's opnum (MS-WKST 3.2.4.1).
const opWkstaGetInfo = 0

// The levels served (MS-WKST 2.2.5.1, 2.2.5.2).
const (
	levelNames   = 100
	levelLanRoot = 101
)

// arms are the levels a reply holds a pointer for, null on a failure: any
// other has no arm in the reply's union (MS-WKST 2.2.4.1).
var arms = []uint32{100, 101, 102, 502, 1013, 1018, 1046}

// service answers the call from svc and keeps nothing of its answers.
type service struct{ svc vfs.Service }

// New is the workstation service over svc.
func New(svc vfs.Service) dcerpc.Interface {
	return dcerpc.Interface{
		Pipe:  "wkssvc",
		ID:    dcerpc.UUID{D1: 0x6bffd098, D2: 0xa112, D3: 0x3610, D4: [8]byte{0x98, 0x33, 0x46, 0xc3, 0xf8, 0x7e, 0x34, 0x5a}},
		Major: 1,
		Table: core.NewOpTable(dcerpc.ErrorTable(), false,
			core.Row(opWkstaGetInfo, "NetWkstaGetInfo", core.NeedsNothing, service{svc}.wkstaGetInfo)),
	}
}

// wkstaGetInfoReply is the server's name and domain, or why there are none.
type wkstaGetInfoReply struct {
	level  uint32
	names  *vfs.ServerNames
	status uint32
}

func (m *wkstaGetInfoReply) EncodeWire(_ core.Version, out *resources.Buf) error {
	w := dcerpc.NewWriter(out)
	w.Uint32(m.level)
	if slices.Contains(arms, m.level) {
		w.Pointer(m.names != nil)
	}
	if m.names != nil {
		w.Uint32(dcerpc.PlatformNT)
		w.Pointer(true) // the computer's name
		w.Pointer(true) // the domain
		w.Uint32(dcerpc.VersionMajor)
		w.Uint32(dcerpc.VersionMinor)
		if m.level == levelLanRoot {
			w.Pointer(false) // the LANMAN root, always null (MS-WKST 3.2.4.1)
		}
		w.String(m.names.Computer)
		w.String(m.names.Domain)
	}
	w.Uint32(m.status)
	return w.Err()
}

func (*wkstaGetInfoReply) MaxWire(core.Version) int { return 0 } // unused: the endpoint measures the encoded reply
func (m *wkstaGetInfoReply) IsZero() bool           { return *m == wkstaGetInfoReply{} }

func (s service) wkstaGetInfo(ctx context.Context, _ *core.Request, q dcerpc.LevelRequest) (wkstaGetInfoReply, error) {
	reply := wkstaGetInfoReply{level: q.Level}
	if q.Level != levelNames && q.Level != levelLanRoot {
		reply.status = dcerpc.StatusInvalidLevel
		return reply, nil
	}
	names, err := s.svc.ServerNames(ctx)
	if err != nil {
		reply.status = dcerpc.StatusInternalError
		return reply, nil
	}
	reply.names = &names
	return reply, nil
}
