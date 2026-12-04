package nfswire

import (
	"context"
	"fmt"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
)

// The minor versions the NFSv4 scripts speak (RFC 7530, RFC 8881, RFC
// 7862), and the export's name in the pseudo-filesystem, which both servers
// root at "/".
const (
	minor0     = 0
	minor1     = 1
	minor2     = 2
	exportName = "nfswire"
)

// v41Session is the session area: EXCHANGE_ID, CREATE_SESSION with no back
// channel, SEQUENCE with RECLAIM_COMPLETE, a SEQUENCE, the same SEQUENCE
// replayed, one misordered two past the slot's seqid, DESTROY_SESSION and
// DESTROY_CLIENTID (RFC 8881 sections 18.35 to 18.37, 18.46, 18.50 and
// 18.51; section 2.10.6.1 for the replay and the misorder).
var v41Session = script{
	name:  "v41-session",
	areas: []string{"negotiation", "sessions"},
	labels: []string{
		"EXCHANGE_ID (42)", "CREATE_SESSION (43)", "SEQUENCE (53)", "RECLAIM_COMPLETE (58)",
		"DESTROY_SESSION (44)", "DESTROY_CLIENTID (57)", "OK (0)",
	},
	run: runV41Session,
}

var _ = register(v41Session)

// runV41Session sends the v41-session script over s.
func runV41Session(ctx context.Context, s *session) error {
	c, err := newClient41(ctx, s, minor1, "nfswire-v41-session")
	if err != nil {
		return err
	}
	seqid := c.next()
	o := c.sequenced(seqid)
	if _, err := c.sendOK(ctx, "sequence", &o); err != nil {
		return err
	}
	o = c.sequenced(seqid)
	if _, err := c.send(ctx, "sequence-replay", &o); err != nil {
		return err
	}
	o = c.sequenced(seqid + 2)
	if _, err := c.send(ctx, "sequence-misordered", &o); err != nil {
		return err
	}

	return c.destroy(ctx)
}

// OPEN's and LOCK's arguments (RFC 8881 sections 18.16.1 and 18.10.1): the
// share access both ways with the want flag that refuses a delegation, deny
// none, the open types and create modes, CLAIM_NULL, and a write lock over
// the first lockLen bytes.
const (
	shareAccessRead  = 1
	shareAccessBoth  = 3
	wantNoDeleg      = 0x0400
	shareDenyNone    = 0
	openNoCreate     = 0
	openCreate       = 1
	createUnchecked4 = 0
	claimNull        = 0
	writeLock        = 2
	lockLen          = 100
)

// open_delegation4's types (RFC 8881 section 18.16.2): none, read, write
// and none with a reason, and the two reasons that carry a flag.
const (
	delegNone        = 0
	delegNoneExt     = 3
	wndContention    = 1
	wndResource      = 2
	openFile         = "v41-open-lock"
	openOwnerName    = "open-owner"
	lockOwnerName    = "lock-owner"
	lockOwnerTesting = "lock-owner-test"
)

// v41OpenLock is the opens and locks area: OPEN creating and OPEN of the
// file it made, a LOCK, a conflicting LOCKT from another lock owner, LOCKU,
// TEST_STATEID of both stateids, FREE_STATEID of the lock's, a CLOSE with
// the open stateid a seqid ahead and the CLOSE (RFC 8881 sections 18.2,
// 18.10 to 18.12, 18.16, 18.38 and 18.48). Every OPEN wants no delegation,
// so neither server grants one or probes a callback, and a delegation
// granted stops the run.
var v41OpenLock = script{
	name:  "v41-open-lock",
	areas: []string{"opens", "locks"},
	labels: []string{
		"EXCHANGE_ID (42)", "CREATE_SESSION (43)", "SEQUENCE (53)", "PUTROOTFH (24)",
		"LOOKUP (15)", "OPEN (18)", "GETFH (10)", "PUTFH (22)", "LOCK (12)", "LOCKT (13)",
		"LOCKU (14)", "TEST_STATEID (55)", "FREE_STATEID (45)", "CLOSE (4)", "OK (0)",
	},
	run: runV41OpenLock,
}

var _ = register(v41OpenLock)

// runV41OpenLock sends the v41-open-lock script over s.
func runV41OpenLock(ctx context.Context, s *session) error {
	c, err := newClient41(ctx, s, minor1, "nfswire-v41-open-lock")
	if err != nil {
		return err
	}

	if _, _, err := c.open(ctx, "open-create", openFile, shareAccessBoth, openCreate); err != nil {
		return err
	}
	opened, fh, err := c.open(ctx, "open", openFile, shareAccessRead, openNoCreate)
	if err != nil {
		return err
	}

	locked, err := c.lock(ctx, "lock", fh, opened)
	if err != nil {
		return err
	}

	// LOCKT4args (section 18.11.1): the range of the lock, by another lock
	// owner of the same client: NFS4ERR_DENIED.
	o := c.onFile(fh)
	w := o.op(op4LockT)
	w.Uint32(writeLock)
	w.Uint64(0)
	w.Uint64(lockLen)
	w.Uint64(c.clientID)
	w.String(lockOwnerTesting)
	if _, err := c.send(ctx, "lockt-conflict", &o); err != nil {
		return err
	}

	// LOCKU4args (section 18.12.1): type, seqid, the lock stateid, range.
	o = c.onFile(fh)
	w = o.op(op4LockU)
	w.Uint32(writeLock)
	w.Uint32(0)
	locked.put(w)
	w.Uint64(0)
	w.Uint64(lockLen)
	r, err := c.sendOK(ctx, "locku", &o, op4PutFH)
	if err != nil {
		return err
	}
	if err := resultOK(r, "locku", op4LockU); err != nil {
		return err
	}
	if locked, err = readStateid(r, "locku"); err != nil {
		return err
	}

	// TEST_STATEID4args (section 18.48.1): both stateids.
	o = c.sequenced(c.next())
	w = o.op(op4TestStateID)
	w.Uint32(2)
	opened.put(w)
	locked.put(w)
	if _, err := c.sendOK(ctx, "test-stateid", &o); err != nil {
		return err
	}

	// FREE_STATEID4args (section 18.38.1): the lock stateid, its lock gone.
	o = c.sequenced(c.next())
	locked.put(o.op(op4FreeStateID))
	if _, err := c.sendOK(ctx, "free-stateid", &o, op4FreeStateID); err != nil {
		return err
	}

	// CLOSE4args (section 18.2.1): seqid, the open stateid. First a seqid
	// the stateid has not reached, NFS4ERR_BAD_STATEID (section 8.2.2),
	// then its own.
	ahead := opened
	ahead.seqid++
	for _, cl := range []struct {
		step string
		sid  stateid
	}{
		{"close-bad-seqid", ahead},
		{"close", opened},
	} {
		o = c.onFile(fh)
		w = o.op(op4Close)
		w.Uint32(0)
		cl.sid.put(w)
		if _, err := c.send(ctx, cl.step, &o); err != nil {
			return err
		}
	}

	return c.destroy(ctx)
}

// open sends OPEN of name in the export with access, creating it under how
// at modeFile, then GETFH, and answers the open stateid and the file's
// handle (RFC 8881 section 18.16). OPEN4args (section 18.16.1): seqid,
// share access and deny, the open owner, openflag4, open_claim4.
func (c *client41) open(ctx context.Context, step, name string, access, how uint32) (stateid, []byte, error) {
	o := c.sequenced(c.next())
	o.op(op4PutRootFH)
	o.op(op4Lookup).String(exportName)
	w := o.op(op4Open)
	w.Uint32(0)
	w.Uint32(access | wantNoDeleg)
	w.Uint32(shareDenyNone)
	w.Uint64(c.clientID)
	w.String(openOwnerName)
	w.Uint32(how)
	if how == openCreate {
		w.Uint32(createUnchecked4)
		fattr4Mode(w, modeFile)
	}
	w.Uint32(claimNull)
	w.String(name)
	o.op(op4GetFH)
	r, err := c.sendOK(ctx, step, &o, op4PutRootFH, op4Lookup)
	if err != nil {
		return stateid{}, nil, err
	}
	if err := resultOK(r, step, op4Open); err != nil {
		return stateid{}, nil, err
	}
	sid, err := openResult(r, step)
	if err != nil {
		return stateid{}, nil, err
	}
	if err := resultOK(r, step, op4GetFH); err != nil {
		return stateid{}, nil, err
	}
	fh, err := readOpaque(r, step)

	return sid, fh, err
}

// onFile starts a sequenced COMPOUND whose current filehandle is fh.
func (c *client41) onFile(fh []byte) ops {
	o := c.sequenced(c.next())
	o.op(op4PutFH).Opaque(fh)

	return o
}

// lock sends a write LOCK of the first lockLen bytes of fh by a new lock
// owner from opened, and answers the lock stateid. LOCK4args (RFC 8881
// section 18.10.1): the type, no reclaim, the range, and a new lock
// owner's open_to_lock_owner4.
func (c *client41) lock(ctx context.Context, step string, fh []byte, opened stateid) (stateid, error) {
	o := c.onFile(fh)
	w := o.op(op4Lock)
	w.Uint32(writeLock)
	w.Uint32(0)
	w.Uint64(0)
	w.Uint64(lockLen)
	w.Uint32(1)
	w.Uint32(0)
	opened.put(w)
	w.Uint32(0)
	w.Uint64(c.clientID)
	w.String(lockOwnerName)
	r, err := c.sendOK(ctx, step, &o, op4PutFH)
	if err != nil {
		return stateid{}, err
	}
	if err := resultOK(r, step, op4Lock); err != nil {
		return stateid{}, err
	}

	return readStateid(r, step)
}

// openResult reads OPEN4resok (RFC 8881 section 18.16.2) and answers its
// stateid: the stateid, change info, rflags, the attributes set and the
// delegation, which must be none, since every OPEN here wants none.
func openResult(r *Reader, step string) (stateid, error) {
	sid, err := readStateid(r, step)
	if err != nil {
		return stateid{}, err
	}
	if err := skipChangeInfo(r, step); err != nil {
		return stateid{}, err
	}
	if _, err := r.Uint32(); err != nil {
		return stateid{}, fmt.Errorf("nfswire: %s: rflags: %w", step, err)
	}
	if err := skipBitmap(r, step); err != nil {
		return stateid{}, err
	}
	deleg, err := r.Uint32()
	if err != nil {
		return stateid{}, fmt.Errorf("nfswire: %s: the delegation: %w", step, err)
	}
	switch deleg {
	case delegNone:
	case delegNoneExt:
		why, err := r.Uint32()
		if err != nil {
			return stateid{}, fmt.Errorf("nfswire: %s: why no delegation: %w", step, err)
		}
		if why == wndContention || why == wndResource {
			if _, err := r.Uint32(); err != nil {
				return stateid{}, fmt.Errorf("nfswire: %s: why no delegation: %w", step, err)
			}
		}
	default:
		return stateid{}, fmt.Errorf("nfswire: %s granted delegation type %d, wanting none", step, deleg)
	}

	return sid, nil
}

// READDIR4resok's bytes but its entries' (RFC 8881 section 18.23.2): the
// cookie verifier, the list's closing value_follows and eof. An entry4 with
// no attribute asked adds value_follows, its cookie, its name's length and
// padded name, and an empty fattr4: a bitmap of no words and no values.
const (
	readdir4Fixed = verifier4Len + lenWord + lenWord
	entry4Fixed   = lenWord + xdrHyper + lenWord + lenWord + lenWord
	nf4Dir        = 2 // nfs_ftype4's NF4DIR (RFC 8881 section 3.3.15)
)

// v4ReadDir is the NFSv4 listing area at its buffer edges, at minor
// version 0 so it needs no client: READDIR whole, at the maxcount that fits
// one entry, and one byte less, NFS4ERR_TOOSMALL (RFC 8881 section
// 18.23.3). Its directory's entries are three directories CREATE makes,
// each of a one-byte name, so whichever a server lists first fits the same
// maxcount.
var v4ReadDir = script{
	name:  "v4-readdir",
	areas: []string{"listing"},
	labels: []string{
		"PUTROOTFH (24)", "LOOKUP (15)", "CREATE (6)", "GETFH (10)", "PUTFH (22)",
		"READDIR (26)", "OK (0)",
	},
	run: runV4ReadDir,
}

var _ = register(v4ReadDir)

// runV4ReadDir sends the v4-readdir script over s.
func runV4ReadDir(ctx context.Context, s *session) error {
	// CREATE4args (section 18.4.1): NF4DIR, the name, a mode.
	create := func(o *ops, name string) {
		w := o.op(op4Create)
		w.Uint32(nf4Dir)
		w.String(name)
		fattr4Mode(w, modeDir)
	}
	var o ops
	o.op(op4PutRootFH)
	o.op(op4Lookup).String(exportName)
	create(&o, "v4-readdir")
	o.op(op4GetFH)
	r, status, err := compound(ctx, s, "create-dir", minor0, &o)
	if err != nil {
		return err
	}
	if status != nfs4OK {
		return fmt.Errorf("nfswire: create-dir answered status %d, want NFS4_OK", status)
	}
	if err := resultsOK(r, "create-dir", op4PutRootFH, op4Lookup); err != nil {
		return err
	}
	if err := resultOK(r, "create-dir", op4Create); err != nil {
		return err
	}
	if err := skipChangeInfo(r, "create-dir"); err != nil {
		return err
	}
	if err := skipBitmap(r, "create-dir"); err != nil {
		return err
	}
	if err := resultOK(r, "create-dir", op4GetFH); err != nil {
		return err
	}
	dir, err := readOpaque(r, "create-dir")
	if err != nil {
		return err
	}

	for _, name := range []string{"a", "b", "c"} {
		o = ops{}
		o.op(op4PutFH).Opaque(dir)
		create(&o, name)
		if _, status, err := compound(ctx, s, "create-"+name, minor0, &o); err != nil {
			return err
		} else if status != nfs4OK {
			return fmt.Errorf("nfswire: create-%s answered status %d, want NFS4_OK", name, status)
		}
	}

	// READDIR4args (section 18.23.1): cookie, cookieverf, dircount,
	// maxcount, and no attribute asked.
	one := readdir4Fixed + entry4Fixed + padToUnit(len("a"))
	for _, rd := range []struct {
		step     string
		maxcount int
	}{
		{"readdir", readdirAll},
		{"readdir-one", one},
		{"readdir-toosmall", one - 1},
	} {
		o = ops{}
		o.op(op4PutFH).Opaque(dir)
		w := o.op(op4ReadDir)
		w.Uint64(0)
		w.Fixed(make([]byte, verifier4Len))
		w.Uint32(uint32(rd.maxcount))
		w.Uint32(uint32(rd.maxcount))
		w.Uint32(0)
		if _, _, err := compound(ctx, s, rd.step, minor0, &o); err != nil {
			return err
		}
	}

	return nil
}

// v4NotSupp is the not-supported area: each operation both servers answer
// NFS4ERR_NOTSUPP, at minor version 2, where every one of them is defined,
// each the last of a COMPOUND of its own: OPENATTR, DELEGPURGE, SET_SSV,
// IO_ADVISE and WRITE_SAME. ALLOCATE is left out: RFC 21 section 9.3 has
// DittoFS refuse it where knfsd serves it.
var v4NotSupp = script{
	name:  "v4-notsupp",
	areas: []string{"not supported"},
	labels: []string{
		"EXCHANGE_ID (42)", "CREATE_SESSION (43)", "SEQUENCE (53)", "PUTROOTFH (24)",
		"LOOKUP (15)", "OPENATTR (19)", "DELEGPURGE (7)", "SET_SSV (54)", "IO_ADVISE (63)",
		"WRITE_SAME (70)", "OK (0)",
	},
	run: runV4NotSupp,
}

var _ = register(v4NotSupp)

// runV4NotSupp sends the v4-notsupp script over s.
func runV4NotSupp(ctx context.Context, s *session) error {
	c, err := newClient41(ctx, s, minor2, "nfswire-v4-notsupp")
	if err != nil {
		return err
	}
	anonymous := stateid{other: make([]byte, otherLen)}
	for _, ns := range []struct {
		step string
		code uint32
		args func(w *Writer)
	}{
		// OPENATTR4args (RFC 8881 section 18.17.1): createdir false.
		{"openattr", op4OpenAttr, func(w *Writer) { w.Uint32(0) }},
		// DELEGPURGE4args (section 18.5.1): the client ID.
		{"delegpurge", op4DelegPurge, func(w *Writer) { w.Uint64(c.clientID) }},
		// SET_SSV4args (section 18.47.1): an SSV and a digest, both empty.
		{"set-ssv", op4SetSSV, func(w *Writer) { w.Opaque(nil); w.Opaque(nil) }},
		// IO_ADVISE4args (RFC 7862 section 15.5.1): the anonymous stateid,
		// offset, count and a bitmap of no hint.
		{"io-advise", op4IOAdvise, func(w *Writer) {
			anonymous.put(w)
			w.Uint64(0)
			w.Uint64(0)
			w.Uint32(0)
		}},
		// WRITE_SAME4args (RFC 7862 section 15.12.1): the anonymous
		// stateid, FILE_SYNC4, and an app_data_block4 of one empty block.
		{"write-same", op4WriteSame, func(w *Writer) {
			anonymous.put(w)
			w.Uint32(stableFileSync)
			w.Uint64(0)
			w.Uint64(1)
			w.Uint64(1)
			w.Uint64(0)
			w.Uint32(0)
			w.Uint64(0)
			w.Opaque(nil)
		}},
	} {
		o := c.sequenced(c.next())
		o.op(op4PutRootFH)
		o.op(op4Lookup).String(exportName)
		ns.args(o.op(ns.code))
		if _, err := c.send(ctx, ns.step, &o); err != nil {
			return err
		}
	}

	return c.destroy(ctx)
}

// The RPC credential flavours a script names itself (RFC 5531 section 8.2,
// RFC 9289 section 4.1): AUTH_TLS's probe, and the verifier that answers
// it, AUTH_NONE whose body is STARTTLS.
const (
	authTLS  = 7
	startTLS = "STARTTLS"
)

// tlsProbe is the security area's one script with security on: the NULL
// call that probes for RPC-with-TLS, credential AUTH_TLS and an AUTH_NONE
// verifier, both empty, answered by an AUTH_NONE verifier of STARTTLS (RFC
// 9289 section 4.1). It upgrades nothing: the handshake that would follow
// is each side's TLS library's, not NFS's.
var tlsProbe = script{
	name:   "tls-probe",
	areas:  []string{"security"},
	labels: []string{"NULL (0)"},
	run:    runTLSProbe,
}

var _ = register(tlsProbe)

// runTLSProbe sends the tls-probe script over s.
func runTLSProbe(ctx context.Context, s *session) error {
	reply, err := s.send(ctx, "nfs4-null-tls", nfsclient.Call{
		Prog: progNFS, Vers: nfsV4, Proc: procNull,
		Cred: nfsclient.Auth{Flavour: authTLS},
		Verf: nfsclient.Auth{Flavour: authNone},
	})
	if err != nil {
		return err
	}
	if reply.Verf.Flavour != authNone || string(reply.Verf.Body) != startTLS {
		return fmt.Errorf(
			"nfswire: nfs4-null-tls answered verifier flavour %d body %q, want %d %q",
			reply.Verf.Flavour, reply.Verf.Body, authNone, startTLS,
		)
	}

	return nil
}
