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

// MaxDialects is the max of the tag on each list of the dialects a client
// offers: a VALIDATE_NEGOTIATE_INFO repeats its NEGOTIATE's, so one the
// NEGOTIATE's codec takes is never refused by the other's.
const MaxDialects = 64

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
	// CommandTreeConnect is TREE_CONNECT, whose reply's header names the tree
	// it made (MS-SMB2 3.3.5.7).
	CommandTreeConnect    = 0x0003
	CommandTreeDisconnect = 0x0004
	CommandCreate         = 0x0005
	CommandClose          = 0x0006
	CommandFlush          = 0x0007
	CommandRead           = 0x0008
	CommandWrite          = 0x0009
	CommandLock           = 0x000A
	CommandIoctl          = 0x000B
	// CommandCancel is CANCEL, which is answered nothing (MS-SMB2 3.3.5.16).
	CommandCancel         = 0x000C
	CommandEcho           = 0x000D
	CommandQueryDirectory = 0x000E
	CommandChangeNotify   = 0x000F
	CommandQueryInfo      = 0x0010
	CommandSetInfo        = 0x0011
	CommandOplockBreak    = 0x0012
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
const lastCommand = CommandOplockBreak

// Flags bits (MS-SMB2 2.2.1.1).
const (
	FlagServerToRedir     = 0x00000001 // the message is a response
	FlagAsyncCommand      = 0x00000002 // the header is in its async form
	FlagRelatedOperations = 0x00000004 // the request is a related member of a chain
	FlagSigned            = 0x00000008 // the message carries a signature
	FlagReplayOperation   = 0x20000000 // the request, of 3.x, is sent again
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
const replyFlags = FlagRelatedOperations | 0x00000070 /* PRIORITY_MASK */ | 0x10000000 /* DFS_OPERATION */ | FlagReplayOperation

// The bits of a CREATE's CreateOptions with a field, a handler's step or a
// refusal of their own (MS-SMB2 2.2.13, RFC 22 Appendix D).
// translate.CreateOptions says what each other bit does.
const (
	FileDirectoryFile    = 0x00000001
	FileWriteThrough     = 0x00000002
	FileSequentialOnly   = 0x00000004
	FileNonDirectoryFile = 0x00000040
	// FileCreateTreeConnection is refused as FileReserveOpfilter is: MS-SMB2
	// leaves the bit undefined.
	FileCreateTreeConnection = 0x00000080
	FileNoEaKnowledge        = 0x00000200
	FileDeleteOnClose        = 0x00001000
	FileOpenByFileID         = 0x00002000
	FileOpenForBackupIntent  = 0x00004000
	FileReserveOpfilter      = 0x00100000
	FileOpenReparsePoint     = 0x00200000
	// FileOptionsInvalid is the bits no option has, any of them an invalid
	// parameter.
	FileOptionsInvalid = 0xFF000000
)

// The file information classes the server tells from every other (MS-FSCC 2.4).
const (
	FileBasicInfo          = 4
	FileStandardInfo       = 5
	FileInternalInfo       = 6
	FileEaInfo             = 7
	FileAccessInfo         = 8
	FileRenameInfo         = 10
	FileLinkInfo           = 11
	FileDispositionInfo    = 13
	FilePositionInfo       = 14
	FileFullEaInfo         = 15
	FileModeInfo           = 16
	FileAlignmentInfo      = 17
	FileAllInfo            = 18
	FileAllocationInfo     = 19
	FileEndOfFileInfo      = 20
	FileAlternateNameInfo  = 21
	FileStreamInfo         = 22
	FilePipeInfo           = 23
	FileCompressionInfo    = 28
	FileObjectIDInfo       = 29
	FileQuotaInfo          = 32
	FileNetworkOpenInfo    = 34
	FileAttributeTagInfo   = 35
	FileValidDataLenInfo   = 39
	FileShortNameInfo      = 40
	FileNormalizedNameInfo = 48
	FileIDInfo             = 59
	FileDispositionInfoEx  = 64
	FileRenameInfoEx       = 65
)

// The directory information classes the server answers, and the first and the
// last of those it does not (MS-FSCC 2.4).
const (
	FileDirectoryInfo              = 1
	FileFullDirectoryInfo          = 2
	FileBothDirectoryInfo          = 3
	FileNamesInfo                  = 12
	FileIDBothDirectoryInfo        = 37
	FileIDFullDirectoryInfo        = 38
	FileIDExtdDirectoryInfo        = 60
	FileID64ExtdDirectoryInfo      = 78
	FileIDAllExtdBothDirectoryInfo = 81
)

// The file system information classes the server tells from every other (MS-FSCC
// 2.5).
const (
	FileFsVolumeInfo      = 1
	FileFsLabelInfo       = 2
	FileFsSizeInfo        = 3
	FileFsDeviceInfo      = 4
	FileFsAttributeInfo   = 5
	FileFsControlInfo     = 6
	FileFsFullSizeInfo    = 7
	FileFsObjectIDInfo    = 8
	FileFsDriverPathInfo  = 9
	FileFsVolumeFlagsInfo = 10
	FileFsSectorSizeInfo  = 11
)

// The FileSystemAttributes the server reports (MS-FSCC 2.5.1).
const (
	FileCaseSensitiveSearch        = 0x00000001
	FileCasePreservedNames         = 0x00000002
	FileUnicodeOnDisk              = 0x00000004
	FilePersistentACLs             = 0x00000008
	FileSupportsSparseFiles        = 0x00000040
	FileSupportsReparsePoints      = 0x00000080
	FileSupportsObjectIDs          = 0x00010000
	FileNamedStreams               = 0x00040000
	FileSupportsHardLinks          = 0x00400000
	FileSupportsExtendedAttributes = 0x00800000
	FileSupportsBlockRefcounting   = 0x08000000
)

// ReparseTagSymlink is IO_REPARSE_TAG_SYMLINK (MS-FSCC 2.1.2.1).
const ReparseTagSymlink = 0xA000000C

// The statuses the server's tables name (MS-ERREF 2.3.1).
const (
	StatusPending                = 0x00000103
	StatusNotifyCleanup          = 0x0000010B
	StatusNotifyEnumDir          = 0x0000010C
	StatusBufferOverflow         = 0x80000005
	StatusNoMoreFiles            = 0x80000006
	StatusNoMoreEAs              = 0x80000012
	StatusEaListInconsistent     = 0x80000014
	StatusStoppedOnSymlink       = 0x8000002D
	StatusUnsuccessful           = 0xC0000001
	StatusInvalidInfoClass       = 0xC0000003
	StatusInfoLengthMismatch     = 0xC0000004
	StatusInvalidHandle          = 0xC0000008
	StatusInvalidParameter       = 0xC000000D
	StatusNoSuchFile             = 0xC000000F
	StatusEndOfFile              = 0xC0000011
	StatusMoreProcessingRequired = 0xC0000016
	StatusAccessDenied           = 0xC0000022
	StatusBufferTooSmall         = 0xC0000023
	StatusObjectNameInvalid      = 0xC0000033
	StatusObjectNameNotFound     = 0xC0000034
	StatusObjectNameCollision    = 0xC0000035
	StatusObjectPathNotFound     = 0xC000003A
	StatusObjectPathSyntaxBad    = 0xC000003B
	StatusSharingViolation       = 0xC0000043
	StatusEAsNotSupported        = 0xC000004F
	StatusEaTooLarge             = 0xC0000050
	StatusNonexistentEaEntry     = 0xC0000051
	StatusNoEAsOnFile            = 0xC0000052
	StatusFileLockConflict       = 0xC0000054
	StatusLockNotGranted         = 0xC0000055
	StatusDeletePending          = 0xC0000056
	StatusInvalidOwner           = 0xC000005A
	StatusInvalidPrimaryGroup    = 0xC000005B
	StatusPrivilegeNotHeld       = 0xC0000061
	StatusLogonFailure           = 0xC000006D
	StatusInvalidSecurityDescr   = 0xC0000079
	StatusRangeNotLocked         = 0xC000007E
	StatusDiskFull               = 0xC000007F
	StatusInsufficientResources  = 0xC000009A
	StatusMediaWriteProtected    = 0xC00000A2
	StatusBadImpersonation       = 0xC00000A5 // STATUS_BAD_IMPERSONATION_LEVEL
	StatusFileForcedClosed       = 0xC00000B6
	StatusFileIsADirectory       = 0xC00000BA
	StatusNotSupported           = 0xC00000BB
	StatusNoneMapped             = 0xC0000073
	StatusNetworkNameDeleted     = 0xC00000C9
	StatusBadNetworkName         = 0xC00000CC
	StatusRequestNotAccepted     = 0xC00000D0
	StatusNotSameDevice          = 0xC00000D4
	StatusInvalidOplockProtocol  = 0xC00000E3
	StatusInternalError          = 0xC00000E5
	StatusDirectoryNotEmpty      = 0xC0000101
	StatusFileCorruptError       = 0xC0000102
	StatusNotADirectory          = 0xC0000103
	StatusCancelled              = 0xC0000120
	StatusCannotDelete           = 0xC0000121
	StatusFileClosed             = 0xC0000128
	StatusInvalidDeviceState     = 0xC0000184
	StatusIODeviceError          = 0xC0000185
	StatusFsDriverRequired       = 0xC000019C
	StatusInvalidLockRange       = 0xC00001A1
	StatusUserSessionDeleted     = 0xC0000203
	StatusDuplicateObjectID      = 0xC000022A
	StatusNotAReparsePoint       = 0xC0000275
	StatusIOReparseDataInvalid   = 0xC0000278
	StatusNetworkSessionExpired  = 0xC000035C
	StatusFileNotAvailable       = 0xC0000467
	// StatusNoPreauthOverlap is STATUS_SMB_NO_PREAUTH_INTEGRITY_HASH_OVERLAP.
	StatusNoPreauthOverlap = 0xC05D0000
)
