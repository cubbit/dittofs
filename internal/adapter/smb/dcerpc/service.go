package dcerpc

import "github.com/cubbit/dittofs/internal/adapter/core"

// The Win32 statuses the server and the workstation service answer in their
// replies (MS-ERREF 2.2).
const (
	StatusSuccess          = 0
	StatusAccessDenied     = 5
	StatusInvalidParameter = 87
	StatusInvalidLevel     = 124
	StatusMoreData         = 234
	StatusInternalError    = 1359
)

// The system both services say the server runs: PLATFORM_ID_NT (MS-SRVS
// 2.2.2.6), at the version Samba states, so a client treats the two alike.
const (
	PlatformNT   = 500
	VersionMajor = 6
	VersionMinor = 1
)

// ServerName reads and drops the server name a call opens with.
//
// decision: the name is not compared with this server's. A client may reach
// the node by any name or address, and every name shows the same shares.
// Overturned if shares are ever scoped to a name.
func (r *Reader) ServerName() {
	if r.Pointer() {
		_ = r.String()
	}
}

// LevelRequest is the request of a call that takes only the level of the
// information to answer: NetSrvGetInfo and NetWkstaGetInfo.
type LevelRequest struct{ Level uint32 }

func (m *LevelRequest) DecodeWire(b []byte, _ core.Version) (int, error) {
	r := NewReader(b)
	r.ServerName()
	m.Level = r.Uint32()
	return r.Len(), r.Err()
}
