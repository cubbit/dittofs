package ioctl

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
)

// Refused is a control code this server does not serve. It names an open as
// one served does, so a FileId that names none is answered that first
// (MS-SMB2 3.3.5.15).
var Refused = Row{Names: Any, Run: refuse}

// ErrNoReferral is a client that asks where a DFS path leads.
var ErrNoReferral = errors.New("smb: a DFS referral, which this server gives none of")

// refused is the control codes that are always refused (RFC 22 §10, Appendix
// F), and those not served yet that name no open, which a code with no row is
// taken to.
var refused = map[uint32]Row{
	// The server is not DFS capable (MS-SMB2 3.3.5.15.2).
	0x00060194: {Names: Nothing, Run: noReferral}, // FSCTL_DFS_GET_REFERRALS
	0x000601B0: {Names: Nothing, Run: noReferral}, // FSCTL_DFS_GET_REFERRALS_EX

	0x001401FC: {Names: Nothing, Run: refuse}, // FSCTL_QUERY_NETWORK_INTERFACE_INFO
	0x00110018: {Names: Nothing, Run: refuse}, // FSCTL_PIPE_WAIT

	// No call turns a file into a symbolic link or back, and a delete and a
	// create in its place would be another file.
	0x000900A4: Refused, // FSCTL_SET_REPARSE_POINT
	0x000900AC: Refused, // FSCTL_DELETE_REPARSE_POINT

	0x00094264: Refused, // FSCTL_OFFLOAD_READ
	0x00098268: Refused, // FSCTL_OFFLOAD_WRITE
	0x001401D4: Refused, // FSCTL_LMR_REQUEST_RESILIENCY
	0x0009C040: Refused, // FSCTL_SET_COMPRESSION
	0x00098208: Refused, // FSCTL_FILE_LEVEL_TRIM
	0x0009027C: Refused, // FSCTL_GET_INTEGRITY_INFORMATION
	0x0009C280: Refused, // FSCTL_SET_INTEGRITY_INFORMATION
	0x00090380: Refused, // FSCTL_SET_INTEGRITY_INFORMATION_EX
	0x00090300: Refused, // FSCTL_QUERY_SHARED_VIRTUAL_DISK_SUPPORT
	0x00090304: Refused, // FSCTL_SVHDX_SYNC_TUNNEL_REQUEST
	0x00090364: Refused, // FSCTL_SVHDX_ASYNC_TUNNEL_REQUEST
	0x00090098: Refused, // FSCTL_SET_OBJECT_ID
	0x000900BC: Refused, // FSCTL_SET_OBJECT_ID_EXTENDED
	0x000900A0: Refused, // FSCTL_DELETE_OBJECT_ID
}

func refuse(context.Context, *core.Request, Call) ([]byte, error) {
	return nil, core.ErrNotSupported
}

func noReferral(context.Context, *core.Request, Call) ([]byte, error) {
	return nil, ErrNoReferral
}
