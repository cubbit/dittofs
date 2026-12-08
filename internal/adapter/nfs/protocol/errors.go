package protocol

import (
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// ErrNotOnlyOp is a COMPOUND whose first operation, one that may begin a
// COMPOUND alone, shares it with another operation: NFS4ERR_NOT_ONLY_OP
// (RFC 8881 sections 18.35.4 and 18.36.4).
var ErrNotOnlyOp = errors.New("nfs4: a first operation that must be alone")

// ErrorTable is a program's error table at fault: a procedure its table lacks
// answered PROC_UNAVAIL, arguments that do not decode GARBAGE_ARGS, a
// security flavour the share refuses, answered AUTH_ERROR AUTH_TOOWEAK; and
// ErrMoved and ErrDraining with no reply at all: an error is final to the
// application, and an unanswered request is replayed after the reconnect (RFC
// 20 section 3.1).
// ErrNotLast, ErrTooManyPending and ErrCancelled never reach NFS, which parks
// and holds nothing, and ErrLogonFailure is met only by an RPCSEC_GSS
// context's creation, which runs no operation: all four are mapped to the
// fault should one arrive, as are ErrNotNegotiated, ErrNoSession and ErrNoTree,
// which no route here needs. ErrExpired, a ticket that ended after the call's
// header verified, is rejected RPCSEC_GSS_CTXPROBLEM. Any other error is the
// fault too (RFC 21 sections 10 and 11.5).
//
// rows are the program's own beyond those. Only the NFSv3 family's tables
// (NFSv3, MOUNT, NLM and NSM) are built here; NFSv4 keeps its own two, since
// its security refusal is NFS4ERR_WRONGSEC, not AUTH_TOOWEAK (RFC 21 section
// 11.5).
func ErrorTable(fault core.Status, rows ...core.ErrorRow) *core.ErrorTable {
	return core.NewErrorTable(fault, append([]core.ErrorRow{
		{
			Err:    core.ErrNotSupported,
			Status: core.Status(wire.StatusAccept | wire.AcceptProcUnavail),
		},
		{Err: core.ErrDecode, Status: core.Status(wire.StatusAccept | wire.AcceptGarbageArgs)},
		{Err: core.ErrMoved, NoReply: true},
		{Err: core.ErrDraining, NoReply: true},
		// decision: a flavour the share refuses is answered AUTH_ERROR
		// AUTH_TOOWEAK, not knfsd's NFS3ERR_ACCES: applications see EACCES
		// either way, and the difference is the line Linux logs, which names
		// the flavour as the cause rather than the file's permissions, and
		// that diagnostic is the whole reason for the choice (RFC 21 section
		// 10). Revisit if a supported NFSv3 client is shown to handle
		// AUTH_TOOWEAK worse than NFS3ERR_ACCES.
		{Err: vfs.ErrWrongSecurity, Status: core.Status(wire.StatusAuth | wire.AuthTooWeak)},
		{Err: core.ErrNotLast, Status: fault},
		{Err: core.ErrTooManyPending, Status: fault},
		{Err: core.ErrCancelled, Status: fault},
		{Err: vfs.ErrLogonFailure, Status: fault},
		// decision: a credential that ended after the call's header verified
		// rejects the RPC RPCSEC_GSS_CTXPROBLEM, as an expired context is
		// answered at unwrap (RFC 21 section 10): the call is one procedure,
		// refused before it runs, so the client renews its context and
		// resends with nothing run twice. Revisit if a family program ever
		// refuses a call after part of it ran.
		{Err: core.ErrExpired, Status: core.Status(wire.StatusAuth | wire.AuthCtxProblem)},
		// decision: no route of these programs needs a negotiation, a
		// session or a tree, since every route resolves its credential and
		// nothing negotiates, so these three are never met and answer the
		// fault, as a failed logon does. Revisit if a family program gains a
		// procedure that needs one.
		{Err: core.ErrNotNegotiated, Status: fault},
		{Err: core.ErrNoSession, Status: fault},
		{Err: core.ErrNoTree, Status: fault},
	}, rows...)...)
}

// FamilyReceives is what core hands every table of the NFSv3 family, and the
// control table, beyond its handlers' own errors: an operation the table
// lacks or an operator switched off, arguments that do not decode, the drain's
// two refusals, a credential that ended after its header verified, and a reply
// reservation that waited past its deadline (RFC 20 sections 4.5 and 7.3).
//
// decision: the family's tables are not handed core's other refusals.
// ErrVersion, ErrNotNegotiated, ErrNoSession, ErrNoTree, ErrNoFH and
// ErrTooLong come from a row's versions or needs, or a compound row, and every
// row of these tables serves the one version Route routes to it, needs
// nothing and has no members, which the totality test asserts; ErrNotLast,
// ErrTooManyPending and ErrCancelled from a hold or a park, which NFS never
// makes; ErrReplyTooBig from a reply past the reply pool's ceiling, which no
// reply of MOUNT, NLM, NSM or the control procedures nears, so only NFSv3's
// READ and READDIR add it. Overturned if a family table gains a row that needs
// or holds, or a reply whose bound can pass the pool's floor.
func FamilyReceives() []error {
	return []error{
		core.ErrNotSupported, core.ErrDecode, core.ErrMoved, core.ErrDraining, core.ErrExpired,
		&vfs.Delay{Cause: vfs.DelayResources},
	}
}
