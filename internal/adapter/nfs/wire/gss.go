package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// RPCSEC_GSS's control and data procedures, its services, and the sequence
// number at which a context must be dropped (RFC 2203 sections 5 and 5.3.3.1).
const (
	GSSProcData         uint32 = 0 // RPCSEC_GSS_DATA
	GSSProcInit         uint32 = 1 // RPCSEC_GSS_INIT
	GSSProcContinueInit uint32 = 2 // RPCSEC_GSS_CONTINUE_INIT
	GSSProcDestroy      uint32 = 3 // RPCSEC_GSS_DESTROY

	GSSSvcNone      uint32 = 1 // rpc_gss_svc_none: the header's checksum alone
	GSSSvcIntegrity uint32 = 2 // rpc_gss_svc_integrity: the arguments checksummed
	GSSSvcPrivacy   uint32 = 3 // rpc_gss_svc_privacy: the arguments encrypted

	// GSSMaxSeq is MAXSEQ: a sequence number at or above it ends its context.
	GSSMaxSeq uint32 = 0x80000000
)

// RPCSEC_GSS's auth_stat values (RFC 5531 section 9, RFC 2203 section 5.3.3.3):
// a credential the server cannot match to a context, and a context it holds no
// longer.
const (
	AuthCredProblem uint32 = 13 // RPCSEC_GSS_CREDPROBLEM
	AuthCtxProblem  uint32 = 14 // RPCSEC_GSS_CTXPROBLEM

	// AuthRejectedCred is AUTH_REJECTEDCRED: a credential the client must
	// begin a new session for (RFC 5531 section 9).
	AuthRejectedCred uint32 = 2
)

// The GSS major statuses a failed context creation answers (RFC 2743
// section 1.2.1.1), each a routine error in bits 16 to 23.
const (
	GSSBadMech        uint32 = 1 << 16  // GSS_S_BAD_MECH: a token of another mechanism
	GSSNoContext      uint32 = 8 << 16  // GSS_S_NO_CONTEXT: no exchange to continue
	GSSDefectiveToken uint32 = 9 << 16  // GSS_S_DEFECTIVE_TOKEN: a token the server will not read
	GSSFailure        uint32 = 13 << 16 // GSS_S_FAILURE: any other failure
)

// gssVersion is RPCSEC_GSS_VERS_1, the only version.
const gssVersion uint32 = 1

var errTrailing = errors.New("bytes left after the value")

// GSSCred is an RPCSEC_GSS credential's body, rpc_gss_cred_vers_1_t (RFC 2203
// section 5).
type GSSCred struct {
	Proc    uint32 // RPCSEC_GSS_DATA, _INIT, _CONTINUE_INIT, _DESTROY
	Seq     uint32
	Service uint32 // rpc_gss_svc_none, _integrity, _privacy
	Handle  []byte // into the record, at most 400 bytes with the rest of the body
}

// DecodeGSSCred reads an RPCSEC_GSS credential's body: version 1, then the
// procedure, sequence number, service and context handle. It refuses another
// version, a procedure or service RFC 2203 does not define, a handle running
// past the body, bytes left after the handle, and an INIT naming a handle,
// which only the server hands out. The handle is a slice of body, never a copy.
func DecodeGSSCred(body []byte) (GSSCred, error) {
	var c GSSCred
	r := reader{b: body}
	v, ok := r.u32()
	if !ok {
		return c, fmt.Errorf("nfs/wire: %w: RPCSEC_GSS's version", errPastRecord)
	}
	if v != gssVersion {
		return c, fmt.Errorf("nfs/wire: RPCSEC_GSS version %d", v)
	}
	for i, p := range []*uint32{&c.Proc, &c.Seq, &c.Service} {
		if *p, ok = r.u32(); !ok {
			return GSSCred{}, fmt.Errorf("nfs/wire: %w: RPCSEC_GSS's field %d", errPastRecord, i+1)
		}
	}
	if c.Proc > GSSProcDestroy {
		return GSSCred{}, fmt.Errorf("nfs/wire: RPCSEC_GSS procedure %d", c.Proc)
	}
	if c.Service < GSSSvcNone || c.Service > GSSSvcPrivacy {
		return GSSCred{}, fmt.Errorf("nfs/wire: RPCSEC_GSS service %d", c.Service)
	}
	at, n, err := r.opaque()
	if err != nil {
		return GSSCred{}, fmt.Errorf("nfs/wire: RPCSEC_GSS's handle: %w", err)
	}
	if r.off != len(body) {
		return GSSCred{}, fmt.Errorf("nfs/wire: %w: %d after RPCSEC_GSS's handle", errTrailing, len(body)-r.off)
	}
	if c.Proc == GSSProcInit && n != 0 {
		return GSSCred{}, fmt.Errorf("nfs/wire: an RPCSEC_GSS INIT naming a %d-byte handle", n)
	}
	c.Handle = body[at : at+n]
	return c, nil
}

// AppendGSSCred appends c's body, as DecodeGSSCred reads it, version 1.
func AppendGSSCred(dst []byte, c GSSCred) []byte {
	dst = binary.BigEndian.AppendUint32(dst, gssVersion)
	dst = binary.BigEndian.AppendUint32(dst, c.Proc)
	dst = binary.BigEndian.AppendUint32(dst, c.Seq)
	dst = binary.BigEndian.AppendUint32(dst, c.Service)
	return appendOpaque(dst, c.Handle)
}

// DecodeGSSInitArg reads an INIT's or CONTINUE_INIT's arguments,
// rpc_gss_init_arg: the context token, a slice of args.
func DecodeGSSInitArg(args []byte) (token []byte, err error) {
	return onlyOpaque(args, "rpc_gss_init_arg")
}

// AppendGSSInitRes appends rpc_gss_init_res: the context handle, the major
// and minor status, the sequence window and the reply token (RFC 2203 section
// 5.2.3.1).
func AppendGSSInitRes(dst, handle []byte, major, minor, window uint32, token []byte) []byte {
	dst = appendOpaque(dst, handle)
	dst = binary.BigEndian.AppendUint32(dst, major)
	dst = binary.BigEndian.AppendUint32(dst, minor)
	dst = binary.BigEndian.AppendUint32(dst, window)
	return appendOpaque(dst, token)
}

// GSSSeqNumLen is seq_num's width, which rpc_gss_integ_data's and
// rpc_gss_priv_data's bodies open with (RFC 2203 section 5.3.3.4).
const GSSSeqNumLen = XDRUnit

// GSSInitResLen is what AppendGSSInitRes writes for a handle of handleLen
// bytes and a token of tokenLen: each opaque's length word, bytes and
// padding, and the gss_major, gss_minor and seq_window words.
func GSSInitResLen(handleLen, tokenLen int) int {
	const majorLen, minorLen, windowLen = XDRUnit, XDRUnit, XDRUnit
	return LengthLen + handleLen + Pad(handleLen) + majorLen + minorLen + windowLen +
		LengthLen + tokenLen + Pad(tokenLen)
}

// GSSIntegBody reads a call's arguments at rpc_gss_svc_integrity,
// rpc_gss_integ_data: body is databody_integ whole, the sequence number and
// the procedure's arguments the checksum covers, and checksum the MIC over it,
// both slices of args (RFC 2203 section 5.3.2.2).
func GSSIntegBody(args []byte) (body, checksum []byte, err error) {
	r := reader{b: args}
	at, n, err := r.opaque()
	if err != nil {
		return nil, nil, fmt.Errorf("nfs/wire: rpc_gss_integ_data's body: %w", err)
	}
	cat, cn, err := r.opaque()
	if err != nil {
		return nil, nil, fmt.Errorf("nfs/wire: rpc_gss_integ_data's checksum: %w", err)
	}
	if r.off != len(args) {
		return nil, nil, fmt.Errorf("nfs/wire: %w: %d after rpc_gss_integ_data", errTrailing, len(args)-r.off)
	}
	return args[at : at+n], args[cat : cat+cn], nil
}

// GSSPrivBody reads a call's arguments at rpc_gss_svc_privacy,
// rpc_gss_priv_data: the wrap token sealing the sequence number and the
// procedure's arguments, a slice of args (RFC 2203 section 5.3.2.3).
func GSSPrivBody(args []byte) (wrapped []byte, err error) {
	return onlyOpaque(args, "rpc_gss_priv_data")
}

// onlyOpaque reads b as exactly one XDR opaque and returns its body.
func onlyOpaque(b []byte, what string) ([]byte, error) {
	r := reader{b: b}
	at, n, err := r.opaque()
	if err != nil {
		return nil, fmt.Errorf("nfs/wire: %s: %w", what, err)
	}
	if r.off != len(b) {
		return nil, fmt.Errorf("nfs/wire: %w: %d after %s", errTrailing, len(b)-r.off, what)
	}
	return b[at : at+n], nil
}

// appendOpaque appends b as an XDR opaque: its length, its bytes, and zeros
// padding it to four.
func appendOpaque(dst, b []byte) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(b)))
	dst = append(dst, b...)
	for range Pad(len(b)) {
		dst = append(dst, 0)
	}
	return dst
}

// clearArgs reports whether a call whose credential is flavour and body
// carries its program's arguments in the clear: any call but an RPCSEC_GSS
// one, and of those only a DATA call at rpc_gss_svc_none. Under integrity or
// privacy the arguments are a protected body (RFC 2203 section 5.3.2), an
// INIT's or CONTINUE_INIT's are a context token, and a credential that does
// not decode says nothing of them.
//
// decision: the header reads an RPCSEC_GSS credential's procedure and service,
// though the credential is judged only by the GSS stage at unwrap (RFC 21
// section 11.1), because whether a COMPOUND's tag and minor version can be read
// with the header depends on them. It judges nothing: a call whose credential
// does not decode, or whose arguments are not in the clear, is parsed up to its
// verifier with no COMPOUND prefix, so it reaches the stage, which refuses or
// unwraps it, rather than failing to decode on its ciphertext. Its minor
// version is therefore not known until the arguments are unwrapped. Overturned
// if the header must route such a call by minor version before unwrap.
//
// A GSS call whose header does not read SEQUENCE has no marked slot: SEQUENCE
// then answers SEQUENCE_POS for it for ever (ops/v4/sequence.go). The stage that
// serves GSS must read SEQUENCE from the unwrapped arguments before Admit.
func clearArgs(flavour uint32, body []byte) bool {
	if flavour != AuthGSS {
		return true
	}
	c, err := DecodeGSSCred(body)
	return err == nil && c.Proc == GSSProcData && c.Service == GSSSvcNone
}

// Checksummed is the part of a call RFC 2203 section 5.3.1's header checksum
// covers: its bytes from the XID through the credential, a slice of c. It is
// nil for a call whose credential the parse did not read whole.
func (c Call) Checksummed() []byte {
	f, err := c.fields()
	if err != nil || !f.credOK {
		return nil
	}
	return c[:f.credAt+f.credLen+Pad(f.credLen)]
}

// CompoundPrefix reads the head of a COMPOUND's arguments, args as RPCSEC_GSS
// leaves them once their protection is removed: the tag, a slice of args,
// and the minor version. ok is false where args do not hold both whole.
func CompoundPrefix(args []byte) (tag []byte, minor uint32, ok bool) {
	r := reader{b: args}
	at, n, err := r.opaque()
	if err != nil {
		return nil, 0, false
	}
	if minor, ok = r.u32(); !ok {
		return nil, 0, false
	}
	return args[at : at+n], minor, true
}

// CompoundSequence reads the SEQUENCE a COMPOUND of minor version 1 or above
// opens with from args, as CompoundPrefix reads them; ok is false as
// Call.Sequence's is.
func CompoundSequence(args []byte) (s Sequence, ok bool) {
	r := reader{b: args}
	if _, _, err := r.opaque(); err != nil {
		return s, false
	}
	minor, ok := r.u32()
	if !ok {
		return s, false
	}
	return readSequence(&r, minor)
}

// CompoundOps reads the operation count of a COMPOUND from args, as
// CompoundPrefix reads them; ok is false as Call.Ops's is.
func CompoundOps(args []byte) (n uint32, ok bool) {
	r := reader{b: args}
	if _, _, err := r.opaque(); err != nil {
		return 0, false
	}

	if _, ok := r.u32(); !ok {
		return 0, false
	}

	return r.u32()
}

// CompoundFirstOp reads the code of a COMPOUND's first operation from args, as
// CompoundPrefix reads them; ok is false for a COMPOUND naming no operation,
// and as Call.FirstOp's ok is.
func CompoundFirstOp(args []byte) (op uint32, ok bool) {
	r := reader{b: args}
	if _, _, err := r.opaque(); err != nil {
		return 0, false
	}

	if _, ok := r.u32(); !ok {
		return 0, false
	}

	if n, ok := r.u32(); !ok || n == 0 {
		return 0, false
	}

	return r.u32()
}

// PutReplyVerifier puts verf, under flavour, in place of the empty AUTH_NONE
// verifier AppendAccepted wrote in reply, shifting what follows it, and
// returns the reply. It grows reply within its capacity and fails where the
// capacity is short, or where reply is not an accepted reply carrying that
// empty verifier: a denied reply carries no verifier (RFC 5531 section 9).
func PutReplyVerifier(reply []byte, flavour uint32, verf []byte) ([]byte, error) {
	if len(reply) < VerfBodyOff || binary.BigEndian.Uint32(reply[ReplyStatOff:]) != ReplyAccepted {
		return reply, errors.New("nfs/wire: a verifier for a reply that is not accepted")
	}
	if binary.BigEndian.Uint32(reply[VerfOff:]) != AuthNone || binary.BigEndian.Uint32(reply[VerfLenOff:]) != 0 {
		return reply, errors.New("nfs/wire: a reply whose verifier is already set")
	}
	grow := len(verf) + Pad(len(verf))
	if cap(reply)-len(reply) < grow {
		return reply, fmt.Errorf("nfs/wire: a reply with room for %d bytes, its verifier needs %d", cap(reply)-len(reply), grow)
	}
	n := len(reply)
	reply = reply[:n+grow]
	copy(reply[VerfBodyOff+grow:], reply[VerfBodyOff:n])
	binary.BigEndian.PutUint32(reply[VerfOff:], flavour)
	binary.BigEndian.PutUint32(reply[VerfLenOff:], uint32(len(verf)))
	clear(reply[VerfBodyOff+copy(reply[VerfBodyOff:], verf) : VerfBodyOff+grow])
	return reply, nil
}
