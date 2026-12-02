// Package v4 is NFSv4's operations: the one table every minor version shares,
// its COMPOUND row and the members' table each operation is a row of (RFC 20
// section 4.8, RFC 21 section 11).
package v4

//go:generate go run ../../wire/gen -o codec_gen.go -types codec_types_gen_test.go access.go acl.go attrs.go commit.go compound.go create.go create_session.go deallocate.go exchange_id.go getattr.go getfh.go illegal.go link.go lookup.go null.go putfh.go read.go readlink.go reclaim_complete.go remove.go rename.go renew.go secinfo.go seek.go sequence.go setattr.go setclientid.go setclientid_confirm.go stateid.go table.go verify.go write.go

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Handlers is what NFSv4's handlers share: the service every operation calls,
// and the constructor of the callbacks value Connect registers per client.
type Handlers struct {
	VFS vfs.Service
	// Callbacks is set by nfs.New; the value Connect registers.
	Callbacks func(cl vfs.ClientID, p vfs.Protocol) vfs.Callbacks
	// Sessions holds the proposals EXCHANGE_ID answered until their confirm.
	Sessions *protocol.Sessions
	// Server is what EXCHANGE_ID names the node by.
	Server Server
}

// Server is the installation's ID and this node's ID, which EXCHANGE_ID
// answers as the server owner and scope (RFC 21 section 3.3).
type Server struct {
	Installation [16]byte
	Node         [16]byte
}

// unsupported answers every operation a minor version defines that this
// server does not serve, OPENATTR, DELEGPURGE, SET_SSV, the layout and device
// operations, ALLOCATE, COPY_NOTIFY, IO_ADVISE and WRITE_SAME, with its error,
// mapped NFS4ERR_NOTSUPP (RFC 21 sections 3.3, 8.2 and 9.3, Appendices B to
// D). Its arguments, never read, are ILLEGAL's:
// every byte left in the COMPOUND.
func (h *Handlers) unsupported(context.Context, *core.Request, illegalArgs) (void, error) {
	return void{}, errNotSupp
}
