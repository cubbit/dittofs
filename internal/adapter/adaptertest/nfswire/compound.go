package nfswire

import (
	"context"
	"fmt"
)

// NFSv4's version and its COMPOUND procedure (RFC 7530 section 16.2, RFC
// 8881 section 16.2), and the operation codes the scripts send (RFC 8881
// section 18, RFC 7862 section 15).
const (
	nfsV4        = 4
	procCompound = 1

	op4Close           = 4
	op4Create          = 6
	op4DelegPurge      = 7
	op4GetFH           = 10
	op4Lock            = 12
	op4LockT           = 13
	op4LockU           = 14
	op4Lookup          = 15
	op4Open            = 18
	op4OpenAttr        = 19
	op4PutFH           = 22
	op4PutRootFH       = 24
	op4ReadDir         = 26
	op4ExchangeID      = 42
	op4CreateSession   = 43
	op4DestroySession  = 44
	op4FreeStateID     = 45
	op4Sequence        = 53
	op4SetSSV          = 54
	op4TestStateID     = 55
	op4DestroyClientID = 57
	op4ReclaimComplete = 58
	op4IOAdvise        = 63
	op4WriteSame       = 70
)

// NFS4_OK, the one status a script reads before it chases a value out of a
// reply; every other status is the diff's to compare.
const nfs4OK = 0

// The widths of NFSv4's fixed opaques (RFC 8881 section 3.2): a session ID,
// a stateid's other field, and a verifier.
const (
	sessionIDLen = 16
	otherLen     = 12
	verifier4Len = 8
)

// SEQUENCE4resok past its session ID (RFC 8881 section 18.46.2): seqid,
// slotid, highest and target highest slotid, and the status flags.
const sequenceResWords = 5

// FATTR4_MODE's bit (RFC 8881 section 5.8.2.15, attribute 33): bit 1 of
// the bitmap's second word, the only attribute a script sets.
const (
	fattr4ModeWords = 2
	fattr4ModeWord1 = 1 << (33 - 32)
)

// ops is one COMPOUND's operations as they are written: their count and
// their bytes, each operation's code then its arguments.
type ops struct {
	n uint32
	w Writer
}

// op starts the operation code and answers the writer its arguments go to.
func (o *ops) op(code uint32) *Writer {
	o.n++
	o.w.Uint32(code)

	return &o.w
}

// compound sends COMPOUND4args (RFC 8881 section 16.2.1: an empty tag, the
// minor version, the operations) and answers its status and a reader past
// the tag and the result count, at the first operation's result.
func compound(ctx context.Context, s *session, step string, minor uint32, o *ops) (*Reader, uint32, error) {
	var w Writer
	w.String("")
	w.Uint32(minor)
	w.Uint32(o.n)
	body, err := s.call(ctx, step, progNFS, nfsV4, procCompound, append(w.Bytes(), o.w.Bytes()...))
	if err != nil {
		return nil, 0, err
	}
	r := NewReader(body)
	status, err := r.Uint32()
	if err != nil {
		return nil, 0, fmt.Errorf("nfswire: %s: the status: %w", step, err)
	}
	if _, err := r.Opaque(); err != nil {
		return nil, 0, fmt.Errorf("nfswire: %s: the tag: %w", step, err)
	}
	if _, err := r.Uint32(); err != nil {
		return nil, 0, fmt.Errorf("nfswire: %s: the result count: %w", step, err)
	}

	return r, status, nil
}

// resultOK reads one nfs_resop4's code and status (RFC 8881 section
// 16.2.2), refusing a code other than want or a status but NFS4_OK.
func resultOK(r *Reader, step string, want uint32) error {
	code, err := r.Uint32()
	if err != nil {
		return fmt.Errorf("nfswire: %s: the result's operation: %w", step, err)
	}
	if code != want {
		return fmt.Errorf("nfswire: %s: a result of operation %d, want %d", step, code, want)
	}

	return okStatus(r, step, nfs4OK)
}

// resultsOK reads results of operations that carry none past their
// status, as PUTFH, PUTROOTFH, LOOKUP and RECLAIM_COMPLETE's, each NFS4_OK.
func resultsOK(r *Reader, step string, codes ...uint32) error {
	for _, c := range codes {
		if err := resultOK(r, step, c); err != nil {
			return err
		}
	}

	return nil
}

// fattr4Mode writes an fattr4 (RFC 8881 section 3.3.6) that sets mode
// alone: a bitmap of two words, and an attribute list of the mode's word.
func fattr4Mode(w *Writer, mode uint32) {
	w.Uint32(fattr4ModeWords)
	w.Uint32(0)
	w.Uint32(fattr4ModeWord1)
	var attr Writer
	attr.Uint32(mode)
	w.Opaque(attr.Bytes())
}

// skipBitmap reads past a bitmap4 (RFC 8881 section 3.3.5).
func skipBitmap(r *Reader, step string) error {
	n, err := r.Uint32()
	if err != nil {
		return fmt.Errorf("nfswire: %s: a bitmap's length: %w", step, err)
	}
	if _, err := r.Fixed(int(n) * lenWord); err != nil {
		return fmt.Errorf("nfswire: %s: a bitmap: %w", step, err)
	}

	return nil
}

// skipChangeInfo reads past a change_info4 (RFC 8881 section 3.3.11):
// atomic, then the change before and after.
func skipChangeInfo(r *Reader, step string) error {
	if _, err := r.Fixed(lenWord + 2*xdrHyper); err != nil {
		return fmt.Errorf("nfswire: %s: the change info: %w", step, err)
	}

	return nil
}

// stateid is a stateid4 (RFC 8881 section 3.3.12): its seqid and other.
type stateid struct {
	seqid uint32
	other []byte
}

// put writes s.
func (s stateid) put(w *Writer) {
	w.Uint32(s.seqid)
	w.Fixed(s.other)
}

// readStateid reads a stateid4.
func readStateid(r *Reader, step string) (stateid, error) {
	seqid, err := r.Uint32()
	if err != nil {
		return stateid{}, fmt.Errorf("nfswire: %s: a stateid's seqid: %w", step, err)
	}
	other, err := r.Fixed(otherLen)
	if err != nil {
		return stateid{}, fmt.Errorf("nfswire: %s: a stateid's other: %w", step, err)
	}

	return stateid{seqid: seqid, other: append([]byte(nil), other...)}, nil
}

// CREATE_SESSION's channel attributes (RFC 8881 section 18.36.1): the
// fore channel a request of 1 MiB and a reply as large, one slot, so
// SEQUENCE's slot 0 is the only one; the back channel the least a server
// takes, though no flag asks for one.
const (
	foreMaxRequest = 1 << 20
	foreMaxCached  = 4 * 1024
	foreMaxOps     = 16
	backMaxMessage = 4 * 1024
	backMaxOps     = 2
	oneSlot        = 1
	cbProgram      = 0x40000000 // the first of the transient range (RFC 5531 section 7.3)
	authNone       = 0
)

// client41 is one NFSv4.1 or NFSv4.2 client of a run: its minor version,
// the client ID and session EXCHANGE_ID and CREATE_SESSION answered, and
// the last seqid slot 0 took.
type client41 struct {
	s        *session
	minor    uint32
	clientID uint64
	sid      []byte
	seq      uint32
}

// newClient41 sets a client up at minor under the owner string owner:
// EXCHANGE_ID, CREATE_SESSION with no back channel, then SEQUENCE with
// RECLAIM_COMPLETE, the client's first act after a fresh start (RFC 8881
// section 18.51.3).
func newClient41(ctx context.Context, s *session, minor uint32, owner string) (*client41, error) {
	c := &client41{s: s, minor: minor}

	// EXCHANGE_ID4args (section 18.35.1): client_owner4's verifier and
	// owner, no flags, SP4_NONE, and no implementation ID.
	var o ops
	w := o.op(op4ExchangeID)
	w.Fixed([]byte("nfswire!")[:verifier4Len])
	w.String(owner)
	w.Uint32(0)
	w.Uint32(0)
	w.Uint32(0)
	r, err := c.send(ctx, "exchange-id", &o)
	if err != nil {
		return nil, err
	}
	if err := resultOK(r, "exchange-id", op4ExchangeID); err != nil {
		return nil, err
	}
	if c.clientID, err = r.Uint64(); err != nil {
		return nil, fmt.Errorf("nfswire: exchange-id: the client ID: %w", err)
	}
	csSeq, err := r.Uint32()
	if err != nil {
		return nil, fmt.Errorf("nfswire: exchange-id: the sequence ID: %w", err)
	}

	// CREATE_SESSION4args (section 18.36.1): client ID, sequence, flags
	// clear, so no back channel and no persistence, the two channels, the
	// callback program, and one AUTH_NONE security parameter.
	o = ops{}
	w = o.op(op4CreateSession)
	w.Uint64(c.clientID)
	w.Uint32(csSeq)
	w.Uint32(0)
	for _, ch := range [][5]uint32{
		{foreMaxRequest, foreMaxRequest, foreMaxCached, foreMaxOps, oneSlot},
		{backMaxMessage, backMaxMessage, 0, backMaxOps, oneSlot},
	} {
		w.Uint32(0) // ca_headerpadsize
		for _, v := range ch {
			w.Uint32(v)
		}
		w.Uint32(0) // ca_rdma_ird: none
	}
	w.Uint32(cbProgram)
	w.Uint32(1)
	w.Uint32(authNone)
	r, err = c.send(ctx, "create-session", &o)
	if err != nil {
		return nil, err
	}
	if err := resultOK(r, "create-session", op4CreateSession); err != nil {
		return nil, err
	}
	sid, err := r.Fixed(sessionIDLen)
	if err != nil {
		return nil, fmt.Errorf("nfswire: create-session: the session ID: %w", err)
	}
	c.sid = append([]byte(nil), sid...)

	// RECLAIM_COMPLETE4args (section 18.51.1): rca_one_fs false.
	o = c.sequenced(c.next())
	o.op(op4ReclaimComplete).Uint32(0)
	if _, err := c.sendOK(ctx, "reclaim-complete", &o, op4ReclaimComplete); err != nil {
		return nil, err
	}

	return c, nil
}

// next is the seqid slot 0 takes for a new request.
func (c *client41) next() uint32 {
	c.seq++

	return c.seq
}

// sequenced starts a COMPOUND with SEQUENCE4args (RFC 8881 section
// 18.46.1) on slot 0 at seqid: highest slotid 0, cachethis false.
func (c *client41) sequenced(seqid uint32) ops {
	var o ops
	w := o.op(op4Sequence)
	w.Fixed(c.sid)
	w.Uint32(seqid)
	w.Uint32(0)
	w.Uint32(0)
	w.Uint32(0)

	return o
}

// send sends o at the client's minor version and answers the reader at
// its first result, whatever the compound's status.
func (c *client41) send(ctx context.Context, step string, o *ops) (*Reader, error) {
	r, _, err := compound(ctx, c.s, step, c.minor, o)

	return r, err
}

// sendOK sends a COMPOUND sequenced starts and refuses any status but
// NFS4_OK; it answers the reader past SEQUENCE's result and those of the
// operations that carry none, codes, at the next operation's result.
func (c *client41) sendOK(ctx context.Context, step string, o *ops, codes ...uint32) (*Reader, error) {
	r, status, err := compound(ctx, c.s, step, c.minor, o)
	if err != nil {
		return nil, err
	}
	if status != nfs4OK {
		return nil, fmt.Errorf("nfswire: %s answered status %d, want NFS4_OK", step, status)
	}
	if err := resultOK(r, step, op4Sequence); err != nil {
		return nil, err
	}
	if _, err := r.Fixed(sessionIDLen + sequenceResWords*lenWord); err != nil {
		return nil, fmt.Errorf("nfswire: %s: SEQUENCE's result: %w", step, err)
	}
	return r, resultsOK(r, step, codes...)
}

// destroy ends the client: DESTROY_SESSION, then DESTROY_CLIENTID, each a
// COMPOUND of its own with no SEQUENCE (RFC 8881 sections 18.37.3 and
// 18.50.3).
func (c *client41) destroy(ctx context.Context) error {
	var o ops
	o.op(op4DestroySession).Fixed(c.sid)
	if _, err := c.send(ctx, "destroy-session", &o); err != nil {
		return err
	}
	o = ops{}
	o.op(op4DestroyClientID).Uint64(c.clientID)
	_, err := c.send(ctx, "destroy-clientid", &o)

	return err
}
