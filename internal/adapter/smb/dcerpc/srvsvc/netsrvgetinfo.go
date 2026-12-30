package srvsvc

import (
	"context"
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The levels of server information served (MS-SRVS 2.2.4.40, 2.2.4.41).
const (
	levelServerName = 100
	levelServerType = 101
)

// serverArms are the levels a reply holds a pointer for, null on a failure:
// any other has no arm in the reply's union (MS-SRVS 2.2.3.7).
var serverArms = []uint32{
	100, 101, 102, 103, 502, 503, 599, 1005, 1010, 1016, 1017, 1018, 1107,
	1501, 1502, 1503, 1506, 1510, 1511, 1512, 1513, 1514, 1515, 1516, 1518, 1523, 1528, 1529, 1530,
	1533, 1534, 1535, 1536, 1538, 1539, 1540, 1541, 1542, 1543, 1544, 1545, 1546, 1547, 1548, 1549,
	1550, 1552, 1553, 1554, 1555, 1556,
}

// The software types a server states (MS-SRVS 2.2.2.7).
const (
	typeWorkstation  = 0x00000001
	typeServer       = 0x00000002
	typeDomainMember = 0x00000100
	typeNT           = 0x00001000
	typeServerNT     = 0x00008000
)

// srvGetInfoReply is the server's own information, or why there is none.
type srvGetInfoReply struct {
	level  uint32
	names  *vfs.ServerNames
	status uint32
}

func (m *srvGetInfoReply) EncodeWire(_ core.Version, out *resources.Buf) error {
	w := dcerpc.NewWriter(out)
	w.Uint32(m.level)
	if slices.Contains(serverArms, m.level) {
		w.Pointer(m.names != nil)
	}
	if m.names != nil {
		w.Uint32(dcerpc.PlatformNT)
		w.Pointer(true) // the name
		if m.level == levelServerType {
			w.Uint32(dcerpc.VersionMajor)
			w.Uint32(dcerpc.VersionMinor)
			w.Uint32(serverType(*m.names))
			w.Pointer(true) // the comment
		}
		w.String(m.names.Computer)
		if m.level == levelServerType {
			w.String("")
		}
	}
	w.Uint32(m.status)
	return w.Err()
}

func (*srvGetInfoReply) MaxWire(core.Version) int { return 0 } // unused: the endpoint measures the encoded reply
func (m *srvGetInfoReply) IsZero() bool           { return *m == srvGetInfoReply{} }

func serverType(n vfs.ServerNames) uint32 {
	t := uint32(typeWorkstation | typeServer | typeNT | typeServerNT)
	if n.Joined {
		t |= typeDomainMember
	}
	return t
}

func (s service) srvGetInfo(ctx context.Context, _ *core.Request, q dcerpc.LevelRequest) (srvGetInfoReply, error) {
	reply := srvGetInfoReply{level: q.Level}
	if q.Level != levelServerName && q.Level != levelServerType {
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
