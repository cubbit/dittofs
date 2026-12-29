package wire

// QueryQuotaInfo is the input of a QUERY_INFO for quotas (MS-SMB2 2.2.37.1). The
// SID a listing of every quota starts at, and whether it starts again, are
// neither read nor written, since nothing here lists them.
type QueryQuotaInfo struct {
	ReturnSingle uint8
	_            uint8
	_            uint16
	_            uint32 `smb2:"name=SidListLength"`
	_            uint32
	_            uint32
	SIDs         []byte `smb2:"len=SidListLength,max=8388608"` // a FileGetQuotaInformation
}

// FileGetQuotaInformation is the principals whose quotas are asked for (MS-FSCC
// 2.4.41.1), no more than one request may name.
type FileGetQuotaInformation struct {
	SIDs []GetQuota `smb2:"max=8388608,align=4,chain=NextEntryOffset,most=1024"`
}

// GetQuota is one of them, its SID the request's own bytes, no more than the
// longest SID's.
type GetQuota struct {
	_   uint32 `smb2:"name=NextEntryOffset"`
	_   uint32 `smb2:"name=SidLength"`
	SID []byte `smb2:"len=SidLength,max=68"`
}

// FileQuotaInformation is class 32, which SMB2 asks for by an InfoType of its
// own (MS-FSCC 2.4.41).
type FileQuotaInformation struct {
	Quotas []QuotaEntry `smb2:"max=8388608,align=8,chain=NextEntryOffset"`
}

// QuotaEntry is one principal's use and limits, in bytes. A limit of -1 is none.
//
// ponytail: the time a quota last changed is written as 0, no time to a client,
// since none is kept. Answer it once a quota has one.
type QuotaEntry struct {
	_              uint32 `smb2:"name=NextEntryOffset"`
	_              uint32 `smb2:"name=SidLength"`
	_              uint64
	QuotaUsed      uint64
	QuotaThreshold uint64
	QuotaLimit     uint64
	SID            []byte `smb2:"len=SidLength,max=68"`
}
