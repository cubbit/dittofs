package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
)

var (
	// ErrUnaddressable is a record too short to hold a call's transaction ID
	// and message type: nothing can be answered, and the connection closes.
	ErrUnaddressable = errors.New("a record too short to address")

	// ErrNotCall is a message of another type where a call was expected: it is
	// dropped and nothing is answered.
	ErrNotCall = errors.New("not a call")

	errPastRecord = errors.New("a value runs past the record")
	errTooLong    = errors.New("an opaque past its limit")
)

// fields are one call's offsets, as the parse bounded them: the credential's
// and verifier's bodies, a COMPOUND's tag and minor version.
type fields struct {
	typ, rpcvers, prog, vers, proc uint32
	credFlavour                    uint32
	credAt, credLen                int
	verfFlavour                    uint32
	verfAt, verfLen                int
	argsAt                         int // where the call's arguments begin: past the verifier, at a COMPOUND's tag
	tagAt, tagLen                  int
	minor                          uint32
	compound                       bool // a COMPOUND whose prefix the parse entered
	tagOK                          bool // its tag, read whole
	minorOK                        bool // its minor version, read whole
	credOK, verfOK                 bool // the credential and verifier, read whole
	seq                            Sequence
	seqOK                          bool   // a COMPOUND of minor 1 or above opening with SEQUENCE
	ops                            uint32 // a COMPOUND's operation count
	opsOK                          bool   // the count, read whole
	firstOp                        uint32 // the code of the COMPOUND's first operation
	firstOpOK                      bool   // the first operation code, read whole
}

// OpSequence is SEQUENCE's operation code (RFC 8881 section 18.46).
const OpSequence uint32 = 53

// The operation codes that may be the first of a COMPOUND of minor version 1
// or above without a SEQUENCE before them (RFC 8881 section 18.46.3), with
// DESTROY_CLIENTID, which section 18.50.3 lets begin a COMPOUND alone.
const (
	OpBindConnToSession uint32 = 41
	OpExchangeID        uint32 = 42
	OpCreateSession     uint32 = 43
	OpDestroySession    uint32 = 44
	OpDestroyClientID   uint32 = 57
	OpIllegal           uint32 = 10044
)

// SessionIDLen is NFS4_SESSIONID_SIZE, a sessionid4's bytes, and
// sequenceWords SEQUENCE4args' words after it: sa_sequenceid, sa_slotid,
// sa_highest_slotid and sa_cachethis (RFC 8881 section 18.46.1).
const (
	SessionIDLen  = 16
	sequenceWords = 4
)

// Sequence is a SEQUENCE operation's arguments, the first of a COMPOUND of
// minor version 1 or above (RFC 8881 section 18.46.1): the session, the slot's sequence ID,
// the slot, the highest slot the client uses, whether the reply is to be
// kept, and the COMPOUND's operation count, which the session's limit on
// operations is judged against (RFC 8881 section 18.46.3).
type Sequence struct {
	Session     [SessionIDLen]byte
	SeqID       uint32
	Slot        uint32
	HighestSlot uint32
	CacheThis   bool
	Ops         uint32
}

// Call is a parsed call: a view over the record's bytes that allocates nothing
// (RFC 20 section 5). Its accessors read the fields the parse bounded.
type Call []byte

// ParseCall parses the call at the start of rec, a record's body: the
// transaction ID and message type, the RPC version, the program, version and
// procedure, the credential and the verifier, and, for procedure 1 of program
// 100003 version 4 whose arguments are in the clear, the COMPOUND prefix's tag
// and minor version (RFC 5531 section 9, RFC 20 section 4.7). An RPCSEC_GSS
// call at integrity or privacy is parsed up to its verifier: its arguments are
// a protected body, left for the GSS stage to unwrap. Every credential and verifier body is at most
// 400 bytes (RFC 5531 section 8.2) and lies inside the record with its padding.
//
// A record too short for its transaction ID and message type is refused with
// ErrUnaddressable, which comes back with no call; a message of another type
// than a call comes back with ErrNotCall and the record, so its transaction
// ID can still be read for a reply that says so. An RPC version other than
// 2 comes back with the
// call and no error, its credential and verifier unread, so the router answers
// RPC_MISMATCH rather than a decode error. A call whose later fields do not
// decode comes back with its error (RFC 21 section 11.5).
func ParseCall(rec []byte) (Call, error) {
	if _, err := walk(rec); err != nil {
		if errors.Is(err, ErrUnaddressable) {
			return nil, err
		}
		return Call(rec), err
	}
	return Call(rec), nil
}

// walk validates the call at the start of c and returns its fields.
func walk(c []byte) (fields, error) {
	var f fields
	r := reader{b: c}
	if _, ok := r.u32(); !ok {
		return f, ErrUnaddressable
	}
	var ok bool
	if f.typ, ok = r.u32(); !ok {
		return f, ErrUnaddressable
	}
	if f.typ != callType {
		return f, ErrNotCall
	}
	if f.rpcvers, ok = r.u32(); !ok {
		return f, fmt.Errorf("nfs/wire: %w: the call's RPC version", errPastRecord)
	}
	if f.rpcvers != RPCVersion {
		return f, nil // RFC 21 section 11.5: decoded no further
	}
	for i, p := range []*uint32{&f.prog, &f.vers, &f.proc} {
		v, ok := r.u32()
		if !ok {
			return f, fmt.Errorf("nfs/wire: %w: the call's field %d", errPastRecord, i+1)
		}
		*p = v
	}
	var err error
	if f.credFlavour, f.credAt, f.credLen, err = r.opaqueAuth(); err != nil {
		return f, err
	}
	f.credOK = true
	if f.verfFlavour, f.verfAt, f.verfLen, err = r.opaqueAuth(); err != nil {
		return f, err
	}
	f.verfOK = true
	f.argsAt = r.off
	if isCompound(f) && clearArgs(f.credFlavour, c[f.credAt:f.credAt+f.credLen]) {
		// The flag is set before the prefix is read: a COMPOUND cut past its
		// tag still reports the tag it read.
		f.compound = true
		if f.tagAt, f.tagLen, err = r.opaque(); err != nil {
			return f, fmt.Errorf("nfs/wire: a COMPOUND's tag: %w", err)
		}
		f.tagOK = true
		if f.minor, ok = r.u32(); !ok {
			return f, fmt.Errorf("nfs/wire: %w: a COMPOUND's minor version", errPastRecord)
		}
		f.minorOK = true
		f.ops, f.opsOK = peekOps(r)
		if f.opsOK && f.ops > 0 {
			f.firstOp, f.firstOpOK = peekFirst(r)
		}
		f.seq, f.seqOK = readSequence(&r, f.minor)
	}
	return f, nil
}

// peekOps reads the operation count that follows a COMPOUND's minor version,
// without moving r.
func peekOps(r reader) (n uint32, ok bool) {
	return r.u32()
}

// peekFirst reads the operation code after a COMPOUND's operation count,
// without moving r.
func peekFirst(r reader) (op uint32, ok bool) {
	r.off += countLen
	return r.u32()
}

// readSequence reads the head of a COMPOUND of minor version 1 or above: the operation
// count, then SEQUENCE's operation code and arguments. A call that does not
// open with SEQUENCE, or is cut inside it, reads none: the parse is not failed,
// the router answers it (RFC 8881 section 18.46.3).
func readSequence(r *reader, minor uint32) (s Sequence, ok bool) {
	if minor == 0 {
		return s, false
	}

	n, ok := r.u32()
	if !ok || n == 0 {
		return s, false
	}

	if op, ok := r.u32(); !ok || op != OpSequence {
		return s, false
	}
	// A record cut inside the session ID fails the next read, past its end.
	copy(s.Session[:], r.b[min(r.off, len(r.b)):])
	r.off += SessionIDLen

	var a [sequenceWords]uint32
	for i := range a {
		if a[i], ok = r.u32(); !ok {
			return Sequence{}, false
		}
	}

	// cachethis is an XDR bool: a word past 1 is no boolean, and the
	// operation's decoder refuses it, so the head reads no SEQUENCE.
	if a[3] > 1 {
		return Sequence{}, false
	}

	s.SeqID, s.Slot, s.HighestSlot, s.CacheThis, s.Ops = a[0], a[1], a[2], a[3] == 1, n

	return s, true
}

// isCompound reports whether f is an NFSv4 COMPOUND call, the only one whose
// tag and minor version the parse reads, where its arguments are in the clear
// (RFC 20 section 4.7).
func isCompound(f fields) bool {
	return f.prog == ProgNFS && f.vers == VersNFS4 && f.proc == ProcCompound
}

// fields returns c's fields and the parse's error: an unaccepted call's
// accessors read what the parse bounded before its refusal.
func (c Call) fields() (fields, error) {
	return walk(c)
}

// XID is the call's transaction ID, and zero on a record too short to hold
// one.
func (c Call) XID() uint32 {
	if len(c) < XIDLen {
		return 0
	}
	return binary.BigEndian.Uint32(c)
}

// Type is the message type: a call, unless ParseCall refused it as one.
func (c Call) Type() uint32 {
	f, _ := c.fields()
	return f.typ
}

// RPCVersion is the call's RPC version, 2 for every call served.
func (c Call) RPCVersion() uint32 {
	f, _ := c.fields()
	return f.rpcvers
}

// Program, Version and Procedure are the call's target.
func (c Call) Program() uint32 {
	f, _ := c.fields()
	return f.prog
}

func (c Call) Version() uint32 {
	f, _ := c.fields()
	return f.vers
}

func (c Call) Procedure() uint32 {
	f, _ := c.fields()
	return f.proc
}

// Credential is the call's credential: its flavour, and its body as a slice of
// the record, never a copy.
func (c Call) Credential() (flavour uint32, body []byte) {
	f, err := c.fields()
	if err != nil || !f.credOK {
		// A call the parse did not accept, or one it did not read that far,
		// names no credential, whatever its bytes would have read as: the
		// router refuses it unread (RFC 21 section 11.5).
		return 0, nil
	}
	return f.credFlavour, c[f.credAt : f.credAt+f.credLen]
}

// Verifier is the call's verifier, as a slice of the record.
func (c Call) Verifier() (flavour uint32, body []byte) {
	f, err := c.fields()
	if err != nil || !f.verfOK {
		// As the credential: a call that never read it names none.
		return 0, nil
	}
	return f.verfFlavour, c[f.verfAt : f.verfAt+f.verfLen]
}

// Args is the call's arguments: its bytes past the verifier, which for a
// COMPOUND begin at its tag. The stage the header codec calls hands them to
// its rows' Decode without parsing the call again (RFC 20 section 4.7).
func (c Call) Args() []byte {
	f, err := c.fields()
	if err != nil || !f.verfOK {
		// A call the parse did not accept, or one it never read that far,
		// hands out no arguments, as it names no credential: a stage calling
		// Args before the router refuses such a call gets nothing to hand its
		// rows (RFC 21 section 11.5).
		return nil
	}
	return c[f.argsAt:]
}

// Tag is a COMPOUND's tag, as a slice of the record; nil for any other call,
// for one whose arguments RPCSEC_GSS protects, and for one whose tag the
// record did not hold. A COMPOUND read whole with
// no tag is not nil: its empty slice is the record's own.
func (c Call) Tag() []byte {
	f, _ := c.fields()
	if !f.tagOK {
		return nil
	}
	return c[f.tagAt : f.tagAt+f.tagLen]
}

// MinorVersion is a COMPOUND's minor version; ok is false for any other call,
// and for a COMPOUND whose arguments RPCSEC_GSS protects, which the parse does
// not read.
func (c Call) MinorVersion() (minor int, ok bool) {
	f, _ := c.fields()
	return int(f.minor), f.minorOK
}

// Sequence is the SEQUENCE arguments of a COMPOUND of minor version 1 or above; ok is false
// for any other call, for one that does not open with SEQUENCE and for one
// cut inside it.
func (c Call) Sequence() (s Sequence, ok bool) {
	f, _ := c.fields()
	return f.seq, f.seqOK
}

// Ops is a COMPOUND's operation count; ok is false for any other call, for one
// whose arguments RPCSEC_GSS protects and for one cut before its count.
func (c Call) Ops() (n uint32, ok bool) {
	f, _ := c.fields()
	return f.ops, f.opsOK
}

// FirstOp is the code of a COMPOUND's first operation; ok is false for any
// other call, for one whose arguments RPCSEC_GSS protects, for one naming no
// operation, and for one cut before the code.
func (c Call) FirstOp() (op uint32, ok bool) {
	f, _ := c.fields()
	return f.firstOp, f.firstOpOK
}

// reader reads the record's big-endian fields, refusing each that does not lie
// inside it before it reads.
type reader struct {
	b   []byte
	off int
}

func (r *reader) u32() (v uint32, ok bool) {
	if r.off+XDRUnit > len(r.b) {
		return 0, false
	}
	v = binary.BigEndian.Uint32(r.b[r.off:])
	r.off += XDRUnit
	return v, true
}

// opaque reads an XDR opaque's length and bounds it: its bytes and their
// padding to four must lie inside the record, its body at most MaxRecord. It
// returns the body's offset and length, no copy and no allocation.
func (r *reader) opaque() (at, n int, err error) {
	l, ok := r.u32()
	if !ok {
		return 0, 0, fmt.Errorf("nfs/wire: %w: an opaque's length", errPastRecord)
	}
	pad := Pad(int(l))
	if l > MaxRecord || r.off+int(l)+pad > len(r.b) {
		return 0, 0, fmt.Errorf("nfs/wire: %w: an opaque of %d bytes", errPastRecord, l)
	}
	at = r.off
	r.off += int(l) + pad
	return at, int(l), nil
}

// opaqueAuth reads an opaque_auth: its flavour and the bounds of its body, at
// most 400 bytes.
func (r *reader) opaqueAuth() (flavour uint32, at, n int, err error) {
	if flavour, ok := r.u32(); ok {
		if at, n, err = r.opaque(); err != nil {
			return 0, 0, 0, err
		}
		if n > maxAuthBody {
			return 0, 0, 0, fmt.Errorf("nfs/wire: %w: a body of %d bytes, past %d", errTooLong, n, maxAuthBody)
		}
		return flavour, at, n, nil
	}
	return 0, 0, 0, fmt.Errorf("nfs/wire: %w: a flavour", errPastRecord)
}

// The RPC message's fields, each one XDR unit (RFC 5531 section 9): the
// transaction ID and message type every message opens with, a call's RPC
// version, program, version and procedure, a reply's reply_stat and
// accept_stat, an opaque_auth's flavour and an opaque's length word, and a
// program's status, operation code, version and count words.
const (
	XIDLen        = XDRUnit
	msgTypeLen    = XDRUnit
	rpcVersLen    = XDRUnit
	progLen       = XDRUnit
	versLen       = XDRUnit
	procLen       = XDRUnit
	replyStatLen  = XDRUnit
	acceptStatLen = XDRUnit
	flavourLen    = XDRUnit
	LengthLen     = XDRUnit
	statusLen     = XDRUnit
	opLen         = XDRUnit
	countLen      = XDRUnit

	// emptyAuthLen is an opaque_auth with no body, AUTH_NONE's.
	emptyAuthLen = flavourLen + LengthLen
)

// Where a reply's fields lie (RFC 5531 section 9): ReplyStatOff its
// reply_stat, past the transaction ID and message type; an accepted reply's
// verifier, VerfOff its flavour, VerfLenOff its length word and VerfBodyOff
// its body; and AcceptStatOff the accept_stat of AppendAccepted's reply,
// whose verifier body is empty.
const (
	ReplyStatOff  = XIDLen + msgTypeLen
	VerfOff       = ReplyStatOff + replyStatLen
	VerfLenOff    = VerfOff + flavourLen
	VerfBodyOff   = VerfLenOff + LengthLen
	AcceptStatOff = AcceptedLen - acceptStatLen
)

// The bytes the encoders write: AcceptedLen is AppendAccepted's, with its
// empty verifier; MaxReplyHeaderLen the most any reply header takes,
// AppendProgMismatch's with its low and high versions; ResultHeadLen a
// COMPOUND member's result head, its operation code and status; and
// NoneCallLen AppendCall's with an AUTH_NONE credential and verifier (RFC
// 5531 sections 9 and 9.2, RFC 7530 section 16.2).
const (
	AcceptedLen       = XIDLen + msgTypeLen + replyStatLen + emptyAuthLen + acceptStatLen
	MaxReplyHeaderLen = AcceptedLen + 2*versLen
	ResultHeadLen     = opLen + statusLen
	NoneCallLen       = XIDLen + msgTypeLen + rpcVersLen + progLen + versLen + procLen + 2*emptyAuthLen
)

// CompoundStatusLen is what AppendCompoundStatus writes for a tag of tagLen
// bytes: the status, the tag's length, the tag and its padding, and the
// results count.
func CompoundStatusLen(tagLen int) int {
	return statusLen + LengthLen + tagLen + Pad(tagLen) + countLen
}

// AppendAccepted appends an accepted reply for xid: the reply state, an empty
// AUTH_NONE verifier, and stat (RFC 5531 section 9.2.2). The program's reply
// follows, at its call's procedure.
func AppendAccepted(dst []byte, xid, stat uint32) []byte {
	dst = binary.BigEndian.AppendUint32(dst, xid)
	dst = binary.BigEndian.AppendUint32(dst, replyType)
	dst = binary.BigEndian.AppendUint32(dst, ReplyAccepted)
	dst = binary.BigEndian.AppendUint32(dst, AuthNone)
	dst = binary.BigEndian.AppendUint32(dst, 0)
	return binary.BigEndian.AppendUint32(dst, stat)
}

// AppendAcceptedStartTLS appends the probe's accepted reply: the reply state,
// an AUTH_NONE verifier whose body is the 8 bytes STARTTLS, and the accept
// state SUCCESS, the reply a client upgrades its connection on and on it
// alone (RFC 9289 section 4.1).
func AppendAcceptedStartTLS(dst []byte, xid uint32) []byte {
	dst = binary.BigEndian.AppendUint32(dst, xid)
	dst = binary.BigEndian.AppendUint32(dst, replyType)
	dst = binary.BigEndian.AppendUint32(dst, ReplyAccepted)
	dst = binary.BigEndian.AppendUint32(dst, AuthNone)
	dst = binary.BigEndian.AppendUint32(dst, 8)
	dst = append(dst, "STARTTLS"...)
	return binary.BigEndian.AppendUint32(dst, AcceptSuccess)
}

// AppendProgMismatch appends an accepted reply answering AcceptProgMismatch,
// naming low and high, the lowest and highest versions served.
func AppendProgMismatch(dst []byte, xid, low, high uint32) []byte {
	dst = AppendAccepted(dst, xid, AcceptProgMismatch)
	dst = binary.BigEndian.AppendUint32(dst, low)
	return binary.BigEndian.AppendUint32(dst, high)
}

// AppendDenied appends a denied reply for xid: RPC_MISMATCH with its two
// versions when mismatch, else AUTH_ERROR with stat (RFC 5531 section 9.2.3).
func AppendDenied(dst []byte, xid uint32, mismatch bool, stat uint32) []byte {
	dst = binary.BigEndian.AppendUint32(dst, xid)
	dst = binary.BigEndian.AppendUint32(dst, replyType)
	dst = binary.BigEndian.AppendUint32(dst, replyDenied)
	if mismatch {
		dst = binary.BigEndian.AppendUint32(dst, rejectRPCMismatch)
		dst = binary.BigEndian.AppendUint32(dst, RPCVersion)
		return binary.BigEndian.AppendUint32(dst, RPCVersion)
	}
	dst = binary.BigEndian.AppendUint32(dst, rejectAuthError)
	return binary.BigEndian.AppendUint32(dst, stat)
}

// AppendCompoundStatus appends a COMPOUND's reply body: its status, its tag as
// it came, and n results, none for a reply that fails before its first member
// (RFC 20 section 4.7).
func AppendCompoundStatus(dst []byte, status uint32, tag []byte, n int) []byte {
	dst = binary.BigEndian.AppendUint32(dst, status)
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(tag)))
	dst = append(dst, tag...)
	for range Pad(len(tag)) {
		dst = append(dst, 0)
	}
	return binary.BigEndian.AppendUint32(dst, uint32(n))
}

// The heads a program's result takes ahead of the procedure's own body.
const (
	headNone     = iota // void, or a result with no status
	headStatus          // a status word
	headCookie          // NLM's: the call's cookie, then the status
	headCompound        // a COMPOUND's: status, tag and results count
)

// head is the head c's result takes: nfsstat3 before every NFSv3 result but
// NULL's (RFC 1813 section 3.3); mountstat3 before MNT's mountres3, while
// DUMP's mountlist, EXPORT's exports and NULL's, UMNT's and UMNTALL's voids
// carry none (section 5.2); NLM version 4's cookie and then its stat before
// TEST's, LOCK's, CANCEL's, UNLOCK's, GRANTED's and NM_LOCK's results and
// SHARE's and UNSHARE's, its other procedures void (section 6.3); NSM's
// res_stat before SM_STAT's and SM_MON's sm_stat_res, while SM_UNMON's and
// SM_UNMON_ALL's sm_stat holds a state alone and its other procedures are
// void (X/Open XNFS's status monitor); and a COMPOUND's status and tag (RFC
// 7530 section 16.2).
func head(c Call, args []byte) int {
	p := c.Procedure()
	switch c.Program() {
	case ProgNFS:
		if c.Version() == VersNFS4 && p == ProcCompound {
			if _, _, ok := CompoundPrefix(args); ok {
				return headCompound
			}
		}
		if c.Version() == VersNFS3 && p != 0 {
			return headStatus
		}
	case ProgMount:
		if p == ProcMountMnt {
			return headStatus
		}
	case ProgNLM:
		if ProcNLMTest <= p && p <= ProcNLMGranted || ProcNLMShare <= p && p <= ProcNLMNMLock {
			return headCookie
		}
	case ProgNSM:
		if p == ProcNSMStat || p == ProcNSMMon {
			return headStatus
		}
	}
	return headNone
}

// cookie is an NLM call's cookie, the netobj its arguments args begin with,
// as a slice of them; nil where they do not hold it whole.
func cookie(args []byte) []byte {
	if len(args) < LengthLen {
		return nil
	}
	n := binary.BigEndian.Uint32(args)
	if uint64(n) > uint64(len(args)-LengthLen) {
		return nil
	}
	return args[LengthLen : LengthLen+n]
}

// AppendStatus appends what a reply to c holds between its accepted header
// and the procedure's own result body, status being the program's status: the
// status word where the result begins with one, a success's included; NLM's
// cookie, echoed from the call, ahead of it; nothing for a result with no
// status; and for a COMPOUND, whose encoder writes a success's status, tag
// and results itself, a refusal's status, tag and empty results.
//
// decision: a program's status on a procedure whose result has no status is
// not written, since its reply has no place to carry it: the result's body,
// if any, follows the header directly. Overturned if such a procedure ever
// needs to report a failure, which only an RPC accept state could carry.
func AppendStatus(dst []byte, c Call, status uint32) []byte {
	return AppendStatusOf(dst, c, c.clearArgs(), status)
}

// AppendStatusOf is AppendStatus for a call whose arguments in the clear are
// args: an RPCSEC_GSS call's as the GSS stage unwrapped them, which an NLM
// cookie and a COMPOUND's tag are read from.
func AppendStatusOf(dst []byte, c Call, args []byte, status uint32) []byte {
	switch head(c, args) {
	case headStatus:
		return binary.BigEndian.AppendUint32(dst, status)
	case headCookie:
		k := cookie(args)
		dst = binary.BigEndian.AppendUint32(dst, uint32(len(k)))
		dst = append(dst, k...)
		for range Pad(len(k)) {
			dst = append(dst, 0)
		}
		return binary.BigEndian.AppendUint32(dst, status)
	case headCompound:
		if status == 0 {
			return dst
		}
		tag, _, _ := CompoundPrefix(args)
		return AppendCompoundStatus(dst, status, tag, 0)
	}
	return dst
}

// StatusLen is the most AppendStatus writes for c.
func StatusLen(c Call) int { return StatusLenOf(c, c.clearArgs()) }

// StatusLenOf is the most AppendStatusOf writes for c and args.
func StatusLenOf(c Call, args []byte) int {
	switch head(c, args) {
	case headStatus:
		return statusLen
	case headCookie:
		n := len(cookie(args))
		return LengthLen + n + Pad(n) + statusLen
	case headCompound:
		tag, _, _ := CompoundPrefix(args)
		return CompoundStatusLen(len(tag))
	}
	return 0
}

// clearArgs is c's arguments where they are in the clear, and nil for an
// RPCSEC_GSS call whose arguments are a protected body or a context token.
func (c Call) clearArgs() []byte {
	if flavour, body := c.Credential(); !clearArgs(flavour, body) {
		return nil
	}
	return c.Args()
}
