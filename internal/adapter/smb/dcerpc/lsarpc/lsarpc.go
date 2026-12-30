// Package lsarpc serves the calls of the local security authority with which a
// client's security tab shows names for SIDs, and finds the SIDs of names
// (MS-LSAT, and MS-LSAD for the policy they are made on).
package lsarpc

import (
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/dcerpc"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The calls served, by opnum (MS-LSAT 3.1.4, MS-LSAD 3.1.4).
const (
	opClose        = 0
	opOpenPolicy   = 6
	opLookupSids   = 15
	opOpenPolicy2  = 44
	opLookupSids2  = 57
	opLookupNames3 = 68
	opOpenPolicy3  = 130
)

// The statuses the calls answer (MS-ERREF 2.3.1).
const (
	statusSuccess          = 0x00000000
	statusSomeNotMapped    = 0x00000107
	statusInvalidParameter = 0xC000000D
	statusAccessDenied     = 0xC0000022
	statusNoneMapped       = 0xC0000073
	statusNotSupported     = 0xC00000BB
	statusInternalError    = 0xC00000E5
)

// errContext is a policy handle the pipe did not give, or whose opens are all
// closed, and faultContextMismatch the fault that answers it (C706 appendix E).
var errContext = errors.New("lsarpc: a policy handle this pipe did not give")

const faultContextMismatch = 0x1C00001A // nca_s_fault_context_mismatch

// service answers the calls from svc and keeps nothing of its answers.
type service struct{ svc vfs.Service }

// New is the local security authority over svc.
func New(svc vfs.Service) dcerpc.Interface {
	s := service{svc}
	return dcerpc.Interface{
		Pipe:  "lsarpc",
		ID:    dcerpc.UUID{D1: 0x12345778, D2: 0x1234, D3: 0xabcd, D4: [8]byte{0xef, 0x00, 0x01, 0x23, 0x45, 0x67, 0x89, 0xab}},
		State: func(c dcerpc.Client) any { return &policy{client: c} },
		Table: core.NewOpTable(dcerpc.ErrorTable(core.ErrorRow{Err: errContext, Status: faultContextMismatch}), false,
			core.Row(opClose, "Close", core.NeedsNothing, closePolicy),
			core.Row(opOpenPolicy, "OpenPolicy", core.NeedsNothing, openPolicy),
			core.Row(opLookupSids, "LookupSids", core.NeedsNothing, s.lookupSids),
			core.Row(opOpenPolicy2, "OpenPolicy2", core.NeedsNothing, openPolicy2),
			core.Row(opLookupSids2, "LookupSids2", core.NeedsNothing, s.lookupSids2),
			core.Row(opLookupNames3, "LookupNames3", core.NeedsNothing, s.lookupNames3),
			core.Row(opOpenPolicy3, "OpenPolicy3", core.NeedsNothing, openPolicy3),
		),
	}
}
