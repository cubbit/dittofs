// Package cb is NFSv4.1's callback program's structs, the operations the
// server sends on a session's back channel and the results it reads back (RFC
// 8881 section 20). The server serves none of it, so it has no Handlers and no
// table: only CB_COMPOUND and the operations sent in it, CB_SEQUENCE,
// CB_RECALL and CB_RECALL_ANY, with CB_ILLEGAL's result (RFC 20 section 2.5).
package cb

//go:generate go run ../../wire/gen -o codec_gen.go -types codec_types_gen_test.go types.go

// The callback program's version and the procedure its calls name (RFC 8881
// section 20); the program number is the client's, from CREATE_SESSION or
// BACKCHANNEL_CTL.
const (
	Vers         uint32 = 1
	ProcCompound uint32 = 1
)

// The nfs_cb_opnum4 values of the operations sent, and CB_ILLEGAL's.
const (
	OpRecall    uint32 = 4
	OpRecallAny uint32 = 8
	OpSequence  uint32 = 11
	OpIllegal   uint32 = 10044
)

// CompoundArgs is CB_COMPOUND4args. The tag has no cap of its own: RFC 21
// section 2.3's record of 1 MiB and 4 KiB bounds it first. A call carries
// CB_SEQUENCE and one operation after it.
type CompoundArgs struct {
	Tag   []byte `xdr:"max=1052672"`
	Minor uint32
	Ident uint32  // callback_ident: zero under NFSv4.1
	Ops   []Argop `xdr:"max=2"`
}

// Argop is nfs_cb_argop4 over the operations sent.
type Argop struct {
	Op        uint32        `xdr:"union"`
	Recall    RecallArgs    `xdr:"case=4"`
	RecallAny RecallAnyArgs `xdr:"case=8"`
	Sequence  SequenceArgs  `xdr:"case=11"`
	_         struct{}      `xdr:"case=10044"`
}

// CompoundRes is CB_COMPOUND4res: the status of the last result, the tag
// echoed and a result for each operation the client ran.
type CompoundRes struct {
	Status uint32
	Tag    []byte  `xdr:"max=1052672"`
	Res    []Resop `xdr:"max=2"`
}

// Resop is nfs_cb_resop4 over the operations sent and CB_ILLEGAL. Each result
// but CB_SEQUENCE's is its status alone: CB_RECALL4res, CB_RECALL_ANY4res and
// CB_ILLEGAL4res.
type Resop struct {
	Op        uint32      `xdr:"union"`
	Recall    StatusRes   `xdr:"case=4"`
	RecallAny StatusRes   `xdr:"case=8"`
	Sequence  SequenceRes `xdr:"case=11"`
	Illegal   StatusRes   `xdr:"case=10044"`
}

// StatusRes is a result that is its nfsstat4 alone.
type StatusRes struct {
	Status uint32
}

// SequenceArgs is CB_SEQUENCE4args. The server refers to no call, so its
// referring-call lists are empty; the bound is one list, for one session, of
// at most its fore channel's 64 slots.
type SequenceArgs struct {
	SessionID   [16]byte
	SequenceID  uint32
	SlotID      uint32
	HighestSlot uint32
	CacheThis   bool
	Referring   []ReferringCallList `xdr:"max=1"`
}

// ReferringCallList is referring_call_list4.
type ReferringCallList struct {
	SessionID [16]byte
	Calls     []ReferringCall `xdr:"max=64"`
}

// ReferringCall is referring_call4.
type ReferringCall struct {
	SequenceID uint32
	SlotID     uint32
}

// SequenceRes is CB_SEQUENCE4res.
type SequenceRes struct {
	Status uint32        `xdr:"union"`
	Ok     SequenceResOk `xdr:"case=0"`
	_      struct{}      `xdr:"default"`
}

// SequenceResOk is CB_SEQUENCE4resok.
type SequenceResOk struct {
	SessionID     [16]byte
	SequenceID    uint32
	SlotID        uint32
	HighestSlot   uint32
	TargetHighest uint32
}

// RecallArgs is CB_RECALL4args: the delegation's stateid, whether the file is
// to be truncated, and its handle, at most NFS4_FHSIZE.
type RecallArgs struct {
	Stateid  Stateid
	Truncate bool
	FH       []byte `xdr:"max=128"`
}

// Stateid is stateid4.
type Stateid struct {
	Seqid uint32
	Other [12]byte
}

// RecallAnyArgs is CB_RECALL_ANY4args: the objects the client may keep and
// the types to recall, RCA4_TYPE_MASK's bits, all of which lie in the first
// word.
type RecallAnyArgs struct {
	Keep     uint32
	TypeMask [1]uint32 `xdr:"bitmap,max=1"`
}
