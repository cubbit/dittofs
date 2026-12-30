// Package srvsvc serves the server service's calls a client browses a server
// with (MS-SRVS): its shares, and its name.
package srvsvc

import (
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The calls served, by opnum (MS-SRVS 3.1.4).
const (
	opShareEnumAll = 15
	opShareGetInfo = 16
	opSrvGetInfo   = 21
)

// service answers the calls from svc and keeps nothing of its answers but, for as
// long as a Write runs, its list.
type service struct{ svc vfs.Service }

// New is the server service over svc.
func New(svc vfs.Service) dcerpc.Interface {
	s := service{svc}
	return dcerpc.Interface{
		Pipe:  "srvsvc",
		ID:    dcerpc.UUID{D1: 0x4b324fc8, D2: 0x1670, D3: 0x01d3, D4: [8]byte{0x12, 0x78, 0x5a, 0x47, 0xbf, 0x6e, 0xe1, 0x88}},
		Major: 3,
		State: func(dcerpc.Client) any { return new(list) },
		Wrote: func(state any) { *state.(*list) = list{} },
		Table: core.NewOpTable(dcerpc.ErrorTable(), false,
			core.Row(opShareEnumAll, "NetShareEnumAll", core.NeedsNothing, s.shareEnumAll, core.Hooks[shareEnumRequest]{Bound: boundShareEnum}),
			core.Row(opShareGetInfo, "NetShareGetInfo", core.NeedsNothing, s.shareGetInfo),
			core.Row(opSrvGetInfo, "NetSrvGetInfo", core.NeedsNothing, s.srvGetInfo),
		),
	}
}

// keyless reports a caller that proved nothing: a null or a guest session's.
func keyless(c vfs.Call) bool { return c.Identity.Proof < vfs.ProofSecret }
