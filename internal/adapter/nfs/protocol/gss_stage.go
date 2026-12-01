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
)

// gssVerfRoom is what a reply's verifier grows by when the stage signs it:
// the MIC token in place of the empty AUTH_NONE body.
const gssVerfRoom = gss.MICTokenLen + (4-gss.MICTokenLen%4)%4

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
	if c.Program() == wire.ProgNFS && c.Version() == wire.VersNFS4 && c.Procedure() == wire.ProcCompound {
		gh.tag, gh.minor, gh.compound = wire.CompoundPrefix(gh.args)
	}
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
	// decision: a call at rpc_gss_svc_integrity or rpc_gss_svc_privacy is
	// refused AUTH_BADCRED once its header verified, before its sequence
	// number reaches the window, since the stage does not yet unwrap
	// rpc_gss_integ_data or rpc_gss_priv_data, and a protected body read as
	// arguments would run on ciphertext. Withdrawn when the stage unwraps
	// both bodies.
	if cred.Service != wire.GSSSvcNone {
		return gh, errAuthCred
	}
	switch ctx.check(cred.Seq, g.table.clock.Now()) {
	case verdictCtxProblem:
		return gh, errGSSCtxProblem
	case verdictDrop:
		return gh, errGSSDropped
	}
	gh.ctx, gh.g, gh.seq = ctx, ctx.g, cred.Seq
	return gh, nil
}

// Wrap signs the reply of a call whose context it holds: the MIC of the
// call's sequence number, or of an INIT's window, in place of the reply's
// empty AUTH_NONE verifier (RFC 2203 sections 5.2.3.1 and 5.3.3.2). A denied
// reply carries no verifier and is sent as it is, so a refusal is never
// signed under a key nothing proved (RFC 20 section 5.5). Once a DESTROY's
// reply is signed, its context is deleted. A reply with lent segments holds
// its header in a part Wrap does not reach, and is refused.
func (g *gssStage) Wrap(h core.Header, reply *resources.Buf) error {
	gh, ok := h.(*gssHeader)
	if !ok || gh.g == nil {
		return nil
	}
	if gh.cred.Proc == wire.GSSProcDestroy {
		defer g.table.delete(gh.cred.Handle)
	}
	if len(reply.B) < 12 || binary.BigEndian.Uint32(reply.B[8:]) != 0 {
		return nil // MSG_DENIED: no verifier to sign
	}
	if len(reply.AppendBuffers(make([][]byte, 0, 1))) != 1 {
		return errors.New("nfs: RPCSEC_GSS: a reply with lent segments, whose header Wrap cannot sign")
	}
	var seq [4]byte
	binary.BigEndian.PutUint32(seq[:], gh.seq)
	mic, err := gh.g.MIC(seq[:])
	if err != nil {
		return fmt.Errorf("nfs: RPCSEC_GSS: the reply's verifier: %w", err)
	}
	reply.B, err = wire.PutReplyVerifier(reply.B, wire.AuthGSS, mic)
	return err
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
