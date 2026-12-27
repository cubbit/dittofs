package wire

// Sizes.
const (
	// FrameHeaderLen is the Direct TCP header's length (MS-SMB2 2.1).
	FrameHeaderLen = 4
	// MaxRecord is the longest message a Direct TCP header may count: the
	// large buffer class's capacity, 8 MiB and 4 KiB (RFC 22 §3.3).
	MaxRecord = 8<<20 + 4<<10
	// HeaderLen is the SMB2 header's length, which its StructureSize states
	// (MS-SMB2 2.2.1).
	HeaderLen = 64
	// SignatureLen is a message's signature's length (MS-SMB2 2.2.1.2), and an
	// encrypted one's authentication tag's (2.2.41).
	SignatureLen = 16
	// TransformLen is the length of the TRANSFORM_HEADER in front of an
	// encrypted message (MS-SMB2 2.2.41).
	TransformLen = 52
	// ErrorLen is the length of the ERROR response's body AppendError
	// writes: its StructureSize of 9 counts one byte of ErrorData (MS-SMB2
	// 2.2.2).
	ErrorLen = 9
)

// ProtocolSMB2 is the protocol ID that opens a server's own SMB2 message on
// the Direct TCP stream, 0xFE 'S' 'M' 'B' read as the little-endian field it
// is (MS-SMB2 2.2.1.2), the one header DecodeHeader decodes. An encrypted
// message is IsTransform's, and an SMB1 NEGOTIATE the server answers (RFC 22
// section 3.1) IsMultiProtocolNegotiate's.
const ProtocolSMB2 = 0x424D53FE

// protocolTransform is the protocol ID that opens an encrypted message, 0xFD
// 'S' 'M' 'B' (MS-SMB2 2.2.41).
const protocolTransform = 0x424D53FD

// The commands the server tells from every other (MS-SMB2 2.2.1.2).
const (
	// CommandNegotiate is NEGOTIATE, which a connection serves once.
	CommandNegotiate    = 0x0000
	CommandSessionSetup = 0x0001
	CommandLogoff       = 0x0002
	CommandTreeConnect  = 0x0003
	CommandCreate       = 0x0005
	CommandClose        = 0x0006
	CommandFlush        = 0x0007
	CommandRead         = 0x0008
	CommandLock         = 0x000A
	CommandIoctl        = 0x000B
	// CommandCancel is CANCEL, which is answered nothing (MS-SMB2 3.3.5.16).
	CommandCancel       = 0x000C
	CommandEcho         = 0x000D
	CommandChangeNotify = 0x000F
	CommandQueryInfo    = 0x0010
	CommandOplockBreak  = 0x0012
)

// The dialects a NEGOTIATE names (MS-SMB2 2.2.3, 2.2.4).
const (
	Dialect210 = 0x0210
	Dialect300 = 0x0300
	Dialect302 = 0x0302
	Dialect311 = 0x0311
	// DialectWildcard answers an SMB1 NEGOTIATE naming "SMB 2.???": the
	// client's SMB2 NEGOTIATE, which follows, fixes the dialect.
	DialectWildcard = 0x02FF
)

// lastCommand is OPLOCK_BREAK, the highest of the command codes MS-SMB2
// 2.2.1.2 defines, all those from 0 to it. MS-SMB2 2.2.1.1 adds 0x0013,
// SERVER_TO_CLIENT_NOTIFICATION, which only a server sends (MS-SMB2 2.2.44).
const lastCommand = 0x0012

// Flags bits (MS-SMB2 2.2.1.1).
const (
	FlagServerToRedir     = 0x00000001 // the message is a response
	FlagAsyncCommand      = 0x00000002 // the header is in its async form
	FlagRelatedOperations = 0x00000004 // the request is a related member of a chain
	FlagSigned            = 0x00000008 // the message carries a signature
)

// replyFlags is the request's flag bits a reply carries: RELATED_OPERATIONS,
// the priority mask, DFS_OPERATION and REPLAY_OPERATION. ASYNC_COMMAND is not
// one: a reply takes the async form only for a request the server put off,
// which the stage that does it owns, with the AsyncId it chose.
//
// decision: MS-SMB2 3.3.4.4, "Sending an Error Response", writes the reply
// over the request's header without naming which request bits it keeps. The
// Samba captures back three: a reply keeps the priority mask and
// REPLAY_OPERATION, and RELATED_OPERATIONS where the chain is answered as one,
// though not where a member is answered in a message of its own. DFS_OPERATION
// is in no capture, and is carried on the reading that a reply states nothing
// the request did not carry. It stays while no capture shows a reply dropping
// it.
const replyFlags = FlagRelatedOperations | 0x00000070 /* PRIORITY_MASK */ | 0x10000000 /* DFS_OPERATION */ | 0x20000000 /* REPLAY_OPERATION */

// The statuses the server's tables name (MS-ERREF 2.3.1).
const (
	StatusPending                = 0x00000103
	StatusNotifyEnumDir          = 0x0000010C
	StatusBufferOverflow         = 0x80000005
	StatusInvalidHandle          = 0xC0000008
	StatusInvalidParameter       = 0xC000000D
	StatusMoreProcessingRequired = 0xC0000016
	StatusAccessDenied           = 0xC0000022
	StatusObjectNameInvalid      = 0xC0000033
	StatusObjectNameNotFound     = 0xC0000034
	StatusObjectNameCollision    = 0xC0000035
	StatusSharingViolation       = 0xC0000043
	StatusEaTooLarge             = 0xC0000050
	StatusFileLockConflict       = 0xC0000054
	StatusLockNotGranted         = 0xC0000055
	StatusDeletePending          = 0xC0000056
	StatusLogonFailure           = 0xC000006D
	StatusNoneMapped             = 0xC0000073
	StatusRangeNotLocked         = 0xC000007E
	StatusDiskFull               = 0xC000007F
	StatusInsufficientResources  = 0xC000009A
	StatusMediaWriteProtected    = 0xC00000A2
	StatusFileIsADirectory       = 0xC00000BA
	StatusNotSupported           = 0xC00000BB
	StatusNetworkNameDeleted     = 0xC00000C9
	StatusBadNetworkName         = 0xC00000CC
	StatusNotSameDevice          = 0xC00000D4
	StatusInternalError          = 0xC00000E5
	StatusUnexpectedIOError      = 0xC00000E9
	StatusDirectoryNotEmpty      = 0xC0000101
	StatusNotADirectory          = 0xC0000103
	StatusCancelled              = 0xC0000120
	StatusCannotDelete           = 0xC0000121
	StatusFileClosed             = 0xC0000128
	StatusUserSessionDeleted     = 0xC0000203
	StatusDuplicateObjectID      = 0xC000022A
	StatusNetworkSessionExpired  = 0xC000035C
	StatusFileNotAvailable       = 0xC0000467
	StatusDiskQuotaExceeded      = 0xC0000802
	// StatusNoPreauthOverlap is STATUS_SMB_NO_PREAUTH_INTEGRITY_HASH_OVERLAP.
	StatusNoPreauthOverlap = 0xC05D0000
)
