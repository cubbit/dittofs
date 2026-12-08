// Package wire is NFS's codecs: the record mark RFC 5531 section 11 writes, the
// call section 9 carries, the AUTH_SYS credential Appendix A defines, and the
// replies section 9.2 answers with. It holds no state, does no I/O, and reads
// no clock (RFC 20 section 2.5).
package wire

// The programs and the versions NFS serves, MOUNT, NLM and NSM being NFS
// version 3's auxiliary programs, and the procedure whose calls carry more
// than a header (RFC 5531 Appendix A, RFC 21 sections 2.1 and 2.2).
const (
	ProgNFS   uint32 = 100003
	ProgMount uint32 = 100005
	ProgNLM   uint32 = 100021
	ProgNSM   uint32 = 100024

	VersNFS3   uint32 = 3
	VersNFS4   uint32 = 4
	VersMount3 uint32 = 3
	VersNLM4   uint32 = 4
	VersNSM1   uint32 = 1

	ProcCompound uint32 = 1
)

// The procedures whose results open with a status, or with NLM's cookie and
// then a status, which AppendStatus writes:
// MOUNT's MNT (RFC 1813 Appendix I); NLM version 4's TEST through GRANTED and
// SHARE through NM_LOCK (RFC 1813 section 6.2); and NSM's SM_STAT and SM_MON.
// SM_NOTIFY is the call a restarted host's status monitor makes (X/Open
// XNFS's status monitor protocol).
const (
	ProcMountMnt   uint32 = 1
	ProcNLMTest    uint32 = 1
	ProcNLMGranted uint32 = 5
	ProcNLMShare   uint32 = 20
	ProcNLMNMLock  uint32 = 22
	ProcNSMStat    uint32 = 1
	ProcNSMMon     uint32 = 2
	ProcNSMNotify  uint32 = 6
)

// The nfsstat3 values, every status an NFSv3 procedure's result begins with
// (RFC 1813 section 2.6).
const (
	NFS3OK             uint32 = 0     // NFS3_OK
	NFS3ErrPerm        uint32 = 1     // NFS3ERR_PERM
	NFS3ErrNoEnt       uint32 = 2     // NFS3ERR_NOENT
	NFS3ErrIO          uint32 = 5     // NFS3ERR_IO
	NFS3ErrNXIO        uint32 = 6     // NFS3ERR_NXIO
	NFS3ErrAcces       uint32 = 13    // NFS3ERR_ACCES
	NFS3ErrExist       uint32 = 17    // NFS3ERR_EXIST
	NFS3ErrXDev        uint32 = 18    // NFS3ERR_XDEV
	NFS3ErrNoDev       uint32 = 19    // NFS3ERR_NODEV
	NFS3ErrNotDir      uint32 = 20    // NFS3ERR_NOTDIR
	NFS3ErrIsDir       uint32 = 21    // NFS3ERR_ISDIR
	NFS3ErrInval       uint32 = 22    // NFS3ERR_INVAL
	NFS3ErrFBig        uint32 = 27    // NFS3ERR_FBIG
	NFS3ErrNoSpc       uint32 = 28    // NFS3ERR_NOSPC
	NFS3ErrROFS        uint32 = 30    // NFS3ERR_ROFS
	NFS3ErrMLink       uint32 = 31    // NFS3ERR_MLINK
	NFS3ErrNameTooLong uint32 = 63    // NFS3ERR_NAMETOOLONG
	NFS3ErrNotEmpty    uint32 = 66    // NFS3ERR_NOTEMPTY
	NFS3ErrDQuot       uint32 = 69    // NFS3ERR_DQUOT
	NFS3ErrStale       uint32 = 70    // NFS3ERR_STALE
	NFS3ErrRemote      uint32 = 71    // NFS3ERR_REMOTE
	NFS3ErrBadHandle   uint32 = 10001 // NFS3ERR_BADHANDLE
	NFS3ErrNotSync     uint32 = 10002 // NFS3ERR_NOT_SYNC
	NFS3ErrBadCookie   uint32 = 10003 // NFS3ERR_BAD_COOKIE
	NFS3ErrNotSupp     uint32 = 10004 // NFS3ERR_NOTSUPP
	NFS3ErrTooSmall    uint32 = 10005 // NFS3ERR_TOOSMALL
	NFS3ErrServerFault uint32 = 10006 // NFS3ERR_SERVERFAULT
	NFS3ErrBadType     uint32 = 10007 // NFS3ERR_BADTYPE
	NFS3ErrJukebox     uint32 = 10008 // NFS3ERR_JUKEBOX
)

// The mountstat3 values, the status MNT's result begins with (RFC 1813
// Appendix I).
const (
	MNT3OK             uint32 = 0     // MNT3_OK
	MNT3ErrPerm        uint32 = 1     // MNT3ERR_PERM
	MNT3ErrNoEnt       uint32 = 2     // MNT3ERR_NOENT
	MNT3ErrIO          uint32 = 5     // MNT3ERR_IO
	MNT3ErrAcces       uint32 = 13    // MNT3ERR_ACCES
	MNT3ErrNotDir      uint32 = 20    // MNT3ERR_NOTDIR
	MNT3ErrInval       uint32 = 22    // MNT3ERR_INVAL
	MNT3ErrNameTooLong uint32 = 63    // MNT3ERR_NAMETOOLONG
	MNT3ErrNotSupp     uint32 = 10004 // MNT3ERR_NOTSUPP
	MNT3ErrServerFault uint32 = 10006 // MNT3ERR_SERVERFAULT
)

// The nfsstat4 values the adapter's tables answer with (RFC 21 section 11.5),
// from RFC 7530 section 13, RFC 8881 section 15, RFC 7862 section 11.1 and
// RFC 8276 section 8.1. NFS4ERR_REP_TOO_BIG and NFS4ERR_TOO_MANY_OPS are
// NFSv4.1's; NFSv4.0 has neither. NFS4ERR_UNION_NOTSUPP is NFSv4.2's, and so
// are NFS4ERR_NOXATTR and NFS4ERR_XATTR2BIG, the extended attributes'.
const (
	NFS4ErrPerm              uint32 = 1     // NFS4ERR_PERM
	NFS4ErrNoEnt             uint32 = 2     // NFS4ERR_NOENT
	NFS4ErrIO                uint32 = 5     // NFS4ERR_IO
	NFS4ErrNXIO              uint32 = 6     // NFS4ERR_NXIO
	NFS4ErrAccess            uint32 = 13    // NFS4ERR_ACCESS
	NFS4ErrExist             uint32 = 17    // NFS4ERR_EXIST
	NFS4ErrXDev              uint32 = 18    // NFS4ERR_XDEV
	NFS4ErrNotDir            uint32 = 20    // NFS4ERR_NOTDIR
	NFS4ErrIsDir             uint32 = 21    // NFS4ERR_ISDIR
	NFS4ErrInval             uint32 = 22    // NFS4ERR_INVAL
	NFS4ErrFBig              uint32 = 27    // NFS4ERR_FBIG
	NFS4ErrNoSpc             uint32 = 28    // NFS4ERR_NOSPC
	NFS4ErrROFS              uint32 = 30    // NFS4ERR_ROFS
	NFS4ErrNameTooLong       uint32 = 63    // NFS4ERR_NAMETOOLONG
	NFS4ErrNotEmpty          uint32 = 66    // NFS4ERR_NOTEMPTY
	NFS4ErrDQuot             uint32 = 69    // NFS4ERR_DQUOT
	NFS4ErrStale             uint32 = 70    // NFS4ERR_STALE
	NFS4ErrBadCookie         uint32 = 10003 // NFS4ERR_BAD_COOKIE
	NFS4ErrNotSupp           uint32 = 10004 // NFS4ERR_NOTSUPP
	NFS4ErrTooSmall          uint32 = 10005 // NFS4ERR_TOOSMALL
	NFS4ErrServerFault       uint32 = 10006 // NFS4ERR_SERVERFAULT
	NFS4ErrBadType           uint32 = 10007 // NFS4ERR_BADTYPE
	NFS4ErrDelay             uint32 = 10008 // NFS4ERR_DELAY
	NFS4ErrSame              uint32 = 10009 // NFS4ERR_SAME
	NFS4ErrDenied            uint32 = 10010 // NFS4ERR_DENIED
	NFS4ErrLocked            uint32 = 10012 // NFS4ERR_LOCKED
	NFS4ErrGrace             uint32 = 10013 // NFS4ERR_GRACE
	NFS4ErrShareDenied       uint32 = 10015 // NFS4ERR_SHARE_DENIED
	NFS4ErrWrongSec          uint32 = 10016 // NFS4ERR_WRONGSEC
	NFS4ErrClientIDInUse     uint32 = 10017 // NFS4ERR_CLID_INUSE
	NFS4ErrResource          uint32 = 10018 // NFS4ERR_RESOURCE
	NFS4ErrMoved             uint32 = 10019 // NFS4ERR_MOVED
	NFS4ErrNoFileHandle      uint32 = 10020 // NFS4ERR_NOFILEHANDLE
	NFS4ErrMinorVersMismatch uint32 = 10021 // NFS4ERR_MINOR_VERS_MISMATCH
	NFS4ErrStaleClientID     uint32 = 10022 // NFS4ERR_STALE_CLIENTID
	NFS4ErrStaleStateid      uint32 = 10023 // NFS4ERR_STALE_STATEID
	NFS4ErrOldStateid        uint32 = 10024 // NFS4ERR_OLD_STATEID
	NFS4ErrBadStateid        uint32 = 10025 // NFS4ERR_BAD_STATEID
	NFS4ErrBadSeqid          uint32 = 10026 // NFS4ERR_BAD_SEQID
	NFS4ErrNotSame           uint32 = 10027 // NFS4ERR_NOT_SAME
	NFS4ErrSymlink           uint32 = 10029 // NFS4ERR_SYMLINK
	NFS4ErrRestoreFH         uint32 = 10030 // NFS4ERR_RESTOREFH
	NFS4ErrAttrNotSupp       uint32 = 10032 // NFS4ERR_ATTRNOTSUPP
	NFS4ErrNoGrace           uint32 = 10033 // NFS4ERR_NO_GRACE
	NFS4ErrReclaimBad        uint32 = 10034 // NFS4ERR_RECLAIM_BAD
	NFS4ErrReclaimConflict   uint32 = 10035 // NFS4ERR_RECLAIM_CONFLICT
	NFS4ErrBadXDR            uint32 = 10036 // NFS4ERR_BADXDR
	NFS4ErrLocksHeld         uint32 = 10037 // NFS4ERR_LOCKS_HELD
	NFS4ErrOpenMode          uint32 = 10038 // NFS4ERR_OPENMODE
	NFS4ErrBadOwner          uint32 = 10039 // NFS4ERR_BADOWNER
	NFS4ErrBadName           uint32 = 10041 // NFS4ERR_BADNAME
	NFS4ErrOpIllegal         uint32 = 10044 // NFS4ERR_OP_ILLEGAL
	NFS4ErrFileOpen          uint32 = 10046 // NFS4ERR_FILE_OPEN
	NFS4ErrAdminRevoked      uint32 = 10047 // NFS4ERR_ADMIN_REVOKED
	NFS4ErrBadSession        uint32 = 10052 // NFS4ERR_BADSESSION
	NFS4ErrBadSlot           uint32 = 10053 // NFS4ERR_BADSLOT
	NFS4ErrCompleteAlready   uint32 = 10054 // NFS4ERR_COMPLETE_ALREADY
	NFS4ErrConnNotBound      uint32 = 10055 // NFS4ERR_CONN_NOT_BOUND_TO_SESSION
	NFS4ErrSeqMisordered     uint32 = 10063 // NFS4ERR_SEQ_MISORDERED
	NFS4ErrSequencePos       uint32 = 10064 // NFS4ERR_SEQUENCE_POS
	NFS4ErrReqTooBig         uint32 = 10065 // NFS4ERR_REQ_TOO_BIG
	NFS4ErrRepTooBig         uint32 = 10066 // NFS4ERR_REP_TOO_BIG
	NFS4ErrRepTooBigToCache  uint32 = 10067 // NFS4ERR_REP_TOO_BIG_TO_CACHE
	NFS4ErrRetryUncachedRep  uint32 = 10068 // NFS4ERR_RETRY_UNCACHED_REP
	NFS4ErrTooManyOps        uint32 = 10070 // NFS4ERR_TOO_MANY_OPS
	NFS4ErrOpNotInSession    uint32 = 10071 // NFS4ERR_OP_NOT_IN_SESSION
	NFS4ErrClientIDBusy      uint32 = 10074 // NFS4ERR_CLIENTID_BUSY
	NFS4ErrSeqFalseRetry     uint32 = 10076 // NFS4ERR_SEQ_FALSE_RETRY
	NFS4ErrEncrAlgUnsupp     uint32 = 10079 // NFS4ERR_ENCR_ALG_UNSUPP
	NFS4ErrNotOnlyOp         uint32 = 10081 // NFS4ERR_NOT_ONLY_OP
	NFS4ErrWrongCred         uint32 = 10082 // NFS4ERR_WRONG_CRED
	NFS4ErrWrongType         uint32 = 10083 // NFS4ERR_WRONG_TYPE
	NFS4ErrDelegRevoked      uint32 = 10087 // NFS4ERR_DELEG_REVOKED
	NFS4ErrUnionNotSupp      uint32 = 10090 // NFS4ERR_UNION_NOTSUPP
	NFS4ErrNoXattr           uint32 = 10095 // NFS4ERR_NOXATTR
	NFS4ErrXattr2Big         uint32 = 10096 // NFS4ERR_XATTR2BIG
)

// The message types, reply states, accept states, reject states, auth stats
// and flavours are RFC 5531's section 9 and Appendix A, and RFC 2203's.
const (
	callType  uint32 = 0 // CALL
	replyType uint32 = 1 // REPLY

	ReplyAccepted uint32 = 0 // MSG_ACCEPTED
	replyDenied   uint32 = 1 // MSG_DENIED

	// AcceptSuccess is RPC executed successfully; the program's reply follows.
	AcceptSuccess uint32 = 0
	// AcceptProgUnavail is a program the server does not serve.
	AcceptProgUnavail uint32 = 1
	// AcceptProgMismatch is a version the program does not serve, with the lowest and highest it does.
	AcceptProgMismatch uint32 = 2
	// AcceptProcUnavail is a procedure the program does not define.
	AcceptProcUnavail uint32 = 3
	// AcceptGarbageArgs is a call whose later fields did not decode.
	AcceptGarbageArgs uint32 = 4
	// AcceptSystemErr is a fault of the server's own.
	AcceptSystemErr uint32 = 5

	rejectRPCMismatch uint32 = 0 // RPC_MISMATCH
	rejectAuthError   uint32 = 1 // AUTH_ERROR

	// AuthBadCred is a credential the server refuses: malformed, or over RFC 5531's limits.
	AuthBadCred uint32 = 1
	// AuthBadVerf is a verifier the server refuses.
	AuthBadVerf uint32 = 3
	// AuthTooWeak is the auth_stat of an AUTH_ERROR the server answers a
	// security flavour it refuses (RFC 5531 section 9).
	AuthTooWeak uint32 = 5

	// RPCVersion is rpcvers, the only RPC version (RFC 5531 section 9).
	RPCVersion uint32 = 2

	// AuthNone is AUTH_NONE, the verifier's flavour and the anonymous credential's.
	AuthNone uint32 = 0
	// AuthSys is AUTH_SYS.
	AuthSys uint32 = 1
	// AuthGSS is RPCSEC_GSS (RFC 2203).
	AuthGSS uint32 = 6
	// AuthTLS is AUTH_TLS, the pseudo flavour of the NFS over TLS probe: a
	// client sends it on a NULL call to ask that the connection switch to
	// TLS (RFC 9289 section 4.1).
	AuthTLS uint32 = 7

	// AuthKrb5, AuthKrb5i and AuthKrb5p are the Kerberos V5 pseudo-flavours
	// over RPCSEC_GSS, by service: none, integrity, privacy (RFC 2623
	// section 2.2), as MNT's and SECINFO's lists of flavours name them.
	AuthKrb5  uint32 = 390003
	AuthKrb5i uint32 = 390004
	AuthKrb5p uint32 = 390005

	// maxAuthBody is the most an opaque_auth's body may be (RFC 5531 section 8.2).
	maxAuthBody = 400
)

// How a Status tells a program's status from the RPC reply state that stands
// in its place, for the header codec's Encode: the two high bits name the
// layer. Layer 0 is a program's status inside an accepted success, so 0 stays
// success; 1 an accept state; 2 RPC_MISMATCH; 3 AUTH_ERROR, its auth_stat in
// the low bits. No program's status reaches bit 30: nfsstat3, nfsstat4,
// mountstat3 and NLM's and NSM's codes all lie below 2^16.
//
// statusShift is where the layer's bits begin, and StatusCodeMask the
// bits below them, the status or state the layer carries.
//
// decision: one uint32 carries both layers. It is this surface's own type, so
// no prior art was sought. Overturned if a program's status ever needs bit 30.
const (
	statusShift           = 30
	StatusCodeMask uint32 = 1<<statusShift - 1

	StatusProgram  uint32 = 0 << statusShift
	StatusAccept   uint32 = 1 << statusShift
	StatusMismatch uint32 = 2 << statusShift
	StatusAuth     uint32 = 3 << statusShift
)

// StatusLayer is st's layer: StatusProgram, StatusAccept, StatusMismatch or
// StatusAuth.
func StatusLayer(st uint32) uint32 { return st &^ StatusCodeMask }
