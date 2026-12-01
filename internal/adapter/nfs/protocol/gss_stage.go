package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The refusals the GSS stage answers at unwrap (RFC 21 section 10, RFC 2203
// section 5.3.3.3): a context the server cannot match the call to, or whose
// header checksum fails, CREDPROBLEM; a context ended by MAXSEQ or its
// ticket's end, CTXPROBLEM; a sequence number below the window or already
// seen, dropped unanswered.
var (
	errGSSCredProblem = errors.New("nfs: RPCSEC_GSS: the credential matches no context it proves")
	errGSSCtxProblem  = errors.New("nfs: RPCSEC_GSS: the context has ended")
	errGSSDropped     = errors.New("nfs: RPCSEC_GSS: a sequence number outside the window or already seen")
	// errGSSGarbage is a protected body whose checksum or seal fails, or
	// whose sequence number is not the credential's: GARBAGE_ARGS, signed
	// under the context the header proved (RFC 20 section 5.5).
	errGSSGarbage = errors.New("nfs: RPCSEC_GSS: a protected body that does not verify")
)

// gssVerfRoom is what a reply's verifier grows by when the stage signs it:
// the MIC token in place of the empty AUTH_NONE body.
const gssVerfRoom = gss.MICTokenLen + (4-gss.MICTokenLen%4)%4

// What a reply's results grow by when the stage protects them (RFC 2203
// section 5.3.3.4): at integrity, rpc_gss_integ_data's two lengths, the
// sequence number, the checksum and the body's padding to four; at privacy,
// rpc_gss_priv_data's length, the sequence number, the room Wrap seals them
// in and the padding to four.
const (
	gssIntegRoom = 4 + 4 + 3 + 4 + gssVerfRoom
	gssPrivRoom  = 4 + 4 + gss.WrapHeadroom + gss.WrapTailroom + 3
)

// gssReplyRoom is what the GSS stage grows a reply to a call under cred by:
// the verifier, and for a data call the room its service's transform adds.
func gssReplyRoom(cred wire.GSSCred) int {
	if cred.Proc != wire.GSSProcData {
		return gssVerfRoom
	}
	switch cred.Service {
	case wire.GSSSvcIntegrity:
		return gssVerfRoom + gssIntegRoom
	case wire.GSSSvcPrivacy:
		return gssVerfRoom + gssPrivRoom
	}
	return gssVerfRoom
}

// gssHeader is an RPCSEC_GSS call's header once the stage has read its
// credential: the record's view, the credential, the arguments as Unwrap left
// them, a COMPOUND's prefix read from them, and what signs the reply.
type gssHeader struct {
	header
	cred wire.GSSCred
	args []byte

	tag      []byte // a COMPOUND's tag, read from args
	minor    uint32 // a COMPOUND's minor version, read from args
	compound bool   // the call is a COMPOUND whose prefix args hold

	// seqArgs is the SEQUENCE an NFSv4.1 COMPOUND opens with, read from args
	// as Unwrap left them, never from the record, whose arguments may be
	// protected; seqArgsOK as Call.Sequence's ok.
	seqArgs   wire.Sequence
	seqArgsOK bool

	// ctx is the context the header checksum proved, and g its gss.Context,
	// held here so the reply is signed under it though another call deletes
	// the context meanwhile. Both nil for a call nothing proved: an INIT, a
	// CONTINUE_INIT and every refusal at unwrap. An INIT that sets up a
	// context sets g alone, for its reply's verifier.
	ctx *gssContext
	g   *gss.Context
	// seq is what the reply verifier's MIC covers: the call's sequence
	// number, or an INIT's window (RFC 2203 sections 5.2.3.1 and 5.3.3.2).
	seq uint32
}

// Op is the control procedure for INIT, CONTINUE_INIT and DESTROY, which
// key the control table, and the call's procedure for a data call.
func (h *gssHeader) Op() uint32 {
	if h.control() {
		return h.cred.Proc
	}
	return h.header.Op()
}

// Version is a COMPOUND's minor version as its arguments carry it, 0 for a
// control procedure, which the control table serves at version 0, and the
// header's own for any other call.
func (h *gssHeader) Version() core.Version {
	switch {
	case h.control():
		return 0
	case h.compound:
		return core.Version(h.minor)
	}
	return h.header.Version()
}

// control reports whether the credential names a control procedure.
func (h *gssHeader) control() bool { return h.cred.Proc != wire.GSSProcData }

// gssIdentity is the principal the call's context proved and its
// credential's service, which a slot's caller key holds; a call nothing
// proved has the zero principal.
func (h *gssHeader) gssIdentity() (vfs.Principal, uint32) {
	if h.ctx == nil {
		return vfs.Principal{}, h.cred.Service
	}
	return h.ctx.principal, h.cred.Service
}

// sequence is the SEQUENCE the call's arguments open with, read from them
// as Unwrap left them.
func (h *gssHeader) sequence() (wire.Sequence, bool) { return h.seqArgs, h.seqArgsOK }

// headerOf is h as the stages read it: the record's view, and the GSS header
// it is part of where the GSS stage read its credential.
func headerOf(h core.Header) (header, *gssHeader, bool) {
	switch hd := h.(type) {
	case header:
		return hd, nil, true
	case *gssHeader:
		return hd.header, hd, true
	}
	return header{}, nil, false
}

// prefix is a COMPOUND's minor version and tag: as the record holds them for
// a call in the clear, and as Unwrap read them from the arguments for an
// RPCSEC_GSS call, whose record may hold them protected.
func prefix(hd header, gh *gssHeader) (minor int, tag []byte, compound bool) {
	if gh != nil {
		return int(gh.minor), gh.tag, gh.compound
	}
	c := hd.call()
	minor, compound = c.MinorVersion()
	return minor, c.Tag(), compound
}

// gssStage is the Security stage of every connection (RFC 20 section 4.7):
// it verifies an RPCSEC_GSS call against the context table every connection
// shares, and signs its reply; a call of any other flavour passes unchanged.
type gssStage struct {
	table *gssTable
}

// Unwrap judges an RPCSEC_GSS call, or passes any other unchanged. The
// credential must decode, AUTH_BADCRED otherwise (RFC 21 section 11.1). A
// control procedure on a procedure other than NULL is AUTH_BADCRED too, a
// DESTROY's once its checksum verified. INIT
// and CONTINUE_INIT pass unverified, since no context exists yet, under an
// AUTH_NONE verifier, AUTH_BADVERF otherwise. A data call or a DESTROY
// must name a context the table holds, and its header checksum, the
// verifier, must verify under it, CREDPROBLEM otherwise; then its sequence
// number goes through the context's window and ends: CTXPROBLEM for a
// context ended, dropped for a number below the window or seen. A refusal
// comes back with the header and no context, so its reply is not signed.
func (g *gssStage) Unwrap(h core.Header, _ *resources.Buf, _ core.Header) (core.Header, error) {
	hd, ok := h.(header)
	if !ok {
		return h, nil
	}
	c := hd.call()
	flavour, body := c.Credential()
	if flavour != wire.AuthGSS {
		return h, nil
	}
	cred, err := wire.DecodeGSSCred(body)
	if err != nil {
		return h, errAuthCred
	}
	gh := &gssHeader{header: hd, cred: cred, args: c.Args()}
	// decision: a control procedure is served only on procedure NULL, as RFC
	// 2203 section 5.2 sends it, and refused AUTH_BADCRED on any other, as
	// knfsd refuses it: an INIT or CONTINUE_INIT at once, a DESTROY once its
	// checksum verified, so a forged one is CREDPROBLEM as any forgery is,
	// and before its sequence number reaches the window, so it touches no
	// context. Overturned if a client is shown to send one on another
	// procedure.
	notNull := gh.control() && c.Procedure() != 0
	vflavour, verf := c.Verifier()
	if cred.Proc == wire.GSSProcInit || cred.Proc == wire.GSSProcContinueInit {
		switch {
		case notNull:
			return gh, errAuthCred
		case vflavour != wire.AuthNone || len(verf) != 0:
			return gh, errAuthVerf
		}
		return gh, nil
	}
	ctx, ok := g.table.get(cred.Handle)
	if !ok || vflavour != wire.AuthGSS || ctx.g.VerifyMIC(c.Checksummed(), verf) != nil {
		return gh, errGSSCredProblem
	}
	if notNull {
		return gh, errAuthCred
	}
	switch ctx.check(cred.Seq, g.table.clock.Now()) {
	case verdictCtxProblem:
		return gh, errGSSCtxProblem
	case verdictDrop:
		return gh, errGSSDropped
	}
	gh.ctx, gh.g, gh.seq = ctx, ctx.g, cred.Seq
	if cred.Proc != wire.GSSProcData {
		return gh, nil // a DESTROY's arguments are void, and never protected
	}
	if err := gh.unprotect(); err != nil {
		return gh, errGSSGarbage
	}
	if c.Program() == wire.ProgNFS && c.Version() == wire.VersNFS4 && c.Procedure() == wire.ProcCompound {
		gh.tag, gh.minor, gh.compound = wire.CompoundPrefix(gh.args)
		gh.seqArgs, gh.seqArgsOK = wire.CompoundSequence(gh.args)
	}
	return gh, nil
}

// unprotect leaves h's args the procedure's arguments in the clear: at
// rpc_gss_svc_integrity, rpc_gss_integ_data's body once its checksum
// verifies; at rpc_gss_svc_privacy, rpc_gss_priv_data's token unsealed where
// it lies in the record; in either, past the sequence number the body starts
// with, which must be the credential's (RFC 2203 section 5.3.2.2).
func (h *gssHeader) unprotect() error {
	var body []byte
	switch h.cred.Service {
	case wire.GSSSvcNone:
		return nil
	case wire.GSSSvcIntegrity:
		b, sum, err := wire.GSSIntegBody(h.args)
		if err != nil {
			return err
		}
		if err := h.g.VerifyMIC(b, sum); err != nil {
			return err
		}
		body = b
	case wire.GSSSvcPrivacy:
		tok, err := wire.GSSPrivBody(h.args)
		if err != nil {
			return err
		}
		if body, err = h.g.Unwrap(tok); err != nil {
			return err
		}
	}
	if len(body) < 4 || binary.BigEndian.Uint32(body) != h.cred.Seq {
		return errors.New("nfs: RPCSEC_GSS: a protected body under another sequence number")
	}
	h.args = body[4:]
	return nil
}

// Wrap signs the reply of a call whose context it holds: the MIC of the
// call's sequence number, or of an INIT's window, in place of the reply's
// empty AUTH_NONE verifier (RFC 2203 sections 5.2.3.1 and 5.3.3.2). A data
// call's successful results are protected at its service, in the buffer
// they lie in (RFC 2203 section 5.3.3.4): at integrity the sequence number
// and results are followed by their checksum, at privacy they are sealed. A
// refusal such as GARBAGE_ARGS carries no results, so it is signed and never
// sealed (RFC 20 section 5.5). A denied reply carries no verifier and is
// sent as it is, so a refusal is never signed under a key nothing proved.
// Once a DESTROY's reply is signed, its context is deleted.
func (g *gssStage) Wrap(h core.Header, reply *resources.Buf) error {
	gh, ok := h.(*gssHeader)
	if !ok || gh.g == nil {
		return nil
	}
	if gh.cred.Proc == wire.GSSProcDestroy {
		defer g.table.delete(gh.cred.Handle)
	}
	// decision: a reply with lent segments, a READ's data Attach joined to
	// it, is refused under every service and its connection closed, before
	// its tail is read as a header: its header lies in a part Wrap does not
	// reach, and krb5i's checksum and krb5p's seal would need the parts
	// joined, a copy of the data RFC 20 section 5.5 forbids. Overturned when
	// a READ row lends its data under RPCSEC_GSS: gss then checksums and
	// seals the parts where they lie.
	if len(reply.AppendBuffers(make([][]byte, 0, 1))) != 1 {
		return errors.New("nfs: RPCSEC_GSS: a reply with lent segments, whose header Wrap cannot sign")
	}
	if len(reply.B) < 12 || binary.BigEndian.Uint32(reply.B[8:]) != 0 {
		return nil // MSG_DENIED: no verifier to sign
	}
	var seq [4]byte
	binary.BigEndian.PutUint32(seq[:], gh.seq)
	mic, err := gh.g.MIC(seq[:])
	if err != nil {
		return fmt.Errorf("nfs: RPCSEC_GSS: the reply's verifier: %w", err)
	}
	if gh.cred.Proc == wire.GSSProcData && gh.cred.Service != wire.GSSSvcNone &&
		len(reply.B) >= wire.AcceptedLen && binary.BigEndian.Uint32(reply.B[wire.AcceptedLen-4:]) == wire.AcceptSuccess {
		reply.B, err = gh.protect(reply.B, mic)
		return err
	}
	reply.B, err = wire.PutReplyVerifier(reply.B, wire.AuthGSS, mic)
	return err
}

// protect writes the verifier verf into reply, an accepted success under an
// empty AUTH_NONE verifier, and protects its results at h's service, all in
// reply's array: the results move once, to where the verifier and the
// service's head leave them, and are then checksummed or sealed where they
// lie (RFC 2203 section 5.3.3.4). Its capacity must hold gssReplyRoom more.
//
// ponytail: the results move once in the buffer to make room ahead of them,
// as the verifier's own shift does at krb5. Have Encode leave that room
// ahead of the results, so nothing moves, if a profile of a large krb5i or
// krb5p reply shows the move.
func (h *gssHeader) protect(reply, verf []byte) ([]byte, error) {
	const at = wire.AcceptedLen // the results, past the empty verifier and the accept state
	n, vlen := len(reply), len(verf)+(4-len(verf)%4)%4
	results := n - at
	body := at + vlen // where the protected body begins: past the verifier and the accept state
	head, tail := 4+4, 3+4+gssVerfRoom
	if h.cred.Service == wire.GSSSvcPrivacy {
		head, tail = 4+gss.WrapHeadroom+4, gss.WrapTailroom+3
	}
	if cap(reply)-n < vlen+head+tail {
		return reply, fmt.Errorf("nfs: RPCSEC_GSS: a reply with room for %d bytes, its protection needs %d", cap(reply)-n, vlen+head+tail)
	}
	reply = reply[:body+head+results]
	copy(reply[body+head:], reply[at:n])
	binary.BigEndian.PutUint32(reply[12:], wire.AuthGSS)
	binary.BigEndian.PutUint32(reply[16:], uint32(len(verf)))
	clear(reply[20+copy(reply[20:], verf) : body])
	binary.BigEndian.PutUint32(reply[body-4:], wire.AcceptSuccess)
	binary.BigEndian.PutUint32(reply[body+head-4:], h.seq)
	if h.cred.Service == wire.GSSSvcIntegrity {
		// rpc_gss_integ_data: databody_integ, the sequence number and the
		// results, then its checksum.
		data := reply[body+4:]
		binary.BigEndian.PutUint32(reply[body:], uint32(len(data)))
		sum, err := h.g.MIC(data)
		if err != nil {
			return reply, fmt.Errorf("nfs: RPCSEC_GSS: the results' checksum: %w", err)
		}
		for len(reply)%4 != 0 {
			reply = append(reply, 0)
		}
		return appendOpaqueIn(reply, sum), nil
	}
	// rpc_gss_priv_data: databody_priv, the sequence number and the results
	// sealed in the room left around them.
	tok, err := h.g.Wrap(reply[body+4:])
	if err != nil {
		return reply, fmt.Errorf("nfs: RPCSEC_GSS: the results' seal: %w", err)
	}
	binary.BigEndian.PutUint32(reply[body:], uint32(len(tok)))
	reply = reply[:body+4+len(tok)]
	for len(reply)%4 != 0 {
		reply = append(reply, 0)
	}
	return reply, nil
}

// appendOpaqueIn appends b to dst as an XDR opaque, within dst's capacity.
func appendOpaqueIn(dst, b []byte) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(b)))
	dst = append(dst, b...)
	for len(dst)%4 != 0 {
		dst = append(dst, 0)
	}
	return dst
}

// gssIdentity is an RPCSEC_GSS data call's Identity, which gss.Identity
// builds from its context and addr, its Protection the credential's service
// (RFC 21 section 11.1, RFC 20 section 4.4).
func gssIdentity(gh *gssHeader, addr netip.Addr) (vfs.Identity, error) {
	id, err := gss.Identity(gh.g, addr)
	if err != nil {
		return vfs.Identity{}, err
	}
	switch gh.cred.Service {
	case wire.GSSSvcIntegrity:
		id.Protection = vfs.ProtectionIntegrity
	case wire.GSSSvcPrivacy:
		id.Protection = vfs.ProtectionPrivacy
	default:
		id.Protection = vfs.ProtectionNone
	}
	return id, nil
}
