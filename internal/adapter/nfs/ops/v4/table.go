package v4

import (
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
)

// The operation codes that bound what some minor version defines: NFSv4.0's
// first, ACCESS (RFC 7530 section 16), through the last of NFSv4.2's,
// REMOVEXATTR (RFC 8276 section 8.4), with NFSv4.1's (RFC 8881 section 18) and
// NFSv4.2's (RFC 7862 section 15) between; and OP_ILLEGAL, whose row answers
// every other code.
const (
	opFirst   = 3     // OP_ACCESS
	opLast    = 75    // OP_REMOVEXATTR
	opIllegal = 10044 // OP_ILLEGAL

	opAccess          = 3  // OP_ACCESS
	opGetAttr         = 9  // OP_GETATTR
	opGetFH           = 10 // OP_GETFH
	opLookup          = 15 // OP_LOOKUP
	opLookupp         = 16 // OP_LOOKUPP
	opPutFH           = 22 // OP_PUTFH
	opPutPubFH        = 23 // OP_PUTPUBFH
	opPutRootFH       = 24 // OP_PUTROOTFH
	opRenew           = 30 // OP_RENEW
	opRestoreFH       = 31 // OP_RESTOREFH
	opSaveFH          = 32 // OP_SAVEFH
	opSecInfo         = 33 // OP_SECINFO
	opSetAttr         = 34 // OP_SETATTR
	opSetClientID     = 35 // OP_SETCLIENTID
	opSetClientIDConf = 36 // OP_SETCLIENTID_CONFIRM
	opExchangeID      = 42 // OP_EXCHANGE_ID
	opCreateSession   = 43 // OP_CREATE_SESSION
	opSecInfoNoName   = 52 // OP_SECINFO_NO_NAME
	opSequence        = 53 // OP_SEQUENCE
	opReclaimComplete = 58 // OP_RECLAIM_COMPLETE
)

// lastMinor is the highest minor version the table serves: NFSv4.2.
const lastMinor = 2

// maxOps is the compound cap: a COMPOUND of more operations is refused whole,
// before any of them runs (RFC 20 section 4.3, RFC 21 section 11.5).
//
// decision: the cap is 128 operations, above every compound a supported
// client was seen to send; a session granted fewer is refused at its
// SEQUENCE, not here. The ceiling: a client that sends more is refused whole,
// NFS4ERR_TOO_MANY_OPS, or NFS4ERR_RESOURCE over NFSv4.0. Raise it when a
// client is seen sending more.
const maxOps = 128

// Table is NFS version 4's one table, labelled nfs4, for every minor version:
// its NULL, procedure 0, and its COMPOUND row, procedure 1, whose members'
// table holds each operation as a row naming the minor versions it serves,
// ILLEGAL among them (RFC 20 section 4.8, RFC 5531 section 9). A procedure
// the table lacks is PROC_UNAVAIL.
func Table(h *Handlers) *core.OpTable {
	nullRow := from(0, core.Row[void, void](0, "NULL", core.NeedsNothing, null))
	putFHRow := from(0, core.Row[putfhArgs, void](opPutFH, "PUTFH", core.NeedsNothing, putFH,
		core.Hooks[putfhArgs]{Handle: putFHHandle}))
	putFHRow.Role = core.RoleContext
	getattrRow := from(0, core.Row[getattrArgs, getattrRes](opGetAttr, "GETATTR", core.NeedsFH, h.getattr,
		core.Hooks[getattrArgs]{Bound: getattrBound}))
	getattrRow.Role = core.RoleContext
	sequenceRow := from(1, core.Row[sequenceArgs, sequenceRes](opSequence, "SEQUENCE", core.NeedsNothing, h.Sequence))
	sequenceRow.Cacheable = true
	sequenceRow.Role = core.RoleContext
	setAttrRow := from(0, core.Row[setattrArgs, setattrRes](opSetAttr, "SETATTR", core.NeedsFH, h.setattr))
	setAttrRow.Cacheable = true
	reclaimCompleteRow := from(1, core.Row[reclaimCompleteArgs, reclaimCompleteRes](opReclaimComplete, "RECLAIM_COMPLETE", core.NeedsSession, h.ReclaimComplete))
	reclaimCompleteRow.Cacheable = true
	// decision: SETCLIENTID is an NFSv4.0 operation, and NFSv4.1 replaced it with
	// EXCHANGE_ID (RFC 8881 section 18.35), so a COMPOUND at minor version 1
	// that carries it is NFS4ERR_NOTSUPP, which its handler answers; at minor
	// version 2 it is NFS4ERR_OP_ILLEGAL, from the row's versions, as any
	// operation the minor version does not define. Overturned by a minor
	// version of NFSv4.1 that RFC 8881 says serves SETCLIENTID.
	setClientIDRow := from(0, core.Row[setClientIDArgs, setClientIDRes](opSetClientID, "SETCLIENTID", core.NeedsNothing, h.SetClientID))
	setClientIDRow.Versions.Last = 1
	setClientIDConfirmRow := from(0, core.Row[setClientIDConfirmArgs, setClientIDConfirmRes](opSetClientIDConf, "SETCLIENTID_CONFIRM", core.NeedsNothing, h.SetClientIDConfirm))
	setClientIDConfirmRow.Versions.Last = 1
	// decision: RENEW is an NFSv4.0 operation too, which NFSv4.1 replaced by
	// SEQUENCE's renewal, so it answers as SETCLIENTID does at each minor
	// version. It is served while the node drains, so a client that holds its
	// lease through the drain reads where the share went (RFC 21 section 7.4).
	// Overturned by a minor version of NFSv4.1 that RFC 8881 says serves RENEW.
	renewRow := from(0, core.Row[renewArgs, renewRes](opRenew, "RENEW", core.NeedsNothing, h.Renew))
	renewRow.Versions.Last = 1
	renewRow.Role = core.RoleContext
	members := core.NewOpTable(memberErrors(), false,
		from(0, core.Row[illegalArgs, illegalRes](opIllegal, "ILLEGAL", core.NeedsNothing, h.illegal)),
		putFHRow,
		from(0, core.Row[void, void](opPutRootFH, "PUTROOTFH", core.NeedsNothing, h.putRootFH)),
		from(0, core.Row[void, void](opPutPubFH, "PUTPUBFH", core.NeedsNothing, h.putPubFH)),
		from(0, core.Row[void, getfhRes](opGetFH, "GETFH", core.NeedsFH, getFH)),
		getattrRow,
		from(0, core.Row[void, void](opSaveFH, "SAVEFH", core.NeedsFH, saveFH)),
		from(0, core.Row[void, void](opRestoreFH, "RESTOREFH", core.NeedsNothing, restoreFH)),
		from(0, core.Row[lookupArgs, void](opLookup, "LOOKUP", core.NeedsFH, h.lookup)),
		from(0, core.Row[void, void](opLookupp, "LOOKUPP", core.NeedsFH, h.lookupp)),
		from(0, core.Row[secinfoArgs, secinfoRes](opSecInfo, "SECINFO", core.NeedsFH, h.secInfo)),
		from(1, core.Row[secinfoNoNameArgs, secinfoRes](opSecInfoNoName, "SECINFO_NO_NAME", core.NeedsFH, h.secInfoNoName)),
		from(0, core.Row[accessArgs, accessRes](opAccess, "ACCESS", core.NeedsFH, h.access)),
		setAttrRow,
		from(1, core.Row[exchangeIDArgs, exchangeIDRes](opExchangeID, "EXCHANGE_ID", core.NeedsNothing, h.ExchangeID)),
		from(1, core.Row[createSessionArgs, createSessionRes](opCreateSession, "CREATE_SESSION", core.NeedsNothing, h.CreateSession)),
		sequenceRow,
		reclaimCompleteRow,
		setClientIDRow,
		setClientIDConfirmRow,
		renewRow,
	)
	members.ReadOp, members.EncodeResult = readOp, encodeResult
	t := core.NewOpTable(compoundErrors(), false, nullRow, &core.Op{
		Code:       wire.ProcCompound,
		Name:       "COMPOUND",
		Versions:   core.Range{First: 0, Last: lastMinor},
		Needs:      core.NeedsNothing,
		Decode:     decodeCompound,
		Members:    members,
		MaxMembers: maxOps,
	})
	t.Protocol = "nfs4"
	return t
}

// from has op serve the minor versions from first through the last the table
// serves, as RFC 7530 section 16, RFC 8881 section 18 and RFC 7862 section 15
// define each operation from one minor version on, and returns it.
func from(first core.Version, op *core.Op) *core.Op {
	op.Versions = core.Range{First: first, Last: lastMinor}
	return op
}

// argop is nfs_argop4's head: a member's operation code.
type argop struct {
	Op uint32
}

// resultHead is nfs_resop4's head: a member's operation code and its status.
type resultHead struct {
	Op     uint32
	Status uint32
}

// defined reports whether some minor version defines op.
func defined(op uint32) bool { return opFirst <= op && op <= opLast || op == opIllegal }

// readOp reads a member's operation code, nfs_argop4's argop: a code some
// minor version defines as itself, any other as OP_ILLEGAL, whose row takes
// the rest of the COMPOUND.
//
// decision: readOp reads no minor version, so a code some minor version
// defines reaches its row, whose Versions refuses it under another, ErrVersion,
// which the members' table answers NFS4ERR_OP_ILLEGAL, as it answers ILLEGAL.
// A defined code no row holds yet is ErrNotSupported, NFS4ERR_NOTSUPP, under
// every minor version, until its row lands with its Versions. Overturned if a
// client is seen relying on NFS4ERR_OP_ILLEGAL for such a code.
func readOp(b []byte) (uint32, int, error) {
	var a argop
	n, err := a.DecodeWire(b, 0)
	if err != nil {
		return 0, 0, err
	}
	if !defined(a.Op) {
		a.Op = opIllegal
	}
	return a.Op, n, nil
}

// encodeResult writes a member's result head, nfs_resop4's resop and its
// status: OP_ILLEGAL for an NFS4ERR_OP_ILLEGAL status, so the client reads
// ILLEGAL's result whether the code was undefined or refused under its minor
// version, and for a code no minor version defines, the 0 core passes for a
// code it could not read among them, so a result never names an operation
// that does not exist.
//
// decision: core writes the row's own reply after this head, so a member a
// row's Versions refuses is answered OP_ILLEGAL followed by that row's fail
// arm, which is ILLEGAL4res only while the zero value, the fail arm, of every
// reply a row's Versions can refuse encodes nothing beside a status that does
// not select an arm. Every such nfs_resop4 holds it today; SETATTR4res, whose
// fail arm is an empty attrsset, is served from NFSv4.0, so no Versions
// refuses it. Overturned by a row from a later minor version whose zero reply
// writes bytes, which its own failure vectors show; such a row would need
// core to skip the reply under NFS4ERR_OP_ILLEGAL.
func encodeResult(out *resources.Buf, op uint32, s core.Status, v core.Version) error {
	if s == core.Status(wire.NFS4ErrOpIllegal) || !defined(op) {
		op = opIllegal
	}
	return (&resultHead{Op: op, Status: uint32(s)}).EncodeWire(v, out)
}
